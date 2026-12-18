# Web Crawler (for LLM Training Data) — System Design Notes

> **Problem framing:** Build a distributed web crawler that starts from seed URLs, downloads pages, extracts and stores **text** for downstream LLM training (think the ingestion pipeline behind GPT-4 / Gemini / LLaMA pre-training data). The interview is about the *crawling machinery*, not the model training. Scale target: **10B pages, in under 5 days.**

These notes take the canonical Hello-Interview writeup (which states the problem well but hand-waves the concrete answers) and fill in the parts you actually get graded on at SDE-2 / senior+: **schemas, algorithms, back-of-envelope numbers, and the bad → optimal reasoning behind each choice.**

---

## 1. Requirements

### Functional (above the line — the top 3)

1. **Crawl the web starting from a given set of seed URLs.** Resolve DNS, fetch HTML from external servers.
2. **Extract text from each page and durably store it** for later processing.
3. **Extract linked URLs and feed them back** into the crawl frontier (this is what turns a fetcher into a *crawler*).

### Non-functional (the ones that actually drive the design)

Each NFR maps directly to a deep dive — this is the senior signal. If your NFRs are good, you never run out of things to say.

| NFR | What it means here | Drives deep dive |
|-----|--------------------|------------------|
| **Fault tolerance** | Failures (dead sites, timeouts, worker crashes) must not lose progress; resume cleanly | §5.1 — pipelining, retries, DLQ |
| **Politeness** | Respect `robots.txt`; ≤ 1 req/sec/domain; honor `Crawl-delay` | §5.2 — robots parsing, per-domain locks, rate limiter |
| **Scalability** | Handle 10B pages | §5.3 — horizontal crawler fleet, DNS scaling |
| **Efficiency** | Finish the crawl in < 5 days | §5.3 — parallelism math, dedup, crawler traps |

### Below the line (explicitly out of scope — say this out loud)

- **Functional:** the LLM training itself; non-text media (images/video/audio); JS-rendered/dynamic content (would need a headless browser like Puppeteer); auth-gated pages.
- **Non-functional:** security (malicious actors), cost optimization, legal/compliance/privacy.
- **Coverage caveat:** you cannot crawl *every* page — small/dark corners of the web are unreachable. State this assumption explicitly.

```mermaid
mindmap
  root((Web Crawler for LLM Training Data))
    Functional
      Crawl from seed URLs
      Extract and store text
      Extract links and follow
    Non-Functional
      Fault tolerance
        pipeline stages
        retries plus DLQ
      Politeness
        robots.txt
        1 req per sec per domain
        crawl-delay
      Scalability
        10B pages
      Efficiency
        under 5 days
    Below the line
      LLM training itself
      Non-text media
      JS-rendered pages
      Auth pages
      Security Cost Compliance
```

---

## 2. Core Entities & Schemas

The notes gloss over the data model — this is the value-add. Two entities carry the whole system: **URL** (per-page state) and **Domain** (per-host politeness state).

```mermaid
erDiagram
    DOMAIN ||--o{ URL : hosts
    URL ||--o{ URL : "links to (depth + 1)"
    URL {
        string id PK "UUID or hash of normalized URL"
        string url UK "normalized, canonical"
        string domain FK
        string status "PENDING FETCHED PARSED FAILED"
        string s3_html_link "raw HTML location"
        string s3_text_link "extracted text location"
        string content_hash "GSI — for content-level dedup"
        int depth "hops from seed; trap guard"
        timestamp last_crawl_time
    }
    DOMAIN {
        string domain PK
        text robots_rules "parsed disallow list"
        int crawl_delay_seconds
        timestamp last_crawl_time "for crawl-delay enforcement"
    }
```

**Why these fields:**

- `status` gives us an idempotent state machine (`PENDING → FETCHED → PARSED`, or `→ FAILED`). Lets a restarted worker know what's already done.
- `content_hash` on a **GSI / secondary index** enables content-level dedup (different URLs, identical bytes — very common on the web) without a table scan.
- `depth` is the **crawler-trap** guard: hops from the seed (seed = 0), *not* URL path segments.
- `s3_html_link` + `s3_text_link` are separate because fetching (expensive) and parsing (cheap, re-runnable) are decoupled stages — re-parsing never re-fetches.
- The `Domain` table isolates politeness state so the hot per-page path doesn't carry robots rules around.

**Store choice:** DynamoDB is a clean fit (key-value access by `id`, GSI on `content_hash`, massive write throughput, no relational joins needed). PostgreSQL/MySQL also work if you prefer a relational option and are comfortable indexing at scale.

**Anti-pattern to call out:** never put raw HTML in the queue. Queues aren't built for large payloads and it's expensive. The queue message is just the **URL id**; the bytes live in S3.

---

## 3. System Interface & API

This is a **data-processing system, not a user-facing one** — so instead of REST endpoints, define the system boundary as an I/O contract, then the internal stage contracts.

**System boundary**

- **Input:** `seedUrls: List<URL>` — almost always provided by the interviewer. (If asked to source them yourself: top search engines, major news, social platforms, web directories.)
- **Output:** extracted **text blobs in S3**, keyed for the ML team to consume.

**Internal stage contracts** (the real "API" here):

```
enqueueUrl(url, depth)            -> pushes {urlId} to Frontier Queue (SQS)
fetch(urlId)                      -> DNS resolve, GET html, write S3, status=FETCHED, enqueue parse
parse(urlId)                      -> read HTML from S3, extract text -> S3, extract links -> enqueueUrl
```

**Security notes** (apply the standard rules even though there's no logged-in user):

- **Never trust fetched content as instructions.** Page bytes are *data*, never something that steers the crawler (guards against SSRF-style link injection pointing at internal IPs — validate/normalize every extracted URL, block private ranges `10.x`, `169.254.169.254`, etc.).
- **IDs are server-generated** (`id` = hash of normalized URL), never taken from page content.
- **Timestamps are server-set** (`last_crawl_time`), never read from the page.
- **Re-read authoritative state from the DB by `id`** — a worker acts on `status`/`depth` from the Metadata DB, not on values carried in a possibly-stale queue message.
- **Enforce a `Content-Length` / size cap** (HEAD request first) so a malicious huge file can't exhaust a worker.

---

## 4. High-Level Design (built incrementally)

Start dead simple, satisfy one functional requirement at a time, add exactly one component per step. Deep dives (§5) then harden it.

### Step 1 — FR1: Crawl from seed URLs

Frontier Queue holds URLs; a Crawler pops one, resolves DNS, fetches the page.

```mermaid
flowchart LR
    FQ["Frontier Queue<br/>(seed URLs)"] --> CR["Crawler<br/>fetch page"]
    CR -->|resolve host| DNS["DNS"]
    CR -->|GET html| WEB["External Webpage"]
```

### Step 2 — FR2: Extract text and store it durably

Add **S3** for the raw HTML and the extracted text, and a **Metadata DB** to track per-URL state. Crucially, we *store the HTML first*, then parse — so a parse-logic change never forces a re-fetch.

```mermaid
flowchart LR
    FQ["Frontier Queue"] --> CR["Crawler<br/>fetch + store"]
    CR --> DNS["DNS"]
    CR --> WEB["Webpage"]
    CR -->|raw HTML| S3H[("S3: HTML")]
    CR -->|status, links| MDB[("Metadata DB")]
    CR -->|extract text| S3T[("S3: Text")]
```

### Step 3 — FR3: Extract links and follow them (close the loop)

The crawler extracts outbound links and pushes them back onto the Frontier Queue. Now it self-sustains from the seeds.

```mermaid
flowchart LR
    FQ["Frontier Queue"] --> CR["Crawler<br/>fetch, store, extract links"]
    CR --> DNS["DNS"]
    CR --> WEB["Webpage"]
    CR --> S3H[("S3: HTML")]
    CR --> S3T[("S3: Text")]
    CR --> MDB[("Metadata DB")]
    CR -->|new URLs| FQ
```

**Components:**

- **Frontier Queue** — URLs still to crawl. Candidates: Kafka, Redis, SQS (decided in §5.1).
- **Crawler** — fetch, extract text, extract links. Scaled out in §5.3.
- **DNS** — hostname → IP. Caching/failover discussed in §5.3.
- **Webpage** — external servers (outside our system boundary).
- **S3** — blob storage for HTML + text; cheap, durable, effectively infinite. (GCS/Azure Blob equivalent.)

This works but the single "do-everything" Crawler is a fault-tolerance liability. On to the deep dives.

---

## 5. Deep Dives

### 5.1 Fault tolerance — don't lose progress

**The problem:** the Step-3 crawler does *everything* — DNS, fetch, store, extract text, extract links. One task failing (usually the **fetch** — dead sites, slow connections, oversized pages) loses all progress for that unit of work. And fetch is by far the flakiest step.

**Fix #1 — pipeline the stages.** Split the monolith into independently-scalable, independently-retryable stages, connected by a queue and S3:

- **URL Fetcher (Crawler):** DNS + GET → write raw HTML to S3 → set `status=FETCHED` → enqueue to Parsing Queue.
- **Parsing Worker:** read HTML from S3 → extract text → S3 → extract links → enqueue back to Frontier. (Text + link extraction are both cheap; keep them one stage.)

> Whenever you see a data-processing question, **reach for a pipeline first.** It isolates failures per stage, lets each stage scale/optimize independently, and makes you robust to changing requirements — e.g. the ML team later wants alt-text included in extraction; you swap the parse function without re-fetching 10B pages.

**Fix #2 — retry the fetch with exponential backoff (bad → optimal):**

```mermaid
flowchart TB
    subgraph BAD["❌ Bad — in-memory timer"]
        B1["sleep(few sec), try again"]
        B2["Lost if crawler dies;<br/>few seconds rarely enough"]
        B1 --> B2
    end
    subgraph GOOD["🟡 Good — Kafka, hand-rolled retry"]
        G1["retry topic + next-fetch-time<br/>stored in the message"]
        G2["Works, but complex to<br/>build and maintain"]
        G1 --> G2
    end
    subgraph OPT["✅ Optimal — SQS visibility timeout + DLQ"]
        O1["ChangeMessageVisibility keyed on<br/>ApproximateReceiveCount → backoff"]
        O2["maxReceiveCount → auto Dead-Letter Queue<br/>(offline after 5 tries)"]
        O1 --> O2
    end
    BAD --> GOOD --> OPT

    classDef bad fill:#ffd6d6,stroke:#c0392b,color:#000;
    classDef good fill:#fff3cd,stroke:#e0a800,color:#000;
    classDef opt fill:#d4edda,stroke:#28a745,color:#000;
    class B1,B2 bad;
    class G1,G2 good;
    class O1,O2 opt;
```

**Why SQS wins here:** the **visibility timeout** is the native primitive. When a consumer receives a message but doesn't delete it, the message reappears after the timeout (default 30s, up to 12h). We read `ApproximateReceiveCount`, compute a backoff (`base * 2^receiveCount` + jitter), and call `ChangeMessageVisibility` to hide it that long. After `maxReceiveCount` (say 5), the **redrive policy** auto-moves it to a **DLQ** — no custom retry service to build (which is Kafka's cost). Kafka *can* do this, but you'd hand-roll the retry topic + timing logic.

**Fix #3 — worker crash = no data loss.** A URL stays in the queue until its work is *confirmed*:

- **SQS:** the message is only **deleted after** HTML is durably in S3. If the crawler dies mid-flight, the visibility timeout expires and another crawler picks it up. Same guarantee for the parsing stage.
- **Kafka (contrast):** offsets aren't committed until processing succeeds; a new consumer resumes from the last committed offset.

This is the "retry / timeout / recovery" workflow — the crawler analog of a durable, human-out-of-the-loop retry loop:

```mermaid
flowchart TD
    START([URL in Frontier Queue]) --> RECV[Crawler receives message]
    RECV --> FETCH{Fetch HTML<br/>succeed?}
    FETCH -->|Yes| STORE[Write HTML to S3<br/>status = FETCHED]
    STORE --> DEL[Delete message from queue]
    DEL --> DONE([Enqueue to Parsing Queue])
    FETCH -->|No / worker dies| VIS{ApproximateReceiveCount<br/>&lt; maxReceiveCount?}
    VIS -->|Yes| BACKOFF["ChangeMessageVisibility<br/>= base * 2^count + jitter"]
    BACKOFF -->|timeout expires| RECV
    VIS -->|No, exceeded 5| DLQ([Move to Dead-Letter Queue<br/>— site considered offline])
```

```mermaid
flowchart LR
    FQ["Frontier Queue (SQS)"] --> CR["Crawler<br/>fetch + store"]
    CR --> DNS["DNS"]
    CR --> WEB["Webpage"]
    CR --> S3H[("S3: HTML")]
    CR --> MDB[("Metadata DB<br/>URL: id,url,s3Link,lastCrawlTime")]
    CR --> PQ["Parsing Queue (SQS)"]
    PQ --> PW["Parsing Worker<br/>1. read HTML from S3<br/>2. text → S3<br/>3. links → Frontier"]
    PW --> S3T[("S3: Text")]
    PW -->|new URLs| FQ
    CR -.retry w/ backoff.-> DLQ["DLQ"]
```

---

### 5.2 Politeness — robots.txt + rate limiting

**`robots.txt` primer:**
```
User-agent: *
Disallow: /private/
Crawl-delay: 10
```
`User-agent` = who the rules apply to; `Disallow` = paths you can't crawl; `Crawl-delay` = seconds between requests. Note: `Crawl-delay` isn't in the official Robots Exclusion Protocol (Googlebot ignores it) — but honoring it is good etiquette and appropriate for us.

**Two obligations:** (a) respect `robots.txt`, (b) cap ourselves at ~1 req/sec/domain.

**(a) Respect robots.txt.** Fetch it **once per domain** (discuss refresh cadence with interviewer; assume one-time for simplicity), parse it, store the rules + `crawl_delay` in the **Domain** table. Then per URL:

1. Pull URL off Frontier.
2. Look up domain rules in Metadata DB.
3. If **disallowed** → ack/delete the message, move on.
4. If allowed → check `Crawl-delay` vs `Domain.last_crawl_time`.
5. If delay hasn't elapsed → `ChangeMessageVisibility` to defer this message (don't busy-wait).
6. If elapsed → crawl, then update `last_crawl_time`.

> `DelaySeconds` only applies to *new* sends. Our messages are already in-flight, so we defer with **ChangeMessageVisibility** (extendable up to 12h).

**The race (bad → optimal):** With N crawlers, two can pull URLs for the *same domain* at once, both read a stale `last_crawl_time`, and both hit the site — violating politeness.

```mermaid
flowchart TB
    subgraph BAD["❌ Bad — read last_crawl_time, then crawl"]
        B1["Crawler A reads t=stale<br/>Crawler B reads t=stale"]
        B2["Both crawl same domain<br/>same second → rude"]
        B1 --> B2
    end
    subgraph OPT["✅ Optimal — atomic per-domain lock"]
        O1["Redis SET domain NX PX=delay<br/>(atomic acquire, TTL = crawl delay)"]
        O2["Lock holder crawls;<br/>loser defers via ChangeMessageVisibility"]
        O1 --> O2
    end
    BAD --> OPT
    classDef bad fill:#ffd6d6,stroke:#c0392b,color:#000;
    classDef opt fill:#d4edda,stroke:#28a745,color:#000;
    class B1,B2 bad;
    class O1,O2 opt;
```

The atomic acquire (`SET key NX PX <delayMs>`) is the fix — only one crawler wins the domain within the delay window; the TTL auto-releases so a dead crawler can't deadlock the domain.

```mermaid
sequenceDiagram
    participant A as Crawler A
    participant B as Crawler B
    participant R as Redis (per-domain lock)
    participant S as example.com
    A->>R: SET lock:example.com NX PX=10000
    R-->>A: OK (acquired)
    B->>R: SET lock:example.com NX PX=10000
    R-->>B: nil (already held)
    B->>B: ChangeMessageVisibility → defer 10s
    A->>S: GET /page  (polite, 1 req)
    S-->>A: 200 HTML
    A->>R: (TTL expires after crawl-delay)
    Note over B: retries after visibility timeout,<br/>now acquires the lock
```

**(b) Global rate limit — 1 req/sec/domain.** A centralized store (Redis) tracks per-domain request counts with a **sliding-window** algorithm; each crawler checks before firing. Problem: **synchronized retries** — many crawlers wake at the window reset, all retry, one wins, repeat (thundering herd). **Fix: jitter** — a small random delay per crawler desynchronizes them.

```mermaid
flowchart LR
    FQ["Frontier Queue (SQS)"] --> CR["Crawler"]
    CR -->|acquire| RL["Rate Limiter + per-domain lock<br/>(Redis, sliding window + jitter)"]
    CR --> DOM[("Domain table<br/>domain, lastCrawlTime, robots")]
    CR --> DNS["DNS"]
    CR --> WEB["Webpage"]
    CR --> S3H[("S3: HTML")]
    CR --> PQ["Parsing Queue"]
    PQ --> PW["Parsing Worker"]
    PW --> S3T[("S3: Text")]
    PW --> FQ
```

---

### 5.3 Scale to 10B pages + finish in < 5 days

Save scaling for last — you now see the whole system (e.g. you wouldn't have known the parser workers were a scaling target if you'd done this first).

**Back-of-envelope: how many crawler machines?** This is an **I/O-bound** job, so reason from bandwidth.

- A network-optimized AWS instance (`c6in.32xlarge` / `c7gn.16xlarge`) does **~200 Gbps**.
- `200e9 bits/s ÷ 8 ÷ 2 MB/page ≈ 12,500 pages/sec` (theoretical ceiling).
- Realistically ~**30% utilization** (server latency, DNS, politeness, retries) → `12,500 × 0.30 ≈ 3,750 pages/sec` per machine.
- Single machine: `10e9 ÷ 3,750 ≈ 2.67e6 s ≈ 30.9 days`.
- Scales linearly → **`30.9 / 8 ≈ 3.9 days` on 8 machines** < 5-day budget. ✅

> The trick that reconciles "1 req/sec/domain" with "3,750 pages/sec": we crawl **millions of domains in parallel**. Any one domain sees ≤1/sec; aggregate throughput is huge because each crawler holds thousands of concurrent connections to *different* hosts.

**Parser workers:** cheap, embarrassingly parallel. Don't estimate — **autoscale** on Parsing Queue depth (Lambda / ECS-Fargate / KEDA on K8s).

**DNS is the sneaky bottleneck.** At thousands of req/sec across millions of unique hosts, DNS resolution dominates — the classic **Mercator crawler** paper found DNS was up to **70% of a thread's elapsed time** before they built a custom resolver. Mitigations:

- **DNS caching** in the crawler — all URLs on a domain reuse one lookup.
- **Multiple DNS providers, round-robin** — spreads load, dodges per-provider rate limits. (A staff candidate's real-world answer — simple and practical beats "academic.")

**Efficiency: don't re-crawl.** Two layers of dedup:

1. **URL-level dedup** — before enqueueing, check the URL table; if `id` exists, skip. First line of defense.
2. **Content-level dedup** — different URLs, identical bytes (`example.com` vs `www.example.com`; mirrored content across domains). Hash the fetched content and compare.

```mermaid
flowchart TB
    subgraph A["Option A — hash column + DB index (GSI)"]
        A1["Store content_hash on URL,<br/>index it (GSI)"]
        A2["Exact; index is large but modern<br/>DBs handle it fine. Practical winner."]
        A1 --> A2
    end
    subgraph B["Option B — Bloom filter (RedisBloom)"]
        B1["BF.ADD / BF.EXISTS on hashes"]
        B2["Tiny + fast, but false positives<br/>(may skip an uncrawled page). Overkill here."]
        B1 --> B2
    end
    classDef opt fill:#d4edda,stroke:#28a745,color:#000;
    classDef good fill:#fff3cd,stroke:#e0a800,color:#000;
    class A1,A2 opt;
    class B1,B2 good;
```

The **GSI-on-hash** approach is the pragmatic pick: exact, simple, and modern indexes handle the write overhead well. A Bloom filter is a fun answer (definitely-not-present vs probably-present, tunable FP rate by size/#hashfns) but its false positives can make you *silently drop pages you haven't crawled* — a bad trade for pre-training coverage.

**Crawler traps.** Pages that self-link infinitely (or fan out enormously) to trap you. Fix: **max depth** — `depth` = link-hops from seed (seed=0), increment on each followed link, stop a branch past a threshold (~15–20). (Depth = hops, *not* path segments.)

---

## 6. Final Design

```mermaid
flowchart LR
    FQ["Frontier Queue (SQS)"] --> CR["Crawler<br/>fetch + store HTML"]
    CR -->|acquire| RLD["Rate Limiter + DNS Cache<br/>+ per-domain lock (Redis)"]
    CR --> DOM[("Domain table<br/>domain, lastCrawlTime, robots")]
    CR --> DNS["DNS<br/>(cached, multi-provider)"]
    CR --> WEB["External Webpage"]
    CR -->|raw HTML| S3H[("S3: HTML")]
    CR -->|status| MDB[("Metadata DB — URL<br/>id, url, s3Link,<br/>lastCrawlTime, hash(GSI), depth")]
    CR -.retry+backoff.-> DLQ["DLQ"]
    CR --> PQ["Parsing Queue (SQS)"]
    PQ --> PW["Parsing Worker<br/>check hash → text→S3 →<br/>extract + dedup links"]
    PW --> S3T[("S3: Text (LLM corpus)")]
    PW --> MDB
    PW -->|new, deduped URLs| FQ
```

**Full happy-path sequence (end to end):**

```mermaid
sequenceDiagram
    autonumber
    participant FQ as Frontier Queue (SQS)
    participant C as Crawler
    participant RL as Redis (lock/rate/DNS cache)
    participant DB as Metadata DB
    participant DNS as DNS
    participant W as Webpage
    participant S3 as S3
    participant PQ as Parsing Queue
    participant P as Parser Worker

    FQ->>C: receive {urlId}
    C->>DB: load URL + Domain (robots, crawl-delay)
    alt disallowed by robots.txt
        C->>FQ: delete message (skip)
    else allowed
        C->>RL: SET lock:domain NX PX=delay
        alt lock not acquired / delay not elapsed
            C->>FQ: ChangeMessageVisibility (defer)
        else lock acquired
            C->>RL: DNS cache lookup (miss → resolve)
            RL->>DNS: resolve host
            DNS-->>C: IP
            C->>W: HTTP HEAD (size check) + GET
            W-->>C: 200 HTML
            C->>S3: put raw HTML
            C->>DB: status=FETCHED, s3Link, lastCrawlTime
            C->>PQ: enqueue {urlId}
            C->>FQ: delete message (done)
        end
    end
    PQ->>P: receive {urlId}
    P->>S3: get raw HTML
    P->>P: hash content → dedup check (GSI)
    alt duplicate content
        P->>PQ: delete (skip parse)
    else new content
        P->>S3: put extracted text
        P->>DB: status=PARSED, s3TextLink, content_hash
        P->>P: extract + normalize links
        loop each new link (depth < max)
            P->>DB: exists? (URL-level dedup)
            P->>FQ: enqueue {new urlId, depth+1}
        end
        P->>PQ: delete message (done)
    end
```

---

## 7. What each level is expected to deliver

| Level | Expectation |
|-------|-------------|
| **Mid (SDE-1/E3)** | Get the simple end-to-end HLD working: Frontier Queue → Crawler → S3, links looped back. Recognizes need for a queue and blob storage. May need prompting on fault tolerance / politeness. |
| **Senior (SDE-2/E5)** | Drives the NFRs into deep dives unprompted. Pipelines the stages, explains SQS visibility-timeout retries + DLQ, robots.txt + per-domain rate limiting, and does the BOE scaling math. Justifies queue/DB tech choices with trade-offs. |
| **Staff (E6+)** | Anticipates second-order problems: DNS as the hidden bottleneck (+ multi-provider round-robin), thundering-herd on rate-limit reset (+ jitter), content-level vs URL-level dedup trade-offs, crawler traps, and forward-compat (re-parse without re-fetch; URL Scheduler for continual crawls). Frames everything as trade-offs and reasons about failure modes and real-world constraints, not textbook answers. |

---

## 8. Trade-off Cheat Sheet

| Decision | Options | Pick & why |
|----------|---------|-----------|
| Frontier / Parsing queue | Kafka · Redis · **SQS** | **SQS** — visibility timeout gives free backoff, redrive policy gives free DLQ, managed scaling. Kafka needs hand-rolled retries. |
| Retry / backoff | in-mem timer · Kafka retry topic · **SQS ChangeMessageVisibility** | SQS — durable across crash, `ApproximateReceiveCount`-driven backoff, auto-DLQ at `maxReceiveCount`. |
| Metadata store | **DynamoDB** · PostgreSQL/MySQL | DynamoDB — KV by `id`, GSI on hash, huge write throughput, no joins needed. |
| Blob store | **S3** · GCS · Azure Blob | S3 — cheap, durable, effectively infinite for HTML + text. |
| Payload in queue? | **No — store id only** | HTML in a queue is an anti-pattern (cost, size limits). Bytes → S3. |
| Per-domain politeness | naive read-then-crawl · **Redis SET NX + TTL lock** | Atomic lock prevents two crawlers hitting one domain; TTL auto-releases. |
| Rate-limit fairness | plain sliding window · **+ jitter** | Jitter breaks synchronized thundering-herd retries. |
| Content dedup | **hash + GSI index** · Bloom filter | Index — exact, simple, modern DBs handle it. Bloom = cool but FPs silently drop real pages. |
| DNS at scale | 3rd-party only · **cache + multi-provider round-robin** | Cache kills repeat lookups; multi-provider dodges rate limits (DNS was ~70% of thread time in Mercator). |
| Trap protection | path-segment limit · **max link-depth (15–20)** | Depth = hops from seed; stops infinite self-linking branches. |
| Parser fleet sizing | fixed · **autoscale on queue depth** | Cheap stage; Lambda/Fargate scale with Parsing Queue backlog. |

**Extra deep dives if time remains:** dynamic/JS content (headless Puppeteer); monitoring (Datadog/New Relic on crawler + parser health); large-file guard (HEAD → `Content-Length` skip > 10MB); **continual updates** (add a *URL Scheduler* — parsers write URLs to DB, scheduler enqueues by last-crawl-time/popularity instead of parsers enqueuing directly); **priority crawling** (multiple SQS queues by priority, poll high first; Kafka → separate topics per priority).

---

## 9. Mock Interview — Staff-Level Curveballs

**Q1. Your Redis per-domain lock and rate limiter are now a single point of failure and a hot shard. What breaks at 3,750 pages/sec × millions of domains, and how do you fix it?**
Redis becomes a throughput bottleneck and a SPOF. Fixes: (1) **shard by domain hash** across a Redis Cluster so lock/rate keys distribute — domain locking is naturally partitionable since keys are independent per host; (2) run **Redis in HA** (replica + Sentinel/Cluster failover); (3) push the "1 req/sec/domain" enforcement **local** where possible — since a domain's URLs can be *routed to a consistent crawler* (partition the Frontier Queue by domain hash), most rate-limiting becomes in-process and Redis only arbitrates cross-partition edges. *Trade-off:* domain-affinity routing reduces Redis load but risks hot-domain skew (one crawler stuck on a giant domain) — mitigate with work-stealing or per-domain sub-queues.

**Q2. Partitioning the Frontier Queue by domain guarantees politeness locally but creates stragglers — a few giant domains (Wikipedia, Reddit) dominate one partition while others idle. How do you keep the fleet balanced *and* polite?**
This is the core tension: politeness wants domain-affinity, efficiency wants even load. Answer: **decouple "ready to crawl" from "waiting on crawl-delay."** Keep a per-domain queue; a scheduler round-robins across domains that are *eligible now* (delay elapsed), so a giant domain contributes at most 1 URL/sec into the active pool and never starves others. Giant domains simply take longer (bounded by their own crawl-delay) — which is correct and unavoidable given politeness. *Design tweak:* this pushes you toward the **URL Scheduler** component (from §8 continual-crawl), promoted from optional to central.

**Q3. Two different domains serve byte-identical content, but one updates daily and one is a frozen mirror. Your content-hash dedup skips the second forever. For an LLM corpus, is that always right? When is it wrong?**
Mostly right (dedup improves training data quality — duplicate text biases the model). But it's wrong when you *want* freshness/provenance or when near-dup (not exact) matters. Exact-hash misses **near-duplicates** (one extra ad, whitespace, boilerplate diff). *Tweak:* upgrade content dedup to **MinHash/SimHash + LSH** for near-dup clustering, and keep dedup as a **downstream corpus-cleaning stage** rather than a crawl-time hard skip — so you still fetch/store, but the ML team dedups with tunable similarity. *Trade-off:* stores more bytes (cheap on S3) but preserves provenance and near-dup control (valuable for training).

**Q4. A malicious site returns a valid `robots.txt` but then serves a 50GB gzip bomb, or dynamically generates infinite unique URLs that all pass your hash/depth checks. How do you defend?**
Layered defenses: (1) **HEAD first** + `Content-Length` cap (skip > 10MB) and **decompressed-size limit** to defeat gzip bombs (stop decompression past a byte budget); (2) **per-domain page budget** — cap total pages/domain so an infinite-URL generator can't consume the whole crawl; (3) **depth limit** (already have it) plus **URL-pattern entropy detection** (many unique URLs, near-identical content hashes → trap signal, back off the domain); (4) treat all fetched URLs as **untrusted** — normalize and block private IP ranges / SSRF targets before enqueueing. *Trade-off:* per-domain budgets risk under-crawling legitimately huge sites; make the budget domain-tier-aware (higher for high-authority domains).

**Q5. The 5-day deadline is fixed, but on day 3 you're at 40% because ~half the crawl budget is being eaten by slow/timing-out sites (long-tail latency). How do you finish on time?**
Root cause: fetch latency variance, not bandwidth. Fixes: (1) **aggressive timeouts + fast-fail** — a p99-slow site shouldn't hold a connection; short connect/read timeouts, send to DLQ-style retry with long backoff so slow sites don't block the fast majority; (2) **concurrency, not machines** — since it's I/O-bound, raise concurrent connections per crawler (event-loop / async) so slow sites don't idle a thread; if bandwidth utilization is still < 30%, the bottleneck is concurrency/DNS, not raw capacity; (3) **prioritize high-yield domains** first (priority queues) so the corpus is *usefully* large even if the tail never finishes; (4) horizontal scale is the last lever — it's linear, so add machines only after fixing per-machine efficiency. *Trade-off:* short timeouts drop some legitimately-slow-but-valuable pages — accept it against a hard deadline, and re-queue them for a post-deadline sweep.

**Q6. Where exactly is your exactly-once vs at-least-once boundary? Walk me through a crash that double-stores or double-enqueues, and why it's fine (or how you make it fine).**
SQS gives **at-least-once**, so duplicates are expected. Two dup scenarios: (a) crawler stores HTML to S3, crashes *before* deleting the SQS message → another crawler re-fetches and re-stores. Fine because S3 puts are **idempotent by key** (`s3://html/{urlId}`) — same key overwrites, no dup data. (b) Parser extracts links and enqueues them, crashes before deleting → links re-enqueued. Fine because **URL-level dedup** on `id` (hash of normalized URL) makes enqueue idempotent — the second copy is skipped at the DB check. The invariant: **make every side effect idempotent (keyed by deterministic id), delete the message only after the durable write succeeds.** That converts at-least-once delivery into effectively-once *effects* without distributed transactions. *Trade-off:* the DB existence-check on enqueue is an extra read per link, but far cheaper than a re-fetch, and it's the same GSI you already maintain.
