# Dealing with Contention — Revision Notes

> **Pattern in one line:** multiple processes race for the same resource → race conditions, double-booking, inconsistent state. Fix = make the read-modify-write **safe**, using the *cheapest* tool that fits the shape of your write.

---

## 1. The core problem: the *lost update*

The classic failure of a **read-modify-write** cycle. Two requests read the same value, both act on it, both write back → one silently overwrites the other.

- **Root cause:** read and write are **not atomic**. There's a gap between them, and the world can change inside it. Window is microseconds (memory) to milliseconds (network) — enough for two requests to both "win" the last seat.
- Gets exponentially worse with scale (10k concurrent users) and across multiple nodes.

```mermaid
sequenceDiagram
    participant A as Alice
    participant DB as DB (1 seat)
    participant B as Bob
    A->>DB: read seats = 1
    B->>DB: read seats = 1
    Note over A,B: both check > 0 ✓, both charge $500
    A->>DB: UPDATE seats = 0 (commits)
    B->>DB: UPDATE seats = -1 (commits)
    Note over A,B: both hold Row5-Seat12 → double-booked
```

**The universal move underneath every fix:** *compare-and-set* — a write made conditional on the value not having changed since you read it.

---

## 2. The toolkit (in order of preference — take the first that fits)

### ① Conditional Write — `WHERE` predicate on the row you write
Cheapest, no lock. When your rule is an `if` about the current data, the DB checks it **and** writes in a single atomic statement.

```sql
UPDATE concerts SET available_seats = available_seats - 1
WHERE concert_id = 'weeknd_tour' AND available_seats > 0;
```
- **Why it's already concurrency-safe:** the DB won't let two updates touch the same row at once; it serializes them. The loser re-checks the predicate against the row the winner left behind, matches **0 rows**.
- ⚠️ **Zero-row match is NOT an error** — the statement "succeeds" doing nothing. So a follow-up `INSERT` (e.g. the ticket record) must be **gated** on the affected rowcount, or you get a ticket with no seat. Use a CTE (`UPDATE … RETURNING` feeding `INSERT … SELECT`) or check `rowcount` in app code and roll back.
- ⚠️ **Guard the resource actually contended.** A counter answers *"is a ticket left?"* — only the **per-seat row** answers *"is THIS seat left?"* With 20 seats left, two buyers can both decrement (20→19) *and* both grab seat A15. Fix: give each seat its own row, aim the conditional write at `status='available'`.

  ```sql
  UPDATE tickets SET status='sold', user_id='u123'
  WHERE concert_id='weeknd_tour' AND seat_number='A15' AND status='available';
  ```
- **Elsewhere:** DynamoDB `ConditionExpression` · Redis `SET NX` · Cassandra LWT · HTTP `If-Match`.
- **Limit:** the DB can only enforce rules it can read in a `WHERE`. Decisions made in app code can't be expressed this way → next tool.

### ② Pessimistic Locking — `SELECT … FOR UPDATE`
When you must **read → decide in application code → write**, and the decision isn't a predicate (find 4 adjacent open seats, check balance vs daily limit, claim a bundle across items).

```sql
BEGIN;
SELECT seat_number FROM seats
WHERE concert_id='weeknd_tour' AND section='floor' AND status='available'
FOR UPDATE;                       -- locks every returned row
-- app scans, picks A15–A18
UPDATE seats SET status='sold', user_id='u123' WHERE seat_number IN ('A15','A16','A17','A18');
COMMIT;
```
- "Pessimistic" = assume conflict, **block upfront**. Lock held rows still while you decide, write before releasing.
- **Two failure modes:**
  - **Locking too much / too long** — lock a table → serialize all writers; hold for seconds → bottleneck. **Worst offender: slow I/O** (payment API call inside the txn makes everyone wait on a 3rd party). Do that work *before* or *after* the lock. Scope tight, hold ms not s.
  - **Deadlocks from inconsistent lock ordering** → see Deep Dive.
- **Downside:** *every* txn pays the cost, even the vast majority that would never collide.

### ③ Optimistic Concurrency Control (OCC) — version + retry
Opposite bet: conflicts are **rare**; don't block, **detect at write time**.

```sql
UPDATE concerts SET available_seats = available_seats-1, version = version+1
WHERE concert_id='weeknd_tour' AND version = 42;   -- the version you read
-- 0 rows → someone beat you → re-read & retry, or tell user "sold out"
```
- Same zero-row-isn't-an-error trap → check rowcount, roll back, skip the insert.
- **Version options:**
  - **Dedicated incrementing counter** — safe default.
  - **Timestamp** — only if every write touches it *and* clock resolution beats your write rate.
  - **Business value** — only if it moves **one way** (bid, seat count). Else → **ABA problem** (see Deep Dive).
- **Elsewhere:** HTTP `ETag`/`If-Match` (412 on mismatch) · etcd revision · DynamoDB version attribute.
- **Use when:** rare collisions, high read/write ratio (most e-commerce). **Avoid when** collisions common — retries cost more than a lock ever would.

### ④ SERIALIZABLE Isolation — for *write skew*
**Write skew:** two txns read an overlapping set, each decision valid alone, together they break an invariant — but they **write different rows**, so ①②③ all sail through (no shared row to lock/version/guard). The conflict is in what they *read* to decide.

> **Canonical example:** on-call rule "≥1 engineer always on call." Alice & Bob both on call, both sick. Each reads schedule, sees the *other* still on, each steps down. Both commit → nobody on call.

- 4 levels (options, not a ladder): `READ UNCOMMITTED` → `READ COMMITTED` (PG default) → `REPEATABLE READ` (MySQL default) → **`SERIALIZABLE`**.
- **Only SERIALIZABLE catches write skew.** Guarantees a result equal to *some* serial order; the double-resignation matches none → aborts one with a **serialization error** → app retries → on retry that engineer sees they'd be last out and backs off.
- **Cost:** tracks all reads/writes to find conflicts; aborts throw away work. Most expensive on the menu. **Relational-mostly** — most NoSQL/distributed stores don't offer true SERIALIZABLE.
- **Cheaper alternative (prefer it):** **materialize the invariant onto one row** — a count on the team row + `FOR UPDATE` on that row → turns a cross-row invariant back into same-row contention the earlier tools handle. (Same lesson as giving each seat its own row.)

### ⑤ Distributed Locks — a *lease* that outlives the transaction
When exclusivity must span a **wait, an external call, or multiple steps** — e.g. hold seat A15 for 10 min during checkout. A `FOR UPDATE` can't: it pins a connection, stalls others, and is invisible to your other stateless servers.

**Fix: hold the lock as *data*** (who holds it + when the hold expires) — survives any txn, readable by any server.

| Where it lives | How | Trade-off |
|---|---|---|
| **Redis `SET NX EX`** (TTL) | atomic create-if-absent + auto-expire; `NX` critical (else 2nd process overwrites) | Fast, no cleanup job. **But TTL ≠ airtight** — holder stalls past TTL (GC pause, slow net) → Redis re-grants → **two holders**. Fine for *soft* holds (seat), **not** where double-grant corrupts data. SPOF. |
| **DB columns** (`reserved_by`, `reserved_until`) | conditional write; expiry in `WHERE` so a lapsed hold reads free — **no cleanup job** | No new infra, same consistency as your data. Slower than cache; lock row becomes a contention point. |
| **ZooKeeper / etcd** | purpose-built; ephemeral nodes auto-clean on session end; Raft (etcd) / ZAB (ZK) consensus | Robust under partitions & leader failure. Operational complexity — separate cluster to run. |

```sql
UPDATE seats SET reserved_by='u123', reserved_until = NOW() + INTERVAL '10 minutes'
WHERE seat_id='A15' AND (reserved_until IS NULL OR reserved_until < NOW());
-- 1 row = you got the hold; 0 rows = someone else has it
```
- Reservation is a **UX win** too: shrinks the fight window from the whole checkout down to the instant of selection.

---

## 3. Decision flowchart

```mermaid
flowchart TD
    S([A write to protect under contention]) --> A{Check = a predicate on<br/>the row you write?}
    A -->|Yes| CW["① Conditional UPDATE<br/>gate follow-up on affected rowcount"]
    A -->|No| B{Read then decide in<br/>app code then write?}
    B -->|"Yes and contention HIGH"| PL["② Pessimistic lock<br/>SELECT … FOR UPDATE"]
    B -->|"Yes and collisions RARE"| OCC["③ Optimistic CC<br/>version column + retry"]
    B -->|No| C{Invariant spans rows<br/>that never collide? write skew}
    C -->|Yes| SER["④ SERIALIZABLE<br/>or materialize onto 1 row"]
    C -->|No| D{Hold must outlive<br/>a single transaction?}
    D -->|Yes| DL["⑤ Distributed lock / lease<br/>Redis TTL · DB cols · etcd"]
```

---

## 4. Trade-off cheat sheet

| Approach | Use when | Avoid when | Latency | Complexity |
|---|---|---|---|---|
| **Conditional write** | check is a predicate on the row (counter, status flip, claim) | decision needs app logic or spans other rows | Low (1 atomic stmt) | Low |
| **Pessimistic lock** | read-decide-write not expressible in `WHERE`; high contention | low contention, or a conditional write already covers it | Low/op, but others wait | Low |
| **Optimistic CC** | same read-decide-write, collisions rare, high read:write | high contention (retries pile up) | Low; retry cost on conflict | Medium |
| **SERIALIZABLE** | write skew / cross-row invariant, no single row to lock | hot high-contention paths (abort/retry cost) | Medium (conflict tracking) | Medium |
| **Distributed lock** | exclusivity spans a wait / external call / multi-step | a single-row guard in one txn already handles it | Low (status writes) | Medium |

---

## 5. The golden rule

> **Keep the contended resource in ONE authoritative store — a single addressable cell (row / key / item) the store can check as it writes.** Every technique here depends on it. 9/10 times this is possible.

**Two things break the single-home assumption (out of scope for this pattern):**
- One op must **atomically span multiple services/shards** → *distributed transaction* (e.g. transfer between sharded accounts).
- Same record writable in **multiple places at once** (multi-leader / leaderless) → *conflict resolution*: last-write-wins, vector clocks, CRDTs.

---

## 6. Deep dives (interviewers love these)

### Deadlocks with pessimistic locking
Bank transfer: Txn A locks Alice→waits on Bob; Txn B locks Bob→waits on Alice → wait forever. Cause = **locks acquired in different orders**.

```mermaid
flowchart LR
    subgraph BAD["❌ inconsistent order → deadlock"]
        direction LR
        TA[Txn A] -->|holds| AL[Alice 456]
        TA -.->|waits| BO[Bob 123]
        TB[Txn B] -->|holds| BO
        TB -.->|waits| AL
    end
    subgraph GOOD["✅ ordered locking: lowest ID first"]
        direction LR
        TC[Txn A] -->|1st| BO2[Bob 123]
        TD[Txn B] -.->|waits| BO2
        BO2 -->|2nd| AL2[Alice 456]
    end
```

- **Fix: ordered locking** — sort *all* resources by a deterministic global key (e.g. user ID) and lock in that order, regardless of business flow. Lock Bob (123) before Alice (456) **whoever initiates**. ⚠️ It's "lowest ID first," **not** "lock the initiator first."
- Belt-and-suspenders: DBs run **automatic deadlock detection** (on by default) → abort one txn with a deadlock error → **catch and retry the loser**. A *lock-wait timeout* is a coarser backstop for a different case (stuck behind a lock held too long, not a true cycle).

### ABA problem with OCC
Value goes A→B→A between your read and write; equality check sees "still A," misses the round trip. E.g. reuse `review_count`=100; a review is deleted (99) then added (100); your `WHERE version=100` passes and clobbers the in-between update.
- **Fix:** a **dedicated version column** that increments on *every* write, whatever the business data did.
- **Fallback (no version col):** put **every field you read** in the `WHERE` so the write only applies if the whole row still matches. Heavier but catches any change. Or use a built-in row version (Postgres `xmin`).

### Hot partition / celebrity problem
Everyone hammers **one row** (Taylor Swift tickets, celebrity follow, rare eBay drop). Normal scaling **fails**: sharding splits rows but everyone wants the same row; load balancers just queue on that row; read replicas don't help a **write** fight.
1. **Change the problem first** — N identical items → N separate auctions; make likes/follows **eventually consistent** (nobody notices a few-second delay on a follower count).
2. **Queue-based serialization** — route all requests for that resource into one queue, processed by a **single worker** → eliminates contention by making it sequential; queue absorbs spikes.

```mermaid
flowchart LR
    C1[Client] --> Q[(Queue for the<br/>hot resource)]
    C2[Client] --> Q
    C3[Client] --> Q
    Q --> W["Single worker<br/>(sequential)"] --> DB[(Hot row)]
```
   - **Trade-off = throughput, not just latency:** one worker caps max speed; it's a SPOF you'd back with a standby. Often the right deal vs. the whole system grinding down.

---

## 7. Interview usage

**Call it out proactively** — don't wait to be asked. Trigger: when your **non-functional requirements** say the system needs **strong consistency** under competition.

**Recognition signals:** users compete for limited resources (tickets, auctions, flash-sale stock, driver-rider match) · prevent double-book/double-charge · consistency under high concurrency (balances, inventory, collab editing) · order-sensitive races across servers.

**Scenario → tool:**
| Scenario | Go-to |
|---|---|
| Online auction | **OCC**, high bid as version (monotonic → no ABA) |
| Ticketmaster | **Distributed lock** reservation (10-min TTL) — reservations beat plain pessimistic locking on UX |
| Banking/payments (single DB) | pessimistic lock **or** OCC (spans services/shards → distributed txn, different pattern) |
| Ride dispatch | status `pending_request` + TTL (cache or expiring column, stale reads as free) |
| Flash sale | OCC version col + cart **holds** (distributed lock w/ TTL) |
| Yelp avg rating | OCC version col (concurrent reviews) |

**When NOT to overcomplicate:** low contention (admin-only edits) → basic OCC + retry · single-user (todos, prefs, private docs) → no coordination · read-heavy → simple OCC for the rare write. **Don't reach for Redis distributed locks when a DB row lock or OCC suffices** — new components = new failure modes.

---

## 8. Mock interview curveballs

**Q: Your conditional `UPDATE` on the counter is atomic — why can you still double-book a seat?**
Because you guarded the wrong resource. The counter only proves *a* seat exists, not *which*. With 20 seats left both buyers decrement fine yet both grab A15. **Tweak:** per-seat rows, aim the conditional write at `status='available'`; count becomes derived/cached data.

**Q: Your Redis TTL lock holder GC-pauses past its TTL — two clients now think they hold it. Acceptable?**
For a **soft seat hold**, yes — rare, harmless, worst case a re-pick. For **money movement or anything a double-grant corrupts**, no. **Tweak:** add a **fencing token** (monotonic number the storage layer checks so a stale holder's write is rejected), or move exclusivity to etcd/ZooKeeper, or enforce correctness at commit with OCC anyway.

**Q: Flash-sale OCC retries are piling up and throughput is collapsing. Now what?**
OCC was the wrong bet — contention is high, not rare. **Tweak:** switch to pessimistic locking, or **queue-based serialization** (single worker per SKU), or **reduce contention** by splitting stock into N sub-counters/shards and summing. Accept the throughput cap as the price of correctness.

**Q: Why not just run everything at SERIALIZABLE and stop thinking?**
It's the most expensive level — full read/write conflict tracking + aborts that redo work — and it's relational-mostly. Reserve it for genuine **cross-row write skew**; when the conflict is same-row, a conditional write / lock / OCC gets you there far cheaper. Cheaper still: **materialize the invariant onto one lockable row**.

**Q: Multi-region and the same row is writable in two regions — do your locks save you?**
No. There's no **single authoritative home** to defend, so conditional writes / locks / versions have nothing to anchor on. You're now in **replication conflict resolution** (LWW / vector clocks / CRDTs) or you route all writes for that record to a **single leader** — a different pattern entirely.

**Q: Interviewer: "how do you avoid deadlocks?" — one sentence.**
Acquire every lock in a **globally consistent order** (sort by primary key), and still treat the DB's deadlock-detector abort as a **retryable** error — prevention + cleanup, not either/or.
