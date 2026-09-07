# Go Senior Interview — Practice Problems (Debugging + Concurrency Drills)

Companion to the study guide. **Solutions are in a separate section at the bottom** — attempt each cold first, ideally under `go run -race`, then check.

Suggested use: Day 6 → debugging drills (D1–D7) timed at ~4 min each. Day 7 → the three concurrency builds (C1–C3), blank file, no reference.

---

# PART 1 — DEBUGGING DRILLS

For each: (1) predict the output/behavior, (2) name the bug class, (3) name the tool that catches it, (4) write the fix. Don't run it first — diagnose by reading.

## D1

```go
func sumSquares(nums []int) int {
    total := 0
    var wg sync.WaitGroup
    for _, n := range nums {
        wg.Add(1)
        go func(n int) {
            defer wg.Done()
            total += n * n
        }(n)
    }
    wg.Wait()
    return total
}
```
> What does this return for `[]int{1,2,3,4,5}`? Is it deterministic?

## D2

```go
func firstReady(a, b func() int) int {
    ch := make(chan int)
    go func() { ch <- a() }()
    go func() { ch <- b() }()
    return <-ch // take whichever finishes first
}
```
> This "works" and returns a value. What's wrong with it anyway?

## D3

```go
func fetchAll(urls []string) []string {
    var wg sync.WaitGroup
    var results []string
    for _, u := range urls {
        go func(u string) {
            wg.Add(1)
            defer wg.Done()
            results = append(results, fetch(u))
        }(u)
    }
    wg.Wait()
    return results
}
```
> Two separate bugs here. Find both.

## D4

```go
type Counter struct {
    mu    sync.Mutex
    count int
}

func (c Counter) Inc() { // note the receiver
    c.mu.Lock()
    defer c.mu.Unlock()
    c.count++
}

func run() {
    c := Counter{}
    var wg sync.WaitGroup
    for i := 0; i < 100; i++ {
        wg.Add(1)
        go func() { defer wg.Done(); c.Inc() }()
    }
    wg.Wait()
    fmt.Println(c.count)
}
```
> Prints... what? Which static tool flags this before you even run it?

## D5

```go
func merge(chans []<-chan int) <-chan int {
    out := make(chan int)
    for _, c := range chans {
        go func(c <-chan int) {
            for v := range c {
                out <- v
            }
            close(out) // close when this input is drained
        }(c)
    }
    return out
}
```
> Runs fine for one input channel. What happens with three?

## D6

```go
func poll(ctx context.Context, check func() bool) bool {
    for {
        if check() {
            return true
        }
        select {
        case <-ctx.Done():
            return false
        default:
            // keep polling
        }
    }
}
```
> It's technically correct. Why will an interviewer still push back hard?

## D7

```go
func worker(ctx context.Context, jobs <-chan int) {
    for {
        select {
        case job := <-jobs:
            process(job)
        case <-ctx.Done():
            return
        }
    }
}
```
> Jobs channel gets closed by the producer when work is done. What subtle bug does that trigger?

---

# PART 2 — BLANK-SLATE CONCURRENCY BUILDS

Write each from an empty file. Constraints are the interview constraints — respect them.

## C1 — Bounded concurrent fetcher, cancel on first error

Implement:
```go
func FetchAll(ctx context.Context, urls []string, maxConcurrency int) ([]string, error)
```
Requirements:
- At most `maxConcurrency` requests in flight at once.
- Return results **in the same order as `urls`**.
- On the first fetch error, cancel remaining in-flight fetches and return that error.
- No goroutine leaks on cancellation.

Assume `fetch(ctx context.Context, url string) (string, error)` exists.

## C2 — Order-preserving parallel map

Implement:
```go
func ParallelMap(ctx context.Context, in []int, workers int, fn func(int) int) []int
```
Requirements:
- Process `in` concurrently with exactly `workers` goroutines.
- Output slice must be in **input order** even though items finish out of order.
- Respect `ctx` cancellation (stop feeding / stop collecting).

This one trips people up: how do you keep order without serializing? (Hint: carry the index alongside the value.)

## C3 — Scatter-gather: first successful replica wins

Implement:
```go
func QueryReplicas(ctx context.Context, replicas []string, query func(ctx context.Context, replica, q string) (string, error), q string) (string, error)
```
Requirements:
- Send the query to **all** replicas concurrently.
- Return the **first successful** response; cancel the rest immediately.
- If **all** replicas fail, return a combined error (`errors.Join`).
- No leaked goroutines regardless of which path wins.

---
---

# SOLUTIONS

## D1 — Data race on `total`

**Returns:** non-deterministic, usually less than 55. Multiple goroutines do `total += ...` (read-modify-write) without synchronization.
**Class:** data race. **Tool:** `go run -race` (prints conflicting read/write stacks).
**Fix:** mutex, atomic, or channel-collect.
```go
var mu sync.Mutex
// inside goroutine:
mu.Lock()
total += n * n
mu.Unlock()
```
For a plain accumulator, `atomic.Int64` + `.Add(int64(n*n))` is faster. Best of all: have each goroutine return its square via a channel and sum on one goroutine — no shared state.

## D2 — Goroutine leak

**Wrong:** `ch` is unbuffered. The **loser** goroutine blocks forever on `ch <- ...` because only one receive happens. It leaks (plus whatever `a`/`b` hold onto).
**Class:** goroutine leak. **Tool:** `go.uber.org/goleak` in tests; pprof goroutine profile shows one stuck on chan send.
**Fix:** buffer the channel so both sends always complete:
```go
ch := make(chan int, 2) // both goroutines can send without a second receiver
```
Or give each goroutine a context and select on `ctx.Done()` for the send.

## D3 — Two bugs: WaitGroup.Add race + slice data race

**Bug 1:** `wg.Add(1)` is called *inside* the goroutine, so `wg.Wait()` may run before any `Add` — it returns immediately and you race the workers (often returns empty). `Add` must happen **before** `go`.
**Bug 2:** concurrent `append` to `results` from many goroutines is a data race.
**Tool:** `-race` catches bug 2; bug 1 shows as flaky/empty output and is caught by reasoning (and sometimes `-race`).
**Fix:**
```go
func fetchAll(urls []string) []string {
    var wg sync.WaitGroup
    results := make([]string, len(urls)) // index writes, no shared append
    for i, u := range urls {
        wg.Add(1)                // BEFORE the goroutine
        go func(i int, u string) {
            defer wg.Done()
            results[i] = fetch(u) // distinct index → no lock needed
        }(i, u)
    }
    wg.Wait()
    return results
}
```
Writing distinct indices of a preallocated slice is race-free and also preserves order — a nice senior touch.

## D4 — Lock (and struct) copied by value receiver

**Prints:** garbage < 100, and each `Inc` locks a **copy**. `func (c Counter)` takes the receiver by value, so `c.mu` and `c.count` are copies; the increment is lost and you're copying a `sync.Mutex` (illegal to copy after use).
**Tool:** `go vet` flags "Inc passes lock by value: Counter contains sync.Mutex" — before you ever run it.
**Fix:** pointer receiver:
```go
func (c *Counter) Inc() { c.mu.Lock(); defer c.mu.Unlock(); c.count++ }
```
And call via a pointer: `c := &Counter{}`. Rule: never copy a type containing a `sync.Mutex`.

## D5 — Closing a channel multiple times → panic

**With three inputs:** the first input to drain calls `close(out)`; the other two then `out <- v` on a closed channel → **panic: send on closed channel** (and a second `close` would also panic).
**Class:** close semantics. **Fix:** one closer after all inputs drain, via WaitGroup:
```go
func merge(chans []<-chan int) <-chan int {
    out := make(chan int)
    var wg sync.WaitGroup
    wg.Add(len(chans))
    for _, c := range chans {
        go func(c <-chan int) {
            defer wg.Done()
            for v := range c {
                out <- v
            }
        }(c)
    }
    go func() { wg.Wait(); close(out) }() // exactly one close, after all done
    return out
}
```
The rule again: the channel is closed once, by a coordinator, only after every sender is finished.

## D6 — Busy-wait (CPU spin)

**Correct but bad:** the `select` has a `default`, so when `check()` is false and ctx isn't done, the loop spins as fast as the CPU allows — 100% core usage, no backoff.
**Fix:** add a ticker so it polls at an interval and blocks between polls:
```go
func poll(ctx context.Context, check func() bool) bool {
    t := time.NewTicker(50 * time.Millisecond)
    defer t.Stop()
    for {
        if check() {
            return true
        }
        select {
        case <-ctx.Done():
            return false
        case <-t.C: // blocks here instead of spinning
        }
    }
}
```
Interviewers care that you notice CPU-burning loops. Removing `default` turns the spin into a proper block.

## D7 — Closed channel makes `select` spin (and process zero jobs)

**Subtle bug:** a receive from a **closed** channel returns immediately with the zero value, `ok == false`. So after `jobs` closes, `case job := <-jobs:` fires forever with `job == 0`, calling `process(0)` in a tight loop — busy-spin plus bogus work.
**Fix:** detect the close and stop, and nil out the channel so its case can't be selected:
```go
func worker(ctx context.Context, jobs <-chan int) {
    for {
        select {
        case job, ok := <-jobs:
            if !ok {
                return // channel closed & drained
            }
            process(job)
        case <-ctx.Done():
            return
        }
    }
}
```
The `, ok` idiom on a channel receive inside `select` is the tell that you understand closed-channel semantics.

---

## C1 — Solution: bounded fetcher, ordered, cancel on first error

```go
import "golang.org/x/sync/errgroup"

func FetchAll(ctx context.Context, urls []string, maxConcurrency int) ([]string, error) {
    results := make([]string, len(urls)) // index-addressed → order preserved, no lock
    g, ctx := errgroup.WithContext(ctx)  // ctx cancels on first error
    g.SetLimit(maxConcurrency)           // bound in-flight fetches

    for i, u := range urls {
        i, u := i, u // pre-1.22 safety
        g.Go(func() error {
            body, err := fetch(ctx, u) // fetch must honor ctx for early cancel
            if err != nil {
                return fmt.Errorf("fetch %s: %w", u, err)
            }
            results[i] = body // distinct index, no synchronization needed
            return nil
        })
    }

    if err := g.Wait(); err != nil {
        return nil, err
    }
    return results, nil
}
```
Talking points: `SetLimit` bounds concurrency; writing distinct indices gives order for free without a mutex; `errgroup.WithContext` cancels the shared ctx on first error so in-flight `fetch` calls unwind (assuming `fetch` respects ctx); `g.Wait` returns the first error.

## C2 — Solution: order-preserving parallel map

The trick: carry the **index** with each job so results can be placed back in order regardless of finish order.

```go
func ParallelMap(ctx context.Context, in []int, workers int, fn func(int) int) []int {
    type job struct {
        idx int
        val int
    }
    out := make([]int, len(in))

    jobCh := make(chan job)
    var wg sync.WaitGroup
    for w := 0; w < workers; w++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for j := range jobCh {
                out[j.idx] = fn(j.val) // distinct index → race-free write
            }
        }()
    }

    // Feeder: stops early on cancellation.
    go func() {
        defer close(jobCh)
        for i, v := range in {
            select {
            case jobCh <- job{idx: i, val: v}:
            case <-ctx.Done():
                return
            }
        }
    }()

    wg.Wait()
    return out
}
```
Why no mutex on `out`: each worker writes a unique index, so there's no overlapping memory access — the classic way to "share" a slice safely. Order is preserved because position is determined by `idx`, not by completion time. If cancelled mid-run, unfilled slots stay at their zero value (mention you'd return a partial-result signal or error if the spec required it).

## C3 — Solution: scatter-gather, first success wins

```go
func QueryReplicas(
    ctx context.Context,
    replicas []string,
    query func(ctx context.Context, replica, q string) (string, error),
    q string,
) (string, error) {
    ctx, cancel := context.WithCancel(ctx)
    defer cancel() // ensures every losing goroutine is unblocked on return

    type res struct {
        val string
        err error
    }
    // Buffered to len(replicas): every goroutine can send and exit even if
    // nobody reads its result (the winner already returned). Prevents leaks.
    resCh := make(chan res, len(replicas))

    for _, r := range replicas {
        r := r
        go func() {
            val, err := query(ctx, r, q)
            resCh <- res{val, err}
        }()
    }

    var errs []error
    for i := 0; i < len(replicas); i++ {
        select {
        case <-ctx.Done():
            return "", ctx.Err()
        case r := <-resCh:
            if r.err == nil {
                return r.val, nil // first success; defer cancel() stops the rest
            }
            errs = append(errs, r.err)
        }
    }
    return "", errors.Join(errs...) // all failed
}
```
Two senior details to say aloud: (1) `resCh` is **buffered to `len(replicas)`** so losing goroutines never block on send after the winner returns — that's what prevents the leak; (2) `defer cancel()` cancels the shared ctx the instant we return, so in-flight `query` calls that respect ctx unwind immediately. `errors.Join` gives the caller every failure when all replicas are down.

---

## Self-scoring rubric

For each solution, did you (without prompting):
- Bound concurrency?
- Handle context cancellation at every blocking point?
- Avoid shared-state races (index writes or mutex)?
- Guarantee no goroutine leaks (buffered channels / ctx exit paths)?
- Propagate/aggregate errors correctly (`%w`, `errors.Join`, errgroup)?

Missing any of these is exactly the gap between "mid" and "senior" in these rounds. Drill until all five are automatic.
