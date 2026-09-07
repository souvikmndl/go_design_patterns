# Go Senior Interview Prep — 1 Week, 2 hrs/day

Target companies: Uber, Stripe, DigitalOcean (and similar). Rounds: **concurrency**, **debugging concurrent code**, **idiomatic API/service design**, plus language gotchas.

This is a *sharpening* guide, not a from-scratch tutorial. Every block below is meant to be typed out from scratch, not read. If you can only nail one thing, make it **§0 — the cancellable worker pool**. It covers a huge fraction of what actually gets asked.

**Daily shape:** ~30 min concept refresh → ~90 min hands-on coding, reasoning aloud about every synchronization choice.

---

## §0 — THE HIGHEST-LEVERAGE PATTERN: Cancellable Worker Pool with Error Propagation

If an interviewer says "process these N items concurrently," they are almost always probing for: bounded concurrency, clean cancellation, first-error propagation, and no goroutine leaks. Master the progression below cold. Be able to write the final version in ~10 minutes and explain every line.

### Progression: naive → correct → great

#### V1 — Naive (what a mid-level dev writes; know why it's wrong)

```go
// BAD: unbounded goroutines, no error handling, no cancellation.
func processAll(items []int) {
    var wg sync.WaitGroup
    for _, item := range items {
        wg.Add(1)
        go func(it int) {
            defer wg.Done()
            _ = doWork(it) // error swallowed
        }(it)
    }
    wg.Wait()
}
```

Problems to say out loud: unbounded goroutines (blows up for large N or heavy work), errors are silently dropped, nothing stops work early if one item fails, no way to cancel from the caller.

> Note: on Go 1.22+ the `go func(it int){...}(it)` explicit-capture trick is no longer required — loop variables are per-iteration. Still worth mentioning you know both.

#### V2 — Bounded worker pool with results (the classic channel pattern)

The canonical "N workers pull from a jobs channel" structure. Know it in your sleep.

```go
type Result struct {
    Job int
    Val int
    Err error
}

func workerPool(jobs []int, numWorkers int) []Result {
    jobCh := make(chan int)
    resultCh := make(chan Result)

    var wg sync.WaitGroup
    // Start a fixed number of workers — this bounds concurrency.
    for w := 0; w < numWorkers; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for j := range jobCh { // exits when jobCh is closed and drained
                val, err := doWork(j)
                resultCh <- Result{Job: j, Val: val, Err: err}
            }
        }()
    }

    // Feed jobs, then close so workers' `range` terminates.
    go func() {
        for _, j := range jobs {
            jobCh <- j
        }
        close(jobCh)
    }()

    // Closer goroutine: once all workers are done, no more sends can happen,
    // so it's safe to close resultCh. This is the idiomatic "fan-in close".
    go func() {
        wg.Wait()
        close(resultCh)
    }()

    var results []Result
    for r := range resultCh { // exits when resultCh is closed
        results = append(results, r)
    }
    return results
}
```

**The three closing rules to recite:**
1. The *sender* closes a channel, never the receiver.
2. Close `jobCh` after the last send so worker `range` loops terminate.
3. Close `resultCh` only after `wg.Wait()` — the dedicated closer goroutine guarantees no worker is still trying to send.

Why the feeder and closer are separate goroutines: if you fed jobs *and* ranged results on the same goroutine you'd deadlock — workers block sending to `resultCh` while you block sending to `jobCh`.

#### V3 — Add context cancellation (senior baseline)

Now the caller can cancel (timeout, upstream request died, etc.) and workers stop promptly instead of finishing every job.

```go
func workerPoolCtx(ctx context.Context, jobs []int, numWorkers int) []Result {
    jobCh := make(chan int)
    resultCh := make(chan Result)

    var wg sync.WaitGroup
    for w := 0; w < numWorkers; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for j := range jobCh {
                select {
                case <-ctx.Done():
                    return // stop pulling work on cancellation
                default:
                }
                val, err := doWork(j)
                select {
                case resultCh <- Result{Job: j, Val: val, Err: err}:
                case <-ctx.Done():
                    return // don't block forever sending if reader gave up
                }
            }
        }()
    }

    go func() {
        defer close(jobCh)
        for _, j := range jobs {
            select {
            case jobCh <- j:
            case <-ctx.Done():
                return // stop feeding on cancellation
            }
        }
    }()

    go func() {
        wg.Wait()
        close(resultCh)
    }()

    var results []Result
    for r := range resultCh {
        results = append(results, r)
    }
    return results
}
```

Key senior insight: **every channel send/receive inside a goroutine must also select on `ctx.Done()`**, otherwise a cancelled pipeline leaks goroutines blocked on a channel no one will ever read/write. That's the single most common goroutine-leak bug interviewers plant.

#### V4 — GREAT: `errgroup` — bounded concurrency + first-error propagation + auto-cancel

This is the version to reach for in an interview when the ask is "process concurrently, stop on first error." It's the smallest correct implementation and shows you know the standard ecosystem.

```go
import "golang.org/x/sync/errgroup"

// Returns results for all successfully-processed jobs, or the first error.
// On first error, ctx is cancelled and remaining in-flight work stops early.
func processWithErrgroup(ctx context.Context, jobs []int, numWorkers int) ([]Result, error) {
    g, ctx := errgroup.WithContext(ctx) // ctx cancels when any g.Go returns non-nil
    g.SetLimit(numWorkers)              // bound concurrency (Go x/sync ≥ 0.1.0)

    var (
        mu      sync.Mutex
        results []Result
    )

    for _, j := range jobs {
        j := j // pre-1.22 safety; harmless on 1.22+
        g.Go(func() error {
            // Respect cancellation before doing expensive work.
            if err := ctx.Err(); err != nil {
                return err
            }
            val, err := doWork(j)
            if err != nil {
                return fmt.Errorf("job %d: %w", j, err) // wrap for errors.Is/As
            }
            mu.Lock()
            results = append(results, Result{Job: j, Val: val})
            mu.Unlock()
            return nil
        })
    }

    if err := g.Wait(); err != nil {
        return nil, err // first non-nil error; others suppressed
    }
    return results, nil
}
```

Talking points that score senior:
- `errgroup.WithContext` returns a `ctx` that is **cancelled the moment any goroutine returns an error** — that's the propagation mechanism.
- `SetLimit(n)` bounds concurrency without a manual semaphore; `g.Go` blocks until a slot frees.
- `g.Wait()` returns the **first** error only. If you need all errors, collect them yourself (or use `errors.Join`).
- The shared slice needs a mutex — even in "great" code, appending to a shared slice from multiple goroutines is a data race. Say this before they ask.
- Wrap errors with `%w` so callers can `errors.Is/As`.

**Semaphore alternative (no errgroup, if they forbid x/sync):**

```go
func processWithSemaphore(ctx context.Context, jobs []int, numWorkers int) ([]Result, error) {
    sem := make(chan struct{}, numWorkers) // buffered chan as a counting semaphore
    var (
        wg      sync.WaitGroup
        mu      sync.Mutex
        results []Result
        firstErr error
        once    sync.Once
    )
    ctx, cancel := context.WithCancel(ctx)
    defer cancel()

    for _, j := range jobs {
        select {
        case <-ctx.Done():
            wg.Wait()
            return results, ctx.Err()
        case sem <- struct{}{}: // acquire slot (blocks if numWorkers in flight)
        }
        wg.Add(1)
        go func(j int) {
            defer wg.Done()
            defer func() { <-sem }() // release slot
            val, err := doWork(j)
            if err != nil {
                once.Do(func() { firstErr = err; cancel() })
                return
            }
            mu.Lock()
            results = append(results, Result{Job: j, Val: val})
            mu.Unlock()
        }(j)
    }
    wg.Wait()
    return results, firstErr
}
```

This is worth writing once so you understand what `errgroup` does under the hood: buffered channel = counting semaphore, `sync.Once` = capture first error and cancel.

### The 10-minute checklist for any concurrency prompt
1. **Bound** concurrency (worker count or `SetLimit`) — never spawn one goroutine per item blindly.
2. **Cancel** via context; select on `ctx.Done()` at every blocking point.
3. **Propagate** the first error and cancel the rest (`errgroup`).
4. **No leaks:** every goroutine has a guaranteed exit path; every channel has a closer.
5. **Protect shared state** with a mutex, or avoid sharing by returning via channels.
6. Run it under `go run -race`.

---

## §0.5 — The Top 3 Concurrency Patterns + Interview Follow-Ups

These three come up more than everything else combined. Two of them already have full code above/below (referenced, not repeated); the third — **Pub/Sub** — isn't elsewhere in this guide, so it gets full code here. What's new for *all three* is the **follow-up questions** — the second-order curveballs interviewers throw once your first solution works. Rehearse the answers; that's where senior is decided.

### Pattern 1 — Worker Pool (Fan-out / Fan-in)

**What it is:** a fixed set of N worker goroutines pull from a shared jobs channel (fan-out) and push to a shared results channel (fan-in). Bounds concurrency, decouples producer from consumer rate. This is the single most-asked pattern.

**Code:** see §0 (V2 → V4) — the naive→errgroup progression is the canonical implementation. Don't re-derive it here.

**When to reach for it:** "process this large batch/stream concurrently with limited parallelism."

**Follow-up questions they'll ask:**
- *"How do you choose the number of workers?"* → CPU-bound work: ~`runtime.GOMAXPROCS(0)` (adding more just adds scheduling overhead). I/O-bound work: higher than core count, tuned to downstream capacity (DB connection pool size, API rate limit) — the bottleneck is the dependency, not the CPU. Never a magic constant; tie it to the resource you're saturating.
- *"What if a job can enqueue more jobs (recursive/graph traversal)?"* → The `range jobCh` + `close` shape breaks: you can't close while workers may still produce work, and workers can deadlock waiting on a full pool. Use a `sync.WaitGroup` that counts *outstanding work items* (Add when enqueuing, Done when a job completes), plus a separate goroutine that closes `jobCh` after `wg.Wait()`. Or model it with `errgroup` + a work counter.
- *"A worker panics — what happens?"* → By default the whole process crashes. Wrap each worker body in a `recover()` that converts the panic to an error (or logs and continues), so one poison job doesn't take down the pool.
- *"Results must come back in input order."* → Don't order the channel; write into a preallocated `results[i]` by index (race-free, distinct slots) as in §0's fetcher.
- *"How do you apply backpressure?"* → Keep `jobCh` unbuffered or small-buffered so a slow pool slows the producer instead of letting an unbounded queue grow in memory.

### Pattern 2 — Pipeline

**What it is:** a chain of stages, each a goroutine that reads from an inbound channel, transforms, and writes to an outbound channel (`gen → square → filter → ...`). Each stage owns and closes its own output channel.

**Code:** see **Day 1 → Hands-on** (`generate` → `square` → `merge`). That's a complete cancellable pipeline; reuse it.

**When to reach for it:** streaming/staged transformation where stages have different costs and you want them to run concurrently.

**Follow-up questions they'll ask:**
- *"The consumer stops reading early (error, `break`, `LIMIT`). Do stages leak?"* → Yes, unless every stage selects on a `done`/`ctx.Done()` channel on its **send** — the "or-done" pattern. Without it, upstream stages block forever on a send no one will receive. This is the #1 pipeline leak.
- *"Buffered vs unbuffered channels between stages?"* → Unbuffered gives tight backpressure (each stage runs lockstep). Small buffers smooth out bursty stages and improve throughput, at the cost of more in-flight memory and weaker backpressure. Never a large buffer to "fix" a slow stage — that just hides the bottleneck.
- *"One stage is much slower than the rest — how do you speed it up?"* → Fan that single stage out into N workers (a worker pool *inside* the pipeline), then fan back in with a `merge`. This is why worker-pool and pipeline compose.
- *"Where do errors flow in a pipeline?"* → Carry them inline as a `struct{ Val T; Err error }` down the same channel, or run a parallel error channel; either way the final consumer decides whether to cancel the whole pipeline (via the shared `ctx`).

### Pattern 3 — Pub/Sub (broadcast to many subscribers)  *(new — full code)*

**What it is:** one publisher, many subscribers; every subscriber gets *every* message (unlike a worker pool, where each item goes to exactly one worker). Think event bus, config-change notifications, live feeds.

```go
type Broker[T any] struct {
    mu   sync.RWMutex
    subs map[chan T]struct{}
}

func NewBroker[T any]() *Broker[T] {
    return &Broker[T]{subs: make(map[chan T]struct{})}
}

// Subscribe returns a receive-only channel and an unsubscribe func.
// buffer > 0 lets a subscriber lag briefly without dropping messages.
func (b *Broker[T]) Subscribe(buffer int) (<-chan T, func()) {
    ch := make(chan T, buffer)
    b.mu.Lock()
    b.subs[ch] = struct{}{}
    b.mu.Unlock()

    unsub := func() {
        b.mu.Lock()
        defer b.mu.Unlock()
        if _, ok := b.subs[ch]; ok {
            delete(b.subs, ch)
            close(ch) // safe: guarded by the map check → never double-closes
        }
    }
    return ch, unsub
}

// Publish broadcasts to all subscribers. A slow subscriber (full buffer) is
// SKIPPED rather than allowed to block the publisher and every other sub.
func (b *Broker[T]) Publish(msg T) {
    b.mu.RLock()
    defer b.mu.RUnlock()
    for ch := range b.subs {
        select {
        case ch <- msg:
        default: // best-effort: drop for this slow subscriber
        }
    }
}
```

Why it's correct: `Publish` holds `RLock`, `Unsubscribe` holds the write `Lock` — they're mutually exclusive, so a channel can never be closed while `Publish` is mid-send to it (that's what would cause a send-on-closed-channel panic). The map-membership check makes `close` idempotent.

**When to reach for it:** fan-*out broadcast* (all subscribers see all events), not fan-out distribution (worker pool).

**Follow-up questions they'll ask:**
- *"A subscriber is slow — what happens to the publisher and the other subscribers?"* → The whole point of the `select`/`default`: a slow subscriber must not block the broadcast. Options to discuss: **drop** (shown here, best-effort), **buffer per subscriber** (bounded lag), or **blocking** (guaranteed delivery but one slow consumer stalls everyone). Name the trade-off explicitly — this is the question that separates senior answers.
- *"How do you unsubscribe safely without a send-on-closed-channel panic?"* → Only the broker closes the channel, under the write lock, guarded so it happens once; publishers hold the read lock so they can't be sending during a close. Never let the subscriber close its own receive channel.
- *"Guaranteed delivery vs best-effort?"* → Best-effort (drop) suits telemetry/UI updates. Guaranteed needs either blocking sends (with the stall risk) or durable per-subscriber queues with acks — at which point you're rebuilding Kafka/NATS, and you should say so and reach for a real broker.
- *"How would you shut the broker down cleanly?"* → A `Close()` that takes the write lock, closes every subscriber channel once, and marks the broker closed so later `Publish`/`Subscribe` calls no-op or error.

### One-line distinction to state crisply

> Worker pool = each item handled by **one** worker (distribute work). Pub/Sub = each item delivered to **every** subscriber (broadcast). Pipeline = items flow through **ordered stages**. Interviewers love hearing you name which one the problem actually is before you code.

---

## Day 1 — Concurrency Core

### Concept refresh (30 min)
- **Unbuffered channel:** send blocks until a receiver is ready (synchronization point / handshake).
- **Buffered channel:** send blocks only when full; receive blocks only when empty. Use for decoupling producer/consumer rates or as a semaphore.
- **`select`:** picks a ready case at random; `default` makes it non-blocking. A `select {}` with no cases blocks forever.
- **Closing:** receiving from a closed channel returns the zero value immediately with `ok == false`. Sending to a closed channel **panics**. Closing twice **panics**. `range ch` exits when the channel is closed and drained.
- **nil channel:** send and receive both block forever — useful to disable a `select` case dynamically.

### Hands-on (90 min): write these from scratch

**Fan-out / fan-in pipeline:**

```go
func generate(ctx context.Context, nums ...int) <-chan int {
    out := make(chan int)
    go func() {
        defer close(out)
        for _, n := range nums {
            select {
            case out <- n:
            case <-ctx.Done():
                return
            }
        }
    }()
    return out
}

func square(ctx context.Context, in <-chan int) <-chan int {
    out := make(chan int)
    go func() {
        defer close(out)
        for n := range in {
            select {
            case out <- n * n:
            case <-ctx.Done():
                return
            }
        }
    }()
    return out
}

// fan-in: merge multiple channels into one
func merge(ctx context.Context, cs ...<-chan int) <-chan int {
    out := make(chan int)
    var wg sync.WaitGroup
    wg.Add(len(cs))
    for _, c := range cs {
        go func(c <-chan int) {
            defer wg.Done()
            for n := range c {
                select {
                case out <- n:
                case <-ctx.Done():
                    return
                }
            }
        }(c)
    }
    go func() { wg.Wait(); close(out) }()
    return out
}
```

**Concurrency limiter (semaphore):** see V4's semaphore version above.

Reason out loud for each: why is `out` unbuffered here? (Backpressure — a slow consumer slows the producer, bounding memory.)

---

## Day 2 — Context + sync + errgroup (the senior differentiators)

### Concept refresh
- `context.WithCancel/WithTimeout/WithDeadline` — always `defer cancel()` even on the timeout variants to release resources.
- Context is **request-scoped**, passed as the first arg, never stored in a struct.
- `sync.Mutex` vs `sync.RWMutex` (many readers, few writers → RWMutex).
- `sync.WaitGroup` — `Add` before starting the goroutine, `Done` via defer.
- `sync.Once` — exactly-once init.
- `errgroup` — covered in §0.

### Hands-on: thread-safe LRU cache

```go
type entry[K comparable, V any] struct {
    key   K
    value V
}

type LRU[K comparable, V any] struct {
    mu       sync.Mutex
    capacity int
    ll       *list.List            // container/list; front = most recent
    items    map[K]*list.Element
}

func NewLRU[K comparable, V any](capacity int) *LRU[K, V] {
    return &LRU[K, V]{
        capacity: capacity,
        ll:       list.New(),
        items:    make(map[K]*list.Element),
    }
}

func (c *LRU[K, V]) Get(key K) (V, bool) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if el, ok := c.items[key]; ok {
        c.ll.MoveToFront(el)
        return el.Value.(*entry[K, V]).value, true
    }
    var zero V
    return zero, false
}

func (c *LRU[K, V]) Put(key K, value V) {
    c.mu.Lock()
    defer c.mu.Unlock()
    if el, ok := c.items[key]; ok {
        c.ll.MoveToFront(el)
        el.Value.(*entry[K, V]).value = value
        return
    }
    el := c.ll.PushFront(&entry[K, V]{key, value})
    c.items[key] = el
    if c.ll.Len() > c.capacity {
        oldest := c.ll.Back()
        if oldest != nil {
            c.ll.Remove(oldest)
            delete(c.items, oldest.Value.(*entry[K, V]).key)
        }
    }
}
```

**Token-bucket rate limiter:**

```go
type TokenBucket struct {
    mu         sync.Mutex
    tokens     float64
    maxTokens  float64
    refillRate float64 // tokens per second
    lastRefill time.Time
}

func NewTokenBucket(max, refillPerSec float64) *TokenBucket {
    return &TokenBucket{
        tokens:     max,
        maxTokens:  max,
        refillRate: refillPerSec,
        lastRefill: time.Now(),
    }
}

func (tb *TokenBucket) Allow() bool {
    tb.mu.Lock()
    defer tb.mu.Unlock()
    now := time.Now()
    elapsed := now.Sub(tb.lastRefill).Seconds()
    tb.tokens = min(tb.maxTokens, tb.tokens+elapsed*tb.refillRate)
    tb.lastRefill = now
    if tb.tokens >= 1 {
        tb.tokens--
        return true
    }
    return false
}
```

Talk about lazy refill (compute tokens on demand from elapsed time) vs a background ticker goroutine — lazy is leak-free and simpler. For production, mention `golang.org/x/time/rate`.

---

## Day 3 — The Debugging Round

This round is almost always a **data race, deadlock, or goroutine leak**. Master the tools and the smells.

### Tools to know
- `go run -race ./...` / `go test -race` — the data race detector. Runs the program and flags concurrent unsynchronized access. **Practice reading its output** (it prints the two conflicting stacks: read-at vs write-at).
- `go vet` — catches lock-copying, bad `printf`, unreachable code.
- `pprof` goroutine profile — `import _ "net/http/pprof"`, then `go tool pprof http://localhost:6060/debug/pprof/goroutine` to see stuck goroutines and where they're blocked.
- **delve:** `dlv debug`, `break`, `continue`, `goroutines`, `goroutine <id> stack`.

### Bug 1 — Data race (fix it under -race)

```go
// BROKEN: concurrent map writes / counter race
func brokenCounter() int {
    counter := 0
    var wg sync.WaitGroup
    for i := 0; i < 1000; i++ {
        wg.Add(1)
        go func() { defer wg.Done(); counter++ }() // RACE
    }
    wg.Wait()
    return counter // non-deterministic, < 1000
}
```
Fixes: `sync.Mutex` around `counter++`, or `atomic.Int64`, or have each goroutine send to a channel and sum. Say the trade-offs (atomic is fastest for a plain counter).

### Bug 2 — Deadlock

```go
// BROKEN: unbuffered channel, single goroutine → deadlock
func brokenDeadlock() {
    ch := make(chan int)
    ch <- 1        // blocks forever; no receiver
    fmt.Println(<-ch)
}
```
Fixes: make it buffered (`make(chan int, 1)`), or receive in a separate goroutine. Also cover the classic **lock-ordering deadlock** (goroutine A locks m1 then m2, B locks m2 then m1) — fix by always acquiring in a consistent order.

### Bug 3 — Goroutine leak (the interview favorite)

```go
// BROKEN: goroutine blocks forever on send when caller returns early
func brokenLeak() int {
    ch := make(chan int) // unbuffered
    go func() {
        ch <- expensive() // leaks: nobody reads if we return via timeout
    }()
    select {
    case v := <-ch:
        return v
    case <-time.After(time.Second):
        return -1 // goroutine still blocked on ch<- forever
    }
}
```
Fix: buffer the channel (`make(chan int, 1)`) so the send never blocks, **or** pass a context and have the goroutine select on `ctx.Done()`. Detect leaks in tests with `go.uber.org/goleak`.

Drill: take your Day 1–2 code, deliberately drop a mutex / leak a goroutine / remove a `ctx.Done()` case, and diagnose each with `-race` and the goroutine profile.

---

## Day 4 — Language Gotchas Interviewers Love

Write a tiny program demonstrating each.

**Slice aliasing & append surprises:**
```go
a := []int{1, 2, 3, 4, 5}
b := a[1:3]           // len 2, cap 4 — shares backing array with a
b = append(b, 99)     // overwrites a[3]! a is now [1 2 3 99 5]
// Guard with a 3-index slice to cap it: a[1:3:3] forces append to reallocate.
```

**nil interface vs nil pointer (the "typed nil" trap):**
```go
func doErr() error {
    var p *MyError = nil
    return p // returns a non-nil interface wrapping a nil pointer!
}
// if doErr() != nil  → TRUE, surprisingly. Return a literal nil instead.
```

**Map concurrency & ordering:**
- Concurrent writes to a map panic ("concurrent map writes"). Use a mutex or `sync.Map`.
- Range order is randomized on purpose — never rely on it.

**defer / panic / recover:**
```go
func safe() (err error) {
    defer func() {
        if r := recover(); r != nil {
            err = fmt.Errorf("recovered: %v", r)
        }
    }()
    panic("boom")
}
// defer args evaluated at defer time; deferred closures see final named-return values.
```

**Value vs pointer receivers:** pointer receiver to mutate or for large structs; be consistent across a type's method set; a value in an interface can't call pointer-receiver methods.

**Error wrapping:**
```go
err := fmt.Errorf("loading config: %w", os.ErrNotExist)
errors.Is(err, os.ErrNotExist) // true — walks the %w chain
var pathErr *os.PathError
errors.As(err, &pathErr)       // extract a typed error from the chain
```

**Loop variable capture:** fixed in Go 1.22+ (each iteration gets a fresh variable). On older versions you must shadow (`i := i`). Mention which version you're targeting.

---

## Day 5 — API / Service Design in Go

Design one real service end to end (URL shortener or rate-limiter service). Grade yourself on these idioms:

**Accept interfaces, return structs:**
```go
type Store interface {
    Get(ctx context.Context, key string) (string, error)
    Put(ctx context.Context, key, val string) error
}

type Service struct { store Store } // depends on the interface, easy to mock

func NewService(s Store) *Service { return &Service{store: s} } // returns concrete
```

**Handler + middleware + context propagation:**
```go
func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context() // propagate request context down to the store
    val, err := s.store.Get(ctx, r.PathValue("key")) // Go 1.22 routing
    if err != nil {
        if errors.Is(err, ErrNotFound) {
            http.Error(w, "not found", http.StatusNotFound)
            return
        }
        http.Error(w, "internal error", http.StatusInternalServerError)
        return
    }
    writeJSON(w, http.StatusOK, val)
}

func loggingMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        start := time.Now()
        next.ServeHTTP(w, r)
        log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start))
    })
}
```

**Graceful shutdown (senior signal):**
```go
func run() error {
    ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
    defer stop()

    srv := &http.Server{Addr: ":8080", Handler: mux}
    go func() {
        if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
            log.Fatalf("listen: %v", err)
        }
    }()

    <-ctx.Done() // wait for signal
    shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
    defer cancel()
    return srv.Shutdown(shutdownCtx) // drains in-flight requests
}
```

**Table-driven tests + `t.Parallel()`:**
```go
func TestShorten(t *testing.T) {
    tests := []struct {
        name    string
        input   string
        want    string
        wantErr bool
    }{
        {"valid url", "https://example.com", "abc123", false},
        {"empty", "", "", true},
    }
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            got, err := Shorten(tt.input)
            if (err != nil) != tt.wantErr {
                t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
            }
            if got != tt.want {
                t.Errorf("got %q, want %q", got, tt.want)
            }
        })
    }
}
```

Skim **Uber's Go style guide** (github.com/uber-go/guide) — it reflects exactly the idioms these shops grade on (error wrapping, avoiding `init`, receiver consistency, zero-value usefulness).

---

## §5.5 — Interfaces: Patterns, Use Cases & Interview Q&A

Interfaces are the design round's core vocabulary. This section starts with the three foundational idioms (each with follow-ups), then covers the classic interface-based **design patterns** (Strategy, Decorator, Adapter, Factory, Null Object, Functional Options), the **method-set** question, and a **rapid-fire Q&A bank** of what actually gets asked. Idioms already covered elsewhere (the typed-nil trap in Day 4, the `Store`/`Service` example in Day 5) are referenced, not repeated; the **follow-up questions** are the added value throughout. The one distinctively-Go thing to internalize: **interface satisfaction is implicit and structural** — a type satisfies an interface just by having the methods, with no `implements` keyword. Everything below flows from that.

### Pattern 1 — Accept interfaces, return structs (and define the interface at the *consumer*)

**What it is:** functions and constructors take interface parameters (flexible, mockable) but return concrete types (callers get the full API, no premature abstraction). The Go-specific twist that trips people from Java/C#: because satisfaction is implicit, you **define the interface in the package that consumes it, not the package that implements it.** The producer just returns a struct and never imports the interface.

**Code:** the `Store`/`Service` example in **Day 5** is the canonical shape — reuse it. The nuance to add out loud:

```go
// producer package "postgres": returns a concrete struct, defines NO interface.
package postgres
func New(dsn string) *DB { ... }          // *DB has Get, Put, Migrate, Stats, ...
func (db *DB) Get(ctx context.Context, k string) (string, error) { ... }

// consumer package "shortener": declares the MINIMAL interface it actually needs.
package shortener
type Store interface {                      // just the 2 methods this package uses
    Get(ctx context.Context, key string) (string, error)
    Put(ctx context.Context, key, val string) error
}
func New(s Store) *Service { return &Service{store: s} }
```

The consumer never sees `Migrate`/`Stats`; it depends on the smallest surface it uses, and `*postgres.DB` satisfies `shortener.Store` automatically.

**Follow-up questions they'll ask:**
- *"Why return a concrete struct instead of the interface?"* → Returning an interface hides methods the caller may need, locks every caller into one abstraction, and makes evolution painful (adding a method to a published interface breaks every implementer). Returning concrete lets each consumer declare its own minimal interface. Legit exceptions: genuinely polymorphic returns (`io.Reader` from a factory, `error`).
- *"Which package should own the interface?"* → The consumer's. It keeps interfaces minimal and tailored, and avoids import cycles (producer doesn't import consumer). This is the inversion from nominally-typed languages.
- *"When is adding an interface a mistake?"* → "Interface pollution" — a one-implementation interface with no test seam adds indirection for nothing. Introduce it when you have a second implementation or need a mock, not speculatively.
- *"How does this give you testing for free?"* → The consumer depends on a 2-method interface, so a test passes a hand-written fake or a generated mock (`gomock`/`moq`) — no DI framework, no real DB.

### Pattern 2 — Small interfaces + composition

**What it is:** "The bigger the interface, the weaker the abstraction." Prefer single-method interfaces (`io.Reader`, `io.Writer`, `fmt.Stringer`, `sort.Interface`) and compose them by **embedding**.

```go
type Reader interface { Read(p []byte) (n int, err error) }
type Writer interface { Write(p []byte) (n int, err error) }

// Composition by interface embedding — the method set is the union.
type ReadWriter interface {
    Reader
    Writer
}

// Consumers accept the smallest interface they need, so anything that can
// Read works — a file, a socket, a bytes.Buffer, an HTTP body, a test string.
func countLines(r Reader) (int, error) { ... }
```

**Follow-up questions they'll ask:**
- *"Why are small interfaces better?"* → More concrete types satisfy them, so functions taking `io.Reader` compose with the whole ecosystem; they're trivial to mock; and callers aren't coupled to methods they don't use. A fat interface couples everyone to its entire surface.
- *"How do you add capability without breaking existing implementers?"* → Don't add a method to the published interface. Define a **new, optional interface** and type-assert for it at the call site — the "feature detection" pattern the stdlib uses (`http.ResponseWriter` optionally also implements `http.Flusher`/`http.Hijacker`):

  ```go
  func writeAndFlush(w io.Writer, b []byte) {
      w.Write(b)
      if f, ok := w.(http.Flusher); ok { // opt-in capability, no break
          f.Flush()
      }
  }
  ```
- *"Interface embedding vs struct embedding?"* → Interface embedding unions method *sets* (builds a bigger interface). Struct embedding promotes the embedded value's fields and methods onto the outer struct — that's composition/delegation, and the outer type can shadow (override) a promoted method. Different mechanisms, both called "embedding."
- *"What's the runtime cost of an interface call?"* → A dynamic dispatch through the itab (method table), which the compiler generally can't inline, plus the concrete value may escape to the heap when boxed. Negligible almost everywhere; worth knowing for a tight hot loop, where you'd pass the concrete type instead.

### Pattern 3 — Type assertions & type switches

**What it is:** recovering the concrete (or another interface) type out of an interface value — safely with comma-ok, or across several types with a type switch.

```go
// Comma-ok: safe, never panics. Prefer this form.
if s, ok := v.(fmt.Stringer); ok {
    fmt.Println(s.String())
}

// Single-return form PANICS on mismatch — use only when a wrong type is a bug.
s := v.(fmt.Stringer)

// Type switch: branch on the dynamic type.
switch x := v.(type) {
case nil:
    // v held no value
case int:
    fmt.Println("int", x)
case fmt.Stringer:
    fmt.Println("stringer", x.String())
default:
    fmt.Printf("unhandled %T\n", x)
}
```

**Follow-up questions they'll ask:**
- *"Plain `v.(T)` vs comma-ok?"* → Plain panics if the dynamic type isn't `T`; comma-ok returns the zero value and `false`. Default to comma-ok; use the panicking form only when a mismatch is a genuine programmer error you *want* to blow up.
- *"When is a type switch the right tool vs polymorphism?"* → Use it when behavior depends on a concrete type you don't own or can't add methods to (error inspection, decoding a `any`, handling AST nodes). When you own the types, a method on an interface is cleaner — a type switch that keeps growing new cases is a code smell signaling you wanted polymorphism.
- *"How does this connect to error handling?"* → `errors.As` is essentially a type-assertion walk over the `%w` wrap chain — it finds the first error in the chain assignable to your target type. Prefer `errors.As`/`errors.Is` over manual `err.(*MyError)`, which only checks the outermost error and misses wrapped ones (ties back to Day 4).
- *"The typed-nil trap again — why does `v != nil` surprise people here?"* → An interface value is nil only when **both** its type and value are nil. Assigning a `(*T)(nil)` to an interface gives it a non-nil type, so `iface != nil` is true even though the pointer inside is nil (see Day 4). This bites hardest returning errors — return a literal `nil`, never a nil concrete pointer typed as `error`.

### One-line distinction to state crisply

> Go interfaces are **implicit** (no `implements`), **consumer-defined**, and **best kept tiny**. Accept them as inputs, return concrete structs, compose them by embedding, and reach for a type switch only when you're inspecting types you don't own.

### More interface-based patterns & use cases

The design round frequently asks "how would you make X pluggable/testable/extensible?" — which is almost always one of these. Each is a few lines in Go because interfaces are structural.

**Strategy — interchangeable algorithms behind one interface.** Swap behavior at runtime (pricing, compression, ret/ry policy, auth provider).

```go
type PricingStrategy interface {
    Price(base float64) float64
}

type Regular struct{}
func (Regular) Price(b float64) float64 { return b }

type Loyalty struct{ Discount float64 }
func (l Loyalty) Price(b float64) float64 { return b * (1 - l.Discount) }

type Checkout struct{ strategy PricingStrategy } // holds the abstraction
func (c *Checkout) Total(base float64) float64 { return c.strategy.Price(base) }
```
*Follow-up: "Why not just a `switch` on a `kind` string?"* → The switch centralizes and must be edited for every new case (open/closed violation); the strategy interface lets a new algorithm be added in its own file/package without touching `Checkout`. *"Interface vs a plain `func` type here?"* → For a single stateless operation, `type PricingStrategy func(float64) float64` is more idiomatic and lighter. Use an interface when the strategy carries state or needs more than one method.

**Decorator / Middleware — wrap an interface with another impl of the same interface** to layer behavior (logging, auth, retries, caching). The most idiomatic Go pattern of all; `net/http` middleware is exactly this.

```go
type Fetcher interface {
    Fetch(ctx context.Context, url string) ([]byte, error)
}

// A decorator: same interface in and out, adds retry behavior around the inner one.
type retryFetcher struct {
    inner   Fetcher
    retries int
}
func (r retryFetcher) Fetch(ctx context.Context, url string) ([]byte, error) {
    var err error
    for i := 0; i <= r.retries; i++ {
        var b []byte
        if b, err = r.inner.Fetch(ctx, url); err == nil {
            return b, nil
        }
    }
    return nil, err
}
func WithRetry(f Fetcher, n int) Fetcher { return retryFetcher{f, n} } // compose freely
```
*Follow-up: "How do you order multiple decorators?"* → They nest; the outermost wraps runs first. `WithLogging(WithRetry(base, 3))` logs the whole retry loop, `WithRetry(WithLogging(base), 3)` logs each attempt — be able to reason about which you want. *"Where's the risk?"* → Each layer must faithfully forward `ctx` and errors; a decorator that swallows an error or drops cancellation is a classic bug.

**Adapter — make a plain function satisfy an interface** (the `http.HandlerFunc` trick). Lets callers pass a func where an interface is expected.

```go
// FetcherFunc adapts an ordinary function to the Fetcher interface.
type FetcherFunc func(ctx context.Context, url string) ([]byte, error)
func (f FetcherFunc) Fetch(ctx context.Context, url string) ([]byte, error) {
    return f(ctx, url) // the method just calls the underlying func
}
```
*Follow-up: "Why is this useful?"* → No need to declare a struct for a one-off implementation (tests, quick wrappers). It's how the stdlib lets you write `http.HandlerFunc(myFunc)`.

**Factory — return an interface chosen at runtime.** One of the few places returning an interface (not a struct) is correct, because the return is genuinely polymorphic.

```go
func NewStore(kind string) (Store, error) {
    switch kind {
    case "memory":
        return newMemStore(), nil
    case "postgres":
        return newPGStore(), nil
    default:
        return nil, fmt.Errorf("unknown store %q", kind)
    }
}
```

**Null Object — a do-nothing implementation instead of `nil`.** Removes nil-checks scattered through the code.

```go
type Logger interface{ Info(msg string, kv ...any) }
type NopLogger struct{}
func (NopLogger) Info(string, ...any) {} // no-op

// Default the field to NopLogger{} so callers never need `if log != nil`.
func NewService(log Logger) *Service {
    if log == nil { log = NopLogger{} }
    return &Service{log: log}
}
```
*Follow-up: "Why not just nil-check everywhere?"* → Null Object localizes the decision to construction; the hot path stays branch-free and can't panic on a nil logger.

**Functional Options — configure with a variadic list of behavior values.** Not an interface (it uses a func type), but it's asked in the same breath and is *the* Go answer to "too many constructor params / optional config."

```go
type Server struct {
    port    int
    timeout time.Duration
}
type Option func(*Server)

func WithPort(p int) Option           { return func(s *Server) { s.port = p } }
func WithTimeout(d time.Duration) Option { return func(s *Server) { s.timeout = d } }

func NewServer(opts ...Option) *Server {
    s := &Server{port: 8080, timeout: 30 * time.Second} // sane defaults
    for _, opt := range opts {
        opt(s)
    }
    return s
}
// NewServer(WithPort(9090)) — extend options without breaking callers.
```
*Follow-up: "Options vs a config struct?"* → Options give defaults for free, are backward-compatible (add an option, old calls still compile), and can validate/compute; a config struct is simpler and more discoverable but every new field is a potential zero-value footgun. Big APIs (grpc, many Uber libs) use options.

*(State, Observer, Template Method exist too, but Observer = the Pub/Sub in §0.5, and the three above cover what actually gets asked.)*

### Method sets: the value-vs-pointer-receiver question (asked constantly)

The most common "gotcha" interface question. Rule:
- Method set of `T` = methods with **value** receivers.
- Method set of `*T` = methods with **value + pointer** receivers.
- So if *any* method uses a pointer receiver, **only `*T` satisfies the interface**, not `T`.

```go
type Speaker interface{ Speak() string }

type Dog struct{}
func (Dog) Speak() string { return "woof" }   // value receiver

type Cat struct{}
func (*Cat) Speak() string { return "meow" }  // pointer receiver

func demo() {
    var s Speaker
    s = Dog{}    // ✅ value receiver → both Dog and *Dog satisfy Speaker
    s = &Dog{}   // ✅
    // s = Cat{} // ❌ COMPILE ERROR: Cat does not implement Speaker
    s = &Cat{}   // ✅ only *Cat satisfies Speaker
    _ = s
}
```
*Why:* assigning a value into an interface copies it, and a copy isn't addressable — so Go can't take its address to dispatch a pointer-receiver method, and those methods stay out of `T`'s method set. *Practical rule to state:* pick one receiver style per type; if any method needs a pointer receiver, use pointer receivers everywhere and store `*T` in interfaces.

**Compile-time implementation check** — the idiom that guarantees a type keeps satisfying an interface (fails the build the moment it doesn't):
```go
var _ Speaker = (*Cat)(nil) // pointer-receiver type
var _ Speaker = Dog{}       // value-receiver type
```

### Rapid-fire interface Q&A — the questions that actually get asked

1. **Zero value of an interface?** `nil` — both the type word and the value word are nil.
2. **How is an interface represented at runtime?** Two machine words. Non-empty interface = `(itab, data)` where the itab holds the dynamic type + method table; empty interface (`any`) = `(type, data)`. `nil` only when **both** words are nil.
3. **Can a non-nil interface hold a nil value?** Yes — the typed-nil trap (Day 4). A `(*T)(nil)` stored in an interface has a non-nil type word, so `iface != nil`. Bites hardest with returned errors; return literal `nil`.
4. **Value vs pointer receiver for interface satisfaction?** See the method-set rule above — pointer-receiver methods put the type in `*T`'s set only.
5. **How do you assert a type implements an interface at compile time?** `var _ Iface = (*T)(nil)` (or `T{}` for value receivers).
6. **`any` / empty interface — when and what's the cost?** Use only when the type is genuinely unknown (decoding, `fmt`). Costs: no static type safety (need assertions), boxing allocation, often reflection. Since 1.18 prefer **generics** for type-safe containers/algorithms.
7. **Interface vs abstract class (Java/C++)?** No inheritance, no fields, no default method bodies; satisfaction is implicit (structural), not declared; a type can satisfy many interfaces with zero coupling to them.
8. **How does Go do polymorphism without inheritance?** Interfaces (dynamic dispatch) + embedding (composition). "Composition over inheritance" is enforced by the language having no inheritance.
9. **Can you embed an interface in a struct?** Yes — it promotes the method set. A common test trick: embed the interface and implement only the methods under test; the rest exist but panic (nil) if called:
   ```go
   type stubStore struct{ Store }              // embeds the interface
   func (stubStore) Get(ctx context.Context, k string) (string, error) {
       return "x", nil                         // only override what the test calls
   }
   ```
10. **Two embedded interfaces declare the same method — legal?** Yes since Go 1.14, provided the signatures are identical (overlapping method sets allowed).
11. **What's a marker interface?** An interface used purely to tag a type (sometimes empty). Rare and discouraged in Go — prefer an explicit method or a type switch over tagging.
12. **`nil` map/slice vs `nil` interface — same thing?** No. A nil slice/map is a usable typed zero value (you can range a nil slice, read a nil map). A nil interface holds no type at all; calling a method on it panics.
13. **Comparing interface values with `==`?** Compares dynamic type **and** value; panics at runtime if the dynamic type is non-comparable (e.g., a slice). Know this before using interface values as map keys.

---

## Day 6 — Timed Mixed Practice

Simulate real rounds, strictly time-boxed. Narrate trade-offs the whole time — talking is graded as much as code.
- **45 min concurrency:** rebuild the §0 errgroup worker pool from a blank file. No reference.
- **30 min debugging:** fix the three Day 3 bugs cold, using `-race` output to justify each fix.
- **30 min design:** whiteboard a rate-limiter service — API surface, storage interface, concurrency model, shutdown.

---

## Day 7 — Patch Weak Spots + One Full Mock

- Redo whatever felt shaky (usually context propagation or the closer-goroutine pattern).
- One uninterrupted 90-min mock: a concurrency problem that *also* has a bug to fix *and* a design justification — mirrors how these interviews actually blend the rounds.

---

## Quick-Reference Cheat Sheet

| Situation | Reach for |
|---|---|
| Process N items concurrently, stop on first error | `errgroup` + `SetLimit` (§0 V4) |
| Bound concurrency, no x/sync allowed | buffered channel as semaphore |
| Fan-out/fan-in | worker goroutines + `merge` + WaitGroup closer |
| Broadcast one event to many consumers | Pub/Sub broker (§0.5 Pattern 3) |
| Staged streaming transform | Pipeline + or-done cancellation (§0.5 Pattern 2) |
| Cancel propagation | `context` + select on `ctx.Done()` everywhere |
| Shared counter | `atomic`; shared map/slice → `sync.Mutex` |
| Many readers, few writers | `sync.RWMutex` |
| Exactly-once init | `sync.Once` |
| Data race | `go run -race` |
| Stuck goroutines | pprof goroutine profile / `dlv goroutines` |
| First error wins, cancel rest | `errgroup.WithContext` |
| Graceful shutdown | `signal.NotifyContext` + `srv.Shutdown(ctx)` |
| Testable dependency | accept a small consumer-defined interface (§5.5 P1) |
| Extend behavior without breaking implementers | optional interface + type assert (§5.5 P2) |
| Inspect a wrapped error's type | `errors.As` over the `%w` chain (§5.5 P3) |

**If you internalize one thing:** §0 V4. Write it cold, explain the mutex, the `SetLimit`, the auto-cancel, and the `%w` wrap. That single pattern answers most of what Uber/Stripe/DO ask at senior level.
