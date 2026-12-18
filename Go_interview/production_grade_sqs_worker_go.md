# Production-Grade SQS Worker Pool in Go

A production-oriented example of an Amazon SQS consumer in Go that:

- Reads messages concurrently
- Uses a fixed number of workers
- Applies backpressure with bounded channels
- Uses `context.Context` for cancellation
- Uses long polling
- Handles processing retries with exponential backoff + jitter
- Extends SQS visibility timeouts while processing
- Deletes messages only after successful processing
- Sends processing results through a result channel
- Supports graceful shutdown
- Explains DLQs, idempotency, observability, batching, and autoscaling

The design is intended to demonstrate the kinds of reliability and concurrency considerations expected in production systems and SDE2-level interviews.

---

## 1. High-Level Architecture

```text
                         ┌──────────────────────┐
                         │       Amazon SQS     │
                         └──────────┬───────────┘
                                    │
                              Long Poll
                                    │
                         ┌──────────▼───────────┐
                         │    SQS Receiver      │
                         │  bounded prefetch    │
                         └──────────┬───────────┘
                                    │
                              jobs channel
                                    │
              ┌─────────────────────┼─────────────────────┐
              │                     │                     │
        ┌─────▼─────┐         ┌─────▼─────┐        ┌─────▼─────┐
        │ Worker 1  │         │ Worker 2  │  ...   │ Worker N  │
        └─────┬─────┘         └─────┬─────┘        └─────┬─────┘
              │                     │                     │
              └─────────────────────┼─────────────────────┘
                                    │
                              result channel
                                    │
                         ┌──────────▼──────────┐
                         │ Result / downstream │
                         └─────────────────────┘
```

The important separation is:

- **Receiver**: responsible for fetching messages from SQS.
- **Jobs channel**: provides a bounded buffer and backpressure.
- **Workers**: process messages concurrently.
- **Result channel**: publishes processing results to downstream code.
- **SQS acknowledgement**: happens by deleting the message after successful processing.

---

# 2. Complete Example

The following is a single-file example. In a real project, split it into packages such as `consumer`, `processor`, `config`, and `observability`.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"math/rand"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

const (
	numWorkers = 10

	// Number of messages requested from SQS per ReceiveMessage.
	batchSize = 10

	// Long polling.
	waitTime = 20 * time.Second

	// Initial visibility timeout.
	visibilityTimeout = 60 * time.Second

	// Extend visibility before it gets close to expiry.
	visibilityHeartbeat = 20 * time.Second

	// Processing retries inside the worker.
	maxProcessRetries = 3

	// Retry backoff.
	initialBackoff = 500 * time.Millisecond
	maxBackoff     = 10 * time.Second
)

type Processor interface {
	Process(ctx context.Context, body string) (string, error)
}

type Message struct {
	ID            string
	Body          string
	ReceiptHandle string
}

type Result struct {
	MessageID string
	Value     string
	Err       error
}

type WorkerPool struct {
	sqs      *sqs.Client
	queueURL string

	processor Processor

	workers int

	jobs    chan Message
	results chan Result

	logger *slog.Logger
}

func NewWorkerPool(
	sqsClient *sqs.Client,
	queueURL string,
	processor Processor,
	workers int,
) *WorkerPool {
	return &WorkerPool{
		sqs:       sqsClient,
		queueURL:  queueURL,
		processor: processor,
		workers:   workers,

		// Bounded queue is important.
		//
		// Don't allow the receiver to continuously pull messages
		// if workers cannot keep up.
		jobs: make(chan Message, workers*2),

		results: make(chan Result, workers*2),

		logger: slog.Default(),
	}
}

func (p *WorkerPool) Run(ctx context.Context) error {
	var wg sync.WaitGroup

	// Start workers.
	for i := 0; i < p.workers; i++ {
		workerID := i + 1

		wg.Add(1)

		go func() {
			defer wg.Done()

			p.worker(ctx, workerID)
		}()
	}

	// Start receiver.
	wg.Add(1)

	go func() {
		defer wg.Done()

		p.receiver(ctx)
	}()

	// Wait until all workers and receiver finish.
	wg.Wait()

	// Close results only after every worker has stopped.
	close(p.results)

	return nil
}

func (p *WorkerPool) receiver(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		output, err := p.receiveMessages(ctx)

		if err != nil {
			if ctx.Err() != nil {
				return
			}

			p.logger.Error(
				"SQS ReceiveMessage failed",
				"error", err,
			)

			// Don't hammer SQS during an outage.
			if !sleepContext(ctx, time.Second) {
				return
			}

			continue
		}

		for _, msg := range output.Messages {
			if msg.Body == nil ||
				msg.MessageId == nil ||
				msg.ReceiptHandle == nil {
				continue
			}

			job := Message{
				ID:            *msg.MessageId,
				Body:          *msg.Body,
				ReceiptHandle: *msg.ReceiptHandle,
			}

			// Backpressure happens here.
			select {
			case p.jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (p *WorkerPool) receiveMessages(
	ctx context.Context,
) (*sqs.ReceiveMessageOutput, error) {
	return p.sqs.ReceiveMessage(
		ctx,
		&sqs.ReceiveMessageInput{
			QueueUrl: aws.String(p.queueURL),

			// Receive up to 10 messages.
			MaxNumberOfMessages: batchSize,

			// Long polling.
			WaitTimeSeconds: int32(waitTime.Seconds()),

			// Initial visibility timeout.
			VisibilityTimeout: int32(
				visibilityTimeout.Seconds(),
			),

			AttributeNames: []sqstypes.QueueAttributeName{
				sqstypes.QueueAttributeNameAll,
			},
		},
	)
}

func (p *WorkerPool) worker(
	ctx context.Context,
	workerID int,
) {
	p.logger.Info(
		"worker started",
		"worker_id", workerID,
	)

	defer p.logger.Info(
		"worker stopped",
		"worker_id", workerID,
	)

	for {
		select {
		case <-ctx.Done():
			return

		case msg, ok := <-p.jobs:
			if !ok {
				return
			}

			result := p.processMessage(
				ctx,
				msg,
				workerID,
			)

			// Send result downstream.
			select {
			case p.results <- result:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (p *WorkerPool) processMessage(
	parentCtx context.Context,
	msg Message,
	workerID int,
) Result {
	p.logger.Info(
		"processing message",
		"worker_id", workerID,
		"message_id", msg.ID,
	)

	// Create a child context for this message.
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Start visibility heartbeat.
	heartbeatDone := make(chan struct{})

	go func() {
		p.visibilityHeartbeat(
			ctx,
			msg,
			heartbeatDone,
		)
	}()

	defer close(heartbeatDone)

	var (
		value string
		err   error
	)

	for attempt := 1; attempt <= maxProcessRetries; attempt++ {
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}

		value, err = p.processor.Process(
			ctx,
			msg.Body,
		)

		if err == nil {
			break
		}

		p.logger.Warn(
			"message processing failed",
			"message_id", msg.ID,
			"worker_id", workerID,
			"attempt", attempt,
			"error", err,
		)

		if attempt == maxProcessRetries {
			break
		}

		delay := exponentialBackoff(attempt)

		if !sleepContext(ctx, delay) {
			err = ctx.Err()
			break
		}
	}

	// Processing failed.
	//
	// IMPORTANT:
	// We intentionally DO NOT delete the SQS message.
	//
	// Once visibility expires, SQS will make it available again.
	if err != nil {
		p.logger.Error(
			"message permanently failed for this attempt",
			"message_id", msg.ID,
			"error", err,
		)

		return Result{
			MessageID: msg.ID,
			Err:       err,
		}
	}

	// Processing succeeded.
	if err := p.deleteMessage(
		ctx,
		msg.ReceiptHandle,
	); err != nil {
		// Processing succeeded but deletion failed.
		//
		// SQS may redeliver the message.
		//
		// Therefore processing MUST be idempotent.
		p.logger.Error(
			"failed to delete SQS message",
			"message_id", msg.ID,
			"error", err,
		)

		return Result{
			MessageID: msg.ID,
			Value:     value,
			Err: fmt.Errorf(
				"delete message: %w",
				err,
			),
		}
	}

	p.logger.Info(
		"message processed successfully",
		"message_id", msg.ID,
		"worker_id", workerID,
	)

	return Result{
		MessageID: msg.ID,
		Value:     value,
	}
}

func (p *WorkerPool) visibilityHeartbeat(
	ctx context.Context,
	msg Message,
	done <-chan struct{},
) {
	ticker := time.NewTicker(visibilityHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			err := p.extendVisibility(ctx, msg)

			if err != nil {
				p.logger.Error(
					"failed to extend visibility timeout",
					"message_id", msg.ID,
					"error", err,
				)
			}

		case <-done:
			return

		case <-ctx.Done():
			return
		}
	}
}

func (p *WorkerPool) extendVisibility(
	ctx context.Context,
	msg Message,
) error {
	_, err := p.sqs.ChangeMessageVisibility(
		ctx,
		&sqs.ChangeMessageVisibilityInput{
			QueueUrl: aws.String(p.queueURL),

			ReceiptHandle: aws.String(
				msg.ReceiptHandle,
			),

			VisibilityTimeout: int32(
				visibilityTimeout.Seconds(),
			),
		},
	)

	return err
}

func (p *WorkerPool) deleteMessage(
	ctx context.Context,
	receiptHandle string,
) error {
	_, err := p.sqs.DeleteMessage(
		ctx,
		&sqs.DeleteMessageInput{
			QueueUrl: aws.String(p.queueURL),

			ReceiptHandle: aws.String(
				receiptHandle,
			),
		},
	)

	return err
}

func exponentialBackoff(attempt int) time.Duration {
	backoff := initialBackoff

	for i := 1; i < attempt; i++ {
		backoff *= 2

		if backoff >= maxBackoff {
			backoff = maxBackoff
			break
		}
	}

	// Full jitter.
	jitter := time.Duration(
		rand.Int63n(int64(backoff)),
	)

	return jitter
}

func sleepContext(
	ctx context.Context,
	duration time.Duration,
) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true

	case <-ctx.Done():
		return false
	}
}

func consumeResults(
	ctx context.Context,
	results <-chan Result,
) {
	for {
		select {
		case <-ctx.Done():
			return

		case result, ok := <-results:
			if !ok {
				return
			}

			if result.Err != nil {
				log.Printf(
					"message failed: id=%s error=%v",
					result.MessageID,
					result.Err,
				)

				continue
			}

			log.Printf(
				"result: id=%s value=%s",
				result.MessageID,
				result.Value,
			)
		}
	}
}

type OrderProcessor struct{}

func (p *OrderProcessor) Process(
	ctx context.Context,
	body string,
) (string, error) {
	// Simulate DB/API calls.
	select {
	case <-time.After(2 * time.Second):
		return "order processed: " + body, nil

	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func main() {
	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	// In real code:
	//
	// cfg, err := config.LoadDefaultConfig(ctx)
	// if err != nil {
	//     log.Fatal(err)
	// }
	//
	// sqsClient := sqs.NewFromConfig(cfg)

	var sqsClient *sqs.Client

	processor := &OrderProcessor{}

	pool := NewWorkerPool(
		sqsClient,
		"https://sqs.us-east-1.amazonaws.com/123456789/orders",
		processor,
		numWorkers,
	)

	go func() {
		if err := pool.Run(ctx); err != nil {
			log.Printf(
				"worker pool stopped: %v",
				err,
			)
		}
	}()

	// In a real service, consume results:
	//
	// consumeResults(ctx, pool.results)

	<-ctx.Done()

	log.Println("shutdown signal received")

	// Context cancellation causes:
	//
	// receiver  -> stop receiving
	// workers   -> stop taking new jobs
	// processors -> cancel
	// heartbeat -> stop
	//
	// Messages that weren't successfully deleted
	// eventually become visible again in SQS.
}
```

---

# 3. Why the Architecture Is Designed This Way

## Fixed Worker Pool

Suppose:

```text
workers = 10
```

Then at most 10 messages are actively processed at a time.

```text
SQS
 │
 ├── message
 ├── message
 ├── message
 └── ...
       │
       ▼
 jobs channel
       │
       ├── Worker 1
       ├── Worker 2
       ├── ...
       └── Worker 10
```

This is much safer than:

```go
for _, message := range messages {
    go process(message)
}
```

because the latter can create an unbounded number of goroutines under heavy load.

---

# 4. Bounded Jobs Channel and Backpressure

The worker pool uses:

```go
jobs: make(chan Message, workers*2)
```

If there are 10 workers:

```text
10 active workers
+
20 buffered messages
```

The receiver cannot endlessly pull messages from SQS.

Once the channel is full:

```text
SQS
 │
 ▼
Receiver
 │
 ▼
jobs channel
 │
 │ FULL
 X
```

The receiver blocks until workers consume messages.

This provides **backpressure**.

Without a bounded queue, a consumer could pull a large number of messages into memory while processing is slower than consumption.

---

# 5. Long Polling

The receiver uses:

```go
WaitTimeSeconds: 20
```

Instead of repeatedly doing:

```text
ReceiveMessage
ReceiveMessage
ReceiveMessage
ReceiveMessage
...
```

when the queue is empty, SQS can wait for messages.

This:

- Reduces empty polling requests
- Reduces API traffic
- Reduces CPU/network overhead
- Usually improves efficiency

The SQS long-polling maximum is 20 seconds.

---

# 6. SQS Visibility Timeout

One of the most important SQS concepts is that receiving a message does **not** delete it.

The lifecycle is:

```text
ReceiveMessage
      │
      ▼
Message becomes temporarily invisible
      │
      ▼
Worker processes message
      │
      ▼
DeleteMessage
      │
      ▼
Message permanently removed
```

Suppose:

```text
visibility timeout = 60 seconds
processing time = 90 seconds
```

Then:

```text
0s                         60s                  90s
│                           │                    │
Worker ───── processing ────┼────────────────────┤
                            │
                            ▼
                       Message visible
                            │
                            ▼
                       Worker B receives it
```

Now two workers can process the same message.

---

# 7. Visibility Heartbeat

The example periodically calls:

```go
ChangeMessageVisibility
```

Conceptually:

```text
Initial visibility = 60 seconds

0s    Receive
20s   Extend → +60s
40s   Extend → +60s
60s   Extend → +60s
80s   Extend → +60s
...
```

The heartbeat interval should generally be comfortably smaller than the visibility timeout.

A common strategy is approximately:

```text
heartbeat interval = visibility timeout / 3
```

For example:

```text
visibility = 60s
heartbeat  = 20s
```

This is especially useful when processing time is unpredictable.

---

# 8. Delete Only After Successful Processing

The worker follows:

```text
Receive
   │
   ▼
Process
   │
   ├──── failure ────> don't delete
   │                         │
   │                         ▼
   │                    visibility expires
   │                         │
   │                         ▼
   │                    SQS redelivery
   │
   └──── success ────> DeleteMessage
```

This is fundamental to the reliability model.

---

# 9. At-Least-Once Delivery

SQS consumers should assume messages can be delivered more than once.

For example:

```text
Worker
  │
  ├── Process payment
  │
  ├── Success
  │
  └── DeleteMessage
          │
          └── network failure
```

The message may become visible again.

Then:

```text
Worker 2
  │
  └── Process payment again
```

Therefore:

> **The business operation must be idempotent.**

---

# 10. Idempotency

A useful event format is:

```json
{
    "event_id": "evt_123",
    "order_id": "order_456",
    "type": "PAYMENT_COMPLETED"
}
```

You can maintain an idempotency table:

```sql
CREATE TABLE processed_events (
    event_id     TEXT PRIMARY KEY,
    processed_at TIMESTAMP NOT NULL
);
```

Then:

```text
BEGIN

INSERT event_id

    │
    ├── inserted
    │      │
    │      ▼
    │   process business operation
    │
    └── already exists
           │
           ▼
       return success

COMMIT
```

The important property is:

```text
same event
   +
same event_id
   =
same business effect
```

This protects against duplicate delivery and failed acknowledgements.

---

# 11. Local Retries

The worker performs a small number of local retries:

```text
attempt 1
    │
    └── failure
         │
         ▼
    backoff + jitter
         │
         ▼
attempt 2
    │
    └── failure
         │
         ▼
    backoff + jitter
         │
         ▼
attempt 3
```

After local retries are exhausted, the message is not deleted.

SQS then handles subsequent delivery attempts.

A good overall architecture is:

```text
Transient failure
       │
       ▼
2-3 local retries
       │
       ▼
still failing
       │
       ▼
don't delete
       │
       ▼
SQS redelivery
       │
       ▼
maxReceiveCount
       │
       ▼
DLQ
```

---

# 12. Exponential Backoff + Jitter

Avoid:

```go
time.Sleep(time.Second)
```

for every retry.

If 1,000 workers fail simultaneously, they may all retry simultaneously.

That creates a retry storm:

```text
1000 workers
     │
     ▼
retry at 1s
     │
     ▼
1000 requests
     │
     ▼
downstream system overloaded
     │
     ▼
more failures
```

Instead use exponential backoff:

```text
attempt 1 → ~500ms
attempt 2 → ~1s
attempt 3 → ~2s
```

and add jitter:

```text
worker 1 → 340ms
worker 2 → 721ms
worker 3 → 190ms
worker 4 → 914ms
...
```

This spreads requests over time and reduces synchronized retries.

---

# 13. Context Cancellation

Every important operation should accept:

```go
context.Context
```

For example:

```go
func (p *OrderProcessor) Process(
    ctx context.Context,
    body string,
) (string, error)
```

This allows cancellation to propagate:

```text
SIGTERM
   │
   ▼
root context canceled
   │
   ├── receiver stops
   ├── workers stop taking new work
   ├── processor calls cancel
   ├── HTTP requests cancel
   ├── DB calls cancel
   └── visibility heartbeat stops
```

Avoid:

```go
time.Sleep(10 * time.Second)
```

inside cancellable code.

Use:

```go
select {
case <-timer.C:
    // continue
case <-ctx.Done():
    // cancel immediately
}
```

---

# 14. Graceful Shutdown

A production service should behave roughly like:

```text
SIGTERM
   │
   ▼
stop receiving new messages
   │
   ▼
existing workers finish/cancel
   │
   ▼
successful work gets acknowledged
   │
   ▼
process exits
```

Not:

```text
SIGTERM
   │
   ▼
os.Exit(0)
   │
   ▼
in-flight messages lost
```

In Kubernetes, the application should have a termination grace period long enough for normal in-flight processing to complete.

---

# 15. Result Channel

The result channel is separate from the SQS acknowledgement mechanism:

```go
type Result struct {
    MessageID string
    Value     string
    Err       error
}
```

Workers send:

```go
p.results <- result
```

A downstream component can consume:

```go
consumeResults(ctx, pool.results)
```

The result channel is buffered:

```go
results: make(chan Result, workers*2)
```

This prevents workers from immediately blocking when the result consumer is briefly slower.

However, the result channel should still be bounded. An unbounded queue can eventually become a memory problem.

---

# 16. Batch Receive

SQS supports receiving multiple messages in one call:

```go
MaxNumberOfMessages: 10
```

This is generally more efficient than:

```text
Receive
Receive
Receive
Receive
...
```

Instead:

```text
Receive
   │
   ├── message 1
   ├── message 2
   ├── ...
   └── message 10
```

The receiver then feeds those messages into the bounded jobs channel.

---

# 17. Batch Delete

For very high throughput, individual:

```go
DeleteMessage()
```

calls can become expensive in terms of API traffic.

A production implementation can accumulate successful messages and use:

```text
DeleteMessageBatch
```

For example:

```text
10 successful messages
        │
        ▼
DeleteMessageBatch
        │
        ▼
1 SQS API call
```

SQS batch APIs operate on batches of up to 10 messages.

For a high-throughput service, batching acknowledgements can significantly reduce API calls.

---

# 18. Dead Letter Queue

A message that continuously fails is sometimes called a **poison message**.

Without a DLQ:

```text
message
  ↓
fail
  ↓
retry
  ↓
fail
  ↓
retry
  ↓
fail
  ↓
retry
  ↓
...
```

This can consume worker capacity indefinitely.

Instead configure:

```text
Main Queue
    │
    │ maxReceiveCount
    ▼
Dead Letter Queue
```

For example:

```text
maxReceiveCount = 5
```

Conceptually:

```text
Attempt 1 → fail
Attempt 2 → fail
Attempt 3 → fail
Attempt 4 → fail
Attempt 5 → fail
                │
                ▼
               DLQ
```

The DLQ can then be inspected, alerted on, and potentially replayed after fixing the underlying issue.

---

# 19. Observability

A production worker should expose metrics rather than relying only on logs.

Useful metrics include:

```text
sqs_messages_received_total
sqs_messages_processed_total
sqs_messages_failed_total
sqs_messages_deleted_total
sqs_visibility_extensions_total

worker_active
worker_busy
worker_idle

processing_duration_seconds
receive_duration_seconds

retry_count
```

Also monitor SQS queue metrics such as:

```text
ApproximateNumberOfMessagesVisible
ApproximateNumberOfMessagesNotVisible
```

A useful operational signal is:

```text
queue depth increasing
        +
processing rate not increasing
        =
consumers can't keep up
```

---

# 20. Structured Logging

Instead of:

```go
log.Println("failed")
```

use structured logs:

```go
logger.Error(
    "message processing failed",
    "message_id", messageID,
    "worker_id", workerID,
    "attempt", attempt,
    "error", err,
)
```

This allows centralized log systems to query:

```text
message_id = evt_123
worker_id = 7
attempt >= 2
```

without parsing arbitrary strings.

---

# 21. Distributed Tracing

For a larger microservice system, propagate a trace context from the producer into the SQS message.

Conceptually:

```text
API request
    │
    ▼
Order Service
    │
    ▼
SQS
    │
    ▼
Worker
    │
    ├── DB
    ├── Redis
    └── Payment Service
```

A trace should allow you to follow the operation across those boundaries.

This is especially useful when processing latency is high or failures occur downstream.

---

# 22. Protecting Downstream Dependencies

Suppose you have:

```text
100 workers
```

and every worker calls PostgreSQL.

You might accidentally turn:

```text
SQS → worker pool
```

into:

```text
SQS
 ↓
100 workers
 ↓
100 concurrent DB requests
 ↓
PostgreSQL overloaded
```

Therefore concurrency should be bounded at the system level.

For example:

```text
SQS workers = 50

DB connection pool = 20
```

The worker pool controls application concurrency while the DB pool controls database concurrency.

You can also use:

- Semaphores
- Connection pool limits
- Rate limiters
- Circuit breakers
- Timeouts
- Bulkheads

---

# 23. Worker Pool vs Goroutine Per Message

Avoid:

```go
for {
    msg := receive()

    go process(msg)
}
```

because the number of goroutines can grow with queue traffic.

Prefer:

```text
Receiver
   │
   ▼
bounded jobs channel
   │
   ├── worker 1
   ├── worker 2
   ├── worker 3
   └── worker N
```

Then:

```text
max active processing = N
```

This gives predictable resource usage.

---

# 24. Scaling Horizontally

You don't necessarily need hundreds of workers in one process.

You can scale instances/pods:

```text
                 SQS
                  │
       ┌──────────┼──────────┐
       │          │          │
       ▼          ▼          ▼
     Pod 1      Pod 2      Pod 3
     10 workers 10 workers 10 workers
```

Total concurrency:

```text
3 pods × 10 workers = 30
```

This is usually easier to operate than creating a huge worker pool in one process.

---

# 25. Autoscaling

A production service can scale based on queue depth.

Conceptually:

```text
                  SQS
                   │
                   ▼
              queue depth
                   │
          ┌────────┴────────┐
          │                 │
      low depth         high depth
          │                 │
          ▼                 ▼
       2 pods             20 pods
```

A Kubernetes environment can use a mechanism such as KEDA to scale consumers based on SQS metrics.

---

# 26. Visibility Timeout vs Processing Timeout

There are several different timeouts and they should not be confused.

### Processing timeout

How long you're willing to let the business operation run.

```text
processor timeout = 30s
```

### Visibility timeout

How long SQS hides the message from other consumers.

```text
visibility timeout = 60s
```

### SQS long-poll timeout

How long `ReceiveMessage` waits for a message.

```text
long poll = 20s
```

A reasonable relationship might be:

```text
long poll       = 20s

normal process  = < 30s

initial visible = 60s

heartbeat       = 20s
```

The exact values depend on the workload.

---

# 27. A More Complete Production Architecture

For a serious production service, the architecture becomes:

```text
                           ┌──────────────────┐
                           │      SQS         │
                           └────────┬─────────┘
                                    │
                             Long polling
                                    │
                                    ▼
                       ┌────────────────────────┐
                       │     SQS Receiver       │
                       │                        │
                       │ MaxNumber = 10         │
                       │ WaitTime = 20s         │
                       └────────────┬───────────┘
                                    │
                           bounded jobs channel
                                    │
                  ┌─────────────────┼─────────────────┐
                  │                 │                 │
                  ▼                 ▼                 ▼
              Worker 1          Worker 2          Worker N
                  │                 │                 │
                  └─────────────────┼─────────────────┘
                                    │
                           ┌────────▼────────┐
                           │    Processor    │
                           │                 │
                           │ DB              │
                           │ Redis           │
                           │ HTTP/gRPC       │
                           └────────┬────────┘
                                    │
                           success / failure
                                    │
                    ┌───────────────┴───────────────┐
                    │                               │
                  success                         failure
                    │                               │
                    ▼                               ▼
             DeleteMessage                    Don't delete
                                                    │
                                                    ▼
                                              SQS redelivery
                                                    │
                                                    ▼
                                             maxReceiveCount
                                                    │
                                                    ▼
                                                   DLQ

             ┌────────────────────────────────────────────┐
             │              Observability                 │
             │                                            │
             │ Metrics + Logs + Traces + Alerts           │
             └────────────────────────────────────────────┘
```

---

# 28. Important SDE2 Interview Concepts

When explaining this architecture in an SDE2 interview, focus on these points.

## 1. Fixed worker pool

Controls concurrency and prevents unbounded goroutine creation.

## 2. Bounded jobs channel

Provides backpressure and protects memory.

## 3. Long polling

Reduces unnecessary SQS polling.

## 4. Batch ReceiveMessage

Improves throughput.

## 5. Context propagation

Allows cancellation and deadlines to propagate through the entire request.

## 6. Exponential backoff + jitter

Prevents synchronized retry storms.

## 7. Visibility heartbeat

Prevents messages from becoming visible while still being processed.

## 8. Delete after success

Provides the acknowledgement semantics.

## 9. At-least-once delivery

Means the processor must be idempotent.

## 10. DLQ

Prevents poison messages from consuming the system forever.

## 11. Graceful shutdown

Stops receiving new work and handles in-flight work safely.

## 12. Observability

Metrics, logs, traces, and alerts are necessary to operate the system.

## 13. Bounded downstream concurrency

Protects databases and other dependencies.

## 14. Horizontal scaling

Allows throughput to increase by adding consumer instances.

## 15. Autoscaling

Allows the system to respond to queue depth and traffic changes.

---

# 29. The Core Mental Model

The most important way to think about SQS consumers is:

```text
                SQS
                 │
                 │ durable buffer
                 ▼
            Worker Pool
                 │
                 │ concurrency control
                 ▼
             Processor
                 │
                 │ business logic
                 ▼
              Success
                 │
                 │ acknowledgement
                 ▼
          DeleteMessage
```

With failures:

```text
             Processor
                 │
              failure
                 │
                 ▼
          local retries
                 │
                 ▼
              failure
                 │
                 ▼
         don't delete
                 │
                 ▼
        visibility expires
                 │
                 ▼
          SQS redelivery
                 │
                 ▼
        maxReceiveCount
                 │
                 ▼
               DLQ
```

And for duplicate delivery:

```text
SQS
 │
 ▼
Message
 │
 ▼
Idempotent processor
 │
 ├── first delivery  → execute operation
 │
 └── duplicate       → detect already processed
```

The key sentence to remember is:

> **SQS is the durable buffer; the worker pool controls concurrency; visibility timeout controls temporary ownership; DeleteMessage is the acknowledgement; DLQ handles poison messages; idempotency protects against duplicates.**

---

# 30. Production Improvements Beyond This Example

The example intentionally keeps the implementation understandable. For a truly production-grade service, consider adding:

- AWS SDK retry configuration
- Explicit per-message processing deadlines
- Typed transient/permanent errors
- Circuit breakers
- Rate limiting
- Bulkheads
- Batch deletes
- Idempotency storage
- OpenTelemetry tracing
- Prometheus metrics
- Structured JSON logging
- Health/readiness endpoints
- Kubernetes graceful termination
- Queue-depth-based autoscaling
- DLQ monitoring and replay tooling
- Configuration validation
- AWS IAM least-privilege policies
- Encryption using AWS KMS where appropriate
- Alerting on queue depth and DLQ growth
- Poison-message detection
- Panic recovery inside workers
- Error classification to avoid retrying permanent errors
- Separate concurrency limits for expensive downstream resources

---

# 31. Recommended Project Structure

For a real Go service, don't keep everything in `main.go`.

A reasonable structure is:

```text
cmd/
  worker/
    main.go

internal/
  consumer/
    consumer.go
    worker.go
    visibility.go
    retry.go

  processor/
    processor.go
    order_processor.go

  sqsclient/
    client.go

  idempotency/
    repository.go

  observability/
    metrics.go
    tracing.go
    logging.go

  config/
    config.go

  models/
    message.go
    result.go

deploy/
  kubernetes/
    deployment.yaml
    service.yaml
```

The main dependency direction should look roughly like:

```text
main
 │
 ├── config
 ├── observability
 ├── sqs client
 ├── idempotency repository
 ├── processor
 └── consumer
```

This makes the consumer independently testable.

---

# 32. Testing Strategy

A production worker should be tested at several levels.

### Unit tests

Test:

- Retry behavior
- Exponential backoff
- Context cancellation
- Visibility heartbeat
- Successful processing
- Failed processing
- Delete failures
- Result publishing

### Integration tests

Test against:

- LocalStack or an AWS test environment
- Real SQS queues in an isolated AWS account/environment
- Real PostgreSQL/Redis where appropriate

### Failure scenarios

Explicitly test:

```text
SQS ReceiveMessage fails
SQS DeleteMessage fails
processor times out
processor returns transient error
processor returns permanent error
visibility extension fails
context is canceled
result consumer is slow
downstream DB becomes unavailable
duplicate message arrives
worker panics
```

The last two are particularly important for production reliability.

---

# 33. Final Takeaway

A simple SQS worker is:

```text
Receive → Process → Delete
```

A production SQS worker is closer to:

```text
              ┌───────────────┐
              │      SQS      │
              └───────┬───────┘
                      │
                long polling
                      │
                      ▼
             ┌────────────────┐
             │ bounded buffer │
             └───────┬────────┘
                     │
              fixed worker pool
                     │
          ┌──────────┼──────────┐
          │          │          │
          ▼          ▼          ▼
       worker      worker      worker
          │          │          │
          └──────────┼──────────┘
                     │
                 processor
                     │
          ┌──────────┴──────────┐
          │                     │
       success                failure
          │                     │
          ▼                     ▼
       delete              retry/backoff
                                  │
                                  ▼
                             redelivery
                                  │
                                  ▼
                                 DLQ

Cross-cutting:
  - context cancellation
  - idempotency
  - visibility heartbeats
  - metrics
  - tracing
  - structured logs
  - rate limiting
  - graceful shutdown
  - autoscaling
```

The goal isn't simply to process messages concurrently. The goal is to build a consumer that remains correct when:

- messages are duplicated,
- processing takes longer than expected,
- dependencies fail,
- SQS calls fail,
- the application is shutting down,
- traffic spikes,
- workers become overloaded,
- messages are permanently invalid,
- and individual components become slow or unavailable.
