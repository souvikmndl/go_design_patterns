# Redis for System Design Interviews — Staff-Level Reference

> A "learn a few things and master them" technology. Because every Redis capability reduces to a handful of in-memory data structures on a single-threaded server, you can reason about scaling and failure from first principles instead of memorizing internals. This note reorganizes the canonical primer and fills in the parts study material usually abstracts away: the *why* behind the design choices, the failure modes interviewers probe, and the remediation patterns that separate a mid-level answer from a staff-level one.

---

## 0. TL;DR — the mental model

Hold three facts in your head and almost everything else about Redis follows:

1. **It's in-memory.** This buys microsecond operations and sub-millisecond network reads, and it costs you durability and RAM economics. Every "when not to use Redis" answer traces back here.
2. **It's single-threaded for command execution.** Commands run one at a time, in order, atomically. No locks, no race conditions *inside* Redis — but one slow command (`KEYS *`, a fat `ZRANGE`, a heavy Lua script) blocks every other client. Newer versions offload I/O and background tasks to helper threads, but the *command* model is still one-at-a-time.
3. **It's a key-value store where the value is a data structure.** A key points at a string, hash, list, set, sorted set, stream, or geospatial index. Choosing your keys *is* choosing how your data shards and scales.

Everything below is an application of those three facts.

![01_capabilities_mindmap](images/01_capabilities_mindmap.png)

---

## 1. Fundamentals

### 1.1 The single-threaded execution model

Redis executes your commands one at a time on a single thread. This is a deliberate design decision, not a limitation they never got around to fixing:

- **No locking is needed** for command execution, so there's no lock contention and no data races inside Redis.
- For operations this cheap (microseconds), a single core is almost never the bottleneck — network and memory bandwidth dominate.
- It makes Redis trivial to *reason about*: whatever command is running has the whole keyspace to itself and completes before the next one starts.

**Staff-level implication the notes skip:** because everything is serialized, a single expensive command stalls the entire server. This is why you avoid `O(N)` commands over large collections in production — `KEYS *`, `SMEMBERS` on a million-member set, `ZRANGE 0 -1` on a huge sorted set. Use `SCAN`/`SSCAN`/`HSCAN` (cursor-based, incremental) and bounded range queries instead. This same serialization is what makes Lua scripts and `MULTI/EXEC` atomic — the whole script/transaction is *one* unit on the single thread.

### 1.2 RESP — the wire protocol

Redis speaks **RESP** (REdis Serialization Protocol), a simple text-ish protocol where commands travel over the wire close to how you'd type them in the CLI. That's why examples like `SET foo 1` / `GET foo` / `INCR foo` read as literal transcripts. Practically, this means low parsing overhead and thin, easy-to-write clients in any language.

### 1.3 Durability — the tradeoff that decides everything

This is the single most important thing to be crisp about, because it's the root of "don't use Redis as your source of truth."

| Mode | What it does | Crash loss window |
|---|---|---|
| **RDB** | Periodic point-in-time snapshots of the whole dataset | Everything since the last snapshot |
| **AOF** (append-only file) | Logs every write command; `fsync` once per second by default | Up to ~1 second of *acknowledged* writes |
| **AOF `everysec` → `always`** | `fsync` on every write | ~0, but you pay back most of the speed you came to Redis for |

The default posture is **not** "commit is on disk" the way a relational DB gives you. It's an intentional speed-for-durability trade. If you genuinely need disk durability with Redis semantics, **AWS MemoryDB** gives it to you (a multi-AZ, Raft-backed transaction log) at some latency cost — versus **ElastiCache**, which is a cache and inherits the loss windows above.

> **Interview line:** "Redis acknowledges a write before it's durable and before replicas have it. So I'll never use it as my system of record — I'll use it as a cache/index/coordination layer in front of a durable store."

---

## 2. Infrastructure configurations

Redis runs in one of three topologies. Know the failure and scaling story of each.

![02_infra_topologies](images/02_infra_topologies.png)

### 2.1 Cluster mechanics — hash slots

- Every key hashes (CRC16) into one of **16,384 hash slots**; each slot is owned by exactly one primary. That's the sharding unit — a node owns a share of slots and therefore a share of keys.
- **Clients cache the slot→node map**, compute the slot locally, and connect *directly* to the owning node. No central query router sits in the path.
- Nodes exchange cluster state over a **gossip protocol**, so every node knows the full slot map.
- Ask the wrong node and you get a **`MOVED`** reply pointing at the right one (the node does *not* forward for you). The client refreshes its map (`CLUSTER SHARDS`) and retries. Think phone book: local map, corrected by `MOVED` on a miss.
- Adding a node migrates whole slots (and their keys) to it.

**Why 16,384 and not a hash ring (the "why" the notes skip):** the number is a deliberate engineering compromise. Cluster heartbeats gossip a bitmap of which slots each node owns; 16,384 bits is ~2 KB per heartbeat, small enough to ship constantly, while still giving fine-enough granularity to balance clusters up to ~1,000 nodes. Redis chose **fixed slots over consistent-hashing rings** so that rebalancing moves *deterministic, nameable* slots rather than reshuffling a ring — you can migrate slot 42 explicitly and reason about exactly which keys moved.

### 2.2 No query router — you shard by key design

Redis clusters do far less than people expect. There is **no scatter-gather**: with narrow exceptions, all data for a single command must live on one node, or you get an *error*, not a slow query. **Choosing your key layout is how you scale Redis.**

**Hash tags** are the escape hatch: only the substring inside `{braces}` is hashed. So `{user:123}:posts` and `{user:123}:likes` always land in the same slot, letting you run a `MULTI` transaction or multi-key command across both.

### 2.3 Replication & consistency — the deepest gotcha

Redis replication is **asynchronous**: the primary acknowledges your write *before* the replica has seen it.

Consequence: if a primary dies and a replica is promoted, the **last few acknowledged writes can simply vanish** — the replica never received them. This is the mechanical reason Redis is not a system of record, and it comes back to bite you in the distributed-lock section.

**Reads from replicas** multiply read capacity, with two caveats interviewers love:
- In cluster mode, clients read from the **primary by default**; you must opt in (`READONLY` on the connection, usually a client flag) to read from replicas.
- Replica reads are **replication-lag stale** — you're reading a moment behind the primary.

---

## 3. Performance

A single node handles on the order of **100k writes/sec**; commands execute in microseconds and you'll see sub-millisecond reads over the network. The speed is *entirely* a function of being in-memory.

**Staff-level nuance — the N+1 anti-pattern is survivable here.** Firing one query per list item is ruinous against SQL, but against Redis each command is microseconds. You still shouldn't do it naively — instead:
- **Pipeline** commands (send many, pay one round-trip) — this fixes the *network* cost, not the server cost.
- Use **multi-key variants** like `MGET`/`MSET` where available.
- Wrap a read-modify-write in **Lua** to make it atomic *and* one round-trip.

Distinction worth stating: **pipelining** batches for latency (no atomicity guarantee); **`MULTI/EXEC`** and **Lua** give atomicity because of the single thread.

---

## 4. Capabilities (the interview bread-and-butter)

### 4.1 Cache

The most common deployment. Cache keys → Redis keys, cached values → Redis values (a JSON blob or a Hash with fields like `name`, `price`, `inventoryCount`). The keyspace shards across the cluster for free; need capacity, add nodes.

![03_cache_aside_sequence](images/03_cache_aside_sequence.png)

Key operational knobs the notes touch and I'll deepen:

- **TTL:** Redis guarantees you never read a key after its TTL expires. TTL handles *staleness*, not memory pressure.
- **Eviction:** out of the box, Redis *rejects writes* when `maxmemory` is hit. For a cache you set an eviction policy — `allkeys-lru` (approximate LRU by sampling, controlled by `maxmemory-samples`) or, often better for skewed access, `allkeys-lfu` (least-frequently-used). LRU here is *approximate* — Redis samples keys rather than tracking exact recency, which is plenty for caching.
- **Cache-aside** is the pattern shown above (a.k.a. lazy loading). Mention the alternatives when asked: **write-through** (write DB + cache together, consistent but slower writes) and **write-behind/write-back** (write cache, async flush to DB, fast but can lose writes — rarely appropriate given Redis durability).

**Gap the notes leave — cache stampede / thundering herd.** When a *hot* key expires, thousands of concurrent requests all miss and hammer the DB simultaneously. Remediations to name: (a) **request coalescing / single-flight** — first miss takes a short lock, others wait; (b) **probabilistic early recomputation** — refresh slightly before TTL with a randomized jitter; (c) **TTL jitter** generally, so a batch of keys written together don't all expire on the same tick.

### 4.2 Distributed lock

Used when you must serialize an action or protect a mutable invariant during updates — the classic **Design Ticketmaster** (hold a seat during checkout) and **Design Uber** (don't dispatch one driver to two riders).

It works because Redis is one shared server every app server can reach, and commands are atomic. The lock is just an agreed key.

**Acquire** (only succeeds if the key doesn't exist; auto-expires so a crashed holder can't lock forever):
```
SET lock:concert:343 <random-token> NX EX 30
```
- `NX` → set only if absent (this is the mutual exclusion).
- `EX 30` → 30s expiry (liveness safety valve).
- `<random-token>` → unique to you; matters at release time.

**Release** — never blind `DEL`. Your lock may have already expired and been re-acquired by someone else; a blind delete nukes *their* lock. Check-and-delete atomically in Lua (one command on the single thread):
```lua
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
```

![04_distributed_lock_sequence](images/04_distributed_lock_sequence.png)

**Pessimistic vs optimistic (a common interviewer trap):** grabbing a lock *before* the work is **pessimistic**. Redis also supports **optimistic** concurrency: `WATCH` a key, do `MULTI/EXEC`; the transaction aborts if the watched key changed underneath you.

**The correctness ceiling — say this out loud.** Because replication is async, a primary that dies right after granting your lock can be replaced by a replica that never heard of it, which then grants the *same* lock again. **Redlock** exists to survive this by acquiring on a majority of independent nodes — but it's **controversial** (Kleppmann's critique): a paused/slow client can still act *after* its lock expired. The real fix is a **fencing token** — a monotonically increasing number issued with each grant, which the storage layer checks and rejects if stale. Redis has nothing built-in for that; systems like **ZooKeeper/etcd** do (their consensus log gives you a monotonic revision for free).

> **Rule of thumb:** treat a Redis lock as an *efficiency* optimization that occasionally fails, never a *correctness* guarantee. If a stale lock-holder would corrupt data, enforce the invariant where the data lives — a `SELECT ... FOR UPDATE` row lock or a conditional `UPDATE ... WHERE version = X` in your DB — or use a real consensus system.

### 4.3 Leaderboards — sorted sets

Sorted sets keep members ordered by score, queryable in **`O(log N)`**, which is a natural fit for leaderboards and "top-K" indexes where SQL's `ORDER BY ... LIMIT` under high write rates would struggle.

Example — top-liked posts for a keyword (from a Post Search design):
```
ZADD tiger_posts 500 "postId1"       # score = like count
ZADD tiger_posts 1   "postId2"
ZREMRANGEBYRANK tiger_posts 0 -6      # keep only the top 5
```
- `ZADD` sets/replaces a member's score, so re-adding a post with its new like-count just moves its rank.
- `ZREMRANGEBYRANK ... 0 -6` uses negative indexes counting from the top: it removes everything from the lowest score up to the 6th-from-top, leaving exactly the top 5.

Read side: `ZREVRANGE`/`ZRANGE ... REV` for the ranked slice, `ZSCORE` for a member, `ZRANK`/`ZREVRANK` for a member's position.

### 4.4 Rate limiting

**Fixed window** — cheap and common:
- `INCR` the counter key for the current window; if it exceeds `N`, reject (`429` + `Retry-After`).
- **Subtlety:** set the expiry **only when `INCR` returns 1** (the first request of the window). Calling `EXPIRE` on every request keeps sliding the reset forward and a steady stream never resets. Run `INCR`+`EXPIRE` as one **Lua** script so a crash between them can't strand a counter that never expires.
- Weakness: bursts at the window boundary can allow up to `2N` in a short span.

**Sliding window** — smoother, uses a sorted set per user with timestamp as score:
```
ZREMRANGEBYSCORE key 0 <now - window>   # drop old entries
ZCARD key                               # count remaining
ZADD key <now> <requestId>              # if under N, record this one
```
Run the sequence as one Lua script for atomicity.

### 4.5 Proximity search — geospatial

Redis has native geo indexes:
```
GEOADD key <lon> <lat> <member>
GEOSEARCH key FROMLONLAT <lon> <lat> BYRADIUS <r> <unit>
```
Search runs in **`O(N + log M)`** where `N` = candidates inside the grid-aligned bounding box and `M` = items actually within the radius.

**Why two terms (the mechanism):** Redis encodes lat/lon into a single sortable **geohash** stored in a sorted set. The `log` term is the seek into that sorted set. Geohash cells are grid-aligned squares, so they're imprecise — a first pass grabs the `N` candidates in the covering boxes, then a second pass filters to the `M` within the exact radius. For very high-scale geo (e.g. Uber-class), interviewers may want **H3 / S2** hierarchical cells instead, but Redis geo is a fine default for "find things near me."

### 4.6 Event sourcing — streams

Streams are **append-only logs** (Kafka-topic-like), the building block for event-sourced designs where you store an ordered event log and derive state from it.

- Producers append with **`XADD`**.
- **Consumer groups** (`XREADGROUP`, `XACK`, `XCLAIM`/`XAUTOCLAIM`) coordinate which consumer handles which entry.
- Each pending entry sits in the group's **PEL** (pending entries list) with an idle timer. If a worker dies mid-task, its entry's idle time climbs until another worker **`XCLAIM`s** it and restarts the job.

![05_streams_consumer_group](images/05_streams_consumer_group.png)

**Delivery semantics:** at-least-once. Because Redis can't distinguish a slow worker from a dead one, an item can be processed **twice** → **make processing idempotent** (dedupe on an event ID). And entries are only as durable as your persistence settings — with defaults, a crash can drop recent entries (the durability tradeoff from §1.3).

**When is this Kafka's job instead?** Redis streams fit when Redis is *already* in your design and the queue is modest — background jobs, notification fan-out, work distribution. Reach for **Kafka** when you need long retention, replay for many independent consumers, or durable ordered throughput at a scale where losing a message is unacceptable.

### 4.7 Pub/Sub

For "deliver to whoever is listening *right now*." Producers `PUBLISH channel msg`; subscribers `SUBSCRIBE channel`. A channel is just a name — nothing to create; publishing/subscribing brings it into existence.

- **At-most-once delivery, no persistence.** An offline subscriber misses the message entirely. Great for chat, live notifications, presence — anywhere ephemeral realtime is fine.
- **Sharded Pub/Sub (Redis 7+):** `SPUBLISH`/`SSUBSCRIBE` hash the channel to a slot like any key, so capacity scales with the cluster. This kills the old myth that cluster Pub/Sub broadcasts every message to every node.
- **Connection overhead is per node, not per channel.** A subscriber holds one connection per node and receives all its subscribed channels over it — millions of channels ≠ millions of connections.

**"Can I roll my own Pub/Sub?" — the answer is almost always no.** The usual homegrown proposal (a key per topic whose value is the set of subscriber server addresses; publishers look it up and send directly) loses on two fronts:
- **More network hops:** native Pub/Sub is 2 hops (client→node, node→subscribers over *already-open* connections). Homegrown is 3 hops, and the last hop pays TCP setup to each subscriber because you don't already hold those connections.
- **Memory & liveness cost:** native Pub/Sub only tracks channels with *active* subscribers and drops them when the last leaves. Homegrown needs heartbeats/TTLs to notice dead servers and prune the map — lots of chatter, especially with many topics.

> If it looks like Pub/Sub, use Pub/Sub. If you need offline delivery or durable fan-out, use **Streams**, or pair Pub/Sub with a queue (SNS→SQS, Kafka) or the **outbox pattern** (write messages to a DB) so consumers can catch up.

---

## 5. Shortcomings & remediations — the hot key problem

If load isn't evenly spread across keys, one slot's node gets a disproportionate share and melts while the rest idle. Example: 100-node cluster caching store items evenly, then one item goes viral and its single key absorbs as much traffic as everything else combined. This isn't Redis-specific — Memcached and even DynamoDB hit it too.

![06_hot_key_problem](images/06_hot_key_problem.png)

Remediations, framed as a bad → optimal progression (recognizing the issue is table-stakes; *designing the fix* is what scores):

![07_hot_key_progression](images/07_hot_key_progression.png)

- **Read replicas** — multiply read capacity. Caveats interviewers probe: clients read from the primary by default (must enable replica reads), and replicas do **nothing** for a *write-hot* key since every write still lands on the one owning primary.
- **Key copies** — store the same value under `product:123:1 … product:123:10` so copies hash to different slots/nodes; readers pick a random suffix. Cost: readers must know which keys are duplicated (keep a hot-key list clients can see), and every write must fan out to all copies.
- **Client-side caching** — each app server keeps a tiny in-memory cache of the hottest items, so most reads never reach Redis. Cost: a second cache to keep coherent → serves data stale by up to that cache's TTL. Best with short TTLs on a small hot set.

In practice you often **combine**: detect hot keys, client-side cache them with a short TTL, and lean on replicas for the long tail.

---

## 6. When *not* to use Redis

State the boundary plainly:

- **Not your system of record** — async replication + persistence loss windows mean acknowledged writes can vanish.
- **Not when the working set can't economically fit in RAM** — memory is the most expensive place to keep data.
- **Not for query flexibility** — no joins, no cross-key queries; in a cluster, multi-key ops must stay within a single slot (hash tags aside).
- **Not for durable, replayable, long-retention streams with many independent consumers** — that's Kafka.

---

## 7. Decision guide

![08_decision_guide](images/08_decision_guide.png)

---

## 8. Trade-off cheat sheet

| Decision | Option A | Option B | Choose based on |
|---|---|---|---|
| Persistence | RDB (snapshots) | AOF (write log) | Recovery speed & compactness (RDB) vs smaller loss window (AOF); combine both in practice |
| Durability tier | ElastiCache | MemoryDB | Pure cache/speed (Elasticache) vs disk-durable, multi-AZ (MemoryDB) |
| Eviction | `allkeys-lru` | `allkeys-lfu` | Recency-driven access (LRU) vs skewed/frequency-driven (LFU) |
| Concurrency | Pessimistic lock (`SET NX`) | Optimistic (`WATCH`/`MULTI`) | High contention → pessimistic; low contention → optimistic |
| Lock correctness | Single-node Redis lock | Fencing token in DB / etcd-ZK | Efficiency-only → Redis; correctness-critical → consensus + fencing |
| Batching | Pipelining | Lua / `MULTI-EXEC` | Latency only → pipeline; need atomicity → Lua/transaction |
| Messaging | Pub/Sub | Streams / Kafka | Ephemeral realtime → Pub/Sub; durable/replayable → Streams/Kafka |
| Read scaling | Replicas | Client-side + key copies | Read-hot → replicas; write-hot or single hot key → copies/client cache |
| Geo | Redis geohash | H3 / S2 | Default "near me" → Redis; planet-scale dispatch → H3/S2 |

---

## 9. Level expectations

**Mid-level (SDE-1 / IC2):**
- Knows Redis is an in-memory cache; can use it cache-aside with a TTL.
- Names sorted sets for leaderboards and `INCR` for counters.
- May forget durability implications and treat Redis as reliable storage.

**Senior (SDE-2 / IC3) — the bar you're targeting:**
- Reasons from the single-threaded, in-memory model; explains the RDB/AOF durability tradeoff and why Redis isn't a source of truth.
- Picks the right structure per job (sorted set, stream, geo, lock) and explains cluster sharding via hash slots + `MOVED`.
- Recognizes the hot-key problem and proposes concrete remediations with their tradeoffs.
- Implements a correct lock (`NX EX` + Lua compare-and-delete) and knows a blind `DEL` is a bug.

**Staff (SDE-3 / IC4+):**
- Volunteers the async-replication failure mode for locks, the Redlock/Kleppmann debate, and reaches for fencing tokens or consensus when correctness (not just efficiency) is on the line.
- Anticipates cache stampede and designs coalescing / early-recompute / TTL jitter.
- Discusses `MULTI/EXEC` vs Lua vs pipelining precisely, and why `O(N)` commands are dangerous on a single thread.
- Knows when to *stop* using Redis (RAM economics, query flexibility, durable long-retention streams → Kafka) and picks MemoryDB vs ElastiCache deliberately.

---

## 10. Command reference by data structure

Quick reference, grouped by structure. Complexity is noted only where it changes a design decision. Reminder from §1.1: everything runs on one thread, so **avoid unbounded `O(N)` commands on large collections** (`KEYS`, `SMEMBERS`, `HGETALL`, full `ZRANGE`) in hot paths — prefer the `SCAN`-family and bounded ranges.

### Generic key-space (any key)

| Command | Does | Notes |
|---|---|---|
| `EXISTS k [k...]` | Count how many exist | |
| `DEL k` / `UNLINK k` | Delete | `UNLINK` frees memory async — prefer for big values |
| `EXPIRE k s` / `PEXPIRE k ms` / `EXPIREAT k ts` | Set TTL | `EXPIRE ... NX/XX/GT/LT` (7.0+) |
| `TTL k` / `PTTL k` | Remaining TTL | `-1` no TTL, `-2` missing |
| `PERSIST k` | Remove TTL | |
| `TYPE k` | Value type | |
| `RENAME k1 k2` / `COPY k1 k2` | Rename / copy | |
| `SCAN cursor [MATCH p] [COUNT n] [TYPE t]` | Incremental iterate | Safe alternative to `KEYS`; weakly consistent |
| `OBJECT ENCODING k` | Internal encoding | Useful to confirm listpack vs hashtable, etc. |
| `TTL`/`DUMP`/`RESTORE` | Serialize/migrate | |

### Strings — counters, flags, cache blobs

| Command | Does |
|---|---|
| `SET k v [EX s\|PX ms\|EXAT\|KEEPTTL] [NX\|XX] [GET]` | Set with expiry / conditional / return old |
| `GET k` / `GETDEL k` / `GETEX k [EX s]` | Read / read+delete / read+set-TTL |
| `MSET k v ...` / `MGET k ...` | Bulk set/get (one round trip) |
| `SETNX` / `SETEX k s v` | Set-if-absent / set-with-expiry (legacy shorthands) |
| `INCR` / `INCRBY` / `DECR` / `INCRBYFLOAT` | Atomic counters |
| `APPEND` / `STRLEN` / `GETRANGE` / `SETRANGE` | Substring ops |

### Hashes — objects with partial updates

| Command | Does | Notes |
|---|---|---|
| `HSET k f v [f v...]` / `HSETNX` | Set field(s) | |
| `HGET` / `HMGET` / `HGETALL` | Read field(s) / all | `HGETALL` is `O(N)` — careful on fat hashes |
| `HDEL` / `HEXISTS` / `HLEN` | Delete / check / size | |
| `HKEYS` / `HVALS` / `HSCAN` | Enumerate | Prefer `HSCAN` on big hashes |
| `HINCRBY` / `HINCRBYFLOAT` | Atomic field counter | |
| `HEXPIRE` / `HTTL` (7.4+) | Per-field TTL | New — lets a hash hold entries with independent expiry |

Use it to store an object's fields and update one without re-serializing the whole blob.

### Lists — queues, stacks, capped logs

| Command | Does |
|---|---|
| `LPUSH` / `RPUSH` / `LPUSHX` / `RPUSHX` | Prepend / append (X = only if list exists) |
| `LPOP k [n]` / `RPOP k [n]` | Pop from either end |
| `LLEN` / `LRANGE k a b` / `LINDEX` / `LSET` | Size / slice / read / set index |
| `LINSERT` / `LREM` / `LTRIM` | Insert / remove by value / trim to range |
| `LMOVE src dst L\|R L\|R` | Atomic move (replaces `RPOPLPUSH`) — the reliable-queue primitive |
| `LPOS` | Find index of a value |
| `BLPOP` / `BRPOP` / `BLMOVE` | Blocking variants (worker waits for work) |

Capped log idiom: `LPUSH list x` then `LTRIM list 0 999` to keep the newest 1000.

### Sets — membership, tags, dedup, relationships

| Command | Does | Notes |
|---|---|---|
| `SADD` / `SREM` / `SCARD` | Add / remove / size | |
| `SISMEMBER` / `SMISMEMBER` | Membership (one / many) | |
| `SMEMBERS` / `SSCAN` | List all / iterate | `SMEMBERS` is `O(N)` — use `SSCAN` on big sets |
| `SPOP k [n]` / `SRANDMEMBER k [n]` | Pop random / peek random | |
| `SINTER` / `SUNION` / `SDIFF` (+ `...STORE`) | Set algebra (optionally store result) | `SINTER` can be `O(N*M)` |
| `SINTERCARD` / `SMOVE` | Intersection size only / move member | |

### Sorted sets — leaderboards, priority queues, sliding windows, numeric indexes

| Command | Does | Notes |
|---|---|---|
| `ZADD k [GT\|LT\|NX\|XX] [CH] [INCR] score m ...` | Add/update score | `GT`/`LT` only raise/lower; `INCR` = atomic bump |
| `ZSCORE` / `ZMSCORE` / `ZINCRBY` | Read score(s) / bump | |
| `ZRANK` / `ZREVRANK` | Position of member | `O(log N)` |
| `ZRANGE k a b [BYSCORE\|BYLEX] [REV] [LIMIT off cnt]` | Unified range query (6.2+) | Replaces `ZRANGEBYSCORE`/`ZRANGEBYLEX`/`ZREVRANGE` |
| `ZCARD` / `ZCOUNT` | Size / count in score range | |
| `ZREM` / `ZREMRANGEBYRANK\|BYSCORE\|BYLEX` | Remove member / range | Leaderboard trim (see §4.3) |
| `ZPOPMIN` / `ZPOPMAX` / `BZPOPMIN` | Pop lowest/highest (blocking variant) | Priority-queue primitive |
| `ZUNIONSTORE` / `ZINTERSTORE` / `ZDIFFSTORE` | Combine sets by score | |
| `ZRANGESTORE` / `ZSCAN` | Store a range / iterate | |

### Geospatial (a sorted set under the hood)

| Command | Does |
|---|---|
| `GEOADD k lon lat member` | Index a point |
| `GEOSEARCH k FROMLONLAT lon lat \| FROMMEMBER m  BYRADIUS r unit \| BYBOX w h unit  [ASC] [COUNT n] [WITHDIST] [WITHCOORD]` | Radius/box search (see §4.5) |
| `GEOSEARCHSTORE` / `GEODIST` / `GEOPOS` / `GEOHASH` | Store results / distance / coords / hash |

(`GEORADIUS`/`GEORADIUSBYMEMBER` are deprecated in favor of `GEOSEARCH`.)

### Streams — event log & durable-ish queue

| Command | Does |
|---|---|
| `XADD k [MAXLEN ~ n \| MINID id] * field v ...` | Append entry (`*` = auto id); `~` = approximate trim |
| `XLEN` / `XRANGE k - +` / `XREVRANGE` | Size / scan entries |
| `XREAD [BLOCK ms] [COUNT n] STREAMS k $` | Read new entries (`$` = only new), tail-follow |
| `XGROUP CREATE k grp $ [MKSTREAM]` | Create consumer group (cursor at `$` or `0`) |
| `XREADGROUP GROUP grp consumer [BLOCK ms] STREAMS k >` | Group read (`>` = undelivered; an id = re-read own pending) |
| `XACK k grp id` | Acknowledge → drop from PEL |
| `XPENDING k grp [...]` | Inspect the pending-entries list |
| `XCLAIM` / `XAUTOCLAIM` | Reassign stuck entries from a dead worker |
| `XDEL` / `XTRIM` / `XSETID` | Delete entry / trim / reset last id |
| `XINFO STREAM\|GROUPS\|CONSUMERS k` | Introspection |

### Pub/Sub — ephemeral fan-out

| Command | Does |
|---|---|
| `PUBLISH channel msg` / `SUBSCRIBE channel` | Send / listen |
| `PSUBSCRIBE pattern` / `PUNSUBSCRIBE` | Pattern (glob) subscribe |
| `PUBSUB CHANNELS [p]` / `NUMSUB` / `NUMPAT` | Introspect active channels |
| `SPUBLISH` / `SSUBSCRIBE` / `SUNSUBSCRIBE` (7.0+) | **Sharded** Pub/Sub — hashes channel to a slot, scales with the cluster |

Gotcha: on RESP2, a connection in subscribe mode can only run `(P)(S)SUBSCRIBE`, `UNSUBSCRIBE`, `PING`, `RESET` until it unsubscribes; RESP3 lifts this.

### Transactions & scripting — atomicity building blocks

| Command | Does |
|---|---|
| `MULTI` / `EXEC` / `DISCARD` | Queue commands, run as one unit |
| `WATCH k` / `UNWATCH` | Optimistic concurrency — `EXEC` aborts if a watched key changed |
| `EVAL` / `EVALSHA` / `SCRIPT LOAD` | Run a Lua script atomically (single thread) |
| `FUNCTION LOAD` / `FCALL` (7.0+) | Persisted server-side functions |

### Queue idioms (a pattern, not a command family)

Three levels of reliability, cheapest first:

1. **Fire-and-forget list queue** — producer `RPUSH jobs x`; worker `BLPOP jobs 0`. Dead simple, but if the worker crashes *after* the pop, the job is gone (effectively at-most-once).
2. **Reliable list queue** — worker `BLMOVE jobs processing:w1 LEFT RIGHT` (atomically moves the job to a per-worker "processing" list), does the work, then `LREM processing:w1 1 x` on success. A reaper periodically re-queues entries left in `processing:*` by crashed workers. At-least-once → make processing idempotent.
3. **Stream consumer group** — `XADD` + `XREADGROUP` + `XACK`, with `XAUTOCLAIM` recovering dead workers' entries (see §4.6). At-least-once with a built-in pending list, inspectable via `XPENDING`, and multiple independent groups can each have their own cursor.

Rule of thumb: use a **list queue** when you want the simplest possible thing; use **Streams** when you need visibility into pending/failed work, replay, or multiple consumer groups.

---

## 11. Sentinel & automatic failover

**Sentinel** is a separate set of processes (not in the data path) that monitor a primary and its replicas, detect failure *by agreement*, promote a replica automatically, and act as **service discovery** — clients ask a Sentinel "who is the primary for `mymaster`?" and get back an address. It's the HA story for a **non-sharded, single-primary** deployment. If you run **Redis Cluster you don't need Sentinel** — Cluster has failover built in via gossip.

![09_sentinel_failover](images/09_sentinel_failover.png)

Key concepts:

- **SDOWN (subjective down):** one Sentinel sees no `PONG` within `down-after-milliseconds`.
- **ODOWN (objective down):** a **quorum** of Sentinels agree it's down. Failover starts only here.
- **Quorum vs majority:** `quorum` is how many Sentinels must agree on ODOWN; separately, a **majority of the whole Sentinel set** must be reachable to elect the leader that runs the failover. This is why you run an **odd number ≥ 3, spread across AZs/failure domains** — a lone Sentinel can't unilaterally fail over.
- **Promotion:** the leader picks the best replica (most caught-up, lowest `replica-priority`), issues `REPLICAOF NO ONE`, repoints the other replicas, and hands clients the new address on their next lookup.

Caveats interviewers probe:

- **Failover can lose writes.** Replication is async, so writes the old primary acked but hadn't shipped are lost on promotion. Shrink the window with `min-replicas-to-write N` + `min-replicas-max-lag M`: the primary refuses writes unless ≥ N replicas are within M seconds of lag — trading availability for less data loss.
- **Split-brain:** a partitioned old primary may keep taking writes on its side until reconfigured; those writes vanish on rejoin. Correct quorum sizing + the min-replicas settings mitigate.
- **Clients must be Sentinel-aware** (most major clients are): connect to Sentinels, resolve the primary, and re-resolve after a failover.

| | **Sentinel** | **Cluster** |
|---|---|---|
| Sharding | No (single primary) | Yes (16,384 slots) |
| Failover | Automatic, external processes | Automatic, gossip-based |
| Use when | Data fits one node but you need HA | Data/throughput exceeds one node |

---

## 12. Making Redis durable

This expands §1.3 from "here's the tradeoff" to "here's the dial and what each turn costs." Redis defaults favor speed; below is how to move toward "won't lose data," in increasing order of safety (and latency).

![10_durability_spectrum](images/10_durability_spectrum.png)

### Single-node persistence

- **RDB** (`save` points or `BGSAVE`): compact point-in-time snapshots, fast restarts, ideal for backups. Loss = everything since the last snapshot. Fork-based, so it can transiently spike memory (copy-on-write).
- **AOF** (`appendonly yes`): logs every write. The `appendfsync` setting is the main dial:
  - `always` — fsync every write; strongest single-node durability, but you give back most of Redis's speed.
  - `everysec` — fsync ~once/second; lose ≤ 1s on crash. The usual sweet spot.
  - `no` — OS decides; fastest, weakest.
  - `BGREWRITEAOF` (or auto-rewrite) compacts the log so it doesn't grow unbounded.
- **Combine RDB + AOF** (recommended when you care about durability): AOF for the small loss window, RDB for fast restart and off-box backups. On restart Redis prefers the AOF.

### Beyond one node

- **Replication alone isn't durability** — it's async — but it shrinks the blast radius of a single machine dying. To make it meaningfully safer:
  - **`WAIT numreplicas timeout`** after a write blocks until N replicas ack it → "at least N copies exist." Not linearizable, but far safer; costs write latency.
  - **`min-replicas-to-write` / `min-replicas-max-lag`** — refuse writes unless enough replicas are caught up, shrinking the failover loss window at the cost of availability.
- **Sentinel or Cluster** for automatic failover so a dead primary means a blip, not an outage (see §11).

### Managed / stronger options

- **AWS MemoryDB** — Redis-compatible with a **multi-AZ, Raft-backed transaction log**: durable and consistent enough to be a primary datastore, surviving node loss without dropping acknowledged writes. Costs some write latency versus ElastiCache.
- **ElastiCache (Redis)** — cache-grade durability (RDB/AOF + replicas). Treat as a cache, not a system of record.

### Operational must-dos

- Put AOF/RDB on storage that actually honors `fsync` (some virtualized disks lie about flushing).
- Keep **memory headroom** for fork-based `BGSAVE`/AOF-rewrite — copy-on-write can transiently near-double memory on write-heavy sets.
- Ship RDB backups **off-box**, and **test both restore and failover** before you need them.

### The honest bottom line

Even with `appendfsync always` + `WAIT` + replicas + Sentinel, Redis replication is asynchronous and its consistency model is weaker than a single-node RDBMS with synchronous commit or a Raft/Paxos store. You can make Redis *durable enough* for many workloads — but if the requirement is "no acknowledged write is ever lost, full stop," use **MemoryDB, a consensus store, or an RDBMS as the system of record** and keep Redis as the fast path in front of it.

---

## 13. Mock interview Q&A (staff-level curveballs)

**Q1. Your Redis lock protects seat inventory for Ticketmaster. The interviewer says: "A network partition promotes a replica that never saw the lock. Two users now hold the same seat. Fix it."**
> Acknowledge that a Redis lock is an efficiency tool, not a correctness guarantee — async replication makes double-grant possible. The correct fix is to enforce the invariant *where the data lives*: a conditional write in the DB, e.g. `UPDATE seats SET status='held', holder=:me, version=version+1 WHERE seat_id=:s AND status='available'`, and treat 0 rows affected as "lost the race." If I want to keep the Redis lock for throughput, I pair it with a **fencing token** (monotonic counter) that the DB checks and rejects if stale. **Design tweak it forces:** the DB, not Redis, becomes the arbiter of truth for seat state; Redis degrades to a fast-path optimization. *Trade-off:* every checkout now does a conditional DB write (more DB load) in exchange for correctness.

**Q2. "One product goes viral. Reads for `product:123` are crushing a single cluster node. Walk me through your options and what each costs."**
> Recognize it as the hot-key problem. Progression: (1) **read replicas** — cheap but need replica-read config and do nothing for write-hot keys; (2) **key copies** `product:123:{1..10}` across slots — spreads reads but readers must know the hot set and writes fan out; (3) **client-side cache with short TTL** — kills most reads at the app tier but adds a coherence layer and bounded staleness. **Tweak it forces:** I maintain a runtime hot-key detector feeding a small client-side cache, replicas for the tail. *Trade-off:* accepting brief staleness on the hottest items in exchange for surviving the surge.

**Q3. "You cache with a 5-minute TTL. Every 5 minutes latency spikes and the DB CPU jumps. Why, and how do you fix it?"**
> Cache stampede: a hot key expires and thousands of concurrent misses hit the DB at once; batch-written keys sharing an expiry tick make it periodic. Fixes: **TTL jitter** so keys don't expire in lockstep; **single-flight/request coalescing** (first miss takes a short lock, others wait for the refill); **probabilistic early recomputation** (refresh slightly before expiry). **Tweak it forces:** the read path gains a coalescing lock and randomized TTLs. *Trade-off:* slightly more complex read path and a tiny window where one request does extra work, versus a periodic DB brownout.

**Q4. "Why not just build our own Pub/Sub with a Redis key mapping topics to subscriber addresses — isn't native Pub/Sub unscalable in cluster mode?"**
> The premise is outdated: since Redis 7, **sharded Pub/Sub** (`SPUBLISH`/`SSUBSCRIBE`) hashes channels to slots so capacity scales with the cluster, and connections are per-node not per-channel. The homegrown version is strictly worse: 3 network hops instead of 2 (the last paying TCP setup to each subscriber), plus a memory/liveness burden — you'd need heartbeats or TTLs to prune dead servers, versus native Pub/Sub which auto-drops channels when the last subscriber leaves. **Tweak it forces:** none — I'd use native (sharded) Pub/Sub. If they need offline catch-up, *that's* the real requirement change → Streams or Pub/Sub + outbox. *Trade-off:* Pub/Sub is at-most-once; durability means adopting Streams/Kafka.

**Q5. "You're using Redis Streams as a work queue. An interviewer notes a job ran twice and charged a customer twice. What happened and how do you prevent it?"**
> Streams are at-least-once: Redis can't tell a slow worker from a dead one, so after the idle timeout another worker `XAUTOCLAIM`s the pending entry and reprocesses. The fix is **idempotency** — dedupe on the event's stream ID (or a business idempotency key) so the second execution is a no-op; for charges specifically, make the payment call idempotent with an idempotency key the payment provider honors. **Tweak it forces:** a dedupe store (a Redis set of processed IDs with TTL, or a unique constraint in the DB) on the consumer path. *Trade-off:* an extra check/write per job in exchange for exactly-once *effects* on top of at-least-once *delivery*.

**Q6. "A junior added `KEYS user:*` to find all users in a hot path and latency for every other request spiked. Explain."**
> Single-threaded execution: `KEYS` is `O(N)` over the whole keyspace and runs to completion before any other command, so it stalls *every* client for the duration. Fix: never use `KEYS` in production — use `SCAN` (cursor-based, incremental, bounded work per call), or maintain an explicit index (e.g. a set of user IDs) if you truly need enumeration. **Tweak it forces:** replace enumeration with a maintained secondary index or cursor iteration. *Trade-off:* `SCAN` gives you a weakly-consistent snapshot (may miss/repeat keys mutated mid-scan), which is the right price for not blocking the server.

**Q7. "We need locks we can actually trust for a financial ledger. Redis or something else?"**
> For correctness-critical mutual exclusion, prefer a system that gives **linearizable** locks with fencing — **etcd or ZooKeeper** (Raft/Zab consensus, monotonic revisions you can use as fencing tokens) — or push the invariant into the ledger DB itself with a conditional/serializable transaction. Redis (even Redlock) can double-grant under partition and offers no built-in fencing. **Tweak it forces:** a consensus service or DB-enforced invariant on the critical path. *Trade-off:* higher latency and an extra dependency, bought in exchange for a guarantee Redis structurally can't make.

---

### One-paragraph summary

Redis is a fast, in-memory, single-threaded key-value store whose value is always a data structure. That model makes its capabilities — caching, locks, leaderboards, rate limiters, geo search, streams, Pub/Sub — easy to reason about, and makes its limits equally predictable: async replication and thin persistence mean it's never your source of truth, RAM economics cap your working set, and there are no joins or cross-slot queries. In an interview, drive value by naming the *why* (16k slots for small gossip heartbeats, geohash for the `N + log M` search, Lua for atomic release), by proactively surfacing the failure modes (hot keys, cache stampede, double-granted locks), and by pairing each with a concrete, trade-off-aware remediation.
