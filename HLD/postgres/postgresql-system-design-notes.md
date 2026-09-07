# PostgreSQL — System Design Interview Deep Dive

> **How to read these notes.** This is a *technology* deep dive, not a "design X" problem, so I've adapted the usual structure: a **capability decision framework** stands in for functional requirements, the **social-media schema** is the anchoring example, and **consistency & concurrency** is the hardest deep dive and gets the full bad → optimal treatment. The source notes (Hello Interview style) do a good job stating *what* Postgres can do; the value-add here is the *why* underneath it — MVCC, the WAL commit path, index internals, and the exact mechanics of the concurrency bugs — because that "why" is what separates a mid-level answer from a staff-level one.
>
> **What the interviewer actually wants.** Not a DBA. They want to see you (1) reach for Postgres as a sane default, (2) know its real limits with numbers, and (3) name the *specific mechanism* you'd use to hit a requirement — "transactions **and** a row lock on the auction row," not "it's ACID compliant." Two classic failure modes: burying them in MVCC/WAL trivia when they asked a scoping question, or hand-waving "NoSQL scales better" with no numbers.

---

## 1. Decision Framework — When Postgres Is the Default (and When It Isn't)

Postgres is your **default OLTP datastore**. Start here, then justify any deviation. That's a much stronger narrative than starting niche and defending it.

Map each capability to the requirement it satisfies — this is the equivalent of mapping NFRs to deep dives:

| If the requirement is… | Postgres gives you… | Mechanism to name |
|---|---|---|
| Complex relationships, referential integrity | Foreign keys, joins | `FOREIGN KEY`, B-tree indexes |
| Strong consistency / correctness on money, inventory, bids | ACID transactions | `BEGIN…COMMIT`, isolation levels, row locks |
| Read-heavy traffic | Read scaling | Async read replicas |
| Full-text search "good enough" | Built-in FTS | `tsvector` + GIN index |
| Flexible / schemaless fields | Document storage | `JSONB` + GIN index |
| Geo / "posts near me" | Spatial queries | PostGIS + GiST index |
| High availability | Failover | Sync replica + promotion |

And the honest boundaries where you'd *deviate*:

- **Millions of writes/sec** → Cassandra (LSM-tree, write-optimized) or Redis for counters.
- **Active-active multi-region writes** → CockroachDB (global ACID) or DynamoDB global tables. Postgres is **single-primary** by design.
- **Pure key-value, no joins** → Redis / DynamoDB. Postgres's MVCC + planner is overhead you're not using.

> **Staff-level framing:** "Scale alone is rarely a reason to leave Postgres — a well-designed sharded Postgres handles enormous scale. I'd leave it only for a *fundamental* mismatch: write throughput past what sharding reasonably buys, true multi-master, or an access pattern so simple that a KV store is strictly better."

```mermaid
mindmap
  root((PostgreSQL<br/>fit?))
    Reads
      B-tree: equality + range + sort
      GIN: full-text + JSONB
      GiST: geospatial via PostGIS
      Covering + partial indexes
      ~50k indexed lookups/core/s
    Writes
      ~5k inserts/core/s
      WAL flush gates commit latency
      Optimize: batch, offload, partition, shard
    Consistency
      ACID transactions
      Row-level locking FOR UPDATE
      Isolation: RC / RR / Serializable
      OCC via version column
    Availability
      Async replicas for read scaling
      Sync replica for durability
      Promotion on primary failure
    Leave Postgres when
      Millions of writes/sec
      Active-active multi-region
      Pure key-value access
```

---

## 2. The Anchoring Example + Full Schema

Growing social platform. Relationships: users create posts, comment on posts, follow users, like posts **and** comments, and DM each other.

Why it's a good probe: mixed consistency needs in one system.
- **DM thread creation** must be **atomic** (thread + participants + first message together).
- **Comments / follows** need **referential integrity** (no orphan comment, no following a ghost user).
- **Like counts** can be **eventually consistent** (a few seconds' lag is fine).
- **Profile fetch** needs efficient "recent posts + follower count."
- **Search** across posts and users.

The source notes name these entities but never give schemas — here's the fill-in, which is exactly what an interviewer probes on.

```sql
CREATE TABLE users (
    id          BIGSERIAL PRIMARY KEY,
    username    TEXT NOT NULL UNIQUE,
    email       TEXT NOT NULL UNIQUE,
    status      TEXT NOT NULL DEFAULT 'active',   -- active | suspended | deleted
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE posts (
    id             BIGSERIAL PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users(id),
    content        TEXT NOT NULL,
    metadata       JSONB,                          -- hashtags, mentions, media, type
    search_vector  TSVECTOR,                       -- maintained by trigger
    location       GEOGRAPHY(Point, 4326),         -- PostGIS, optional
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE comments (
    id          BIGSERIAL PRIMARY KEY,
    post_id     BIGINT NOT NULL REFERENCES posts(id),
    user_id     BIGINT NOT NULL REFERENCES users(id),
    content     TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Follows: a self-referential many-to-many on users.
CREATE TABLE follows (
    follower_id BIGINT NOT NULL REFERENCES users(id),
    followee_id BIGINT NOT NULL REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (follower_id, followee_id),
    CHECK (follower_id <> followee_id)
);

-- Likes are polymorphic (post OR comment) — a real design decision, see note below.
CREATE TABLE likes (
    user_id     BIGINT NOT NULL REFERENCES users(id),
    target_type TEXT   NOT NULL CHECK (target_type IN ('post','comment')),
    target_id   BIGINT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, target_type, target_id)
);

-- DMs: thread + participants + messages.
CREATE TABLE dm_threads (
    id          BIGSERIAL PRIMARY KEY,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE dm_participants (
    thread_id   BIGINT NOT NULL REFERENCES dm_threads(id),
    user_id     BIGINT NOT NULL REFERENCES users(id),
    PRIMARY KEY (thread_id, user_id)
);
CREATE TABLE dm_messages (
    id          BIGSERIAL PRIMARY KEY,
    thread_id   BIGINT NOT NULL REFERENCES dm_threads(id),
    sender_id   BIGINT NOT NULL REFERENCES users(id),
    body        TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

> **Schema trade-off the notes skip — polymorphic likes.** "Like a post *or* a comment" has three designs: **(a)** one polymorphic `likes` table with `(target_type, target_id)` — flexible, but you *lose the FK* (can't `REFERENCES` two tables), so integrity is enforced in app code; **(b)** two tables `post_likes` / `comment_likes` — keeps FKs and integrity, costs a `UNION` when you need "everything I liked"; **(c)** a shared `likeable` supertype table everything FKs into — clean, extra join. At staff level, call the trade-off explicitly: **(b)** when integrity matters most, **(a)** when you expect many likeable types and want to avoid table sprawl. The like *count* is denormalized onto `posts`/`comments` and updated async regardless (it's the eventually-consistent requirement).

```mermaid
erDiagram
    USERS ||--o{ POSTS : creates
    USERS ||--o{ COMMENTS : writes
    POSTS ||--o{ COMMENTS : has
    USERS ||--o{ FOLLOWS : "follower"
    USERS ||--o{ FOLLOWS : "followee"
    USERS ||--o{ LIKES : gives
    USERS ||--o{ DM_PARTICIPANTS : "is in"
    DM_THREADS ||--o{ DM_PARTICIPANTS : has
    DM_THREADS ||--o{ DM_MESSAGES : contains
    USERS ||--o{ DM_MESSAGES : sends

    USERS {
        bigint id PK
        text username UK
        text email UK
        text status
        timestamptz created_at
    }
    POSTS {
        bigint id PK
        bigint user_id FK
        text content
        jsonb metadata
        tsvector search_vector
        geography location
        timestamptz created_at
    }
    COMMENTS {
        bigint id PK
        bigint post_id FK
        bigint user_id FK
        text content
        timestamptz created_at
    }
    FOLLOWS {
        bigint follower_id PK,FK
        bigint followee_id PK,FK
        timestamptz created_at
    }
    LIKES {
        bigint user_id PK,FK
        text target_type PK
        bigint target_id PK
        timestamptz created_at
    }
    DM_THREADS {
        bigint id PK
        timestamptz created_at
    }
    DM_PARTICIPANTS {
        bigint thread_id PK,FK
        bigint user_id PK,FK
    }
    DM_MESSAGES {
        bigint id PK
        bigint thread_id FK
        bigint sender_id FK
        text body
        timestamptz created_at
    }
```

---

## 3. Access Patterns & Data-Integrity Rules

The interview equivalent of "API security" at the DB layer is **never trusting client-supplied identity or values**. Carry these rules down into SQL:

- **Identity from the session, never the request body.** Ownership checks read the user id from the JWT/session: `WHERE user_id = $session_uid`, not a `user_id` the client sent. A client that can name its own `user_id` can act as anyone.
- **Server-generated timestamps.** `created_at TIMESTAMPTZ DEFAULT now()` — never let the client set it. Same for ids (`BIGSERIAL`).
- **Re-read authoritative values by id inside the transaction.** For a bid/payment/inventory decrement, read the current amount/price *from the DB by id* at write time; never act on a price the client echoed back. This is also why the auction check must live *inside* the transaction (§8).
- **Parameterized queries only.** `$1` placeholders, never string concatenation — SQL injection is the one "security" answer interviewers still love.
- **Enforce invariants in the schema, not just app code.** `UNIQUE`, `CHECK`, `NOT NULL`, and FKs are your last line of defense against a buggy service. A unique constraint on `(follower_id, followee_id)` makes double-follows impossible even under a race.

Core access patterns this system must serve (drives the index choices in §4): posts-by-user (profile), recent-feed reads, follower-count, full-text post search, geo "near me," and atomic DM creation.

---

## 4. Read Performance — Deep Dive

Reads dominate: users browse far more than they post. The interviewer wants to see you pick the *right index for the access pattern*, and know when an index is a liability.

### 4.1 B-tree — the default

Balanced tree, `O(log n)` lookups. Postgres auto-creates one on the PK. Good for **equality**, **range**, and **sort** (when `ORDER BY` matches the index column order).

```sql
CREATE INDEX idx_users_email       ON users(email);              -- exact match
CREATE INDEX idx_posts_user_date   ON posts(user_id, created_at); -- composite
```

> **The leftmost-prefix rule (notes skip this — it's a common gotcha).** A composite index on `(user_id, created_at)` serves `WHERE user_id = ?` and `WHERE user_id = ? ORDER BY created_at`, but **not** `WHERE created_at = ?` alone — the index is sorted by `user_id` first, so `created_at` is only usable once `user_id` is pinned. Order composite columns **equality-first, then range/sort**.

**Anti-pattern to flag out loud:** "index every column." Each index (a) slows writes — it needs its own WAL entries and updates, (b) costs disk, (c) may be ignored by the planner if a sequential scan is cheaper (small table, or you're reading most rows anyway).

### 4.2 GIN — full-text search & JSONB

**GIN = Generalized Inverted Index.** Like the index at the back of a book: it maps each *key* (word, JSONB key/value, array element) → the list of rows containing it. Perfect when one row contains *many* searchable keys. Trade-off: **slower, larger writes** (many posting-list updates per row), so it fans out on write.

```sql
-- Full-text search, replacing a small Elasticsearch cluster
ALTER TABLE posts ADD COLUMN search_vector tsvector;
CREATE INDEX idx_posts_search ON posts USING GIN(search_vector);
SELECT * FROM posts WHERE search_vector @@ to_tsquery('postgresql & database');

-- JSONB metadata, replacing a "we need Mongo" argument
CREATE INDEX idx_posts_metadata ON posts USING GIN(metadata);
SELECT * FROM posts WHERE metadata @> '{"type":"video","hashtags":["coding"]}';
```

FTS gives stemming (find/finds/finding), relevance ranking, multi-language, boolean queries. **Reach for Elasticsearch only when** you need advanced relevance tuning, faceting, fuzzy / search-as-you-type, cross-huge-dataset distribution, or heavy analytics/aggregations. Otherwise the extra cluster is pure operational tax.

### 4.3 GiST + PostGIS — geospatial

**GiST = Generalized Search Tree**, a framework for indexing data with no natural linear order. PostGIS uses it with **bounding-box** strategies so "within 5km" doesn't scan every row.

```sql
CREATE EXTENSION postgis;
ALTER TABLE posts ADD COLUMN location geography(Point, 4326);
CREATE INDEX idx_posts_location ON posts USING GIST(location);

SELECT * FROM posts
WHERE ST_DWithin(location, ST_MakePoint(-122.4194, 37.7749)::geography, 5000);
```

> **Origin worth name-dropping:** Uber ran its *entire* early ride-matching on PostGIS before building custom systems for scale — a concrete illustration of how far Postgres extensions carry you before you need a specialist store. (When Uber did outgrow it, the replacement for geo-indexing was **H3**, their hexagonal grid — different problem, but a nice bridge if the interviewer pivots to "how would Uber shard this.")

And they compose — one query, one database:

```sql
SELECT * FROM posts
WHERE search_vector @@ to_tsquery('food')
  AND metadata @> '{"type":"video","hashtags":["restaurant"]}'
  AND ST_DWithin(location, ST_MakePoint(-122.4194,37.7749)::geography, 5000);
```

### 4.4 Covering & partial indexes

**Covering index** — put the selected columns *in the index* so the query never touches the heap (an **index-only scan**):

```sql
CREATE INDEX idx_posts_user_include
  ON posts(user_id) INCLUDE (title, created_at);
```

> **Nuance the notes gloss over:** an index-only scan also needs the row's page to be marked all-visible in the **visibility map**, which `VACUUM` maintains. On a write-heavy, rarely-vacuumed table, Postgres may still hit the heap to check visibility — so "covering index ⇒ no heap access" holds only when the table is reasonably vacuumed. Worth a sentence if pushed.

**Partial index** — index only the subset you query:

```sql
CREATE INDEX idx_active_users ON users(email) WHERE status = 'active';
```

Smaller, faster, cheaper to maintain when most queries target `active` rows and you have lots of soft-deleted/inactive rows you never search.

### 4.5 Practical read limits (memorize the ballpark)

- Simple indexed lookup: **tens of thousands/core/s** (often 50k+)
- Multi-table indexed join: **thousands → tens of thousands/s**
- Complex analytical aggregation: **hundreds → low thousands/s**
- Full-table scan: depends entirely on whether it fits in RAM

Scale rules of thumb (soft, not hard): tables get unwieldy past **~100M rows**; FTS is happy to **tens of millions of docs**; complex joins strain past **~10M-row** tables; and everything falls off a cliff once the **working set exceeds RAM**. **Memory is king** — an in-RAM query is orders of magnitude faster than one that hits disk. These numbers are the trigger to start talking partitioning/sharding.

---

## 5. Write Performance — Deep Dive

Writes gate user experience — nobody wants a spinner after hitting "Post." To reason about write cost you need the commit path, and *that* means understanding MVCC and the WAL, which the source notes deliberately skip.

### 5.1 What actually happens on a write (the "why")

**MVCC (Multi-Version Concurrency Control).** Postgres never overwrites a row in place. Every tuple carries `xmin`/`xmax` (creating/deleting transaction ids). An `UPDATE` writes a **new** tuple version and marks the old one dead; a `DELETE` just marks it dead. Consequences you should be able to state:

- **Readers never block writers and writers never block readers** — each transaction reads from a consistent *snapshot*. (This is also the root cause of the §8 auction race.)
- Dead tuples accumulate → **`VACUUM`/autovacuum** reclaims them. Neglected vacuum ⇒ **table bloat** and transaction-id wraparound risk. A real operational gotcha.
- An `UPDATE` is a new tuple ⇒ **every index must be updated too** — which is why updates (~1–2k/core/s) are far slower than inserts (~5k/core/s). (`HOT` updates avoid index churn *only* when no indexed column changed and the page has room.)

**The WAL commit path.** On commit, durability comes from the **Write-Ahead Log**, not from flushing data pages:

```mermaid
flowchart TD
    A["Client: COMMIT"] --> B["Modify data pages in shared buffer cache<br/>(mark 'dirty') — in memory"]
    B --> C["Generate WAL records — in memory"]
    C --> D["Update indexes: also WAL-logged"]
    D --> E{"fsync WAL to disk<br/>(sequential write)"}
    E -->|"durable ✔"| F["ACK commit to client"]
    E -.->|"crash before ACK"| X["Replay WAL on restart<br/>→ committed data recovered"]
    F --> G["Background writer / checkpoint later<br/>flushes dirty pages to data files (batched, async)"]

    classDef mem fill:#dbeafe,stroke:#1e40af,color:#1e3a8a;
    classDef disk fill:#fef3c7,stroke:#b45309,color:#7c2d12;
    classDef ack fill:#dcfce7,stroke:#15803d,color:#14532d;
    class B,C,D mem;
    class E,G disk;
    class F ack;
```

The key insight: **commit latency is gated by the WAL `fsync`** (sequential disk write), *not* by writing data pages — those are batched to disk later by the background writer/checkpointer. Most of the work is in memory; only the WAL flush is synchronous. This is why (a) Postgres writes are fast despite full durability, and (b) **more indexes ⇒ slower writes** (more WAL per commit). Group commit batches concurrent commits' fsyncs to amortize the cost.

### 5.2 Throughput limits (single node, decent hardware, default Read Committed)

- Simple inserts: **~5,000/core/s**
- Updates w/ index changes: **~1,000–2,000/core/s**
- Complex multi-table/multi-index txns: **hundreds/s**
- Bulk load: **tens of thousands of rows/s**

Bottlenecks: **disk I/O for WAL fsync**, number of indexes, synchronous replication latency, transaction complexity, and **connections** — Postgres forks an **OS process per connection** (~several MB each), so hundreds of raw connections burn RAM and context-switching. Put a **connection pooler (PgBouncer)** in front to multiplex many app connections onto a small DB pool — essential when you run many app instances. (PgBouncer *transaction* pooling gives the best reuse but forbids session-level features like `SET`/prepared statements across the boundary — a good detail if pressed.)

> Single node caps around ~5k writes/s does **not** rule Postgres out — it means shard.

### 5.3 The five write optimizations (simple → architectural)

1. **Vertical scaling** — NVMe for WAL, more RAM for buffer cache, more cores. Cheap first move; weak interview answer alone.
2. **Batch processing** — one txn for many rows (`INSERT … VALUES (…),(…),(…)`). Fewer fsyncs. Risk: a crash mid-batch loses the buffered batch.
3. **Write offloading** — push non-critical writes (analytics, activity logs, "last seen," metric aggregation) to a queue (Kafka), drain with background workers, optionally into a separate analytics DB. Keeps the hot path clean.
4. **Table partitioning** — split one logical table into physical partitions, classically **by time**:
   ```sql
   CREATE TABLE posts (id SERIAL, user_id INT, content TEXT, created_at TIMESTAMP)
     PARTITION BY RANGE (created_at);
   CREATE TABLE posts_2024_01 PARTITION OF posts
     FOR VALUES FROM ('2024-01-01') TO ('2024-02-01');
   ```
   Helps **writes** (concurrent sessions hit different partitions; index updates touch only the relevant partition; partition-at-a-time bulk load) *and* **reads** (recent-feed queries scan only recent partitions). Bonus: tier storage — recent partitions on NVMe, cold ones on cheap disk. Ideal for data with a natural lifecycle like posts.
5. **Sharding** — the go-to interview answer past a single node. Distribute across instances; be explicit about the **shard key**. Shard `posts` by `user_id` so a user's data lives on one shard and profile reads avoid **scatter-gather** across shards. Shard on the column you query by most. Costs: cross-shard queries, schema consistency across shards, multi-DB ops. Postgres has **no built-in sharding** — do it in the app layer, or use **Citus** (extension that transparently distributes tables; acquired by Microsoft and the engine behind Azure's distributed Postgres) to offload the hard parts.

---

## 6. Replication — Read Scaling & High Availability

Two jobs: **scale reads** and **survive node failure**.

```mermaid
flowchart LR
    App["Application<br/>(via PgBouncer)"]
    App -->|"all writes"| P[("PRIMARY")]
    App -->|"reads"| R1[("Replica 1<br/>async")]
    App -->|"reads"| R2[("Replica 2<br/>async")]
    P ==>|"synchronous<br/>(waits for ACK)"| S[("Sync Replica<br/>durability copy")]
    P -.->|"asynchronous<br/>(background)"| R1
    P -.->|"asynchronous"| R2
    S -. "promote on<br/>primary failure" .-> P

    classDef prim fill:#fee2e2,stroke:#b91c1c,color:#7f1d1d;
    classDef rep fill:#dbeafe,stroke:#1d4ed8,color:#1e3a8a;
    class P prim;
    class R1,R2,S rep;
```

**Async (default):** primary ACKs the client immediately, ships WAL to replicas in the background. Best write latency, but a failure window where a replica is behind ⇒ **possible data loss on failover**.

**Sync:** primary waits for ≥1 replica to confirm before ACKing. Stronger durability/consistency, **higher write latency** (every commit waits on a possibly-distant replica).

**Hybrid (common):** a small number of sync replicas for durability + more async replicas for read scaling. Postgres lets you designate which replicas are synchronous.

**Read scaling:** send reads to replicas, writes to primary → read throughput ≈ ×N replicas. Perfect for read-heavy social feeds.

> **The gotcha to raise unprompted — replication lag / read-your-writes.** A user posts, then immediately refreshes, hits a lagging async replica, and *doesn't see their own post*. Fixes: route that user's reads to the primary briefly after a write ("read-your-writes" routing / sticky-to-primary), or read from a sync replica for the affected path.

**High availability:** on primary failure — detect down → promote a replica → update connection info → repoint apps. In an interview it's enough to know failover *exists* and roughly the steps; managed services (**RDS**, **Cloud SQL**) automate it. Frame replication as **reliability, not just scaling**: "replicas give us read scale *and* keep us serving if we lose a node."

---

## 7. Consistency & Concurrency — THE Hardest Deep Dive

If you chose consistency over availability in your NFRs, Postgres is the right tool — but *saying "it's ACID"* is a non-answer. You have to name the mechanism that produces the guarantee.

### 7.1 Transactions ≠ concurrency safety

A transaction gives **atomicity** — all-or-nothing:

```sql
BEGIN;
UPDATE accounts SET balance = balance - 100 WHERE id = 1;
UPDATE accounts SET balance = balance + 100 WHERE id = 2;
COMMIT;
```

But atomicity of *one* transaction says nothing about *concurrent* transactions. That's where candidates fall over.

### 7.2 The auction race (why default isolation isn't enough)

Rule: accept a bid only if it beats the current max. Naive "transaction":

```sql
BEGIN;
SELECT maxBid FROM Auction WHERE id = 123;          -- read
-- app decides: is my $100 > current max?
INSERT INTO bids (item_id, user_id, amount) VALUES (123, 456, 100);
UPDATE Auction SET maxBid = 100 WHERE id = 123 AND maxBid < 100;
COMMIT;
```

Under **Read Committed** (default), because MVCC gives each txn its own snapshot, two bidders can both read the *same* stale max. The **check and the write aren't atomic** — a competitor slips in between.

```mermaid
sequenceDiagram
    autonumber
    participant A as Txn A ($100)
    participant DB as Auction row (maxBid=90)
    participant B as Txn B ($95)
    A->>DB: SELECT maxBid → 90
    B->>DB: SELECT maxBid → 90
    A->>DB: INSERT bid 100 + UPDATE maxBid→100
    A-->>DB: COMMIT (maxBid now 100)
    Note over B: B still holds stale snapshot (saw 90)
    B->>DB: UPDATE maxBid=95 WHERE maxBid<95 → 0 rows
    B->>DB: but INSERT bid 95 already went through
    B-->>DB: COMMIT
    Note over DB: ❌ Inconsistent — a $95 bid exists<br/>after a $100 bid was accepted
```

### 7.3 Bad → Optimal progression

```mermaid
flowchart TD
    subgraph BAD["❌ BAD — bare transaction, Read Committed"]
        B1["SELECT max; app checks; INSERT + UPDATE<br/>Check & write not atomic → lost-update race"]
    end
    subgraph GOOD["🟠 GOOD — row-level lock"]
        G1["SELECT … FOR UPDATE locks the auction row<br/>Serializes bidders on THIS row only"]
    end
    subgraph GREAT["🟡 GREAT — Serializable isolation"]
        R1["SET TRANSACTION ISOLATION LEVEL SERIALIZABLE<br/>DB detects conflict, aborts one → app retries"]
    end
    subgraph OPTIMAL["🟢 OPTIMAL — pick per conflict rate"]
        O1["Known hot row + frequent conflicts → FOR UPDATE<br/>Complex/hard-to-lock txn → Serializable + retry<br/>Rare conflicts, no locks → OCC via version column"]
    end
    BAD --> GOOD --> GREAT --> OPTIMAL

    classDef bad fill:#fee2e2,stroke:#b91c1c,color:#7f1d1d;
    classDef good fill:#ffedd5,stroke:#c2410c,color:#7c2d12;
    classDef great fill:#fef9c3,stroke:#a16207,color:#713f12;
    classDef opt fill:#dcfce7,stroke:#15803d,color:#14532d;
    class B1 bad;
    class G1 good;
    class R1 great;
    class O1 opt;
```

**Option 1 — Row-level locking (`FOR UPDATE`).** Lock the row you're about to conditionally update; other `FOR UPDATE` readers wait.

```sql
BEGIN;
SELECT maxBid FROM Auction WHERE id = 123 FOR UPDATE;  -- 🔒 lock the row
INSERT INTO bids (item_id, user_id, amount) VALUES (123, 456, 100);
UPDATE Auction SET maxBid = 100 WHERE id = 123;
COMMIT;
```

```mermaid
sequenceDiagram
    autonumber
    participant A as Txn A ($100)
    participant DB as Auction row 123
    participant B as Txn B ($95)
    A->>DB: SELECT … FOR UPDATE 🔒 (lock acquired, max=90)
    B->>DB: SELECT … FOR UPDATE ⏳ (blocks, waits for A)
    A->>DB: INSERT bid 100 + UPDATE maxBid→100
    A-->>DB: COMMIT 🔓 (lock released)
    DB-->>B: lock granted, now sees max=100
    B->>DB: app checks 95 > 100? NO → reject bid
    B-->>DB: COMMIT (no bad row) ✔
```

Say it precisely: *"transactions **and** a row lock on the auction row,"* not "we'll use transactions."

**Option 2 — Serializable isolation.** DB makes txns behave as if run one-at-a-time; on conflict it **aborts one, and your app must retry**.

```sql
BEGIN;
SET TRANSACTION ISOLATION LEVEL SERIALIZABLE;
-- same logic
COMMIT;   -- may raise serialization_failure → retry
```

> **Name-drop with origin:** Postgres Serializable is **SSI — Serializable Snapshot Isolation** (Cahill/Fekete research, implemented by Kevin Grittner in PG 9.1). It tracks read/write *dependencies* between concurrent snapshots and aborts a transaction only if a genuine serialization anomaly would result — far cheaper than classic two-phase locking, but it still needs retry logic.

### 7.4 The three isolation levels

- **Read Committed (default)** — sees only data committed before *each statement* began; different statements in the same txn can see newer commits → **non-repeatable reads** possible. Fast.
- **Repeatable Read** — a **consistent snapshot as of transaction start**. Postgres's implementation is **stronger than the SQL standard**: it prevents non-repeatable reads *and* **phantom reads** (other DBs allow phantoms here). So you often *don't* need Serializable where you would elsewhere.
- **Serializable** — full serial-equivalence, all anomalies gone, at the cost of retries and dependency tracking.

### 7.5 Row locking vs Serializable vs OCC

| Aspect | Serializable (SSI) | Row-level locking (`FOR UPDATE`) | Optimistic (OCC) |
|---|---|---|---|
| Concurrency | Lower — retries on conflict | Higher — conflicts only on same rows | Highest when conflicts rare |
| Overhead | Tracks all read/write deps | Locks specific rows only | A version check on write |
| Best when | Complex txn, hard to know what to lock | You know exactly which rows | Conflicts are rare |
| Complexity | Simple code + **retry logic** | Explicit locks, **no retries** | Retry only on version clash |
| Failure mode | serialization_failure | deadlocks | stale-version retry |
| Example | Multi-table financial calc | Auction bid, inventory decrement | Low-contention edits |

**OCC pattern** (Postgres has no built-in syntax — do it with a `version` column):

```sql
SELECT maxBid, version FROM Auction WHERE id = 123;   -- version=5
UPDATE Auction SET maxBid = 100, version = 6
  WHERE id = 123 AND version = 5;                      -- 0 rows ⇒ someone won → retry
```

Default: **row-level locking when you know the hot rows** (auctions, inventory). **Serializable** when the transaction is too complex to reason about which locks you'd need. **OCC** when contention is genuinely low and you want to avoid holding locks — a bad fit under heavy contention (wasted retries).

---

## 8. When to Consider Alternatives

Not maximalists. Legit reasons to leave Postgres:

1. **Extreme write throughput (millions/s).** WAL + index updates create I/O bottlenecks; even sharded, coordinating writes across many primaries adds latency. → **Cassandra** (LSM-tree, append-optimized) for event streams; **Redis** for real-time counters.
2. **Global active-active multi-region.** Single-primary architecture: one region writes, others replicate. True multi-master fights consistency/conflict resolution Postgres wasn't built for, and cross-region sync replication adds heavy latency. → **CockroachDB** (global ACID, Postgres-wire-compatible), **Cassandra** (eventual, global), **DynamoDB** global tables.
3. **Pure key-value.** If it's just get/put by key with no joins/complex queries, MVCC + WAL + planner is dead weight. → **Redis** (in-memory), **DynamoDB** (managed), **Cassandra** (write-heavy).

> **Scalability alone is NOT a reason to leave Postgres.** With good schema, indexing, partitioning, replication, and sharding it handles serious scale. Deviate for a *fundamental* mismatch, not a vibe.

---

## 9. Trade-off Cheat Sheet

| Decision | Option A | Option B | Rule of thumb |
|---|---|---|---|
| Search | Postgres FTS (GIN) | Elasticsearch | Start FTS; ES only for relevance tuning, faceting, fuzzy, huge-scale analytics |
| Flexible fields | JSONB + GIN | Separate NoSQL (Mongo) | JSONB unless you need a document DB's full model |
| Geo | PostGIS (GiST) | Dedicated geo store | PostGIS until you outgrow single-node geo |
| Write durability vs latency | Sync replication | Async replication | Async default; sync for money/critical data |
| Concurrency control | Row lock `FOR UPDATE` | Serializable / OCC | Row lock when hot rows known; Serializable when complex; OCC when rare conflicts |
| Isolation | Read Committed | Repeatable Read / Serializable | RC default; RR for consistent snapshot; Serializable for full safety + retries |
| Scale writes | Partition | Shard (Citus) | Partition by time first; shard by access key when one node isn't enough |
| Index breadth | Fewer, targeted | Index everything | Targeted — every index taxes writes & disk |
| Composite index order | equality-first | arbitrary | equality columns first, then range/sort (leftmost-prefix) |
| Connections | PgBouncer pool | Raw connections | Always pool — process-per-connection is expensive |
| Store durably now vs offload | Direct write | Queue + async workers | Offload analytics/logs/non-critical; keep the hot path lean |

---

## 10. Level Expectations

**Mid-level (SDE-1 / early SDE-2):**
- Picks Postgres as a reasonable default; models tables with FKs.
- Knows "add an index to speed up reads" and B-tree basics.
- Uses transactions for atomicity; says "it's ACID."
- Knows read replicas scale reads.

**Senior (solid SDE-2):**
- Maps each NFR to a mechanism; picks the *right* index type (GIN/GiST/covering/partial) for the access pattern and knows the write cost.
- Spots the concurrency race and names the fix: row lock vs isolation level, with the trade-off.
- Reasons about the WAL/replication-lag/read-your-writes implications; puts PgBouncer in front.
- Knows the ballpark limits (~5k writes/core/s) and when to partition/shard, with a stated shard key.

**Staff:**
- Explains the *why* — MVCC snapshots as the root of the RC race, WAL fsync as the commit-latency gate, index-only scans depending on the visibility map, HOT updates, autovacuum/bloat as an ops risk.
- Weighs OCC vs pessimistic locking by contention rate; knows SSI is what Serializable actually is.
- Justifies leaving Postgres only on a fundamental mismatch (write ceiling, active-active, pure KV) with numbers, and articulates the migration/sharding path (incl. Citus) and its cross-shard costs.
- Designs for evolution: partition lifecycle + storage tiering, capacity headroom, failover story on managed infra.

---

## 11. Mock Interview — Staff-Level Curveballs

**Q1. "A user posts, immediately refreshes, and their post is missing. What happened and how do you fix it without killing read scaling?"**
Replication lag: the refresh hit an async replica behind the primary — a read-your-writes violation. Fix without sacrificing scale: route *that user's* reads to the primary for a short window after their write (sticky-to-primary / session read-your-writes), or serve the affected path from a synchronous replica. Don't force all reads to the primary — that throws away the read fan-out. **Trade-off it forces:** you're adding write-aware read routing at the app/proxy layer, and you accept slightly higher primary read load right after writes.

**Q2. "Your `posts` table hit 300M rows and profile queries are slowing down. Walk me through it before you say 'shard.'"**
First confirm the access pattern is indexed (`(user_id, created_at)` composite, leftmost-prefix satisfied) and the working set fits RAM. Then **partition by `created_at`** so recent-feed reads scan only recent partitions and writes touch one partition's indexes; tier cold partitions to cheap storage. Only if a single node still can't keep up do I **shard by `user_id`** so a profile read stays on one shard (no scatter-gather). **Tweak it forces:** cross-shard queries (global search, "latest across everyone") now need scatter-gather or a separate search index, and I must keep schemas consistent across shards.

**Q3. "Two services decrement inventory concurrently and you oversold. Fix it, and tell me why your fix is better than bumping the isolation level."**
Oversell is a lost-update on a known hot row → `SELECT … FOR UPDATE` on that inventory row inside the txn, decrement, commit; concurrent decrements serialize on that row only. It beats Serializable here because I know *exactly* which row needs protecting, so I avoid SSI's dependency-tracking overhead and app-side retry churn. **Trade-off it forces:** I now own deadlock avoidance (consistent lock ordering across services) and I'm serializing on hot SKUs, so a viral item becomes a contention point — at which point I'd consider reservation tokens or moving the counter to Redis.

**Q4. "You claimed Postgres FTS replaces Elasticsearch. When does that claim break, concretely?"**
It breaks when I need tunable relevance (BM25-style, field boosts), faceted/aggregated search, fuzzy / typo-tolerant / search-as-you-type, or search distributed across data far larger than one node's working set. GIN FTS covers stemming, ranking, boolean, multi-language up to ~tens of millions of docs. **Tweak it forces:** introducing ES means a second store to keep in sync (CDC/outbox from Postgres → ES), which adds eventual consistency and operational surface — so I only pay it when a real requirement demands it.

**Q5. "Write throughput needs to 10× to ~50k/s. Is Postgres off the table?"**
No. Order of moves: (1) offload non-critical writes (analytics, activity, last-seen) to Kafka + async workers so the hot path shrinks; (2) batch where possible to cut fsyncs; (3) vertical (NVMe WAL, RAM); (4) partition to raise write concurrency; (5) **shard** by the dominant access key across ~10+ nodes. It's off the table only at *millions*/s or if I also need active-active multi-region. **Trade-off it forces:** sharding adds cross-shard query complexity and schema-management overhead; offloading adds eventual consistency for the offloaded data.

**Q6. "Why is an `UPDATE` heavier than an `INSERT` in Postgres, and where does that bite you?"**
MVCC: an `UPDATE` writes a *new* tuple version and marks the old dead rather than editing in place, so **every index** must point at the new tuple (unless it's a HOT update — no indexed column changed and the page has room), plus more WAL. That's why updates run ~1–2k/core/s vs ~5k for inserts. Where it bites: hot-updated rows (counters) generate dead tuples and index churn, needing aggressive autovacuum to avoid bloat. **Tweak it forces:** for high-churn counters I'd fewer-index the table, lean on HOT updates, or move the counter out of Postgres entirely (Redis) and reconcile async.

**Q7. "You need durability such that a committed write survives losing the primary instantly. What do you change, and what does it cost?"**
Switch the critical path to **synchronous replication** — the primary won't ACK until ≥1 replica has the WAL, so a committed write already exists on another node before the client hears success. **Trade-off it forces:** every commit now pays the round-trip to the sync replica (worse write latency, especially cross-AZ/region), so I'd keep sync for only the durability-critical writes and run additional async replicas for read scaling — the hybrid topology.

---

### Appendix — One-line mental models
- **B-tree**: sorted → equality, range, ORDER BY.
- **GIN**: inverted index → many keys per row (FTS, JSONB, arrays); write-heavy.
- **GiST**: bounding boxes → geospatial/ranges.
- **MVCC**: versioned tuples → readers ∦ writers; needs VACUUM.
- **WAL**: sequential log; its fsync is the commit-latency gate.
- **Replica lag**: the source of read-your-writes bugs.
- **`FOR UPDATE`**: pessimistic lock on known hot rows.
- **SSI (Serializable)**: dependency-tracked serial-equivalence; needs retries.
- **OCC**: version-column check; great when conflicts are rare.
