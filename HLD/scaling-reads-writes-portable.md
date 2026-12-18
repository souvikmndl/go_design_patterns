# Scaling Reads & Writes — Decision-First Notes

> Quick-revision notes. **Part 1: Writes** · **Part 2: Reads** (below). For any bottleneck: **BOTE the numbers first**, then climb the cheapest rung that clears it — and be ready to say *why that rung and not the others*.

---

# PART 1 — Scaling Writes

> **The one idea:** reads scale by *copying* (any replica can answer). Writes don't — every copy has to *agree*. So write scaling is never "add a replica"; it's a ladder of choices, each with a cost. Climb it cheapest-first, and always justify *why this rung and not the others*.

**Golden rule for interviews:** do the back-of-envelope math *first*. Prove the bottleneck is real before adding complexity. The worst answer is solving a problem that doesn't exist.

---

## The Decision Ladder (use this to pick a strategy)

![diagram 1](portable_assets/diagram_1.png)

**Order matters:** exhaust hardware + engine → then shard → then absorb bursts → then reshape the writes. Jumping straight to sharding/queues signals you skipped the cheap wins.

---

## Rung 1 — Vertical Scaling & Write-Optimized DB

**When:** first sign of write pressure. Before *any* distributed complexity.

**What to do (points):**
- BOTE the real write throughput and compare to hardware limits (disk I/O, CPU, network).
- Use bigger cloud boxes — 200 cores / 10 GbE exist. Hardware goes further than most assume.
- If write volume genuinely warrants it, pick a **write-optimized engine**:
  - **Cassandra** — append-only commit log, sequential writes → ~10k+ writes/s on modest HW vs ~1k for a relational DB.
  - **Time-series (InfluxDB / TimescaleDB)** — timestamped firehose + delta encoding.
  - **LSM stores (LevelDB)** — append instead of update-in-place.
  - **Column stores (ClickHouse)** — batch writes for analytics.
- Tune the DB you have: disable FK constraints / heavy triggers / FT indexing during high-write windows; tune WAL to batch flushes (group commit); keep the **fewest indexes** possible.

**Why this over the alternatives:**
- Cheapest, fastest, zero distributed-systems complexity, **no consistency compromise**. Sharding and queues add operational cost and weaken guarantees — don't pay that until the box and the engine are maxed.

**Why Cassandra beats MySQL here (say the mechanism, not "faster DB"):**
- MySQL does **in-place B-tree updates** = random disk seeks. Cassandra does **sequential appends** = no seeks. That's the 10x.

**Trade-off / watch out:**
- Write-optimized ⇒ **read-optimized suffers.** Cassandra reads merge multiple SSTables → slower than a well-indexed relational read. Pick the engine to match *your* bottleneck; different subsystems can use different engines.

---

## Rung 2 — Sharding & Partitioning

**When:** one node is maxed even after tuning. Time to go horizontal.

### Horizontal sharding (split rows)
- 10 servers ≈ 10x write capacity (the *big should*). Spread rows across "shards" that look like one logical DB to the app.
- **How routing works (interviewers probe this):**
  - Redis Cluster: `CRC16(key) → 1 of 16384 slots → slot map → node`.
  - Or **consistent hashing + virtual nodes** so adding/removing a node moves only ~1/N of keys.

![diagram 2](portable_assets/diagram_2.png)

### Choosing the partition key — the whole ballgame
- **Good key:** hash of a primary id (userId, postId) → even load, low variance across shards.
- **Bad key:** something skewed like `country` → China shard overloaded, New Zealand shard idle.
- **Also weigh reads:** ask *"how many shards does this request hit, and how often?"* Spreading writes but forcing every read to scatter-gather all shards just moves the bottleneck.

![diagram 3](portable_assets/diagram_3.png)

### Vertical partitioning (split columns by access pattern)
- Split one hot table into workload-specific tables, then move each to a store tuned for it:
  - `post_content` — write-once / read-many → B-tree, read-optimized.
  - `post_metrics` (likes/views) — high-frequency updates → in-memory counters.
  - `post_analytics` — append-only time-series → columnar compression.
- **Why:** stops workloads from interfering (metric updates no longer fight content reads).

**Why sharding over queues/batching:** it's the only strategy that actually *multiplies* throughput. **Why not do it first:** operational complexity, no cross-shard transactions, and the read path can degrade — so tuning/engine choice comes first.

---

## Rung 3 — Bursts: Queues & Load Shedding

**When:** traffic is **spiky**, not chronically over capacity (Black Friday 4x orders, NYE 3x drivers). Steady-state must already fit — queues don't fix a DB that can't handle normal load.

> Autoscaling isn't the fix: scaling is slow and DB scale-ups often mean downtime/reduced throughput — the opposite of what you want mid-spike.

![diagram 4](portable_assets/diagram_4.png)

### Option A — Write queue (Kafka / SQS)
- Decouples *accept* from *process*; queue buffers the spike, DB drains at a steady rate.
- **Cost:** async → app only knows it's *enqueued*, not *committed* ⇒ client needs a completion callback/poll; adds delay + eventual consistency.
- **Danger:** if inflow > drain rate at steady-state, the queue grows unbounded and writes lag forever. **Use for short bursts only.**

### Option B — Load shedding (drop the least-useful writes)
- When overwhelmed, reject low-value writes to keep the system alive.
- **Uber/Strava:** drop a location update if <15s since the last — a fresher one arrives in seconds anyway.
- **Analytics:** drop impressions, keep clicks.

**Queue vs shed — how to choose:**
- **Queue** when every write matters and the burst is short (orders, payments).
- **Shed** when writes are redundant/replaceable, or you simply can't scale in time (location pings, low-value telemetry).

---

## Rung 4 — Batching & Hierarchical Aggregation

**When:** per-write overhead (round trips, txn setup, index updates) dominates and the writes are **aggregatable**. Instead of accepting the writes as-is, *reshape* them.

### Batching — pick the layer
- **App layer:** batch before sending. Safe when the app isn't the source of truth (crash → replay Kafka). Risky when it *is* the source of truth (confirmed writes lost if it crashes pre-flush).
- **Intermediate (the "Like Batcher"):** collapse many events into few. 100 likes on a post in 1 min → **1** write.
- **DB layer:** flush-interval tuning (Redis flushes every ~100ms). The "big hammer" — reserve for extremes.

![diagram 5](portable_assets/diagram_5.png)

- **Staff-level caveat:** batching only helps if items *collide* in the window. 1 like/hour with a 1-min window = zero benefit. Match window to arrival rate.

### Hierarchical aggregation — the extreme case
- **When:** intractable fan-in/fan-out (live-stream comments: millions writing, millions reading the same eventually-consistent view).
- **What:** stage the reduction.
  - **Write processors** own a slice of comments (by comment id), aggregate deltas over a window.
  - **Root processor** just merges those pre-aggregated batches.
  - **Broadcast nodes** (consistent hashing over viewers) fan the merged view back out.

![diagram 6](portable_assets/diagram_6.png)

- **Why over plain batching:** when even a *single* aggregation point can't absorb the fan-in, you split the aggregation across a tree. Cost: added latency from the extra hops.

---

## Deep Dive 1 — Resharding without downtime

**Scenario:** 8 shards → need 16. How to migrate live?

- **Don't:** take it offline and rehash everything — hours of downtime.
- **Do: dual-write / gradual migration.**
  - Write to **both** old and new shard during migration.
  - **Read with preference for the new** shard.
  - Backfill in the background; cut over once the new shard is complete.
- **Why:** no data lost, no downtime — availability maintained throughout.

![diagram 7](portable_assets/diagram_7.png)

---

## Deep Dive 2 — Hot key too big for one shard

**Scenario:** viral tweet gets 100k likes/s. Even a perfect key can't help — one key, one shard.

**Option A — Split *all* keys a fixed k:** store `post1Likes-0 … post1Likes-(k-1)`.
- Simple. But **dataset ×k** and **read volume ×k** (must sum all sub-keys). Fine if a small k brings load in line.

**Option B — Split *hot* keys dynamically:** only split keys detected as hot (e.g. 100 sub-keys × 1k/s each), aggregate on read.
- Efficient, but **readers and writers must agree which keys are hot.**
  - **Readers always check all sub-keys** — simple, low overhead → what most production systems use.
  - **Writers announce the split** to readers — efficient but complex; all readers must get the memo first.

![diagram 8](portable_assets/diagram_8.png)

- **Only works for aggregatable data** (likes, views, counts, balances). **Not** for atomic data (user profiles) — which luckily is rarely under this write pressure.

---

## Scenario → Move → Why (cheat sheet)

| Interviewer says / you see | Reach for | Why this, not the others |
|---|---|---|
| "How does it scale?" (first ask) | BOTE math, then vertical + engine tuning | Prove the bottleneck; cheapest fix, no consistency cost |
| Write-heavy, timestamped firehose (metrics) | Time-series DB + batching | Built for sequential timestamped writes; batch collapses volume |
| Write-heavy, few reads | Cassandra / LSM | Sequential appends >> in-place B-tree updates for writes |
| One node maxed, steady load | Shard by hash(userId/postId) | Only lever that multiplies throughput; even distribution |
| Reads must gather from all shards | Rethink the key / co-locate | Avoid scatter-gather turning reads into the new bottleneck |
| Mixed workloads fighting in one table | Vertical partitioning | Isolate write-hot columns from read-hot ones |
| Black Friday 4x, NYE 3x (short burst) | Write queue | Absorbs spike; DB drains steadily — but bursts only |
| Redundant/replaceable writes under overload | Load shedding | Dropped ping is replaced in seconds; keeps system alive |
| Many small collidable writes (likes/views) | Batching (Like Batcher) | Amortizes per-write overhead; 100 → 1 |
| Millions-to-millions shared live view | Hierarchical aggregation | Turns N×N into staged reduce + broadcast |
| Need more shards, no downtime | Dual-write + read-new | Gradual migration, zero data loss |
| Single viral key melts a shard | Split hot key into sub-keys | Spreads write load; readers sum sub-keys |

---

## Trade-off recap (what each rung costs you)

| Strategy | Buys | Costs |
|---|---|---|
| Vertical + engine tuning | Throughput, simplicity, consistency | Hardware ceiling + $$; write-opt hurts reads |
| Fewer indexes / relaxed WAL | Faster writes | Slower reads / small loss window |
| Horizontal sharding | Real scale-out | No cross-shard txns, resharding pain, read scatter |
| Vertical partitioning | Workload isolation | More stores to operate; joins across them |
| Write queue | Burst absorption | Eventual consistency, async callbacks, unbounded if misused |
| Load shedding | Survival under overload | Some writes dropped (must be acceptable) |
| Batching | Fewer, bigger writes | Latency; useless if writes don't collide |
| Hierarchical aggregation | Tames extreme fan-in/out | Latency + moving parts |

---

## When NOT to reach for this

- **No real bottleneck** — BOTE says one tuned box is fine. Don't invent scale.
- **Every strategy has a tax:** queues → delay/eventual consistency; sharding → compromised read path; batching → latency + moving parts. Name the tax *before* proposing the fix, or you'll create a problem where none existed.

---

## Level expectations

- **Mid:** knows sharding exists; reaches for a queue; can pick a reasonable partition key.
- **Senior:** picks the key deliberately (weighs reads too), tunes the engine, uses load shedding for redundant writes, knows batching only helps when writes collide.
- **Staff:** BOTEs the bottleneck before acting, argues hardware limits from the performance curve, reasons about resharding + hot keys operationally, and ties every rung back to the read/write ratio and the consistency/latency budget — including when *not* to scale.

---

# PART 2 — Scaling Reads

> **The one idea:** reads are the *easy* side — data is copyable and cacheable. Read traffic usually grows **10:1 to 100:1** vs writes, so this is the scaling talk you hit most. Same discipline: **cheapest rung first.** Tune the DB → replicate/shard → cache.

## The Reads Decision Ladder

![diagram 9](portable_assets/diagram_9.png)

**Cache vs replica (the key fork):** cache when access is **skewed** (same hot data read repeatedly); read replicas when reads are spread across **many keys** and must stay **fresh**.

---

## Rung 1 — Optimize Within the DB

**When:** first. Usually enough. Cheapest, no new infra, no consistency loss.

- **Indexes** — turn a full table scan **O(n) → O(log n)**. Index the columns you filter / join / sort on.
  - Compound index order matters: `(status, created_at)` serves `status` and `status + created_at`, **not** `created_at` alone.
  - Don't fear "too many indexes" on the read side — under-indexing kills more apps than over-indexing.
- **Hardware** — SSD (10–100x random I/O), more RAM (dataset in memory). Fast breathing room; sidesteps the real question, so mention and move on.
- **Denormalize** — store redundant data to kill joins (one `order_summary` row instead of a 4-table join). Trades write complexity + storage for read speed → only when read-heavy.
- **Materialized views** — precompute expensive aggregations (e.g. avg rating) via a background job instead of on every read.

---

## Rung 2 — Scale Horizontally

**When:** single box maxed *after* indexing (rough rule: **>50k–100k reads/s**).

### Read replicas (leader–follower) — the usual move
- All **writes → leader**; **reads → any follower**. Bonus: redundancy (promote a follower on failover).
- **sync** = consistent but slower; **async** = fast but **replication lag** (a user may not see their own just-written data). ← classic interview probe.

![diagram 10](portable_assets/diagram_10.png)

### Sharding (secondary for reads)
- **Functional** — users DB vs products DB (each request hits the smaller relevant DB).
- **Geographic** — US/EU DBs; nearby = faster.
- Note: sharding is mainly a *write* technique; for reads, **caching is usually easier and more effective**.

---

## Rung 3 — Caching

**When:** **skewed access** — the same data read repeatedly (viral tweet, popular product). Best performance for read-heavy. Serves from RAM: **sub-ms vs tens of ms** from disk.

- **App cache (Redis / Memcached)** — **cache-aside**: check cache → on miss, query DB → populate for next time.
- **CDN / edge** — cache near users: **200ms → <10ms**, cuts origin load **90%+**. Only for **shared** data (public posts, catalogs, search results) — **never** user-specific data (private messages, settings): no hit-rate benefit.

![diagram 11](portable_assets/diagram_11.png)

**Invalidation (the hard part) — pick by need:**
- **TTL** — simplest; stale until expiry. Set it from the staleness NFR ("≤30s stale" → 30s TTL).
- **Write-through** — update cache on every write → consistent, slower writes.
- **Versioned keys** — bump a version on change; old keys become unreachable → no race conditions.

---

## Reads Deep Dives (fast)

- **Queries slow as data grows** → missing index → full table scan. **Fix:** add the index; call out indexed columns when you sketch the schema.
- **Millions read one hot key** → **(1) request coalescing** (dedupe in-flight fetches → backend load drops to *N* app servers, not millions); **(2) cache-key fanout** (copy the hot value under *k* keys, clients pick one at random → load ÷k).
- **Cache stampede** (popular key expires → all miss at once → DB self-DDoS) → **probabilistic early refresh** (refresh chance rises as TTL nears, spreading rebuilds), or a lock (one request rebuilds), or background refresh for critical keys.
- **Update must be instantly visible** → **cache versioning** (version bumped in the same DB txn; readers auto-move to the new key — no race, no broadcast). For computed data (feeds/search) → **deleted-items cache** (small set of recent deletions, filtered out on read).

---

## Scenario → Move → Why (reads cheat sheet)

| Scenario | Move | Why this |
|---|---|---|
| Bitly / URL shortener | Cache mapping in Redis (no expiry) + CDN | Extreme read/write ratio; URLs never change |
| Ticketmaster event page | Cache event/venue/seatmap — **not** live seat availability | Shared static-ish data; availability must be fresh or you oversell |
| News feed | Precompute feeds, cache recent posts, paginate | Users read only the first few items |
| YouTube metadata | Cache titles/thumbnails; view counts eventually consistent | Metadata rarely changes; counts tolerate staleness |
| One viral/celebrity read | Request coalescing + cache-key fanout | A single key overwhelms one cache server |
| Popular key keeps expiring | Probabilistic early refresh | Avoids synchronized stampede on the DB |

---

## When NOT to reach for read-scaling

- **Write-heavy** (Uber locations, ~1:1) → scale *writes* first (Part 1).
- **Small scale** (~1k users) → one well-indexed DB handles thousands of QPS.
- **Strong consistency** (payments, inventory) → cache carefully: short TTL / aggressive invalidation.
- **Real-time collab** (Google Docs) → caching *hurts*; every keystroke must be live.
- **DB copes but latency is high** → that's a latency problem (edge / service mesh), not a read-scaling one.

---

## Trade-off recap (reads)

| Lever | Buys | Costs |
|---|---|---|
| Indexes | O(log n) lookups | Small write cost, storage |
| Denormalize / mat. views | No joins on read | Write complexity, staleness |
| Read replicas | Read throughput + failover | Replication lag (stale reads) |
| Sharding | Smaller per-query datasets | Scatter-gather reads, ops complexity |
| App cache | Sub-ms, offloads DB | Invalidation, stale risk |
| CDN / edge | Global low latency, ~90% origin cut | Invalidation across edges; shared data only |

---

## Reads vs Writes — one-line contrast

| | Reads | Writes |
|---|---|---|
| Why hard | Volume (10:1–100:1) | Coordination (every copy must agree) |
| Cheap rung | Index / denormalize | Vertical + write-optimized engine |
| Scale-out | Replicas (copy freely) | Shard (replicas don't help writes) |
| Top tool | **Caching** | **Sharding + batching** |
| Burst tool | Cache absorbs hot reads | Queue absorbs / load-shed |
