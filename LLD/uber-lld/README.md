# Uber Ride Request Flow: Low-Level Design in Go

Scope: the path from **"rider taps Request"** to **"driver assigned"**, plus the trip lifecycle that follows (arrive, start, complete, cancel). Payments, ratings, ETA routing and the driver-side location pipeline are stubbed behind interfaces.

```
go test -race ./...      # 10 tests, including a 25-riders-vs-1-driver race test
go run ./cmd/demo        # narrated end-to-end ride in Kolkata
```

## 1. Package layout (ports & adapters)

| Package | Responsibility | Production equivalent |
|---|---|---|
| `domain` | Entities, `RideStatus` state machine, errors. No dependencies. | — |
| `fare` | `PricingStrategy` per vehicle type, `SurgeProvider`, `ETAEstimator` | Pricing service, routing engine |
| `location` | `Index` interface + grid implementation (k-ring search) | H3-sharded in-memory index / Redis GEO |
| `driverstate` | Per-driver dispatch status with compare-and-set (the driver lock) | Redis `SET NX PX` / DynamoDB conditional write |
| `matching` | `Dispatcher`: search, rank, offer, timeout, accept | Dispatch service sharded by city/cell |
| `repository` | Ride / Quote / Idempotency ports with optimistic locking | DynamoDB / MySQL |
| `notify` | Driver offers + `EventPublisher` (Observer) | WebSocket gateway, Kafka |
| `service` | `RideService` orchestrating all of the above | API layer |

Every dependency of `RideService` is an interface, so each piece can be replaced with a real backend without touching the flow.

```mermaid
classDiagram
    class RideService {
      +GetQuote(riderID, pickup, drop, vehicle) Quote
      +RequestRide(riderID, quoteID, idemKey) Ride
      +CancelRide(riderID, rideID, reason) Ride
      +GoOnline / GoOffline / UpdateLocation
      +RespondToOffer(driverID, offerID, accept)
      +MarkArrived / StartTrip / CompleteTrip / DriverCancel
      -runMatching(ctx, ride)
      -mutate(rideID, fn) Ride
    }
    class Dispatcher {
      +FindDriver(ctx, ride) driverID
      +Respond(driverID, offerID, accept)
      -offerTo(ctx, ride, candidate)
      -pending map~offerID, pendingOffer~
    }
    class RankingStrategy { <<interface>> +Rank(pickup, candidates) }
    class PricingStrategy { <<interface>> +Price(km, duration) Money }
    class Index { <<interface>> +Upsert() +Nearby(loc, r, vehicle, limit) }
    class Store { <<interface>> +CompareAndSet(id, from, to) bool }
    class RideRepository { <<interface>> +Create() +Get() +Update() }
    class EventPublisher { <<interface>> +Publish(RideEvent) }
    RideService --> Dispatcher
    RideService --> RideRepository
    RideService --> EventPublisher
    RideService --> PricingStrategy : via fare.Calculator
    Dispatcher --> Index
    Dispatcher --> Store
    Dispatcher --> RankingStrategy
```

## 2. Ride state machine

All transitions are declared in one table (`domain/state.go`). Handlers cannot invent a transition, so a late "driver accepted" message can never resurrect a cancelled ride.

```mermaid
stateDiagram-v2
    [*] --> REQUESTED
    REQUESTED --> MATCHING
    REQUESTED --> CANCELLED
    MATCHING --> DRIVER_ASSIGNED : driver accepts
    MATCHING --> NO_DRIVER_FOUND : candidates exhausted / deadline
    MATCHING --> CANCELLED : rider cancels
    DRIVER_ASSIGNED --> DRIVER_ARRIVED
    DRIVER_ASSIGNED --> MATCHING : driver cancels (re-dispatch)
    DRIVER_ASSIGNED --> CANCELLED
    DRIVER_ARRIVED --> IN_PROGRESS
    DRIVER_ARRIVED --> CANCELLED
    IN_PROGRESS --> COMPLETED
    COMPLETED --> [*]
    CANCELLED --> [*]
    NO_DRIVER_FOUND --> [*]
```

The driver has a separate, smaller state machine: `OFFLINE → AVAILABLE → OFFERED → ON_TRIP → AVAILABLE`. `AVAILABLE → OFFERED` is the lock.

## 3. Happy path

```mermaid
sequenceDiagram
    participant R as Rider app
    participant S as RideService
    participant Q as QuoteRepo
    participant DB as RideRepo
    participant D as Dispatcher
    participant L as Geo Index
    participant DS as DriverState
    participant A as Driver app

    R->>S: GetQuote(pickup, drop, UBER_GO)
    S->>Q: Save(quote, expiresAt = now + TTL)
    S-->>R: quoteID, fare
    R->>S: RequestRide(quoteID) + Idempotency-Key
    S->>S: idempotency PutIfAbsent
    S->>Q: Get(quoteID), check owner + expiry
    S->>DB: Create(ride REQUESTED), rejects if rider has an active ride
    S->>DB: Update(MATCHING, version check)
    S-->>R: 202 ride MATCHING
    S->>D: go FindDriver(ctx, ride)
    loop radius 2km, 4km, 7km
        D->>L: Nearby(pickup, radius, vehicle)
        D->>D: rank by ETA
        D->>DS: CAS(driver, AVAILABLE→OFFERED)
        D->>A: SendOffer (expires in 10s)
        A->>D: Respond(accept)
    end
    D->>DS: CAS(OFFERED→ON_TRIP)
    D-->>S: driverID
    S->>DB: Update(DRIVER_ASSIGNED, driverID, version check)
    S-->>R: push DRIVER_ASSIGNED
```

`RequestRide` returns as soon as the ride is `MATCHING`; matching runs asynchronously and the rider learns the outcome by push (or by polling `GET /rides/{id}`). Holding an HTTP request open for up to a minute of dispatch would tie up connections and break on mobile network hiccups.

## 4. The concurrency decisions that matter

These are the parts interviewers probe. Each one maps to a test in `service/ride_service_test.go`.

**Two rides grabbing one driver.** Before an offer is sent, the dispatcher does `CompareAndSet(driver, AVAILABLE, OFFERED)`. Only one caller can win. Losers skip to the next candidate without sending anything. In production this is `SET driver:{id}:lock {rideID} NX PX 15000`, and the TTL matters: if the dispatcher crashes mid-offer, the lock expires instead of leaving the driver stuck forever. *Test: `TestNoDoubleBooking`, where 25 concurrent riders and 1 driver produce exactly 1 assignment.*

**Driver answers at the exact moment the offer times out.** `Respond`, the timeout and rider cancellation all race to remove the offer from `pending` under one mutex. Whoever deletes it owns the outcome. If the timeout path finds the entry already gone, it reads the driver's answer from the buffered channel instead of discarding it. *Test: `TestTimeoutMovesToNextDriver`.*

**Rider cancels while a driver is accepting.** `CancelRide` writes `CANCELLED` with a version check, then cancels the matching `context`. Two orderings are possible. If cancel lands first, the dispatcher sees `ctx.Done()` and releases the driver. If accept lands first, the dispatcher returns a driver, but committing `DRIVER_ASSIGNED` fails because `CANCELLED → DRIVER_ASSIGNED` is illegal, and `runMatching` hands the driver back to the pool. Either way the driver is never stranded. *Test: `TestCancelWhileOfferPending`.*

**Lost updates on the ride row.** `Update` succeeds only if the stored `Version` equals the one read (DynamoDB `ConditionExpression: version = :v`, or `UPDATE ... WHERE version = ?` in MySQL). The `mutate` helper retries on conflict and re-runs the transition against fresh state. It does not blindly overwrite.

**Retried POST creates a second ride.** The `Idempotency-Key` header is stored as `riderID#key → rideID` with put-if-absent semantics, and the key is scoped per rider so riders cannot collide. A retry returns the original ride. *Test: `TestIdempotentRetry`.* Separately, `Create` atomically rejects a second active ride for the same rider (a GSI on `riderID` plus a conditional write). *Test: `TestSecondActiveRideRejected`.*

**Price tampering.** The client sends only `quoteID`. The fare, pickup and dropoff are read from the server-side quote, which is checked for ownership and expiry. All IDs (`riderID`, `driverID`) come from the auth token, never the request body. *Test: `TestQuoteValidation`.*

## 5. Design patterns used, and why

**Strategy** is used three times. `PricingStrategy` handles per-vehicle rate cards. `RankingStrategy` lets ETA ranking be replaced by acceptance-rate or ML scoring. `Index` lets the grid be swapped for H3 or Redis. These are the three things that actually change in a ride-hailing business.

**State pattern** is implemented as a transition table rather than one class per state. In Go, a map is easier to read and audit than eight structs that each implement `Next()`.

**Observer.** `EventPublisher` fans ride events out to rider push, billing, analytics and surge computation. Matching does not need to know who is listening.

**Repository and ports/adapters.** The service depends only on interfaces, which makes it testable with in-memory fakes and race-checkable.

## 6. Why these specific choices

**Sequential offers instead of broadcasting to N drivers.** Broadcasting is faster, but N−1 drivers get a "ride taken" notification, which trains them to ignore offers and makes acceptance rates worse. The sequential approach costs up to `OfferTimeout` per decline. Uber mitigates this with a short timeout and by pre-ranking well. A middle ground is batching: offer to the top 2–3 drivers with first-accept-wins. The CAS-lock design already supports this.

**Rank by ETA, not distance.** A driver 500 m away on the far side of the Hooghly can be 20 minutes out. In this repo the `ETAEstimator` is straight-line, so ETA order happens to match distance order. Plugging in a routing engine is where the two diverge, and the ranker needs no change.

**Expanding radius (2 → 4 → 7 km).** Most matches are found in the first ring, so the common case scans few cells. Widening only on exhaustion keeps long pickups as a last resort.

**Grid cells for the geo index.** These have the same shape as H3 `kRing`. Uber built H3 because hexagons have a single neighbour distance, whereas a square's diagonal neighbours are about 1.41× farther than its edge neighbours, which skews "nearby" queries. The `Index` interface is where H3 plugs in.

## 7. What changes at production scale

At roughly 1M concurrent drivers pinging every 4 seconds (about 250k writes/sec), the location index cannot be a single map. It is sharded by H3 cell or city across dispatch nodes using consistent hashing. Uber used Ringpop for this, and a ride's pickup cell determines which node runs its matching.

The in-process `pending` map assumes the driver's accept reaches the same node that sent the offer. In production, offers are keyed in Redis, or responses are routed back to the owning dispatcher through the gateway.

The goroutine-per-match approach does not survive a process crash. A durable workflow fixes this: Cadence or Temporal (Cadence originated at Uber), or a queue with a visibility timeout such as SQS, where an unacknowledged matching job reappears and is resumed.

`Publish` after the DB write can lose events if the process dies in between. The fix is a transactional outbox, or DynamoDB Streams feeding Kafka.

## 8. Likely interview follow-ups

**"How do you handle a driver who accepts and then goes offline?"** Add a heartbeat watchdog. If a `DRIVER_ASSIGNED` driver misses N pings, run the same path as `DriverCancel`, which already re-dispatches through the `DRIVER_ASSIGNED → MATCHING` transition.

**"Should the driver who cancelled be re-offered the same ride?"** No. Persist a per-ride exclusion set and pass it into `FindDriver` (today `tried` is local to a single run).

**"Could you optimise globally instead of greedily?"** Yes. Collect requests over a 2-second window per cell and solve a bipartite assignment (Hungarian algorithm or min-cost flow) to minimise total ETA. This trades a little latency for better fleet utilisation, and is what Uber's batched matching does.

**"What if the quote expires while matching is in progress?"** Nothing happens. The fare was locked when the ride was created, and the quote TTL only gates `RequestRide`.

**"How does surge stay consistent between quote and charge?"** The surge multiplier is frozen into the quote, and the ride copies the fare. Surge changes after the quote do not affect it.
