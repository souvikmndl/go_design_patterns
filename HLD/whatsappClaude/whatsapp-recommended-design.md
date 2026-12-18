# WhatsApp - Recommended Design (Simplified)

A leaner, opinionated version of the WhatsApp design. Same non-negotiable foundation as the
canonical notes - **durable-before-publish** delivery, WebSockets over an L4 LB, direct pre-signed
media uploads - but with the handful of changes I'd actually make. Every change below says *what*
and, in one line, *why*.

The whole design still rests on one invariant: **a message is durably written before any best-effort
delivery attempt.** Everything else (pub/sub, push, cursors) is just a faster path on top of a store
that already guarantees the message isn't lost.

---

## Architecture

```mermaid
flowchart TB
    subgraph Clients
        P["Phone (may be backgrounded)"]
        L["Laptop"]
    end
    P & L -->|"WebSocket / TLS"| LB["L4 Load Balancer"]
    LB --> CS["Chat Server pool<br/>in-mem socket map"]

    CS <-->|"SUB / PUB channel:userId<br/>(fast path, at-most-once)"| PS["Redis Pub/Sub<br/>(sharded by userId)"]
    CS <-->|"INCR chatSeq (order)<br/>INCR userSeq (gap detect)"| RC["Redis counters"]
    CS --> DDB[("DynamoDB<br/>durable state")]

    CS -->|"enqueue push job<br/>for offline clients"| PW["Push Worker"]
    PW -->|"APNs"| APNS["Apple APNs"]
    PW -->|"FCM"| FCM["Google FCM"]
    APNS -.->|"wake / banner"| P
    FCM -.->|"wake / banner"| P

    CS -->|"presigned URL"| S3[("Blob storage<br/>keyed by content hash")]
    P -.->|"direct PUT/GET"| S3

    subgraph DynamoDB tables
        T1["Chat"]
        T2["ChatParticipant (+GSI userId)"]
        T3["Message (PK chatId, SK ULID, chatSeq)"]
        T4["Inbox (small chats) - per clientId, TTL 30d"]
        T5["ChatCursor (large chats) - per clientId"]
        T6["Clients (+GSI userId, deviceToken)"]
        T7["LastSeen"]
        T8["Attachment (contentHash, refcount)"]
    end
    DDB --- T1 & T2 & T3 & T4 & T5 & T6 & T7 & T8
```

- **L4 LB -> Chat Server pool.** Servers hold WebSocket connections and an in-memory `userId -> socket`
  map. Unchanged - it's the right call.
- **Redis Pub/Sub** routes real-time messages between servers (fast path, at-most-once).
- **Redis counters** mint two different sequence numbers (see change #2).
- **DynamoDB** holds all durable state.
- **Push Worker -> APNs/FCM** wakes offline mobile clients (see change #5).
- **Blob storage** for media, keyed by content hash (see change #6).

---

## The Changes (what + why)

### 1. Client-supplied idempotency key on every send
`sendMessage` now carries a `clientMessageId` (a UUID the client generates). The server dedupes on
`(chatId, clientMessageId)` and returns the original `messageId` on a retry.
**Why:** the network is flaky (that's the whole reason for heartbeats). If a SUCCESS response is
lost, the client retries - and without an idempotency key the server writes a *second* message and
you get duplicate bubbles. Any at-least-once write path needs this.

### 2. Order by a per-chat sequence number, not by timestamp
Two counters, two jobs: a **per-chat `chatSeq`** (`INCR`) is the authoritative ordering key within a
chat; a **per-user `userSeq`** is only for gap detection. Timestamps are kept for display grouping,
not ordering.
**Why:** two messages in one chat can be stamped by two different servers, and even small NTP skew
lets a reply sort *above* the message it answers - which users notice. The design already generates
`chatSeq`, so using it for ordering is nearly free.

### 3. Adaptive fan-out: Inbox for small chats, log + cursor for large ones
Keep the per-recipient **Inbox (fan-out on write)** for small chats. For chats above ~25 members,
switch to a **per-chat message log with a per-device read cursor (fan-out on read)**.

```mermaid
flowchart LR
    M["Message sent to a chat"] --> Q{"chat size > 25?"}
    Q -->|"small chat (typical 1:1)"| SM["fan-out on WRITE<br/>1 Inbox row per recipient device<br/>(fast reconnect, 1 query)"]
    Q -->|"large group"| LG["fan-out on READ<br/>1 append to chat log + per-device cursor<br/>(no write amplification)"]

    classDef small fill:#d3f9d8,stroke:#2b8a3e,color:#000;
    classDef large fill:#d0ebff,stroke:#1971c2,color:#000;
    class SM small;
    class LG large;
```

**Why:** fan-out-on-write means one message becomes one row *per recipient device*. A 100-person,
3-device group turns a single send into ~300 writes plus ~300 deletes. The log-plus-cursor pattern
makes it one append instead. Small chats (the 1:1 majority) keep the cheap single-query reconnect.

### 4. Heartbeat sequence check is the primary recovery path; polling is a rare fallback
Recover dropped real-time messages mainly by piggybacking the current `userSeq` on the heartbeat
`ping` - if the client is behind, it syncs immediately. Demote the periodic `sync` poll to a long,
jittered backstop.
**Why:** the canonical design's "everyone polls every 30s" is ~7M queries/sec of almost-pure waste.
The heartbeat already flows, so gap detection on it costs almost nothing. (If you want replayable
catch-up without hitting DynamoDB, **Redis Streams** is a reasonable swap for plain Pub/Sub - at the
cost of memory and per-key overhead.)

### 5. Push notifications (APNs / FCM) for offline mobile clients
For a recipient device with no live socket, the Chat Server enqueues a push job; a **Push Worker**
delivers it via Apple APNs or Google FCM.

```mermaid
sequenceDiagram
    autonumber
    participant A as Sender
    participant CS as Chat Server
    participant DDB as DynamoDB
    participant PS as Redis Pub/Sub
    participant PW as Push Worker
    participant B as Recipient device

    A->>CS: sendMessage(chatId, text, clientMessageId)
    Note over CS,DDB: dedupe on (chatId, clientMessageId)<br/>assign chatSeq for ordering
    CS->>DDB: write Message + delivery record (durable)
    CS-->>A: SUCCESS(messageId)

    alt recipient device has a live socket
        CS->>PS: PUBLISH channel:userB (fast path)
        PS-->>B: newMessage then ack then clear record
    else device offline (backgrounded / killed)
        CS->>PW: enqueue push(deviceToken)
        PW->>B: APNs/FCM wake or banner
        Note over B: app opens socket, drains<br/>from durable store on reconnect
    else push fails or token stale
        Note over B: message still durable,<br/>delivered on next app open
    end
```

Push is a **wake-up signal, not a delivery mechanism** - it either wakes the app to open a socket and
drain the durable store, or just shows a banner. It never holds the only copy of a message.
**Why:** mobile OSes suspend and kill backgrounded apps, so "the client will reconnect on its own"
often isn't true - there's no live process to reconnect. Push bridges that gap.
**Note on E2E:** since the server can't read encrypted content, the push payload carries generic text
or ciphertext that the app decrypts locally (iOS Notification Service Extension) before rendering the
banner. Collapse bursts into one notification per chat; send chat messages high-priority, never push
for things like "last seen".
**Trade-off:** APNs/FCM are third parties with no delivery guarantee and rotating tokens - fine,
because we never depend on them for correctness, only for notification latency. Isolating them in a
worker keeps that dependency off the hot socket path.

### 6. Content-address media (bring back the hash)
Key blobs in storage by their **content hash (SHA-256)** with a reference count, instead of a unique
key per upload.
**Why:** forwarding is a huge share of media traffic; a viral image should be stored once and
referenced many times, not re-uploaded per send. Cost: you need refcounting to know when it's safe
to expire, which is more complex than a flat 30-day TTL.

### 7. Present pub/sub routing honestly as a trade-off, not a clear winner
Redis Pub/Sub adds a Redis hop to every real-time message and makes a sharded Redis fleet
latency-critical. Direct registry-based routing (per-user server ownership, closer to Discord)
avoids the hop but brings an N x N mesh and rebalance complexity.
**Why:** within a 500ms budget the hop is fine and the elasticity story is simpler, so I'd still pick
pub/sub - but I'd frame it as "big Redis bus vs connection mesh," not settled fact. Interviewers
reward the candidate who names the cost of their own choice.

---

## What I deliberately kept

- **Durable-before-publish** invariant, WebSocket transport, **L4** LB.
- **Per-client** Inbox/cursor granularity (multi-device convergence, and it pays off under E2E).
- **Direct pre-signed** media upload/download - servers never relay bytes.
- 30-day retention via TTL; ack-driven cleanup of delivery records.

## Changes at a glance

| # | Change | One-line reason |
|---|---|---|
| 1 | `clientMessageId` idempotency key | Retries after a lost ack would otherwise duplicate messages |
| 2 | Order by per-chat `chatSeq`, not timestamp | NTP skew across servers misorders replies |
| 3 | Adaptive fan-out (write vs read) | Kills per-device write amplification in big groups |
| 4 | Heartbeat seq as primary recovery | Avoids ~7M qps of wasteful polling |
| 5 | APNs/FCM push for offline clients | Mobile OS kills backgrounded apps; nothing to reconnect |
| 6 | Content-addressed media | Store forwarded/viral media once, not per send |
| 7 | Honest pub/sub-vs-registry framing | Naming the cost of your own choice is a seniority signal |
