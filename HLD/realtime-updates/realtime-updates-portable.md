# Real-time Updates — Concept Note

> **Scope.** This is a *pattern* note, not a single design question. There are no functional requirements to enumerate or entities to schema. The deliverable is a mental model you can drop into *any* interactive-system question — chat, Uber, Google Docs, Robinhood, live comments, auctions — plus the trade-off reasoning to defend whatever protocol you reach for. Read it as the reference you consult when the interviewer says "…and users should see this update immediately."

---

## 1. The one mental model: two hops

Every real-time feature decomposes into exactly two independent problems. Getting this decomposition out loud early is itself a senior signal — it tells the interviewer you're not going to hand-wave "we'll use WebSockets" and stop thinking.

- **Hop 1 — Server → Client.** How does an update leave a server and reach the browser/app? This is a *networking/protocol* choice: polling, long-polling, SSE, WebSockets, WebRTC.
- **Hop 2 — Source → Server.** When the actual event happens (another user sends a message, a driver moves, a price ticks), how does *the specific server holding that client's connection* find out it needs to push? This is a *routing/messaging* choice: pull-polling a DB, consistent hashing, or pub/sub.

The two hops are chosen **independently** and combined. A extremely common production pairing is *SSE for reads (Hop 1) + plain HTTP POST for the occasional write + pub/sub for propagation (Hop 2)*. Don't collapse them into one decision.

![01-two-hops](assets/01-two-hops.png)

**The single most important instinct:** most questions do *not* actually need true real-time. If a 2–5s delay is acceptable, propose simple polling, bank the complexity budget, and spend it on the part of the system that actually matters. Over-engineering real-time is the most common way strong candidates leak points.

---

## 2. Networking foundations (the part most candidates fumble)

The protocols in Hop 1 are just application-layer choices sitting on top of TCP. If you understand what a connection *costs* and *is*, every protocol trade-off falls out for free.

### 2.1 The three layers that matter

| OSI layer | Protocol | What it gives you | The catch |
|---|---|---|---|
| L3 Network | IP | Addressing + best-effort packet routing | No delivery, ordering, or dedup guarantees |
| L4 Transport | **TCP** | Connection-oriented, ordered, reliable byte stream | Handshake latency + per-connection state/memory |
| L4 Transport | **UDP** | Connectionless "spray and pray" | No ordering, no reliability |
| L7 Application | HTTP, WebSocket, WebRTC, DNS | Semantics apps understand | Built on the layer below — inherits its costs |

The takeaway that drives everything downstream: **a TCP connection is state.** Both ends allocate memory and file descriptors, and establishing one costs at least one round trip (more with TLS). Real-time is largely the art of deciding *whether to pay that cost once and keep the connection, or pay it repeatedly.*

### 2.2 The request lifecycle — and where latency hides

![02-http-lifecycle](assets/02-http-lifecycle.png)

Two facts to say out loud in an interview:

1. **Every round trip is latency.** You pay ≥1 RTT for the TCP handshake *before* your GET even leaves. On a 100ms link that's 100ms of dead time per fresh connection.
2. **Setup/teardown is pure overhead.** Repeating it per request is wasteful. `HTTP keep-alive` reuses one TCP connection for many requests — this is the cheap trick that makes *simple polling* far less wasteful than it looks (set keep-alive longer than the poll interval and you handshake once).

> **Gap the notes skip — HTTP/2.** The classic "browsers cap you at ~6 connections per domain" disadvantage (which bites SSE and long-polling) is an **HTTP/1.1** limitation. Under **HTTP/2**, many streams are *multiplexed over a single TCP connection*, so the 6-connection ceiling largely evaporates. If an interviewer raises the connection-limit objection against SSE, the staff-level answer is "that's an HTTP/1.1 concern; over HTTP/2 we multiplex and it's a non-issue." Worth knowing that HTTP/2 introduces its own TCP-level head-of-line-blocking, which is what HTTP/3 (over QUIC/UDP) fixes.

### 2.3 Load balancers: L4 vs L7 (this decides whether WebSockets even work)

![03-l4-vs-l7](assets/03-l4-vs-l7.png)

- **L4** routes on IP/port only, doesn't read payloads, and effectively *pins* one TCP connection to one backend for its whole life. Fast, dumb, and exactly what a persistent connection wants. **This is why L4 is the default for WebSockets** — the same server owns the connection start to finish.
- **L7** terminates the client's TCP, reads HTTP (URL, headers, cookies), and opens a *fresh* connection to whichever backend it picks per request. Great for content-based routing and long-polling (each poll is a normal HTTP request), but the "persistent TCP to a consistent server" guarantee lives only at the LB, not to your backend. Some L7 LBs explicitly support WebSocket upgrade; support is spotty, so prefer L4 for WS unless you've confirmed otherwise.

Rule of thumb: **persistent binary connection (WebSocket) → L4. HTTP-shaped real-time (long-poll, SSE) → L7 is fine and gives you routing flexibility.**

---

## 3. Hop 1 — Server → Client protocols

Treat these as a **bad → optimal progression**. In an interview you climb this ladder only as far as the requirements force you.

![04-protocol-progression](assets/04-protocol-progression.png)

### 3.1 Simple Polling — the baseline

Client hits `GET /updates` on a fixed interval; server answers with current state. Not real-time, but the honest baseline.

![05-simple-polling](assets/05-simple-polling.png)

- **Why it's underrated:** stateless, needs zero special infra, works through any proxy/LB, and takes ten seconds to explain — which *preserves interview time for the hard part*. Pair with keep-alive so you handshake once.
- **Cost to watch:** latency ≈ interval + processing; and at scale it's brutal — **1M clients polling every 10s = 100k read TPS** even when nothing changed. Say this number out loud; interviewers love that you did the arithmetic.
- **Use when:** latency-tolerant, or the update window is short (e.g. polling a LeetCode-style submission result, or a payment status).

### 3.2 Long Polling — near-real-time on plain HTTP

Client requests; server **holds the request open** until data exists (or a timeout), responds, and the client *immediately* re-requests. It's a normal HTTP request that happens to take a long time.

![06-long-polling](assets/06-long-polling.png)

- **The hidden latency trap** (worth drawing): after each response the client must round-trip a *new* request before it can receive the next event. With 100ms link latency and two updates 10ms apart, update #1 lands ~100ms late but update #2 can land ~290ms late (90ms to finish response 1 + 100ms new request + 100ms response 2). So long-polling is *bad for bursty/high-frequency* streams.
- **Infra note:** every hop must tolerate the long request — don't let the LB hang up at 30s while your server holds for 60s. A **15–30s hold** is the common sweet spot.
- **Killer use case:** "tell me the instant this async job finishes" — payment processing is the canonical one. Long-poll the payment status, then show the success page.

### 3.3 SSE (Server-Sent Events) — the efficient one-way stream

An HTTP response that never ends. Instead of `Content-Length`, the server sends `Transfer-Encoding: chunked` and streams `data: {...}\n\n` events over one long-lived connection. Native browser support via `EventSource`.

![07-sse-stream](assets/07-sse-stream.png)

- **Why it beats long-polling:** no per-event re-request, so the 290ms trap disappears — it's genuinely streaming, one connection, low overhead.
- **Built-in reconnection:** `EventSource` auto-reconnects and replays the **`Last-Event-ID`** header on reconnect. Server uses that ID to backfill everything missed during the gap. This is the answer to "what about dropped connections?" for SSE — it's in the standard.
- **The real gotcha (name it, interviewers rarely know it):** intermediate proxies/LBs that **buffer** responses will silently hold your stream until it "completes," breaking SSE in an opaque, miserable-to-debug way. Every hop must support streaming.
- **Where it shines today:** **AI chat token streaming** (ChatGPT-style) is the poster child — one-way, high-frequency, and SSE is perfect. Also live dashboards, feeds, notifications.

### 3.4 WebSockets — the full-duplex champion

Starts as HTTP, then an `Upgrade` handshake flips the *same TCP connection* to the WebSocket L7 protocol. After that, both sides send opaque binary/text messages freely. Think "TCP with browser-friendly setup + reuse of HTTP cookies/headers for auth."

![08-websocket-upgrade](assets/08-websocket-upgrade.png)

The complexity is entirely operational — and this is where senior/staff points live:

- **Statefulness.** A WS connection is long-lived server state. Balancing is harder: you can't freely re-route an in-flight connection, so a **"least connections"** LB strategy beats round-robin, and L4 is preferred (L7 doesn't guarantee same-TCP).
- **Deployments churn connections.** On redeploy you either sever all connections and force reconnect (simpler, preferred) or drain gracefully. Either way clients must handle reconnect + missed-message recovery.
- **The reference architecture** — terminate WS *early* into a dedicated, rarely-deployed **WebSocket service** so the connection state is isolated and the rest of the system stays stateless and independently scalable:

![09-ws-reference-arch](assets/09-ws-reference-arch.png)

- **Don't over-reach for it.** The most common candidate error is grabbing WebSockets when SSE + HTTP POST would do. Reserve WS for genuinely **high-frequency, bidirectional** needs (live chat, collaborative editing, multiplayer). If writes are occasional, do them over plain POST and keep reads on SSE.

### 3.5 WebRTC — the peer-to-peer / media option

Clients discover each other via a lightweight **signaling server**, then attempt a *direct* peer connection. Because most clients sit behind NAT and refuse inbound connections, WebRTC uses:

- **STUN** — helps a peer discover its own public IP:port ("hole punching") so peers can address each other directly.
- **TURN** — a relay fallback that bounces traffic through a central server when a direct connection is impossible.

![10-webrtc-setup](assets/10-webrtc-setup.png)

- Note the recursion: the **signaling server is itself a real-time update system** and needs WS or SSE underneath.
- **Use only when it's obvious:** video/audio calls, screen share, low-latency gaming. The one clever non-media use is **offloading server bandwidth** by letting clients talk directly — e.g. Canva's cursor/presence sharing and Google-Docs-style collaboration paired with CRDTs. Rare in a standard interview; if you reach for it, the reason should be self-evident.

### 3.6 Hop-1 decision flowchart

![11-hop1-decision](assets/11-hop1-decision.png)

---

## 4. Hop 2 — Source → Server propagation

Now the harder, more distinctive half. Once a client holds a persistent connection to *one specific server*, and an event originates *somewhere else*, you must route that event to the exact server holding the connection. Three patterns.

### 4.1 Pull via polling — decouple through a database

With simple polling you don't route at all: writers persist updates to a DB, readers poll the DB. The poll *is* the trigger.

![12-pull-polling](assets/12-pull-polling.png)

- **Beauty:** producer and consumer are fully decoupled — data flows through the DB, no live path between them, no connection-routing problem at all. State is confined to the DB.
- **Cost:** high latency by design, and **excess DB load** when polls are frequent but updates rare (the 100k-TPS-of-mostly-empty-reads problem again).
- **Use when:** you want a *slightly* fresher UX but real-time isn't required. It sidesteps *both* hops, which is why it's the senior-friendly minimal-complexity answer.

### 4.2 Push via consistent hashing — when connection state is expensive

The routing problem stated plainly: *"To message User C, which server holds C's connection?"*

**Naïve fix — modulo hashing.** A coordination service (**ZooKeeper / etcd**) tracks the server count `N` and numbers servers `0…N-1`. Server `n` owns users where `userId % N == n`. On connect, the client is redirected to its owning server; an **Update Server** hashes the target userId to find the right server and forwards.

![13-consistent-hashing](assets/13-consistent-hashing.png)

**Why plain modulo breaks:** change `N` (scale up/down or a crash) and `userId % N` reshuffles for *nearly everyone* — mass disconnect/reconnect. Catastrophic when each connection carries expensive state.

**Consistent hashing** fixes this: map servers *and* users onto a hash ring; each user is owned by the next server clockwise. Add/remove a server and **only the arc between it and its neighbor moves** — a small fraction of connections churn instead of all of them.

![14-hash-ring](assets/14-hash-ring.png)

> **Gap the notes skip — virtual nodes.** Plain consistent hashing gives *lumpy* load: with few servers, arcs are unequal, so some servers own far more users than others. The standard fix is **virtual nodes** — each physical server is placed at *many* points on the ring (e.g. 100–200 vnodes each). This smooths distribution and makes the load that moves during scaling more even. If you mention consistent hashing at staff level, mention vnodes in the same breath, or expect the follow-up.

- **Orchestrating a scale event** (say this, it's the senior differentiator): signal scale-start → record *both* old and new assignments → **double-send** messages to old *and* new server during transition → slowly drain clients from old to new → signal scale-end → update coordination service. The central registration/redirect service can itself become a bottleneck mid-scaling — flag that trade-off.
- **Use when:** persistent connections *plus* expensive per-connection state that you don't want to rebuild — e.g. **Google Docs**, where a connection is tied to a document whose collaborative state (loaded doc + pending ops + collaborator sync) is costly. Consistent hashing keeps that state on one server and moves few connections when scaling.

### 4.3 Push via pub/sub — the default for lightweight fan-out

Insert a **pub/sub layer (Redis, Kafka)** that holds the routing state. Now clients connect to *any* lightweight **endpoint server**; the endpoint subscribes to the relevant topic on the client's behalf. Updates get published to a topic; every endpoint subscribed to it receives the message and forwards it down its held connections.

![15-pubsub-arch](assets/15-pubsub-arch.png)

- **Why it's usually the right answer:** endpoint servers become stateless and interchangeable → route new connections with a dumb **least-connections** LB; broadcast to huge audiences efficiently; state concentrates in the pub/sub layer instead of spreading everywhere. Added latency is minimal (<~10ms).
- **Costs to name:** pub/sub is a **SPOF + bottleneck** (scale it with **Redis Cluster**, sharding subscriptions by key); you get **many-to-many** wiring (every endpoint connects to every pub/sub host); and you *don't* natively know when a subscriber connected/disconnected.

> **Gap the notes skip — Redis pub/sub vs Kafka are NOT interchangeable.** The source lists them together, but they behave oppositely on the property that matters most for reconnection:
> - **Redis pub/sub is fire-and-forget.** No persistence. If no subscriber is connected at publish time, the message is *gone*. Great for ephemeral fan-out (presence, live cursors) where a missed frame doesn't matter.
> - **Kafka (and Redis Streams) persist + are replayable.** A reconnecting client can resume from an **offset / sequence number** and backfill what it missed. This is what you want when *no message can be dropped* (chat, order updates).
> Choosing between them *is* the answer to "how do you not lose messages on reconnect?" — pick a persistent log, or layer Redis Streams on top of Redis pub/sub.

### 4.4 Hop-2 decision flowchart

![16-hop2-decision](assets/16-hop2-decision.png)

---

## 5. Cross-cutting deep dives (the follow-ups interviewers actually ask)

### 5.1 Connection failure & reconnection

Networks are hostile: mobile drops, WiFi flaps, servers restart. Two sub-problems.

**Detecting dead connections.** A TCP connection can be a **zombie** — the client thinks it's live while the server already reaped it (or vice versa). TCP won't always tell you. Fix: **application-level heartbeats** (WebSocket ping/pong frames, or SSE comment keep-alives). Miss N heartbeats → declare dead, clean up, reconnect.

**Recovering missed messages.** On reconnect the client must get everything it missed with no gaps and no dupes. Mechanisms:
- **Sequence numbers / cursors** — client tracks "last seen ID," sends it on reconnect, server replays from there. (SSE standardizes this as `Last-Event-ID`.)
- **Per-user durable queue / log** — **Redis Streams** or Kafka retain events so a reconnecting client can replay. This is exactly why Hop-2's Redis-pub/sub-vs-persistent-log choice (§4.3) matters.

![17-reconnection](assets/17-reconnection.png)

### 5.2 The celebrity fan-out problem

One user with millions of followers posts; millions need the same update at once. Naïve per-follower writes create a fan-out storm that melts the system.

Fix: **cache the update once + distribute hierarchically.** Don't fan out to millions of individual queues from a single node; push through a tree of aggregation/broadcast nodes so no single component eats the full fan-out. (See the Scaling Writes pattern's batching + hierarchical aggregation for depth.)

![18-celebrity-fanout](assets/18-celebrity-fanout.png)

### 5.3 Message ordering across distributed servers

Two messages sent 5ms apart can arrive out of order via different paths/servers.

- **Rigorous but heavy:** **logical/vector clocks** — each server stamps messages so recipients can reconstruct a partial order. Reserve for deep-infra questions.
- **Pragmatic and almost always right for product interviews:** **funnel all related messages through a single server/partition.** One host stamps a monotonic timestamp → total order is trivial. You trade a little scalability for a lot of simplicity — the correct default for "Design an Online Auction" or a chat room. Partition by room/document/entity so each ordered stream is single-homed but the system still scales horizontally across entities.

![19-message-ordering](assets/19-message-ordering.png)

---

## 6. Trade-off cheat sheet

**Hop 1 — Server → Client**

| Protocol | Direction | Latency | Infra cost | Stateful? | Reach for it when |
|---|---|---|---|---|---|
| Simple polling | C→S req/resp | interval + proc | none | no | latency-tolerant; short update window; save complexity |
| Long polling | one-way-ish | good, bad on bursts | none (mind LB timeouts) | no | infrequent updates; "notify when async job done" (payments) |
| SSE | S→C stream | low | HTTP, but no proxy buffering | light | one-way high-freq (AI token streaming, dashboards, feeds) |
| WebSockets | full-duplex | lowest (no headers) | L4 LB, WS service, reconnection | **heavy** | high-freq bidirectional (chat, collab edit, multiplayer) |
| WebRTC | P2P duplex | lowest, direct | signaling + STUN + TURN | heavy | audio/video, screen share, or offloading server bandwidth |

**Hop 2 — Source → Server**

| Pattern | State lives in | Scaling story | Reach for it when |
|---|---|---|---|
| Pull via DB polling | the DB | trivial; watch read TPS | not truly real-time; want minimal complexity |
| Consistent hashing | on the owning server | vnodes + drain/double-send on scale | expensive per-connection state (Google Docs) |
| Pub/Sub | the pub/sub layer | Redis Cluster shard by key; least-conn LB | lightweight msgs, big fan-out (the usual default) |

**Two rules to repeat under pressure:** (1) default to the *simplest* rung that meets latency — polling → SSE → WebSockets, never the reverse. (2) For writes, you can keep reads on SSE and do writes over plain HTTP POST; you rarely need WebSockets *just* for the write path.

---

## 7. Where this shows up in interviews (question → choice map)

| Question | Hop 1 | Hop 2 | The twist to mention |
|---|---|---|---|
| Chat (WhatsApp) | WebSockets | Pub/Sub | ordering, delivery/read receipts, presence, offline queue |
| Google Docs | WebSockets | Consistent hashing | conflict resolution: **CRDTs / Operational Transforms** |
| Uber | WebSockets/SSE | Pub/Sub + geo | driver location fan-out; H3 geospatial indexing upstream |
| Robinhood / live prices | SSE | Pub/Sub | high-freq one-way; per-symbol topics; throttle/coalesce ticks |
| FB Live Comments | SSE/WS | Pub/Sub + hierarchical | extreme fan-out → batching + aggregation tree |
| Online Auction | WebSockets | single-partition per auction | total ordering of bids via one partition owner |
| Live dashboards | SSE | Pub/Sub or pull | "real-time enough?" — pick an aggregation interval |
| Online Chess / gaming | WebSockets (WebRTC if P2P) | Pub/Sub | low latency, move ordering, reconnection |
| ChatGPT | **SSE** | streaming from model server | token streaming is the textbook SSE use case |

**When NOT to use real-time:** if polling every few seconds is acceptable, do that. It dodges *both* hops — no client-protocol complexity and no source-to-server propagation. Minimizing complexity is itself a senior+ signal; over-engineering real-time is the classic anti-pattern.

---

## 8. Mock interview Q&A — staff-level curveballs

**Q1. "You picked WebSockets for the live dashboard. Why is that the wrong call?"**
Because a dashboard is *one-way* (server → client) and doesn't need the client to push. WebSockets add stateful connections, L4-LB constraints, a dedicated WS service, and reconnection handling — all cost with no benefit here. **SSE** gives the same push with plain HTTP, native `EventSource` reconnection, and no bidirectional baggage. *Design tweak it forces:* reads move to SSE; any occasional user action (change a filter) goes over a normal POST. Trade-off: I accept SSE's proxy-buffering fragility, which I mitigate by disabling response buffering on the LB/proxy path.

**Q2. "Your SSE stream works locally but in prod some users see nothing for 30s then a burst. What's happening?"**
A proxy or L7 LB in the path is **buffering** the chunked response instead of streaming it — it waits for `Content-Length`/completion that never comes, then flushes. *Fix:* disable buffering on that hop (e.g. `X-Accel-Buffering: no` on nginx, ensure the LB supports streaming), and add periodic SSE comment keep-alives so the stream is never idle long enough to be buffered or timed out. *Trade-off:* keep-alives cost a little bandwidth; worth it for reliability.

**Q3. "Chat on WebSockets + pub/sub. A user's phone loses signal for 20 seconds. Walk me through no-message-loss."**
Two parts. **Detection:** ping/pong heartbeat every ~10s; miss 2–3 → server reaps the zombie connection and unsubscribes. **Recovery:** the client tracks `last_seen_message_id`. On reconnect it sends that ID; the server replays from a **durable per-conversation log (Kafka / Redis Streams)**, not from Redis pub/sub (which is fire-and-forget and would have dropped the 20s of messages). *Design tweak it forces:* Hop-2 must use a *persistent* log, not plain Redis pub/sub — this single requirement flips the messaging-layer choice. *Trade-off:* persistence adds storage + retention policy, but it's non-negotiable for chat.

**Q4. "Why consistent hashing for Google Docs but pub/sub for chat? Aren't both just 'route to the right server'?"**
It's about **where state lives**. A Docs connection carries *expensive* state — the loaded document, pending operations, collaborator sync — that's costly to rebuild, so I want every connection for a doc pinned to *one* server, and I want scaling to move as few connections as possible: that's consistent hashing (with vnodes). Chat messages are tiny and stateless to forward, so I'd rather keep endpoint servers interchangeable and put the routing state in the pub/sub layer. *Design tweak:* for Docs I add a coordination service (ZooKeeper/etcd) and a scale-event orchestration (double-send + drain); for chat I add Redis Cluster and a least-connections LB. *Trade-off:* hashing gives locality at the cost of orchestration complexity; pub/sub gives simplicity at the cost of a SPOF/bottleneck to scale.

**Q5. "1M concurrent users, consistent hashing, one node crashes. What happens in the next 5 seconds?"**
Every connection on that node drops simultaneously (~1M/N clients). With vnodes, the crashed node's key ranges redistribute across *all* survivors rather than dumping onto one neighbor. Those clients detect the drop via failed heartbeat and reconnect; they land on their new owning server and **replay from `last_seen`** against the durable log. Risks to name: a **reconnection thundering herd** — mitigate with jittered backoff — and the **coordination/redirect service becoming the bottleneck** during mass reconnect, which I'd pre-scale or cache. *Trade-off:* consistent hashing minimizes *who* moves but can't avoid the reconnect storm from a hard crash; graceful drain avoids it only for planned scaling.

**Q6. "Online auction, final seconds, thousands of bids. How do you guarantee the highest valid bid wins with correct ordering?"**
**Funnel all bids for one auction through a single partition owner** and stamp a monotonic sequence on arrival — total order becomes trivial and last-writer/highest-bid logic is unambiguous. I partition *by auction ID* so different auctions live on different servers and the system still scales, but each auction's bid stream is single-homed. I avoid vector clocks — overkill for a product question. *Design tweak it forces:* the write path is intentionally *not* fully distributed per-auction; I trade per-auction write scalability (fine — one auction's bid rate is bounded) for a clean total order. *Trade-off:* that partition is a hotspot for a hot auction; I keep its per-message work minimal and push heavy processing downstream.

**Q7. "When would you deliberately choose 'worse' simple polling over SSE in a senior interview?"**
When latency tolerance is real (2–5s is fine), the update window is short, or real-time simply isn't the crux of the problem. Polling dodges *both* hops, needs zero special infra, survives any proxy, and takes seconds to explain — freeing time and complexity budget for the actually-hard part of the design. I'd say explicitly: "I'll start with polling so I can focus on X; we can upgrade to SSE/WebSockets if requirements demand." *Trade-off I'm accepting:* higher latency and, at scale, real read-TPS load on the DB (1M clients / 10s = 100k TPS) — which I'd blunt with keep-alive and a read cache. The point is that *choosing* the simple option deliberately, with the numbers, reads as senior; reaching for WebSockets reflexively reads as junior.

---

*End of concept note.*
