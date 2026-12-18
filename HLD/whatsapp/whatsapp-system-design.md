# WhatsApp / Messaging App — System Design Interview Notes

> Staff/senior-level notes for the Hello Interview "Design WhatsApp" problem. The canonical
> write-up states the problems but abstracts away a lot of the *answers* — the schemas, the
> exact API contracts, the sequence numbers, the ordering invariants. This fills those in and
> adds a mock-interview curveball round at the end.

**The one-line framing to open with:** *"1:1 chat is just the N=2 special case of group chat, so
I'll design for groups. The problem splits cleanly into two halves — (a) durably delivering every
message, and (b) delivering it in real time — and almost every deep dive lands in one of those two
buckets."* Saying this up front signals you've seen the shape of the problem.

---

## 1. Requirements

```mermaid
mindmap
  root((WhatsApp<br/>Messaging))
    Functional (above the line)
      Group chats
        2 to 100 participants
        1:1 is the N=2 special case
      Send / receive messages
      Offline delivery
        stored up to 30 days
      Send / receive media
    Non-Functional
      Low latency delivery
        under 500ms
      Guaranteed delivery
        no lost messages
      Billions of users
        ~200M concurrent
      Minimal server retention
        delete once delivered
      Fault tolerant
    Below the line (out of scope)
      Audio / video calling
      Business messaging
      Registration / profile mgmt
      Exhaustive security
      Spam / scraping prevention
```

### Functional (above the line)

1. **Group chats, 2-100 participants.** 1:1 is the degenerate case. The 100 cap is load-bearing - it
   kills the "celebrity/fan-out" problem before it starts and lets us make partitioning choices we
   couldn't at Slack/Discord scale.
2. **Send / receive messages.**
3. **Offline delivery** - a user offline for up to 30 days still gets everything on reconnect.
4. **Send / receive media** (images, video, docs).

### Non-Functional -> and the deep dive each one forces

| NFR | Target | Drives which deep dive |
|---|---|---|
| Low-latency delivery | < 500ms p99 end-to-end | Real-time routing -> **Redis Pub/Sub** (DD1) |
| Guaranteed delivery | zero lost messages | **Inbox + ack**, durable-before-publish invariant (HLD-3, DD4) |
| Scale | billions of users, ~200M concurrent | **Connection routing / horizontal scale** (DD1) |
| Minimal server retention | delete once delivered | **TTL + ack-driven Inbox cleanup** (HLD-3) |
| Fault tolerance | survive single-component loss | **Heartbeats, reconnect, re-sync** (DD3, DD4) |

### Below the line (out of scope - say them, then move on)

Audio/video calling, business messaging, registration & profile management, exhaustive E2E
security, spam/scraping prevention. Naming these earns "product thinking" points cheaply; don't
spend more than ten seconds here.

### Back-of-envelope (compute *just in time*, not up front)

- 1B total users, ~200M concurrent connections.
- ~20 messages/user/day x 200M active ~= **4B msgs/day ~= ~40-50K msgs/sec** average; call it
  ~100K writes/sec at peak once you count group fan-out (Message + one Inbox row per recipient).
  -> comfortably within DynamoDB with `userId`/`clientId` as partition key.
- WhatsApp famously ran **1-2M connections per host**, so 200M concurrent implies **~100-200 chat
  servers** just for connections. That number is what makes an N x N server mesh painful and pushes
  us toward Pub/Sub in DD1.

---

## 2. Core Entities & Schemas

The nouns: **User, Client (device), Chat, Message** - plus an **Inbox** (delivery queue) and a
**LastSeen** table that fall out of the requirements.

```mermaid
erDiagram
    USER ||--o{ CLIENT : "has 1-3 devices"
    USER ||--o{ CHAT_PARTICIPANT : "member of"
    CHAT ||--o{ CHAT_PARTICIPANT : "has 2-100"
    CHAT ||--o{ MESSAGE : "contains"
    CLIENT ||--o{ INBOX : "has pending"
    MESSAGE ||--o{ INBOX : "queued as"

    USER {
        string userId PK
        string phoneNumber
        string displayName
    }
    CLIENT {
        string clientId PK
        string userId FK
        string deviceType
    }
    CHAT {
        string chatId PK
        string name
        json metadata
    }
    CHAT_PARTICIPANT {
        string chatId PK "partition key"
        string participantId FK "sort key"
        timestamp joinedAt
    }
    MESSAGE {
        string chatId PK "partition key"
        ulid messageId FK "sort key"
        string creatorId
        string contents
        string attachmentUrl
        timestamp serverTs
        long chatSeq
    }
    INBOX {
        string recipientClientId PK "partition key"
        ulid messageId FK "sort key"
        timestamp enqueuedAt
    }
    LAST_SEEN {
        string userId PK
        timestamp lastDisconnect
    }
```

Why these shapes (the part the canonical notes skip):

- **ChatParticipant** - composite key `PK=chatId, SK=participantId`. A `Query` on `chatId` returns
  every member of a chat (the fan-out lookup on every send). We add a **GSI keyed
  `participantId -> chatId`** so we can also answer "what chats is this user in?" on connect. DynamoDB
  keeps the GSI in sync automatically.
- **Message** - `PK=chatId, SK=messageId`. Make `messageId` a **ULID/KSUID** (time-sortable), not a
  random UUID: a `Query` on `chatId` then returns messages already in creation order, and range
  scans ("give me everything after X") are free. Also carry a per-chat monotonic `chatSeq` for gap
  detection (DD4).
- **Inbox** - the delivery queue. `PK=recipientClientId, SK=messageId`. **Per-client, not
  per-user** (see DD2 - multi-device). A row exists *only while undelivered*; it's deleted on ack
  and has a 30-day TTL as a backstop.
- **Clients** - `PK=clientId` with a **GSI on `userId`** so one user resolves to their <=3 devices.
- **LastSeen** - one row per user, written *only on disconnect* (see DD6). One row per user is the
  whole point - it's what makes the feature cheap.

---

## 3. API / System Interface

Chat is **high-frequency, bidirectional, server-push** - the textbook case for a **persistent
socket**, not request/response REST. Use **WebSocket over TLS** (a raw TLS-encrypted TCP framing
protocol also works; WhatsApp historically did its own). The "API" is the set of **commands** sent
each way over that socket, each acknowledged with an `ack` so we know it landed.

> **Why L4, not L7, in front of the sockets:** we route by connection, not by HTTP path/header, and
> we don't want the LB re-spreading frames within a connection. L4 is sufficient and faster. Use L7
> only for the separate HTTP attachment service.

### Commands the client sends

```jsonc
// -> createChat
{ "participants": ["u2","u3"], "name": "Team" }            -> { "chatId": "c_123" }

// -> sendMessage
{ "chatId": "c_123", "text": "hi", "attachmentUrl": null } -> { "status": "SUCCESS", "messageId": "01J..." }

// -> getAttachmentTarget   (replaces a naive createAttachment; see HLD-4)
{ "mimeType": "image/jpeg", "sizeBytes": 84213 }           -> { "uploadUrl": "https://...", "attachmentUrl": "https://..." }

// -> modifyChatParticipants
{ "chatId": "c_123", "userId": "u4", "operation": "ADD" }  -> "SUCCESS" | "FAILURE"

// -> ack   (client confirms receipt so the server can clear the Inbox)
{ "messageId": "01J..." }

// -> getLastSeen
{ "targetUserId": "u9" }
```

### Commands the server pushes

```jsonc
// <- newMessage
{ "chatId": "c_123", "userId": "u1", "text": "hi", "attachmentUrl": null, "chatSeq": 42 } -> "RECEIVED"
// <- chatUpdate
{ "chatId": "c_123", "participants": ["u1","u2","u3"] }                                   -> "RECEIVED"
// <- updateLastSeen
{ "targetUserId": "u9", "reporter": "DATABASE" | "SERVER", "lastSeen": "ONLINE" | "<date>" }
```

### Security notes (state these unprompted - it's free seniority signal)

- **Never trust client-supplied identity or time.** `senderId` comes from the **authenticated
  session/JWT on the socket**, never from the message body. `serverTs` is **stamped by the server**,
  never sent by the client (this is also what makes ordering work - see DD5).
- **`messageId` is server-generated** on write; the client's returned id is authoritative.
- **Authorization on every send:** verify the authenticated user is actually a member of `chatId`
  before fan-out - otherwise anyone can post into any chat by guessing an id.
- **Attachments** go through **pre-signed URLs scoped** to a single object, content-type, size, and
  a short expiry - the client never gets blanket bucket access.

> In the interview, don't type all of these out. Write the *command names* in two columns
> (Sent / Received) and say "I'll flesh out payloads as I go." It saves minutes.

---

## 4. High-Level Design (built one requirement at a time)

Golden rule for infra interviews: **solve it on a single node first, then scale.** If you jump
straight to scale you'll paint yourself into a corner on the mechanics.

### 4.1 Start group chats

```mermaid
flowchart LR
    C["Client<br/>(WebSocket)"] -->|createChat| LB["L4 Load<br/>Balancer"]
    LB --> CS["Chat Server"]
    CS -->|"write Chat + N ChatParticipant<br/>(txn if small, batch if near 100)"| DB[("DynamoDB<br/>Chat / ChatParticipant")]
    CS -->|"return chatId"| C
```

Client opens a WebSocket -> `createChat` -> the Chat Server writes one `Chat` row plus one
`ChatParticipant` row per member. For small chats that's a single **DynamoDB transaction** (<=100
items, which conveniently matches our cap); near the limit, batch the writes. Return `chatId`.

### 4.2 Send / receive messages (single host, everyone online)

```mermaid
flowchart LR
    A["Client A<br/>(sender)"] -->|sendMessage| CS["Chat Server<br/>(single host)<br/>in-mem: userId → socket"]
    CS -->|"lookup participants"| DB[("DynamoDB")]
    CS -->|"newMessage (push)"| B["Client B"]
    CS -->|"newMessage (push)"| C["Client C"]
    B -->|ack| CS
    C -->|ack| CS
```

The Chat Server keeps an **in-memory hash map `userId -> socket`**. On `sendMessage`: look up
participants -> look up each one's socket -> push `newMessage` -> client `ack`s. Strong assumptions
(all online, all on this one host) - but it works, and naming the assumptions out loud keeps the
interviewer from interrupting.

### 4.3 Offline delivery (the Inbox)

```mermaid
flowchart TD
    A["Client A"] -->|sendMessage| CS["Chat Server"]
    CS -->|"1 - lookup participants"| CP[("ChatParticipant")]
    CS -->|"2a - write message"| MSG[("Message")]
    CS -->|"2b - one row per recipient"| INB[("Inbox<br/>recipientClientId, messageId")]
    CS -->|"3 - SUCCESS + messageId"| A
    CS -->|"4 - push newMessage if online"| B["Client B"]
    B -->|"5 - ack"| CS
    CS -->|"6 - delete Inbox row on ack"| INB
    INB -. "TTL 30d cleanup" .-> INB
```

Introduce the **Inbox**: a per-recipient queue of undelivered messages.

**Send path:** (1) look up participants -> (2a) write `Message` (durable) + (2b) one `Inbox` row per
recipient -> (3) return `SUCCESS` + `messageId` to sender -> (4) push `newMessage` to anyone online ->
(5) on `ack`, (6) delete that recipient's `Inbox` row.

**Reconnect path:** query the user's `Inbox` -> hydrate each `messageId` from `Message` -> push ->
`ack` -> delete. A **TTL** on both tables reclaims anything older than 30 days.

### 4.4 Media (don't pipe bytes through the chat servers)

```mermaid
flowchart LR
    A["Client A"] -->|"1 - getAttachmentTarget"| CS["Chat Server"]
    CS -->|"2 - presigned PUT url"| A
    A -->|"3 - PUT bytes directly"| S3[("Blob Storage<br/>TTL 30d")]
    A -->|"4 - sendMessage w/ opaque url"| CS
    CS -->|"5 - fan out newMessage"| B["Client B"]
    B -->|"6 - GET via presigned url"| S3
```

Bad -> good -> **optimal**:

- **Bad:** stream media through the Chat Server into the DB. DynamoDB isn't built for large blobs
  and you're burning socket-server bandwidth on dumb storage.
- **Good:** Chat Server accepts bytes, forwards to **blob storage (S3)** with a 30-day TTL; readers
  fetch via pre-signed URL. Better, but the server is still a pointless relay.
- **Optimal (how WhatsApp actually does it):** client asks for a **pre-signed upload URL**
  (`getAttachmentTarget`), **PUTs bytes directly to S3**, then sends only the **opaque URL** in the
  message. Chat Servers never touch media. CDN in front is optional - with <=100 recipients the cache
  hit-rate is low, so it's usually not worth it.

### Full happy path, end to end (post-scaling, for reference)

```mermaid
sequenceDiagram
    autonumber
    participant A as Client A (sender)
    participant CS1 as Chat Server 1
    participant DDB as DynamoDB
    participant PS as Redis Pub/Sub
    participant CS2 as Chat Server 2
    participant B as Client B (recipient)

    A->>CS1: sendMessage(chatId, text)
    CS1->>DDB: Query ChatParticipant (participants)
    CS1->>DDB: Query Clients for each participant
    CS1->>DDB: Put Message (durable, server ts + chatSeq)
    CS1->>DDB: Put Inbox row per recipient client
    CS1-->>A: SUCCESS(messageId)
    CS1->>PS: PUBLISH channel:userB(newMessage)
    Note over CS1,PS: durable write happens BEFORE publish
    PS-->>CS2: deliver (B is subscribed here)
    CS2->>B: newMessage(...)
    B-->>CS2: ack(messageId)
    CS2->>DDB: Delete Inbox row for B
```

---

## 5. Deep Dives (bad -> good -> great -> optimal)

### DD1 - How do we serve billions of concurrent users? *(the hardest one)*

With ~200M concurrent connections across ~100-200 hosts, sender and recipient are almost never on
the same host. That's a **routing** problem, not a raw-capacity problem.

```mermaid
flowchart TB
    subgraph BAD["BAD - stateless LB + horizontal scale"]
        direction LR
        b1["Sender → LB → random Chat Server"] --> b2["Recipient may be on a<br/>DIFFERENT server → no socket → LOST"]
    end
    subgraph GOOD["GOOD - Kafka topic per user"]
        direction LR
        g1["1 topic per userId"] --> g2["~50KB overhead/topic ×1B<br/>= 50TB+; Kafka not built<br/>for billions of topics"]
    end
    subgraph GREAT["GREAT - consistent-hash users to servers"]
        direction LR
        gr1["ZooKeeper/Etcd registry<br/>maps userId → owner server"] --> gr2["Servers hold N×N mesh;<br/>scaling = careful drain +<br/>double-publish to avoid loss"]
    end
    subgraph OPT["OPTIMAL - Redis Pub/Sub per userId"]
        direction LR
        o1["Subscribe channel:userId on connect"] --> o2["Publish to channel on send;<br/>in-mem socket map, no persistence,<br/>shard Redis by userId"]
    end
    BAD --> GOOD --> GREAT --> OPT

    classDef bad fill:#f8d7da,stroke:#c92a2a,color:#000;
    classDef good fill:#ffe3bf,stroke:#e8590c,color:#000;
    classDef great fill:#fff3bf,stroke:#f08c00,color:#000;
    classDef opt fill:#d3f9d8,stroke:#2b8a3e,color:#000;
    class BAD,b1,b2 bad;
    class GOOD,g1,g2 good;
    class GREAT,gr1,gr2 great;
    class OPT,o1,o2 opt;
```

- **BAD - stateless LB + "just add hosts."** A server that accepts a message has no guarantee it
  holds the recipient's socket. Messages silently vanish. Never propose this.
- **GOOD - Kafka topic per user.** Conceptually clean (Inbox-as-topic), but Kafka carries ~50KB of
  overhead *per topic*; 1B topics implies 50TB+ just in metadata, and Kafka isn't built for billions
  of topics. "Super-topics" per server claw some back but reinvent the wheel.
- **GREAT - consistent-hash users to owner servers.** A registry (**ZooKeeper/Etcd**) maps each
  `userId` to the server that owns it; to deliver, you call that owner directly. Works, but forces a
  **big-and-few** server fleet with an N x N connection mesh, and scaling means carefully draining
  connections and **double-publishing during rebalance** to avoid dropping messages mid-move.
- **OPTIMAL - Redis Pub/Sub, one channel per `userId`.** On connect, the Chat Server `SUBSCRIBE`s
  `channel:userId`; to deliver, whoever holds the message `PUBLISH`es to that channel and the owning
  server forwards it down the socket.

```mermaid
flowchart TB
    A["Client A"] -->|WS| LB["L4 LB"]
    B["Client B"] -->|WS| LB
    LB --> CS1["Chat Server 1<br/>subs channel:A"]
    LB --> CS2["Chat Server 2<br/>subs channel:B"]
    CS1 <-->|"SUBSCRIBE / PUBLISH<br/>channel:userId"| PS["Redis Pub/Sub<br/>(sharded by userId)"]
    CS2 <--> PS
    CS1 --> DDB[("DynamoDB<br/>Chat / Participant / Message / Inbox / Clients / LastSeen")]
    CS2 --> DDB
    CS1 -.->|presigned url| S3[("Blob Storage")]
    A -.->|"direct PUT/GET"| S3
```

**Why Pub/Sub beats Kafka here:** Redis Pub/Sub stores *nothing* - a channel is just an in-memory
pointer to subscriber sockets, so millions of channels are cheap (Kafka pays disk + offset overhead
per topic). Shard channels across a Redis cluster by `userId`. Canva benchmarked ~100K messages/sec
on a *single* Redis host at 27% CPU precisely because Pub/Sub is "dumb pipe" work.

**The catch - Pub/Sub is at-most-once.** No subscriber (or a transient Redis blip) = message
dropped. We tolerate that because **durability already lives in the Inbox** (see the invariant
below). Pub/Sub is the *fast path*; the Inbox is the *safe path*.

> **Partition by user or by chat?** Default **by user** - WhatsApp is 1:1-dominated and capped at
> 100, so per-chat channels would be mostly redundant. The senior flourish: **adaptively** switch
> large chats (say > 25 members) to a **per-chat channel** so a single publish reaches everyone,
> while small chats stay per-user. Mind the transition window - publish to *both* channel types
> briefly while subscriptions catch up.

### The durability invariant (state this explicitly - it ties DD1 and DD4 together)

```mermaid
sequenceDiagram
    autonumber
    participant CS as Chat Server
    participant DDB as DynamoDB (Message + Inbox)
    participant PS as Redis Pub/Sub

    rect rgb(217, 240, 220)
    Note over CS,DDB: DURABLE PHASE (must succeed first)
    CS->>DDB: Put Message
    CS->>DDB: Put Inbox rows (one per recipient client)
    DDB-->>CS: committed
    end
    rect rgb(255, 243, 205)
    Note over CS,PS: BEST-EFFORT PHASE (at-most-once)
    CS->>PS: PUBLISH newMessage
    Note right of PS: if this drops,<br/>Inbox still holds it →<br/>delivered on reconnect / sync
    end
```

**Durable write must complete before the best-effort publish.** Write `Message` + `Inbox`, ack the
sender, *then* publish to Pub/Sub. If the publish is lost, the message is still in the Inbox and gets
delivered on reconnect or via the sync backstop. This single ordering rule is what lets us use a
lossy transport and still promise guaranteed delivery.

### DD2 - Multiple devices per user

A phone + laptop + tablet must all converge. Changes, kept minimal:

- Add the **Clients** table (`GSI on userId`) to resolve user -> devices.
- Make the **Inbox per-`clientId`**, not per-user - each device tracks its own undelivered set, so
  the laptop that was asleep still drains its queue on wake.
- On send, fan out to **every client of every participant**.
- Pub/Sub is unchanged - servers still subscribe by `userId`; the owning server fans out to that
  user's local device sockets.
- Cap at **~3 clients/account** to bound storage and write amplification.

### DD3 - WebSocket silently dies (bad network)

A socket can be "open" but functionally dead; TCP keepalive can take *minutes* to notice - unusable
for chat. Progression:

- **Bad:** do nothing, let TCP time out. Minutes of missed messages.
- **Better:** rely on the send-time ack - retry a few times, then close and force reconnect. Only
  detects failure when you happen to be sending.
- **Optimal - application-level heartbeats:** server sends `ping` every 10-30s; client must `pong`
  within ~5s or the server closes the socket. Guaranteed detection bound = interval + timeout
  (~15s). Cost: 200M users x 10s implies ~20M ping/pong per sec - fine, they're tiny.

```mermaid
stateDiagram-v2
    [*] --> Connected
    Connected --> Connected: pong within 5s / activity
    Connected --> AwaitingPong: server sends ping (every 10-30s)<br/>+ current user seq
    AwaitingPong --> Connected: pong received (seq matches)
    AwaitingPong --> Resync: pong ok but client seq < server seq
    Resync --> Connected: pull missing rows from Inbox
    AwaitingPong --> Dead: no pong within 5s
    Dead --> Reconnecting: server closes socket
    Reconnecting --> Syncing: client reopens WS
    Syncing --> Connected: replay undelivered Inbox rows → ack → delete
    Dead --> [*]: user truly offline<br/>(LastSeen updated on disconnect)
```

### DD4 - Pub/Sub dropped a message; how does a *connected* client recover fast?

Durability is already handled (Inbox); this is about *latency to recover* a dropped real-time push.

- **Polling backstop:** client sends a `sync` every 30-60s; server checks Inbox. Simple, but 200M
  users polling every 30s ~= ~7M qps of pure sync load. A tunable knob, not a solution on its own.
- **Sequence numbers:** per-chat (or per-user) monotonic `seq`. Client saw #3, receives #5 implies it
  knows #4 is missing implies request re-sync. Generate with Redis `INCR`. Gap detection only fires
  *when a later message arrives*, so a quiet chat hides the gap.
- **Optimal - piggyback seq on the heartbeat:** maintain a **per-user global seq** (`INCR`); include
  the current server-side seq in every `ping`. If the client's local seq is behind, it syncs
  immediately. Fast detection, ~zero extra load (heartbeats already flow). Cost: the atomic counter
  is one more Redis dependency.

Production reality: **all three combined** - heartbeats catch dead sockets, seq numbers catch missed
messages, polling is the final backstop.

### DD5 - Out-of-order messages

**We don't reorder.** Total ordering needs buffering + late-arrival windows (a la Flink's
bounded-out-of-orderness watermarks) and users would rather see messages *now* than wait for perfect
order. Instead: all Chat Servers sync clocks via **NTP**; the **server stamps `serverTs` on
arrival**; clients **display sorted by `serverTs`**. Ordering is then *consistent across all
clients* even if a message occasionally "pops in above" a later one. Users find this acceptable.

### DD6 - "Last seen"

- **Bad:** write a `lastSeen` timestamp on every message/heartbeat. With 200M users heartbeating
  every 10-30s that's millions of writes/sec of near-worthless data - write amplification hell, and
  it's stale the instant you read it.
- **Optimal:** exploit two facts - (1) we *know* the exact moment a socket disconnects, and (2) an
  online user can just tell us live. So write `LastSeen` **only on disconnect** (guard with a
  DynamoDB **conditional write** - only overwrite if the new timestamp is greater, so two servers
  can't race). To answer a `getLastSeen`, do both in parallel: read the `LastSeen` row *and* forward
  the query over Pub/Sub to the target's channel; if the target is connected, its server replies
  `ONLINE`. Client merges: any `ONLINE` implies green dot, else show the stored disconnect time.

```mermaid
sequenceDiagram
    autonumber
    participant Req as Requesting Client
    participant CSr as Chat Server requester
    participant DDB as LastSeen table
    participant PS as Redis Pub/Sub
    participant CSt as Chat Server target
    participant Tgt as Target Client

    Req->>CSr: getLastSeen(targetUserId)
    par DB path
        CSr->>DDB: read lastDisconnect(target)
        DDB-->>CSr: timestamp
        CSr->>PS: updateLastSeen(reporter=DATABASE, ts)
        PS-->>Req: DATE value
    and Live path
        CSr->>PS: forward getLastSeen to channel target
        PS-->>CSt: getLastSeen
        alt target is connected
            CSt->>PS: updateLastSeen(reporter=SERVER, ONLINE)
            PS-->>Req: ONLINE
        end
    end
    Note over Req: merge - if any ONLINE show green,<br/>else show last disconnect DATE
```

One row per user, one write per disconnect. For extra robustness, also write `LastSeen` on
*connect* so a crashed server that never reported the disconnect self-heals when the user reconnects.

---

## 6. Final Design

```mermaid
flowchart TB
    subgraph Clients
        A["Client A (phone)"]
        B["Client B (laptop)"]
        C["Client C (tablet)"]
    end
    A & B & C -->|"WebSocket over TLS"| LB["L4 Load Balancer"]
    LB --> P1["Chat Server pool<br/>(1-2M conns/host)<br/>in-mem socket map"]
    P1 <-->|"SUB channel:userId<br/>PUB on send"| PS["Redis Pub/Sub cluster<br/>(sharded by userId)"]
    P1 <-->|"INCR per-user seq"| SEQ["Redis (seq counters)"]
    P1 --> DDB[("DynamoDB")]

    subgraph DynamoDB tables
        T1["Chat (PK chatId)"]
        T2["ChatParticipant<br/>PK chatId, SK participantId<br/>GSI participantId→chatId"]
        T3["Message<br/>PK chatId, SK messageId(ULID)"]
        T4["Inbox<br/>PK recipientClientId, SK messageId<br/>TTL 30d"]
        T5["Clients (PK clientId, GSI userId)"]
        T6["LastSeen (PK userId)"]
    end
    DDB --- T1 & T2 & T3 & T4 & T5 & T6

    P1 -->|"getAttachmentTarget<br/>→ presigned URL"| S3
    A -.->|"direct PUT/GET bytes"| S3[("Blob Storage / S3<br/>TTL 30d")]
    REG["ZooKeeper/Etcd<br/>(server registry, optional<br/>for hashed-ownership variant)"] -.-> P1
```

Everything together: L4 LB terminating WebSockets -> a horizontally-scaled Chat Server pool
(1-2M conns/host, in-memory socket maps) -> Redis Pub/Sub (sharded by `userId`) for real-time
fan-out -> Redis `INCR` for per-user sequence -> DynamoDB for all durable state (Chat,
ChatParticipant + GSI, Message, per-client Inbox with TTL, Clients + GSI, LastSeen) -> S3 for media
via direct pre-signed upload/download. Optional Etcd registry if you take the hashed-ownership
routing variant instead of Pub/Sub.

---

## 7. What's Expected at Each Level

- **Mid (E4):** ~80% breadth / 20% depth. Clean API, a working single-host-then-scaled HLD that
  meets all four functional requirements, and the honesty to say "this single host won't scale." Can
  explain what a WebSocket *is* if probed. Interviewer drives most deep dives; scaling answer is
  allowed rough edges as long as you know where they are.
- **Senior (E5):** proactively kills the single-host bottleneck and lands the **Pub/Sub routing**
  answer with its trade-offs; handles the Inbox durability invariant and multi-device without
  hand-holding.
- **Staff+ (E6):** owns the whole session, looks around corners unprompted - the durable-before-
  publish invariant, adaptive per-chat vs per-user partitioning for large chats, heartbeat-
  piggybacked sequence gap detection, conditional-write races on LastSeen - and can defend each
  against a pushy interviewer.

---

## 8. Trade-off Cheat Sheet

| Decision | Chosen | Rejected alternative | Why |
|---|---|---|---|
| Transport | WebSocket/TLS | REST polling | Server push + low latency for bidirectional traffic |
| Load balancer | L4 | L7 | No path/header routing needed; L4 is faster for raw sockets |
| Real-time routing | Redis Pub/Sub | Kafka-topic-per-user | Kafka ~50KB/topic implies 50TB+ for 1B users; Pub/Sub stores nothing |
| Routing (alt) | Pub/Sub | Consistent-hash ownership | Avoids N x N mesh + rebalance double-publish complexity |
| Delivery guarantee | Inbox + ack, durable-before-publish | Trust Pub/Sub | Pub/Sub is at-most-once; Inbox makes it lossless |
| Ordering | Server `serverTs`, no reorder | Total order / watermarks | Users prefer immediacy; consistent enough across clients |
| Media | Direct pre-signed S3 up/download | Through chat server / in DB | Saves socket bandwidth; DB is bad at blobs |
| Message id | ULID/KSUID | random UUID | Time-sortable implies ordered range queries for free |
| Inbox granularity | Per-client | Per-user | Multi-device convergence |
| Last seen | Write on disconnect + live Pub/Sub check | Write on every event | Kills millions of low-value writes/sec |
| Gap detection | Seq piggybacked on heartbeat | Standalone polling | Fast detection at ~zero extra load |
| Retention | 30-day TTL + ack-driven delete | Keep forever | "Minimal server retention" NFR; cost |

---

## 9. Mock Interview - Staff-Level Curveballs

Each answer names the **design tweak / trade-off** the question forces.

**Q1. A message is written to the Inbox and acked to the sender, then the Chat Server crashes before
publishing to Pub/Sub. What does the recipient see?**
It still arrives - that's the whole point of durable-before-publish. The lost publish only cost
*latency*: the recipient gets it on their next reconnect, `sync`, or heartbeat-seq gap check.
*Tweak it forces:* you must guarantee the write+ack happens strictly before publish, and you need at
least one of {reconnect drain, polling, seq-gap} as a recovery path - you can't rely on Pub/Sub for
correctness, only speed.

**Q2. Two of my devices both ack the same message. Do we double-store or double-delete anything?**
No - Inbox is per-`clientId`, so each device has its *own* row; each ack deletes only that device's
row. The message body in `Message` is shared and untouched by acks (it expires on TTL).
*Trade-off:* per-client granularity costs write amplification (one Inbox row per device per
recipient) in exchange for clean multi-device convergence - which is why we cap devices at 3.

**Q3. A 100-person chat where everyone replies at once - does per-user Pub/Sub blow up?**
One inbound message fans out to up to 99 recipient channels; a burst multiplies that. At the 100
cap it's bounded and fine. The failure mode only appears if the cap were lifted.
*Tweak it forces:* adaptive partitioning - promote chats above ~25 members to a **per-chat channel**
(one publish reaches all subscribers) while small chats stay per-user, with a dual-publish window
during the switch.

**Q4. Redis Pub/Sub is at-most-once and a whole shard restarts. Convince me messages aren't lost.**
Correctness never depended on Redis - it's the fast path. Every message is in DynamoDB `Message` +
`Inbox` before publish. A shard restart drops only in-flight real-time pushes; affected clients
recover via reconnect drain, the 30-60s poll, or the heartbeat seq-gap check.
*Trade-off:* you're explicitly buying availability/latency with a lossy transport and paying it back
with a durable queue + recovery paths - more moving parts, but each is simple.

**Q5. Sender's clock is 10 minutes ahead. Does their message jump to the top for everyone?**
No - we ignore client time entirely and sort by **server-stamped `serverTs`** (NTP-synced servers).
The worst case is a small skew *between servers*, not a 10-minute client jump.
*Tweak it forces:* server-authoritative timestamps in the API contract; the client `text`/`ts` in
the body is untrusted.

**Q6. How do you roll out a new Chat Server / scale the pool without a thundering herd or dropped
messages?**
Because routing is via Pub/Sub (not sticky ownership), a server draining just closes sockets;
clients reconnect through the LB to any server, re-subscribe, and drain their Inbox - no central
rebalance. Stagger the drain (jittered close) to avoid a synchronized reconnect storm.
*Trade-off:* this is exactly why Pub/Sub beats the consistent-hash ownership model, which *would*
need careful drain + double-publish during rebalance. You trade a little per-message Redis hop
latency for dramatically simpler elasticity.

**Q7. "Delivered" vs "read" (blue ticks) - how do you add read receipts?**
Model them as their own lightweight events: a `messageDelivered`/`messageRead` command from the
recipient, fanned out over the same Pub/Sub channel to the *sender* and stamped server-side. Store
only the latest read-watermark `seq` per (chat, participant) rather than per-message to bound writes.
*Tweak it forces:* reuse the existing seq + Pub/Sub machinery; per-participant watermark instead of
per-message state to avoid write amplification.

**Q8. E2E encryption is suddenly in scope. What in this design breaks?**
The *transport* is fine: ciphertext is just an opaque blob in `Message`/`Inbox`, and `serverTs`
ordering still works on metadata. What breaks is any server-side feature needing plaintext (search,
server-side previews). You add a key-exchange/prekey service (Signal-protocol style) and per-device
session keys - which is *why* Inbox is per-`clientId` (each device decrypts independently). Media is
already opaque bytes in S3, so encrypt client-side before the pre-signed PUT.
*Trade-off:* you lose server-side plaintext features and take on key-management complexity - the
per-client Inbox choice pays off here.
