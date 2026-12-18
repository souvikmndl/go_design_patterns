# Google News — System Design Notes

> Aggregator that pulls articles from thousands of publishers worldwide and serves an infinitely-scrollable feed. It does **not** host content — it points to the publisher's site. That single fact shapes the whole design: our job is *discovery + fast delivery of metadata + thumbnails*, not content storage.

---

## 1. Requirements

### Functional (above the line — the 3 that matter)
1. View an **aggregated feed** of articles from thousands of publishers worldwide.
2. **Infinitely scroll** the feed.
3. **Click through** an article → redirect to the publisher's site for the full read.

### Below the line (explicitly out of scope)
- Feed customization by interest, save-for-later, social sharing. *(Personalization and categories are covered as bonus deep dives, but I'd scope them out in a 35-min interview unless asked.)*

### Non-functional (core)
| NFR | Target | Drives which deep dive |
|-----|--------|------------------------|
| **Availability >> consistency** (CAP) | Stale news beats no news | Regional Redis + replicas; multi-region deployment |
| **Scale** | 100M DAU, spikes to 500M | Pre-computed feeds, horizontal stateless services, read replicas |
| **Low latency feed load** | < 200ms p99 | CDC-driven pre-computed feeds in Redis |
| **Freshness** *(implied by "news")* | Article visible < 30 min of publish | Ingestion pipeline: tiered polling → scraping → webhooks |

**Why availability over consistency?** News is not money. A user seeing a feed that's 30 seconds behind is fine; a user seeing an error page during a breaking-news spike is not. So we pick AP and lean on eventual consistency everywhere.

```mermaid
mindmap
  root((Google News))
    Functional
      Aggregated feed from 1000s of publishers
      Infinite scroll
      Click through to publisher site
    Non-Functional
      Availability over Consistency
      100M DAU spike to 500M
      Feed load under 200ms
      Freshness under 30 min
    Out of Scope
      Feed customization
      Save for later
      Social sharing
```

---

## 2. Core Entities

Three entities. The interesting part is the **fields the canonical notes skip** — the ones that actually make the deep dives work (`hash` for dedup, `scrapeType`/`priority` for ingestion, `region`/`category` for feed sharding).

```mermaid
erDiagram
    PUBLISHER ||--o{ ARTICLE : publishes
    USER }o--|| REGION : "belongs to"
    ARTICLE }o--|| REGION : "tagged with"

    PUBLISHER {
        string id PK
        string name
        string url
        string rssFeedUrl
        enum   scrapeType "RSS | WEB | WEBHOOK"
        int    priority "1=high 2=mid 3=low"
        string region
        datetime lastScraped
        string webhookSecret "HMAC key"
    }
    ARTICLE {
        string   id PK "ULID - time-ordered"
        string   publisherId FK
        string   title
        string   summary
        string   url "publisher deep link"
        string   thumbnailUrl "our S3/CDN url"
        string   region
        string   category
        string   hash "SimHash of title+body for dedup"
        datetime publishDate
    }
    USER {
        string id PK
        string region "inferred from IP or set"
    }
```

**Why ULID for `Article.id`?** A ULID is a 128-bit identifier that is *lexicographically sortable by creation time* (timestamp in the high bits, randomness in the low bits — invented by Alizain Feerasta as a UUID alternative). Because articles are ingested chronologically, a ULID gives us monotonic-ish IDs **for free**, which collapses our entire pagination problem into "sort by id." More on that in Deep Dive 1.

---

## 3. API Design

One real endpoint. Everything else is a browser redirect.

```
# Feed (starts offset-based; evolves to cursor-based in Deep Dive 1)
GET /feed?cursor={opaque}&limit=20&region=US&category=sports  ->  { articles: Article[], nextCursor }

# Click tracking (out of scope, but this is the shape)
GET /article/{id}  ->  302 redirect to Article.url   (logs the click first)

# Ingestion (internal / partner-facing)
POST /webhooks/article-published   (publisher pushes new article; HMAC-signed)
```

**Security notes (staff-level habits):**
- **Never trust the client for `region`.** Derive it server-side from IP/geo or an authenticated session claim. A client-supplied region is a hint at best, not authority.
- **Server generates all timestamps.** `publishDate` comes from the RSS/webhook payload but is validated and clamped server-side; never let a publisher backdate into the future to pin their article to the top.
- **Webhook auth = shared secret + HMAC signature** over the payload (like Stripe/GitHub webhooks). Verify the signature *and* rate-limit per publisher, or a leaked key floods the feed.
- **The redirect endpoint is a click-logger**, not a proxy — 302 to the publisher and log asynchronously so tracking never adds latency to the click.

---

## 4. High-Level Design (built one requirement at a time)

### FR1 — Aggregated feed

Two very different halves: **ingestion** (write-heavy, batchy, background) and **serving** (read-heavy, real-time, user-facing). We split them because they scale, deploy, and fail independently.

```mermaid
flowchart LR
    subgraph Ingestion
        DC[Data Collection Service]
        PUB[(External Publishers)]
    end
    subgraph Serving
        C[Client]
        GW[API Gateway<br/>auth, routing, rate limit]
        FS[Feed Service]
    end
    DB[(Database)]
    S3[(S3 - thumbnails)]

    PUB -- RSS/API --> DC
    DC -- write articles --> DB
    DC -- store thumbs --> S3
    C --> GW --> FS
    FS -- query recent by region --> DB
    C -- load thumbs --> S3
```

- **Data Collection Service** polls publisher RSS feeds/APIs, extracts metadata, downloads the hero image → resizes → S3, writes the article row.
- **Why re-host thumbnails instead of hot-linking?** Publisher image servers are slow, change URLs, or go down — and we want to standardize size/quality. We control the user experience; we don't outsource it to 10,000 origin servers.
- **Feed Service** reads recent articles for the user's region, ordered by publish date.

### FR2 — Infinite scroll

Start naive: **offset pagination** — `GET /feed?page=2&limit=20` → `LIMIT 20 OFFSET 20`. Works in a demo, breaks under a live news feed (Deep Dive 1 fixes it).

### FR3 — Click → redirect

Free. The browser navigates to `Article.url`. We're an aggregator; we don't host the article. (In real life we'd bounce through a click-logging endpoint for analytics.)

### Happy-path: a feed request end-to-end

```mermaid
sequenceDiagram
    participant C as Client
    participant GW as API Gateway
    participant FS as Feed Service
    participant R as Redis (regional feed)
    participant DB as Database
    C->>GW: GET /feed?region=US&limit=20&cursor=...
    GW->>FS: route (after auth + rate limit)
    FS->>R: ZREVRANGE feed:US by cursor
    alt cache hit (normal)
        R-->>FS: 20 article metas
    else cache miss (cold/rare)
        FS->>DB: SELECT ... WHERE region=US ORDER BY id DESC
        DB-->>FS: rows
        FS->>R: warm cache
    end
    FS-->>C: articles + nextCursor
    C->>C: render feed, thumbs from CDN
```

---

## 5. Deep Dives (bad → good → great → optimal)

### Deep Dive 1 — Pagination that doesn't drift

**Problem:** On a busy news day, 50–100 articles/hour get inserted at the *top* of the feed. With offset pagination, page 3 shifts under the user → they see **duplicates or skip** breaking news.

- **Bad — offset:** `LIMIT/OFFSET`. Drifts as new rows arrive; also `OFFSET 100000` forces the DB to scan-and-discard.
- **Good — timestamp cursor:** `WHERE published_at < :cursor ORDER BY published_at DESC`. Stable relative to a fixed point, no drift. **But** many articles share identical timestamps (batch imports) → we skip rows at the boundary.
- **Great — composite cursor `(published_at, id)`:** `WHERE (published_at, id) < (:ts, :id)` with a composite index. Tuple comparison gives total ordering, ties broken by id. This is what Twitter/Instagram timelines do. Cost: cursor encoding/decoding complexity.
- **Optimal — monotonic id (ULID) cursor:** design IDs to increase with time, then the cursor is *just an id*: `WHERE id < :cursor ORDER BY id DESC LIMIT 20`. No timestamps, no tuples, single-column index. Timestamp collisions vanish because each id is unique and ordered.

**Trade-off:** ULID must be chosen up front — retrofitting monotonic IDs onto a UUID system is a painful migration. For a greenfield news feed, it's the cleanest choice, so we pick it.

### Deep Dive 2 — < 200ms feed load at 1B requests/day *(the hard one)*

100M DAU × 5–10 refreshes = **0.5–1B feed requests/day**. Hitting the DB per request is dead on arrival.

- **Bad — query DB every request:** millions of concurrent region-filtered scans. Blows past 200ms and melts the DB.
- **Good — cache-aside with TTL:** Redis sorted set per region (`feed:US`), 30-min TTL, cache-aside on miss. Cuts DB load hugely. **But** two problems: (1) up to 30-min staleness violates freshness; (2) **thundering herd** — when a hot region's key expires, thousands of requests stampede the DB simultaneously.
- **Optimal — CDC-driven pre-computed feeds:** no TTL. When the Data Collection Service writes an article, **Change Data Capture** emits a change event; Feed Generation Workers `ZADD` it into the right regional sorted set, then `ZREMRANGEBYRANK` to keep only the newest ~2,000. Reads are `ZREVRANGE` in <5ms. Fresh *and* fast, no herd (nothing ever "expires").

**What is CDC?** Change Data Capture tails the database's write-ahead log (e.g. via Debezium) and turns row changes into a stream. It's how you keep a derived store (our cache) in sync with a source of truth (the DB) without dual-writes or polling.

```mermaid
flowchart LR
    A["BAD<br/>DB per request"]:::bad --> B["GOOD<br/>Redis cache-aside + TTL"]:::good --> C["OPTIMAL<br/>CDC pre-computed feeds"]:::opt
    A -.->|melts DB| A2["millions of scans"]:::note
    B -.->|thundering herd<br/>+ 30min stale| B2["herd on expiry"]:::note
    C -.->|fresh + <5ms reads| C2["ZADD on CDC<br/>ZREVRANGE on read"]:::note
    classDef bad fill:#e74c3c,color:#fff,stroke:#922
    classDef good fill:#f1c40f,color:#000,stroke:#b8940a
    classDef opt fill:#2ecc71,color:#000,stroke:#1e8b4d
    classDef note fill:#f7f7f7,color:#333,stroke:#ccc,stroke-dasharray: 3 3
```

**How an article becomes visible (consistency path):**

```mermaid
sequenceDiagram
    participant DC as Data Collection
    participant DB as Database
    participant CDC as CDC Stream
    participant W as Feed Gen Worker
    participant R as Redis feed:US
    participant U as User
    DC->>DB: INSERT article (region=US)
    DB-->>CDC: change event (WAL)
    CDC->>W: article created
    W->>R: ZADD feed:US {score=id, member=meta}
    W->>R: ZREMRANGEBYRANK feed:US 0 -2001 (trim)
    U->>R: ZREVRANGE feed:US (later request)
    R-->>U: sees new article (eventually consistent, ~seconds)
```

### Deep Dive 3 — Freshness: article visible < 30 min

Polling every 3–6h means we learn about breaking news *after* everyone's phone already buzzed. Progression from reactive to proactive:

- **Tiered polling:** high-priority sources (CNN, BBC, Reuters) every 5–10 min, mid every 30 min, long-tail every 2–3h. Uses `Publisher.priority`. **Cost:** 100k+ HTTP req/hr, risk of getting IP-blocked by small publishers; still reactive (5-min floor).
- **Web scraping fallback:** many newer publishers have *no* RSS. A crawler visits homepages, extracts articles via CSS selectors, dedups with `Article.hash`. **Cost:** brittle (HTML changes break selectors), slower, legal gray areas. Use only as a fallback.
- **Optimal — publisher webhooks (push):** at 100M DAU, publishers *want* to be on our platform. Give them `POST /webhooks/article-published`; we ingest within seconds. Keep polling + scraping as fallback for those who won't integrate.

**Why hybrid, not pick-one?** Coverage vs. control. Webhooks are fastest but need publisher buy-in; scraping covers the rest; polling is the reliable baseline. Combine all three.

```mermaid
flowchart TD
    START[New article at publisher] --> Q{Publisher scrapeType?}
    Q -->|WEBHOOK| WH[POST /webhooks<br/>verify HMAC] --> ING
    Q -->|RSS| P{Priority tier}
    P -->|High| PH[poll 5-10 min]
    P -->|Mid| PM[poll 30 min]
    P -->|Low| PL[poll 2-3 h]
    PH --> ING
    PM --> ING
    PL --> ING
    Q -->|WEB| SC[Scraper: CSS selectors<br/>hash-dedup] --> ING
    ING[Ingestion pipeline<br/>normalize + thumbnail + write DB] --> CDC2[CDC -> feed workers]
```

### Deep Dive 4 — Thumbnails, cheap and fast

We only need thumbnails (we don't host articles), but at 100M users even thumbnails must be fast.

- **Terrible — blobs in the DB:** 20–50KB × millions bloats the DB, wrecks backups, starves query memory. Databases store structured data; blobs go to object storage. (Listed only to say why we don't.)
- **Good — S3 + URL in the row:** proper separation of concerns. **But** global users pull from a distant region → latency; S3 egress adds up.
- **Optimal — S3 + CloudFront CDN + multiple sizes:** generate 150×100 / 300×200 / 600×400, serve via `srcset`, cache at edge. Sub-200ms globally, CDN absorbs >90% of origin requests → lower S3 cost too.

### Deep Dive 5 — Surviving breaking-news spikes

Normal 100M DAU can spike to ~10M *concurrent* per region in minutes. Walk each layer:

- **Feed Service:** stateless → horizontal auto-scaling behind a load balancer. Spin up/down in seconds; pay only during the spike.
- **Database:** already shielded — nearly all reads hit the cache, so the DB mostly sees writes.
- **Redis:** one instance ≈ 100k req/s; 10M concurrent ⇒ ~100 replicas. Only ~2,000 articles/region, so **no sharding needed** — the challenge is read *throughput*, solved with **read replicas** + Redis Sentinel for failover (replica promoted on master death, replication lag <200ms is fine for news).
- **Regional deployment:** news is inherently regional. Deploy per region; a spike in one region doesn't touch others, and users get <50ms from their nearest cluster.

```mermaid
flowchart TD
    LB[Load Balancer] --> M[(Redis Master<br/>writes only)]
    M -- replicate --> R1[(Replica 1)]
    M -- replicate --> R2[(Replica 2)]
    M -- replicate --> RN[(Replica N)]
    Reads[10M concurrent reads] --> R1
    Reads --> R2
    Reads --> RN
    SENT[Redis Sentinel] -.watch/failover.-> M
```

### Bonus — Categories & Personalization (only if asked)

**Categories (Sports/Politics/Tech):** the tempting answer is 250+ sorted sets (`feed:sports:US` …) — but that's 250 keys to invalidate. **Simpler optimal:** store full article metadata (incl. `category`) in the *regional* set, read the newest ~1,000, and **filter in-memory** (~1–2ms). One cache per region, no duplication. *The best solution is often the least clever one.*

**Personalization:** don't score billions of article×user pairs in real time (kills latency), and don't keep a per-user cache for 50M users (50B entries). **Optimal:** store a tiny per-user **preference vector** (KBs) and *assemble* a feed on-demand by mixing category caches (e.g. 60% tech / 30% business / 10% trending). 100× less memory; ML tunes the ratios. The actual scorer is an ML model we black-box — this isn't an MLE interview.

---

## 6. Final Design

```mermaid
flowchart LR
    subgraph Ingestion
        PUB[(Publishers)]
        WH[Webhook Service]
        HP[High-Pri Poller]
        MP[Mid-Pri Poller]
        LP[Low-Pri Poller]
        WS[Web Scraper]
        DC[Data Collection<br/>normalize+thumbnail]
    end
    DB[(Database<br/>source of truth)]
    S3[(S3)] --> CDN[CloudFront CDN]
    CDC[CDC Stream] --> FW[Feed Gen Workers]
    subgraph Serving
        C[Client]
        GW[API Gateway]
        FS[Feed Service]
        R[(Redis regional feeds<br/>master + replicas)]
    end

    PUB --> WH & HP & MP & LP & WS
    WH & HP & MP & LP & WS --> DC
    DC --> DB
    DC --> S3
    DB --> CDC
    FW --> R
    C --> GW --> FS --> R
    C --> CDN
```

---

## 7. Level Expectations

| Level | What the interviewer wants |
|-------|----------------------------|
| **Mid (E4)** | Working HLD: ingestion + feed service + DB + cache. Names offset→cursor pagination. Can black-box the ingestion pipeline. |
| **Senior (E5)** | Drives the low-latency deep dive unprompted: cache-aside → CDC pre-computed feeds. Explains thundering herd and the fix. Reasons about regional sharding and read replicas. |
| **Staff (E6)** | Treats ingestion as a first-class design (polling tiers + scraping + webhooks trade-offs), argues AP over CP with conviction, handles dedup/spam/failure modes, and knows *when to stop* (category in-memory filter over 250 keys). Runs the interview as a back-and-forth on scope. |

---

## 8. Trade-off Cheat Sheet

| Decision | Chosen | Over | Why |
|----------|--------|------|-----|
| CAP | **AP** (availability) | CP | Stale news > no news |
| Pagination | **ULID id cursor** | offset / timestamp / composite | Total order, single-column index, no drift |
| Feed delivery | **CDC pre-computed feeds** | cache-aside TTL | Fresh + no thundering herd |
| Cache structure | **Redis sorted set** | list / stream | O(log n) range-by-score for cursors + easy trim |
| Ingestion | **Hybrid: webhook + poll + scrape** | poll-only | Speed (webhook) + coverage (scrape) + baseline (poll) |
| Thumbnails | **S3 + CloudFront + multi-size** | DB blob / S3-only | Global low latency, 90% origin offload |
| Scale strategy | **Regional deployment + read replicas** | one global cluster | Regionality of news; blast-radius isolation |
| Categories | **In-memory filter of regional cache** | per-category sorted sets | 1 cache not 250; no dup invalidation |

---

## 9. Senior / Staff Mock Q&A

**Q1. Your CDC pipeline stalls for 20 minutes during a breaking-news event. What do users see, and how do you recover?**
Feeds go stale (frozen at the last processed offset) but stay *available* — consistent with our AP choice, so no outage. Recovery: (a) a **low-frequency TTL/reconciliation job** as a safety net that rebuilds a region's sorted set straight from the DB (`ORDER BY id DESC LIMIT 2000`), which is safe because the rebuild is **idempotent** — `ZADD` by id score is a no-op for rows already present; (b) alert on **CDC lag** (event time vs. now) so we catch it in seconds, not after users complain. *Design tweak it forces:* keep the DB as the authoritative rebuild source and make every cache write idempotent, so the cache is always disposable/reconstructable.

**Q2. The same story is filed by 50 publishers. How do you keep the feed from being 50 identical headlines?**
Near-duplicate detection at ingestion: compute a **SimHash/MinHash** over title+body (that's what `Article.hash` is for), cluster articles within a Hamming-distance threshold, and surface one **canonical** article with an "also reported by N sources" rollup. *Tweak:* dedup must happen *before* the CDC→cache write, or duplicates propagate into every regional feed and you're deduping on the hot read path instead of the cheap write path.

**Q3. Why a sorted set and not a Redis list or a stream? What breaks with the wrong choice?**
Sorted set gives O(log n) **range-by-score**, which is exactly cursor pagination (`ZREVRANGE`/`ZREVRANGEBYSCORE`) plus O(log n) trim (`ZREMRANGEBYRANK`). A **list** is O(n) for arbitrary ranges and can't seek to a cursor efficiently. A **stream** is a great CDC *transport* (append-only log, consumer groups) but is built for sequential consumption, not random-access paginated reads. *Tweak:* streams for the ingestion→worker pipe, sorted sets for the served feed — right tool per layer.

**Q4. A publisher's webhook secret leaks and an attacker floods you with fake articles. How do you contain it?**
Defense in depth: (1) **HMAC signature** verification rejects unsigned/tampered payloads; (2) **per-publisher rate limits** at the gateway cap the blast radius even with a valid key; (3) **anomaly detection** on publish rate flags a 100× spike; (4) route suspicious sources to a **quarantine/moderation queue** instead of straight to the feed; (5) **rotate/revoke** the key. *Tweak:* the webhook endpoint can't write directly to the cache — it enqueues to the same validated ingestion pipeline everything else uses, so there's one choke point to defend.

**Q5. Redis replication lag hits 5s during a spike and a user paginates across replicas. Do they see duplicates or gaps?**
Neither, because the cursor is a **deterministic monotonic id**, not an offset. A lagging replica just returns a slightly *older* view — the same `WHERE id < cursor` query is stable regardless of which replica answers, so the worst case is momentarily *missing the newest* items, never dupes or skips. To tighten it, add **sticky routing** (hash user→replica) so a single scroll session stays on one replica. *Tweak:* this is the payoff of the ULID cursor choice from Deep Dive 1 — it makes read-replica lag a non-event.

**Q6. One hyperactive publisher posts 500 articles/hour and drowns the regional feed. Fix?**
Add **per-publisher quotas/diversity constraints** in the Feed Gen Worker: cap how many consecutive slots one source can hold (round-robin/interleave by publisher), or apply a decay so a single source can't monopolize the top N. *Tweak:* feed generation stops being "insert by time" and becomes "insert by time *with a diversity policy*" — a small ranking layer between CDC and the sorted set.

**Q7. A user in India wants US election news, but your model is regional. How do you serve cross-region without wrecking latency?**
Two options with a clear trade-off: (a) **cross-region read** to the remote cache — simplest, accepts higher latency for a minority of requests; or (b) a **replicated "global/international" feed** (a curated set of high-importance stories) pushed to every region's Redis, so international news is local everywhere. *Tweak:* introduce a `feed:global` set maintained by an editorial/importance signal, mixed into regional feeds — cheap because it's a small, bounded set, and it keeps 99% of traffic on the fast regional path.
