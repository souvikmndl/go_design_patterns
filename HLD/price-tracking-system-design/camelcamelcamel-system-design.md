# CamelCamelCamel — System Design Notes (Staff-level)

> A price-tracking service that monitors Amazon prices over time, shows price-history charts, and alerts users when a product drops below their threshold. The twist that shapes the whole design: **a Chrome extension with 1M active users**, which we turn from a "feature" into our primary data-collection network. We have to be *polite* to Amazon (no API, aggressive anti-scraping, ~1 req/s/IP) while serving millions of users.

---

## 1) Requirements

### Functional — above the line (the three that matter)
1. **View price history** for any Amazon product (website or extension).
2. **Subscribe to price-drop notifications** with a user-set price threshold.
3. **One-click subscribe from the extension**, directly on the Amazon product page (no context switch).

> Note: requirement 3 is really a *channel* requirement. The extension is both a **client** (view/subscribe in place) and — revealed in the deep dives — our **crowdsourced ingestion firehose**. Call this out early; it's the single most important insight in the whole problem.

### Functional — below the line (explicitly out of scope)
- Product search & discovery on our platform.
- Cross-retailer price comparison.
- Reviews/ratings integration.

### Non-Functional
- **Availability ≫ Consistency.** Eventual consistency is fine; a chart showing a price 20 minutes stale is acceptable, a down service is not.
- **Scale:** 500M products, ~3K new/day, 1M extension users.
- **Low-latency price-history queries:** p99 < 500ms even for multi-year charts.
- **Timely notifications:** delivered < 1 hour after a price change (we'll actually get to seconds).

### NFR → Deep-dive map (state this so the interviewer sees the plan)
| NFR | Drives deep dive |
|---|---|
| Scale to 500M products under a 1 req/s crawl budget | **DD1** — discovery & tiered/crowdsourced crawling |
| Trustworthy data from 1M untrusted clients | **DD2** — trust-but-verify integrity |
| Notifications < 1h (really < 1 min) | **DD3** — event-driven pipeline (CDC / outbox) |
| Chart queries < 500ms at billions of rows | **DD4** — time-series store |

```mermaid
mindmap
  root((CamelCamelCamel))
    Functional above the line
      View price history for any Amazon product
      Subscribe to price-drop alerts with a threshold
      Extension - one-click subscribe from product page
    Functional below the line
      Search and discover products
      Multi-retailer price comparison
      Reviews and ratings
    Non-Functional
      Availability over Consistency
        eventual consistency OK
      Scale
        500M products
        1M extension users
      Low-latency price history
        under 500ms
      Timely notifications
        under 1 hour from change
    NFR to Deep-Dive map
      Scale 500M --> DD1 Discovery and Crawl
      Trusted data --> DD2 Trust but Verify
      Under 1h alerts --> DD3 Event-driven
      Under 500ms charts --> DD4 Time-series
```

---

## 2) Core Entities & Schemas

The notes list `Product / User / Subscription / Price` but abstract away the actual columns. Here are the full schemas — this is where the design becomes concrete.

**Product** — one row per tracked Amazon item. `subscription_count` is denormalized so the crawler's priority scorer can read demand cheaply.
```
Product
  id                uuid        PK
  amazon_asin       varchar     UNIQUE, indexed   -- Amazon's product id (ASIN)
  title             text
  category          varchar
  current_price_cents int                         -- integer cents, never floats for money
  currency          char(3)     default 'USD'
  subscription_count int         default 0         -- denormalized demand signal for DD1
  last_scraped_at   timestamptz                     -- staleness / scheduling
  created_at        timestamptz
```

**User**
```
User
  id                uuid        PK
  email             varchar     UNIQUE
  notification_prefs jsonb                          -- email/push, quiet hours, digest vs instant
  reputation        real        default 1.0        -- trust weight for extension reports (DD2)
  created_at        timestamptz
```

**Subscription** — links a user to a product with a threshold.
```
Subscription
  id                uuid        PK
  user_id           uuid        FK -> User
  product_id        uuid        FK -> Product
  threshold_cents   int                            -- notify when price <= threshold
  notification_type varchar                        -- email | push
  status            varchar     default 'active'   -- active | paused | fired
  last_notified_at  timestamptz                     -- idempotency / cooldown
  created_at        timestamptz
  UNIQUE (user_id, product_id)                      -- one sub per user per product
  INDEX (product_id, status, threshold_cents)       -- the notification lookup index
```

**Price** — the append-only time series. This is the table that grows to **billions of rows**, so it lives in its own store (DD4).
```
Price
  product_id        uuid                            -- part of composite / partition key
  ts                timestamptz                     -- observation time (server-assigned)
  price_cents       int
  currency          char(3)
  source            varchar                          -- 'crawler' | 'extension'
  PRIMARY KEY (product_id, ts)
```

Why split the stores: `Users/Products/Subscriptions` are small, CRUD-shaped, and want normal OLTP guarantees → **Primary DB (Postgres)**. `Price` is append-only, huge, time-series, eventual-consistency-tolerant → **dedicated time-series store**. Splitting lets each scale on its own axis.

```mermaid
erDiagram
    USER ||--o{ SUBSCRIPTION : creates
    PRODUCT ||--o{ SUBSCRIPTION : "is tracked by"
    PRODUCT ||--o{ PRICE : "has history"
    USER {
        uuid id PK
        string email UK
        json notification_prefs
        timestamp created_at
    }
    PRODUCT {
        uuid id PK
        string amazon_asin UK
        string title
        int current_price_cents
        int subscription_count
        timestamp last_scraped_at
    }
    SUBSCRIPTION {
        uuid id PK
        uuid user_id FK
        uuid product_id FK
        int threshold_cents
        string status
        timestamp last_notified_at
    }
    PRICE {
        uuid product_id FK
        timestamp ts
        int price_cents
        string source
    }
```

---

## 3) API Design (with security notes)

**Read price history**
```
GET /products/{product_id}/price?period=30d&granularity=daily  ->  PriceHistory[]
```
- `product_id` in the **path** (not body) → cache-friendly + REST-correct. A `(product_id, period, granularity)` tuple is a clean CDN/Redis cache key.
- `granularity` lets us return daily buckets for a 2-year view or hourly for last-24h — the client never fetches raw points.

**Create subscription**
```
POST /subscriptions
{ product_id, price_threshold, notification_type }   ->  201
```

**Extension price report (internal-ish)**
```
POST /price-reports
{ amazon_asin, price_cents }   ->  202 Accepted
```

**Security rules (say these out loud — free staff-level points):**
- **Never trust client-supplied identity.** `user_id` comes from the **JWT/session**, never the request body.
- **Server-generated timestamps.** `observed_at` / `ts` are stamped server-side; a client-supplied time is untrusted (attacker could backdate to poison history).
- **Re-read money from the source of truth.** When firing a notification, re-read the *current* price from the DB by `product_id` — don't trust the price echoed in an event that may be stale or forged.
- **Validate the threshold.** Reject absurd values (negative, or > current price by orders of magnitude) to blunt spam.
- **The `/price-reports` endpoint is the attack surface.** Per-user rate limits, signed extension payloads, and reputation weighting — all handled in **DD2**.

---

## 4) High-Level Design (built one requirement at a time)

### Step 1 — View price history
Foundation: a crawler writes prices, a read-optimized service serves charts. The crawler is a **black box** for now (we crack it open in DD1).

```mermaid
flowchart LR
    Client["Client<br/>website / extension"] --> GW["API Gateway<br/>auth, rate limit, routing"]
    GW --> PHS["Price History Service<br/>read-heavy"]
    PHS --> PriceDB[("Price DB<br/>time-series, append-only")]
    PHS --> PrimaryDB[("Primary DB<br/>Users / Products / Subs")]
    Crawler["Web Crawler<br/>black box for now"] -->|scrape| Amazon(["Amazon.com"])
    Crawler -->|write prices| PriceDB
    Crawler -->|upsert products| PrimaryDB
```

Request path: `Client → GET /products/{id}/price → GW (authenticate, route) → Price History Service → Price DB (filter by product_id + time range) → JSON → chart`.

### Step 2 — Subscribe to notifications (start deliberately naive)
Add a Subscription Service (CRUD) and a **naive cron** that scans for changes every 2h. This *works* but violates our < 1h SLA and does expensive scans — we fix it in DD3. Starting simple and naming the flaw is the right interview move.

```mermaid
flowchart LR
    Client["Client<br/>website / extension"] --> GW["API Gateway"]
    GW --> PHS["Price History Service"]
    GW --> SubS["Subscription Service<br/>CRUD on subscriptions"]
    PHS --> PriceDB[("Price DB")]
    SubS --> PrimaryDB[("Primary DB<br/>Users / Products / Subs")]
    Crawler["Web Crawler"] -->|scrape| Amazon(["Amazon.com"])
    Crawler --> PriceDB
    Cron["Notification Cron<br/>every 2h - NAIVE"] -->|scan recent price changes| PriceDB
    Cron -->|match thresholds| PrimaryDB
    Cron -->|email| Notify["Email Provider"]
```

### Happy path end-to-end (both flows)
```mermaid
sequenceDiagram
    autonumber
    actor U as User
    participant Ext as Extension / Web
    participant GW as API Gateway
    participant PHS as Price History Svc
    participant SubS as Subscription Svc
    participant TS as Price DB TimescaleDB
    participant PDB as Primary DB
    participant K as Kafka
    participant W as Notify Worker
    participant Email as Email Provider

    Note over U,Email: Flow A - view price history
    U->>Ext: open Amazon product page
    Ext->>GW: GET /products/id/price?period=30d
    GW->>GW: authenticate JWT, rate-limit
    GW->>PHS: route
    PHS->>TS: time_bucket 1 day, avg price
    TS-->>PHS: pre-bucketed points
    PHS-->>Ext: PriceHistory chart JSON

    Note over U,Email: Flow B - subscribe and get notified
    U->>Ext: one-click subscribe with threshold
    Ext->>GW: POST /subscriptions
    GW->>SubS: route, user_id from JWT
    SubS->>PDB: insert sub, increment subscription_count
    SubS-->>Ext: 201 Created

    Note over Ext,Email: later - a price drop occurs
    Ext->>GW: POST /price-reports asin, price
    GW->>TS: append new price via Price Update Svc
    TS-->>K: CDC / outbox event old, new
    K->>W: consume price-change event
    W->>PDB: select subs where threshold >= new
    PDB-->>W: matching subscribers
    W->>Email: send drop alerts, idempotent
    W->>PDB: set last_notified_at
```

---

## 5) Deep Dives (bad → good → great → optimal)

### DD1 — Discover & track 500M products under a 1 req/s budget *(the hardest one)*

**The arithmetic that kills the naive idea:** 500M products ÷ 1 req/s ≈ **15 years** for one crawler to visit each page *once*. Even 1,000 distinct-IP crawlers ≈ **5+ days** per full refresh — during which millions of price changes go unseen. New products may sit undiscovered for weeks.

- **Bad — naive BFS crawler.** Frontier queue + visited set (Bloom filter to keep the set small), treat Amazon like a site to index, crawl everything equally. Fails the arithmetic above; wastes the scarce request budget on the long tail nobody watches.
- **Good — priority-tiered crawling (Pareto).** Product interest is heavily Pareto: a small % of products get almost all attention. Score each product and tier it:
  `priority = w1·subscription_count + w2·recent_search_freq + w3·price_volatility + w4·notification_click_rate`
  High-priority → every few hours; mid → daily; low → weekly. A positive feedback loop boosts products whose alerts led to clicks/purchases. **Problem:** cold-start — a hot new release has *no* signal yet, exactly when its price is most volatile.
- **Great — crowdsource via the 1M-user extension.** When a user views a product with the extension installed, it DOM-parses the page and reports `{asin, price}`. This *naturally* prioritizes popular/trending items, gives near-real-time data for what people actually look at, and **discovers new products** (an unknown ASIN → insert into `Product`). Crawlers shrink to a fallback for the cold long tail. **Problem:** niche categories with few extension users still lag → and reports from 1M untrusted clients can be wrong or malicious → **DD2**.
- **Optimal — hybrid.** Extension = the firehose for hot + newly-trending; **priority crawler** = long-tail backfill **and** the verification arm for DD2. Best coverage per unit of crawl budget, and it feeds directly into the integrity pipeline.

> Interview framing if you don't "know Chrome extensions": *"Your extension is installed on a million browsers actively sitting on product pages — can you exploit that?"* That's the whole unlock.

> Staff nuance: Amazon *does* have a Product Advertising API, but it's gated behind an affiliate sales quota and is unreliable for bulk price polling — which is exactly why crawling + crowdsourcing exists. Naming this shows you considered the "just use the API" objection.

```mermaid
flowchart TB
    subgraph BAD["BAD - Naive BFS crawler"]
        direction TB
        b1["Frontier queue + visited set<br/>crawl every product equally"]
        b2["500M / 1 req-s = 15 years single crawler<br/>1000 IPs = 5+ day full refresh<br/>weeks of discovery lag"]
        b1 --> b2
    end
    subgraph GOOD["GOOD - Priority-tiered crawl"]
        direction TB
        g1["Priority score = f(subs, search_freq, volatility)<br/>High=hours, Mid=daily, Low=weekly"]
        g2["Spend limited req budget on products users care about<br/>PROBLEM: cold-start for new / trending items"]
        g1 --> g2
    end
    subgraph GREAT["GREAT - Crowdsource via 1M extensions"]
        direction TB
        gr1["Extension DOM-parses viewed pages<br/>reports asin, price; discovers new products"]
        gr2["Naturally prioritizes popular items, near real-time<br/>crawlers become fallback / long-tail backfill"]
        gr1 --> gr2
    end
    subgraph OPT["OPTIMAL - Hybrid + integrity"]
        direction TB
        o1["Extension = primary firehose<br/>Priority crawler = backfill + verification"]
        o2["Covers hot + long tail<br/>feeds DD2 trust-but-verify pipeline"]
        o1 --> o2
    end
    BAD --> GOOD --> GREAT --> OPT
    classDef bad fill:#ffd6d6,stroke:#c0392b,color:#000;
    classDef good fill:#ffe9c7,stroke:#e67e22,color:#000;
    classDef great fill:#fff6bf,stroke:#c9a900,color:#000;
    classDef opt fill:#d6f5d6,stroke:#27ae60,color:#000;
    class BAD,b1,b2 bad;
    class GOOD,g1,g2 good;
    class GREAT,gr1,gr2 great;
    class OPT,o1,o2 opt;
```

### DD2 — Handling malicious / wrong reports from extension users

**Threat:** a user reports "iPhone = $0.01" → false alerts blast thousands of subscribers → they hit Amazon, see the real price → trust destroyed. With 1M reporters, some fraction is malicious, mistaken, or glitchy.

- **Bad — trust everything.** Directly the attack above.
- **Good — consensus / validate-by-committee.** Hold new reports in `pending`; only accept once **N independent users** report the same price within a window (e.g. 1h). Scale N with stakes: a $500 drop on a high-subscription iPhone needs 5 confirmations; a $2 book move needs 2. Weight confirmations by user `reputation`. **Problems:** legitimate niche-product drops may *never* reach consensus (miss flash sales); mega-sale events flood the pending queue; motivated attackers can *coordinate* to beat the threshold.
- **Great / Optimal — trust-but-verify.** Accept immediately for **fast notifications**, but compute a **risk score** (`drop_pct`, subscription count, reporter reputation). Low risk → trust and notify now. Suspicious → write the price as **provisional**, enqueue a **high-priority verification crawl** that checks Amazon within **1–5 min**. If confirmed → promote & notify. If wrong → roll back / correct, send a correction, and **drop the reporter's reputation**. Most data flows through instantly; the dangerous minority is caught before it does damage. **Trade-off:** more crawler complexity + extra Amazon load (mitigated because only *suspicious* reports trigger a crawl).

**Consistency of the provisional→verified transition** (this is our "locking/consistency" flow):
```mermaid
sequenceDiagram
    autonumber
    participant Ext as Extension user
    participant PUS as Price Update Svc
    participant Risk as Risk Scorer
    participant TS as Price DB
    participant VQ as Verify Queue (high-pri)
    participant Cr as Priority Crawler
    participant W as Notify Worker

    Ext->>PUS: report price asin, price, user_rep
    PUS->>Risk: score drop_pct, subs, user_rep
    alt low risk
        Risk-->>PUS: TRUST
        PUS->>TS: write price accepted
        TS-->>W: emit change event -> notify now
    else suspicious
        Risk-->>PUS: TRUST-BUT-VERIFY
        PUS->>TS: write price provisional
        PUS->>VQ: enqueue verify job
        VQ->>Cr: crawl Amazon 1-5 min SLA
        Cr-->>PUS: ground-truth price
        alt confirmed
            PUS->>TS: mark verified -> notify
        else wrong
            PUS->>TS: rollback / correct price
            PUS->>W: send correction + drop reputation
        end
    end
```

**Verification lifecycle with timeouts** (the human/crawler-in-the-loop workflow). Note the **fail-open vs fail-closed** split on timeout: cheap items fail-open (notify anyway), high-value items fail-closed (suppress until proven).
```mermaid
stateDiagram-v2
    [*] --> Reported: extension submits price
    Reported --> Trusted: risk = LOW
    Reported --> Provisional: risk = HIGH
    Trusted --> Notified: emit event
    Provisional --> Verifying: enqueue high-pri crawl
    Verifying --> Confirmed: crawler agrees
    Verifying --> Rejected: crawler disagrees
    Verifying --> Confirmed: verify TIMEOUT and low-value<br/>fail-open
    Verifying --> Rejected: verify TIMEOUT and high-value<br/>fail-closed
    Confirmed --> Notified: promote price
    Rejected --> Corrected: rollback + reputation--
    Notified --> [*]
    Corrected --> [*]
```

### DD3 — Process price changes & notify within the SLA

The naive cron asks *"what changed in the last 2 hours?"* every 2 hours. Wrong question, wrong time. The right question is *"who cares about **this** change?"* — asked **the instant** a change lands. Move to **event-driven**.

Two ways to emit events:
- **CDC (change data capture):** DB publishes a change event on every price write → Kafka. Fully automatic, no app coordination — but fires on *every* write (noisy) and you can't easily filter/enrich at the source.
- **Dual-write:** the Price Update Service writes the DB *and* publishes to Kafka. Lets us **filter** (ignore sub-threshold fluctuations, batch bursts) — but a naive dual-write can succeed one side and fail the other → lost or phantom notifications.

**Optimal — transactional outbox.** Write the price **and** an `outbox` row **in the same DB transaction**; a CDC tail on the outbox publishes to Kafka. You get dual-write's smart filtering *without* the dual-write consistency hole. Workers then:
1. Read a price-change event.
2. `SELECT` from `Subscription` where `product_id = ? AND status='active' AND threshold_cents >= new_price` (that composite index makes this cheap).
3. **Re-read the authoritative current price** from the DB (don't trust the event's price).
4. Send **idempotently** — dedup key `(subscription_id, price_bucket)` + `last_notified_at` cooldown so a flapping price can't spam a user.

We only process *actual changes*, not table scans — most products rarely move, so event volume stays manageable, and delivery drops from ≤2h to seconds.

```mermaid
flowchart LR
    PUS["Price Update Svc<br/>crawler + extension"] -->|1. write price| TS[("Price DB")]
    PUS -->|"2. same txn: write to outbox"| OB[("Outbox table")]
    OB -->|CDC tail| K{{"Kafka<br/>price-change topic"}}
    K --> F["Filter<br/>drop < X% moves, de-dupe bursts"]
    F --> W1["Notify Worker 1"]
    F --> W2["Notify Worker N"]
    W1 -->|"query subs: threshold >= new_price"| PDB[("Primary DB")]
    W1 -->|"idempotent send (dedup key)"| Email["Email / Push"]
    W1 -->|set last_notified_at| PDB
```

### DD4 — Serve price-history charts < 500ms at billions of rows

Raw `(product_id, ts)` Postgres works early but chokes when a popular product has years of points and the user asks for a 2-year chart — on-the-fly aggregation of thousands of rows blows the 500ms budget.

- **Bad — raw table + index.** Aggregate at query time. Too slow at scale.
- **Good — scheduled pre-aggregation.** Nightly job computes daily/weekly/monthly buckets (avg/min/max/open/close) into `price_aggregations(product_id, granularity, bucket_date, ...)`. Charts hit dozens of pre-computed rows → ms. **Trade-off:** up to 24h stale (fine for historical trends) + extra storage.
- **Great / Optimal — TimescaleDB.** A Postgres time-series extension: `Price` becomes a **hypertable** (auto time-partitioned, compressed). `time_bucket('1 day', ts)` aggregations return in ms even over billions of rows, *on demand*, for any range/granularity — no separate pre-agg job, and it stays in the Postgres ecosystem we already run. Use **continuous aggregates** (auto-maintained materialized rollups) to get pre-agg speed *and* freshness. Layer **Redis/CDN caching** on the hot products (Pareto again) keyed by `(product_id, period, granularity)`.
  - *Alternative:* ClickHouse — higher analytical throughput, but a separate system to operate. TimescaleDB wins on **operational simplicity per unit of performance** here.

---

## 6) Final Design

```mermaid
flowchart TB
    subgraph Clients
        Web["Website"]
        Ext["Chrome Extension<br/>1M users - firehose"]
    end
    Web --> GW["API Gateway<br/>auth / rate limit"]
    Ext --> GW
    GW --> PHS["Price History Svc"]
    GW --> SubS["Subscription Svc"]
    GW --> PUS["Price Update Svc"]
    subgraph Ingestion
        Sched["Scheduler"] --> PQ["Priority Frontier Queue"]
        PQ --> Cr["Priority Crawler<br/>backfill + verify"]
        Cr -->|scrape| Amazon(["Amazon.com"])
    end
    Ext -. reports .-> PUS
    Cr --> PUS
    PUS --> Risk["Risk Scorer<br/>trust-but-verify"]
    Risk -. verify .-> PQ
    PUS --> TS[("Price DB<br/>TimescaleDB<br/>hypertable + continuous aggs")]
    PUS --> OB[("Outbox")]
    OB --> K{{"Kafka"}}
    K --> NW["Notify Workers"]
    NW --> PDB[("Primary DB<br/>Users/Products/Subs")]
    NW --> Email["Email / Push"]
    PHS --> Cache[("Redis / CDN<br/>hot chart cache")]
    PHS --> TS
    SubS --> PDB
```

---

## 7) Level Expectations

- **Mid (SDE-1):** Gets the two functional flows, a clean API with `product_id` in the path, sensible entities, and a working (even if cron-based) notifier. May black-box the crawler and not internalize the 1 req/s arithmetic.
- **Senior (SDE-2):** Does the crawl-budget math, reaches priority-tiered crawling, moves the notifier to event-driven, and separates the time-series store from OLTP with a real reason. Handles the < 500ms path with pre-agg or TimescaleDB.
- **Staff:** *Recognizes the extension as the ingestion firehose* unprompted, designs the **trust-but-verify** integrity layer with reputation + fail-open/closed timeouts, closes the dual-write hole with a **transactional outbox**, and reasons about cost (crawl budget as the scarce resource) and the "just use Amazon's API" objection. Treats consistency as a per-path choice, not a global setting.

---

## 8) Trade-off Cheat Sheet

| Decision | Chosen | Over | Because |
|---|---|---|---|
| Data collection | Extension firehose + priority crawler | Comprehensive crawling | 500M ÷ 1 req/s = 15 years; crowdsourcing turns the constraint into an asset |
| Which products to crawl | Priority tiers (subs, search, volatility) | Uniform crawling | Pareto: spend the scarce request budget where users care |
| Bad-data defense | Trust-but-verify (async crawl) | Pure consensus | Consensus delays legit niche drops and can be coordinated around |
| Verify timeout policy | Fail-open (cheap) / fail-closed (costly) | One global rule | Match risk of a false alert to the item's stakes |
| Event emission | Transactional outbox | Raw CDC / naive dual-write | Filtering of dual-write **without** its consistency hole |
| Notify trigger | Event-driven | 2h cron polling | Meets < 1h SLA (really seconds); no giant scans |
| Price store | TimescaleDB hypertable + continuous aggs | Raw Postgres / nightly pre-agg / ClickHouse | ms aggregation at billions of rows, stays in Postgres, fresh |
| Money type | Integer cents | Float | Avoid rounding errors in thresholds/alerts |
| Consistency | Eventual (per NFR) | Strong | Availability ≫ consistency; stale-by-minutes charts are fine |
| Notification safety | Idempotent send + cooldown | Fire-on-every-event | Flapping prices must not spam users |

---

## 9) Mock Interview — Staff-level curveballs

**Q1. Your transactional outbox is the source of truth for notifications. What happens on a poison message or a worker crash mid-batch, and how do you guarantee at-least-once without spamming users?**
Kafka gives at-least-once; the app makes it *effectively-once* at the user. Workers commit offsets only after the send + `last_notified_at` write. On redelivery, the **dedup key** `(subscription_id, price_bucket)` + cooldown suppresses the repeat. Poison messages go to a DLQ after N retries so one bad event can't stall the partition. *Tweak:* notification sends become idempotent, and you accept a tiny duplicate-suppression store (Redis with TTL) as the cost.

**Q2. Amazon starts A/B-testing prices and showing different values to different users/regions. Your extension reports now legitimately disagree. How do you not treat that as an attack?**
Price is no longer a single scalar — key observations by `(asin, region, maybe user-segment)`. Consensus/verification runs *within* a segment. The risk scorer must stop flagging cross-segment disagreement as fraud. *Trade-off:* history becomes multi-series per product; charts default to a region and let the user switch — more storage and a more complex aggregation key.

**Q3. A flash sale drops 100K products at once. Walk me through what melts and how you hold the < 1h SLA.**
Hot spots: the verify crawl queue (100K suspicious drops), Kafka consumer lag, and email provider throughput. Mitigations: the risk scorer should *lower* suspicion during a known sale window (many independent reporters agree fast), so most bypass verification; autoscale notify workers on lag; shard the email fan-out and rate-limit per provider; shed load by prioritizing high-subscription products first. *Tweak:* verification concurrency and worker pools must autoscale on queue depth, not run at a fixed size.

**Q4. Reputation is your anti-abuse backbone — but it's cold-start-hostile and gameable. How do you bootstrap it and stop a farm of aged, "trustworthy" accounts?**
New users start at a neutral-low weight; reputation rises only via reports later *confirmed by the crawler* (a costly-to-fake signal). Cap any single user's influence so no account, however aged, can alone move a high-value price. Cross-check device/IP clustering to catch farms. *Trade-off:* stricter caps mean more verification crawls (cost) for genuinely fast-moving niche items.

**Q5. You chose eventual consistency globally. Name a path where that bites a user and how you'd tighten just that path.**
A user subscribes at threshold $100, price is already $95, but their read hit a replica showing $110 — they think they're waiting when the deal is live. Tighten *only the subscribe path*: on `POST /subscriptions`, do a **read-your-writes** check against the primary for current price and fire an immediate alert if already below threshold. *Trade-off:* one synchronous primary read per subscribe — cheap, and scoped so the rest of the system stays eventually consistent.

**Q6. Storage math: 500M products × years of price points. Is the Price table even affordable, and what do you drop?**
Even at a modest cadence this is tens of billions of rows. Lean on TimescaleDB **native compression** (columnar, high ratio on slowly-changing prices) + **tiered retention**: raw points hot for ~90 days, then keep only rolled-up daily/weekly buckets via continuous aggregates and drop raw. *Tweak:* charts beyond the hot window are served from rollups only — accept coarser granularity for old ranges in exchange for an order-of-magnitude storage cut.
