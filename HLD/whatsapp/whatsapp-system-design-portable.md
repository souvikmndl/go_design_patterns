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

![requirements](diagrams/01-requirements.png)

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

![entities](diagrams/02-entities.png)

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

![hld chat](diagrams/03-hld-chat.png)

Client opens a WebSocket -> `createChat` -> the Chat Server writes one `Chat` row plus one
`ChatParticipant` row per member. For small chats that's a single **DynamoDB transaction** (<=100
items, which conveniently matches our cap); near the limit, batch the writes. Return `chatId`.

### 4.2 Send / receive messages (single host, everyone online)

![hld messages](diagrams/04-hld-messages.png)

The Chat Server keeps an **in-memory hash map `userId -> socket`**. On `sendMessage`: look up
participants -> look up each one's socket -> push `newMessage` -> client `ack`s. Strong assumptions
(all online, all on this one host) - but it works, and naming the assumptions out loud keeps the
interviewer from interrupting.

### 4.3 Offline delivery (the Inbox)

![hld inbox](diagrams/05-hld-inbox.png)

Introduce the **Inbox**: a per-recipient queue of undelivered messages.

**Send path:** (1) look up participants -> (2a) write `Message` (durable) + (2b) one `Inbox` row per
recipient -> (3) return `SUCCESS` + `messageId` to sender -> (4) push `newMessage` to anyone online ->
(5) on `ack`, (6) delete that recipient's `Inbox` row.

**Reconnect path:** query the user's `Inbox` -> hydrate each `messageId` from `Message` -> push ->
`ack` -> delete. A **TTL** on both tables reclaims anything older than 30 days.

### 4.4 Media (don't pipe bytes through the chat servers)

![hld media](diagrams/06-hld-media.png)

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

![happy path sequence](diagrams/07-happy-path-sequence.png)

---

## 5. Deep Dives (bad -> good -> great -> optimal)

### DD1 - How do we serve billions of concurrent users? *(the hardest one)*

With ~200M concurrent connections across ~100-200 hosts, sender and recipient are almost never on
the same host. That's a **routing** problem, not a raw-capacity problem.

![routing progression](diagrams/10-routing-progression.png)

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

![pubsub scaled](diagrams/11-pubsub-scaled.png)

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

![write path consistency](diagrams/08-write-path-consistency.png)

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

![connection workflow](diagrams/12-connection-workflow.png)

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

![last seen sequence](diagrams/09-last-seen-sequence.png)

One row per user, one write per disconnect. For extra robustness, also write `LastSeen` on
*connect* so a crashed server that never reported the disconnect self-heals when the user reconnects.

---

## 6. Final Design

![final design](diagrams/13-final-design.png)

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
