---
title: "State & high availability"
description: "What state Tring holds, what survives a restart, and how it scales and deploys."
order: 2
label: State & high availability
---

**Status:** design / decision doc. Defines what state Tring holds, what survives a
restart, how we scale, and how we deploy without dropping the world. Companion to
[Architecture](/tring/architecture/overview/).

---

## 1. Why this doc exists

Tring's gateway and orchestrator hold **in-process call state** (SFU rooms,
PeerConnections, ESL channels, the masking pool). That has two consequences we
must design around deliberately, not discover in an incident:

- A process restart **drops the calls that process is anchoring**.
- You **cannot** put N gateways behind a round-robin LB and expect calls to work —
  a call's media lives in exactly one process.

This doc commits to a posture for both.

## 2. The core constraint (read this first)

**Media state is process-bound and cannot be migrated.** A live WebRTC
`PeerConnection`, an RTP socket, a DTLS-SRTP session, an SFU fan-out track, or a
FreeSWITCH channel **cannot be moved to another process** — they're bound to the
OS sockets and crypto state of the process that created them. This is true of
*every* media server (mediasoup, Janus, FreeSWITCH itself), not a Tring choice.

Therefore **"make active calls survive a restart" is not an achievable goal** and
we will stop treating it as one. The achievable goals are:

1. **Contain the blast radius** — one node's restart affects only *its* calls.
2. **Drain gracefully** — a planned deploy finishes or sheds calls cleanly, it
   doesn't guillotine them mid-sentence.
3. **Recover NEW-call capacity fast** — a restarted/replacement node serves new
   calls within seconds, with correct system state.
4. **Leave no orphans** — a dropped call's CDR is *settled*, never stuck
   `answered` forever; presence/locks self-heal.

Reconnect ≠ restart: a *transient socket drop with the page still alive* IS
recoverable (the room grace window + `sessionToken` reattach, already built).
Only the signalling socket is lost there: the gateway keeps the call's SFU peer
for the grace window, and an SDK that rejoins with `resume_media` gets it back
(`joined` with `media_kept`), so the audio never stops. A *process restart* or
*full page navigation* is not recoverable — the media is gone. We keep the
grace window for the former and design the posture around the latter.

## 3. State inventory

State falls into three classes. The design hinges on classifying each correctly.

### Class A — Media / session state (process-bound, NOT relocatable)
| State | Where |
|---|---|
| SFU rooms, publications, fan-out tracks, ports | gateway `internal/media/sfu` |
| PeerConnections, RTP sockets, DTLS sessions | gateway (pion) |
| Room participants + grace timers | gateway `internal/media/room` |
| Inbound ESL connection + per-call channels | orchestrator ↔ FreeSWITCH |
| FreeSWITCH channels / bridges | FreeSWITCH |

→ **Dies with the process. Not externalizable. Drain, don't migrate.**

### Class B — Coordination / lookup state (SHOULD be externalized)
| State | Where today | Durable? |
|---|---|---|
| Agent state: online, on a call, in wrap-up (see below) | Redis (TTL keys) | ✅ already Redis |
| Online list per tenant, call to resume, open wrap-up form | Redis (TTL keys) | ✅ already Redis |
| Single-use token jti | Redis `SetNX` | ✅ already Redis |
| Queue depth | Redis (orchestrator writes) | ✅ ephemeral, fine |
| CDR "in progress" (which calls are live) | gateway `callcdr` in-memory + `calls.status='answered'` | ⚠️ row is durable but no liveness link |
| Last ring per agent | Redis (TTL keys) | ✅ Redis |
| Wrap-up deadline | Postgres (`calls.wrap_up_ends_at`) | ✅ no process keeps a wrap-up timer |
| pending rings | gateway in-memory | ❌ (derivable; acceptable) |

→ **The consistency-critical ones (presence, masking, CDR liveness) must live in
Redis/Postgres so the system view is correct across restarts and nodes.**

#### Agent state in Redis

What decides whether an agent can be rung is three separate facts, each written only by the process that owns it:

| Fact | Key | Written by | Lifetime |
|---|---|---|---|
| Online | `presence:online:<tenant>:<agent>` | the api, which holds the agent's presence socket | 30 s, refreshed every 10 s |
| On a call | `presence:oncall:<tenant>:<agent>`, a sorted set with one entry per gateway holding a leg | each gateway, its own entry only | each entry 30 s after its last refresh, refreshed every 10 s |
| In wrap-up | `presence:wrapup:<tenant>:<agent>` | written by the gateway that ended the call; cleared by whichever process ends the wrap-up (see [wrap-ups](#wrap-ups)) | the wrap-up's deadline plus 10 s |

The status the console shows is derived from them: on a call if any entry in the on-call set is unexpired (even with no presence socket), otherwise offline if there is no online key, otherwise in wrap-up if there is a wrap-up key, otherwise online. The wrap-up key is written before the on-call entry is cleared, so there is no moment when an agent looks free between the two.

The gateway rings an agent only when all of these hold: online, not on a call, not in wrap-up, not Away, and not reserved by another ring in progress. The ring reaches the agent's presence socket on the api over the events bus (below). The gateway also keeps its own record of the call legs it holds and checks it as a second guard. Reads on the ring path are bounded at 500 ms.

Four more facts serve agents whose presence socket is on the api while their call is on a gateway:

| Fact | Key | Written by | Used for |
|---|---|---|---|
| Online list | `presence:onlineset:<tenant>`, a sorted set scored by each member's expiry | with every online key, by the same process | a ring-all with no member list rings the tenant's online agents |
| Call to resume | `presence:resume:<tenant>:<agent>` | the gateway holding the agent's dropped call leg; lives for the grace window | a page that connects is offered `resume-call` for it |
| Wrap-up form | `presence:wrapupform:<tenant>:<agent>:<call>` | with the wrap-up key, by the same gateway | a page that connects mid-wrap-up is shown the form |
| Last ring | `presence:ring:<tenant>:<agent>`: the room, the ring's expiry, and whether it was cancelled | the ringing gateway, before it publishes each ring or cancel | a page that connects while a ring is out: a cancelled or expired ring's popup is withdrawn, a live one's expiry is armed. No ring is sent again |

When a presence socket connects, the api reads the call to resume, the wrap-up form and the last ring from these facts only. If Redis does not answer within 500 ms the page is offered none of them.

- **Redis unreachable:** a fact that cannot be read means the agent is not rung, so nobody is rung until Redis is back. The 500 ms bound holds against a Redis that has stopped answering, not only one that refuses connections: the Redis client gives up at the caller's deadline instead of waiting out its own 3 s read timeout. Writes are best-effort with the same 500 ms bound. Every 10 s the gateway sets again its on-call entries and retries the on-call clears that did not land. A retry is dropped once the entry has expired on its own, or when the gateway has a new leg for that agent since, so a retry never frees an agent who is busy again. A wrap-up's clear that fails is retried a few times at once, then by the process that ended the wrap-up: the api on each sweep pass, a gateway (an agent placing a call, or a wrap-up it could not start) on each 10 s refresh, until the fact would have expired anyway. A clear that lands then publishes the agent `online` if they are free. Each retry pass stops at its first failure and keeps the rest for the next one, so a stalled Redis costs a pass one bounded try. A failed online clear is not retried: the key expires in 30 s, and until then a ring to that agent reaches no socket and times out as a no-answer.
- **Away:** read from the cache, then from the database. If neither answers, the agent is not rung. A gateway started without its database connection has no Away lookup, so it does not ring an agent whose Away flag is not cached, although the console shows that agent as online.
- **Without Redis:** one `tring` process running both roles keeps the same facts in memory, carries rings on an in-process bus and holds the presence sockets in its api role, so rings and the console's online badge work without Redis on that one process. An api-only process (`tring --api`) without Redis does not serve presence sockets: it answers `register` with an `error` message and closes the socket. A gateway-only process (`tring --gateway`) never serves them.
- **Clock:** on-call entries expire by wall-clock time, and a wrap-up's deadline is written with the gateway's clock and compared with the api's, so keep the servers' clocks within a few seconds of each other.
- **Half-connected Redis:** the api role and the gateway role each refuse to start when Redis is configured but only partly reachable at boot: some of the presence store, the event publisher and the event subscriber connected and some did not. They must all be on Redis or all in-process, since a mix would ring agents through a bus their sockets are not on. The startup error names the role and the failed parts, and the process exits. (If the part that failed is the presence cache and gateway auth is on, the gateway exits earlier with the auth error, which does not name a part.) A Redis that is configured but wholly unreachable at boot is not a partial connection: each part logs a warning and falls back as if `TRING_REDIS_ADDR` were empty. With `gateway_require_auth` on (the default) the gateway then refuses to start anyway, because single-use call tokens need Redis. With it off, a `tring` process running both roles starts with presence and rings in-process, as one process that other processes cannot see. A gateway-only process starts too, but rings no agent: their presence sockets are on an api it cannot reach without Redis. An api-only process starts and refuses `register`. None of them switches to Redis when Redis comes back: restart it.

#### Rings on the events bus

Agents' presence sockets are held by the api (`internal/agentsock`); a gateway holds none. A gateway publishes each ring on the tenant's events channel (`tring:events:<tenant>`, Redis pub/sub; the in-process bus without Redis), and the api, the holder of the agent's socket, delivers it. There is one path for one gateway or several, and Redis pub/sub is on the path of every ring. These messages are never forwarded to the dashboard stream.

| Message | From → to | Data |
|---|---|---|
| `agent.deliver` | the gateway running the call (rings, cancels, the wrap-up form), or the process ending a wrap-up (`wrap-up-end`) → the holder of the agent's socket | `sip`, `kind` (`ring`, `cancel`, `wrap-up`, `wrap-up-end`), `msg` (the `/rtc` message), `expires_ms` (rings only) |
| `agent.decline` | the holder of the agent's socket → every gateway | `sip`, `room`; only the gateway ringing that room for that agent acts on it |
| `agent.kick` | the api that renamed or deleted the agent → every holder | `sip`; the holder closes every socket of that agent, and the agent goes offline |

- **What reaches the browser:** the holder accepts only the `/rtc` message type that matches `kind` (`incoming`, `incoming-cancel`, `wrap-up`, `wrap-up-end`), rebuilds it from that type's own fields and sends it to the agent's newest tab. Anything else is dropped and logged without its contents. The tenant is the channel's, never a field of the message. Number masking is applied by the ringing gateway when it builds the ring.
- **Order:** messages for one agent reach the socket in the order they were published. Each presence socket has its own queue, so a stalled socket delays only its own agent.
- **Answering:** the agent's call socket is relayed by the api to the gateway holding the room. That gateway still checks the answer against the invite it holds in memory, so only an agent it rang gets in.
- **Lost messages are not retried.** Publishing is best-effort and bounded at 500 ms. A lost ring is a no-answer: the ring times out, the agent's claim is released and the router moves on. Every ring carries an expiry, its ring time plus 5 s: if its cancel is lost, the holder withdraws the popup itself then. Until the popup goes, the agent's widget declines at once any ring for another call, so the agent is not offered other calls meanwhile. A lost `wrap-up-end` is covered by the form's own deadline.
- **Clock:** the expiry is the ringing gateway's wall clock compared on the holder's. It is the ring time plus 5 s, so a popup is withdrawn before its ring ends only when the holder's clock is ahead of the ringing gateway's by more than 5 s. A holder whose clock is behind keeps a popup whose cancel was lost up for that much longer. Keep the hosts' clocks within a few seconds of each other.
- **A ring is counted as rung when it is published**, on the call's timeline too: the ringing gateway cannot know whether a socket received it.
- **Late decline:** a decline is ignored when the ringing gateway no longer holds that agent's invite: the ring timed out, was cancelled or was answered. The agent may be rung again for that call in a later round.
- **Each ring costs one more Redis round trip:** before publishing a batch of rings or cancels, the gateway writes the agents' last-ring facts in one write (see above). Each write and publish is bounded at 500 ms, so with Redis stalled a ring batch can be held up for about 1 s.
- **A reconnect mid-ring:** when an agent's socket drops and comes back while a ring is out (for example across an api restart), the api reads the last ring: a popup whose ring was cancelled or has expired is withdrawn, and a live one is withdrawn at its expiry. The ring itself is not sent again.
- **Kick:** renaming an agent's SIP username or deleting the agent publishes `agent.kick`, and their sockets close. A kick lost in a Redis blip is caught by the api's own check: about once a minute it looks up each connected agent in the user directory, and closes the agent's sockets when the user is gone or the SIP username now belongs to another user. A lookup that fails closes nothing.

#### Wrap-ups

No process keeps a wrap-up timer. When an answered call ends into a wrap-up, the gateway writes the wrap-up fact (before it clears the agent's on-call entry, so the agent never looks free in between), then stores the wrap-up's deadline on the call row (`calls.wrap_up_ends_at`) and sends the form. The wrap-up then ends in one of three ways, two of them on the api:

- **Save:** the agent's save (`POST /v1/sdk/calls/wrap-up`) closes the row and ends it at once.
- **Deadline:** about once a second the api closes the open rows whose deadline has passed, as `timeout`, so a timed-out wrap-up can end up to about a second late.
- **A new call:** an agent who places a call ends their own wrap-up first; the gateway closes the row.

Exactly one of these closes each row, and `call.wrapped_up` is sent once, by whichever did. Ending a wrap-up always does the same steps in the same order: clear the wrap-up fact if it is still this call's; then, if the agent is online and on no other call, restart their idle clock (unless they are Away) and publish them `online`; then send `wrap-up-end` to their socket.

- **Across a restart:** a wrap-up survives a restart of either role. With the gateway down, the api still ends it at its deadline. With the api down, its first sweep after it is back ends whatever came due meanwhile, and the agent's form comes back when their socket reconnects.
- **Redis at call end:** if the gateway cannot write the wrap-up fact when the call ends, the agent gets no wrap-up and is free at once. A write that timed out may still have landed: the gateway then clears it, and if Redis is still stalled its refresh retries the clear every 10 s and publishes the agent `online` once it lands.
- **Without Redis:** the wrap-up fact is in the memory of the one `tring` process and is lost if it restarts; the row's deadline is not, and the sweep closes the row.

### Class C — Durable record (already correct)
Postgres (`calls`/CDR, tenants, agents, flows, numbers), finished recordings
(local volume → S3). These survive everything. No change.

Sounds (IVR prompts, hold music, campaign audio) are in this class too: their
bytes are in Postgres (`audio_files`). Each role's `audio_dir` is a local copy
that refills from the table, so a gateway does not share a folder with the api
and a lost folder loses nothing.

## 4. Failure modes today

| Event | Result today | Acceptable? |
|---|---|---|
| Transient WS drop, page alive (gateway up, e.g. a proxy restart in front of `/rtc`) | the media connection is kept and the audio continues; the SDK rejoins with its session token + `resume_media` for up to 28 s (inside the 30 s grace), then the call ends. An older SDK closes its media and rejoins with a fresh one (up to 3 attempts; audio gap while it reconnects) | ✅ handled |
| API restart | every `/rtc` socket drops (the api holds the relayed sockets and agents' presence sockets); live calls continue, since the gateway keeps their media, and an SDK with reconnect-with-media-kept rejoins them (see [When the connection drops](/tring/sdk/javascript-api/#when-the-connection-drops)); an older SDK closes its media and rebuilds it, with an audio gap, and the call may end. Agents show offline for the few seconds until their SDK reconnects by itself, and are not rung meanwhile; each reconnect registers the agent again and restarts the idle clock of every free, available agent, so the longest-idle order starts over; open wrap-ups are not affected | ✅ handled (newer SDK) |
| Gateway restart/crash | all its calls drop (media is in-process); the SDK's rejoin is refused (`call ended`) or times out at 28 s, and the call ends; **CDRs stuck `answered`**; agents' presence sockets are on the api, so idle agents stay connected and online; presence self-heals (TTL): the dead gateway's on-call entries keep the agents who were on its calls unringable for up to 30 s; an open wrap-up still ends at its deadline | ⚠️ orphaned CDRs |
| Orchestrator restart | FS-path calls drop; **masking pool lost** (active masked calls misroute) | ❌ masking loss |
| Deploy (`docker compose up`) | hard kill mid-call | ❌ no drain |
| Add a 2nd gateway | the api relays each call's `/rtc` sockets to the gateway holding the call, an inbound call on any gateway rings any agent over the events bus, and connect, click-to-call, campaign attempts and transfers through the API reach whichever gateway pulls them from the Redis control queues. Recordings are still written to a folder the api shares, and each gateway's media and SIP addresses are still configured by hand | ❌ not yet supported |
| Redis pub/sub blip | rings and cancels published during it are lost: a lost ring times out as a no-answer and the router moves on; a lost cancel's popup is withdrawn at the ring's expiry, and until then the widget declines that agent's rings for other calls | ⚠️ accepted |
| Gateway down, inbound phone call arrives | caller keeps ringing in FreeSWITCH (parked); answered when a gateway is back, else ends at `TRING_PARK_SECONDS` and is recorded as missed | ✅ handled (inbound queue) |
| Gateway dies holding a call it pulled but had not answered | its heartbeat expires (15 s); the api puts the call back at the front of the queue | ✅ handled |
| Redis or api down | inbound phone calls ring unanswered to the park limit (no fallback); a caller who hangs up while Redis is down leaves no missed-call record | ⚠️ accepted |
| Gateway down, outbound call requested (connect, click-to-call, transfer through the API) | with no live gateway the api answers 502 at once. A gateway that crashed keeps its heartbeat for up to 15 s, and a connect or click-to-call in that window waits its full deadline (10 s), then answers 502. A transfer in that window answers at once when a live gateway holds the call; if the live gateway answers that it does not hold it (404) while the dead one is still listed, the transfer waits out its deadline and answers 502, since the dead one might have held it. A draining gateway takes no new call: once its heartbeat says so (within 5 s of the drain starting) a connect or click-to-call with no other gateway answers 502 at once, and before that it waits out its deadline; a transfer of one of its own calls still works. A campaign attempt stays queued and is dispatched again once a gateway is back | ✅ handled |
| Redis down | no connect, click-to-call, campaign attempt or transfer reaches a gateway: each answers 502 (an api started without Redis logs an error at start); campaign attempts stay queued. For inbound calls see "Redis or api down" | ⚠️ accepted |
| Redis unreachable from the api (Redis configured) | the api cannot find a gateway for a new `/rtc` socket (a new call, answering a ring, a rejoin), so it closes it with 1013 and the SDK retries; sockets already relayed are not affected | ⚠️ accepted |

## 5. The posture (decisions)

### P1 — Anchored calls, graceful drain. Never migrate media.
A call is anchored to one node for its lifetime. We do **not** build live media
migration. Availability comes from draining + fast capacity recovery, not from
keeping individual calls alive across a restart.

### P2 — Scale in cells (shared-nothing media), not by sharing call state.
The scaling unit is a **cell**: one co-located `{FreeSWITCH + orchestrator +
gateway}`. A call lives entirely within one cell. Cells share **only** Postgres +
Redis (coordination + records), never call/media state. Scale by adding cells; a
**router** assigns each new call to a cell and pins all of that call's legs +
sockets to it.

Rationale: this sidesteps the impossible problem (moving media between nodes) and
matches the existing reality (gateway/orchestrator already bind per-FreeSWITCH).
It's the standard shape for stateful real-time systems.

### P3 — Externalize Class-B state.
- **CDR liveness** → a restarted/peer node, and a reconciliation sweep, must be
  able to tell a live call from an orphaned row (see P5).
- Presence, jti, queue depth: already external. Keep.

### P4 — Graceful drain on deploy (SIGTERM).
On shutdown signal each node:
1. Fails its **readiness** probe → the router stops sending it new calls.
2. Keeps serving existing calls until they end **or** a `drain_timeout` (e.g.
   60–120s) elapses.
3. On timeout, sheds remaining calls *cleanly* — sends each leg a terminal
   `ended`, settles its CDR — then exits.
Rolling deploys then move new traffic to new nodes while old calls finish on old
nodes. No mid-call guillotine.

### P5 — Reconciliation sweeper for orphans.
A periodic job (in the API, the system-of-record service) settles state that a
dead node left behind:
- `calls` rows `answered`/`ringing` with **no live anchor** and `started_at`
  older than `max_call_seconds` → mark `ended` (cause `node_lost`) + finalize.
- Liveness signal options: a per-call heartbeat key in Redis written by the
  anchoring node (TTL ~30s), absence = dead; or a node-id stamped on the call +
  a node-liveness key. The sweeper trusts the absence of the heartbeat.
This guarantees **no CDR is stuck `answered`** and the dashboard on-call count is
eventually correct even after an ungraceful crash.

### P6 — Routing & affinity rules.
- **Affinity key = call/room id.** Every leg of a call (visitor offer, agent
  answer, the phone leg) and the related sockets must reach the **same gateway**.
- **Agent homing:** an agent's browser connects to **one** gateway (their cell);
  presence in Redis is global (any cell can *see* who's online) but *ringing*
  them routes the call into their cell. Cross-cell media bridging is a non-goal
  for v1 (see §7).
- Mechanism: sticky routing at the edge (consistent-hash on call id, or the
  guest-credentials/agent-token mint returns a cell-pinned gateway URL — the mint
  already returns `gateway_url`, so it's the natural place to pin a cell).

## 6. What to build (mapped to current code)

| Item | Where | Effort |
|---|---|---|
| Per-call liveness heartbeat (node writes, sweeper reads) | gateway `callcdr` + orchestrator runner → Redis | M |
| Reconciliation sweeper | new job in the api role (system of record) | S |
| Graceful drain (SIGTERM → readiness false → drain → shed) | `cmd/tring` (gateway role) + signaling (done) | M |
| Readiness vs liveness probes split | all three binaries (`/readyz` vs `/healthz`) | S |
| Cell-pinned gateway URL in the mints | `internal/api` guest-credentials / agent token | M |
| Edge router / cell selection | new (only when >1 cell is real) | L — defer |

## 7. Non-goals (explicit)

- **Live call migration** between nodes. Impossible for media; we don't attempt it.
- **Cross-cell media bridging** (a call in cell A talking to an agent homed in
  cell B). Deferred — single-cell vertical scale covers near-term load; design the
  router so it's *possible* later, don't build it now.
- **Surviving a process restart with the call intact.** Not a goal (§2).
- **HA of FreeSWITCH itself** (carrier-grade SIP redundancy). Separate concern;
  the plug boundary (`room.PstnGateway`) lets us swap in a redundant trunk stack
  later without touching call logic.

## 8. Phasing

1. **Correctness first (single cell):** liveness heartbeat + reconciliation
   sweeper (P5). Closes the "stuck CDR" gap with zero scaling work. *This is the high-value, low-cost start.*
2. **Operability:** graceful drain + readiness probes (P4). Makes deploys
   non-disruptive on a single cell.
3. **Scale-out:** cell-pinned mints + edge router (P2, P6). Only when one cell's
   ceiling (≈150–300 concurrent calls, per [Architecture](/tring/architecture/overview/) §12) is in sight.

## 9. Open questions

- **Agent homing across cells.** If agents and inbound calls land in different
  cells, ringing requires either cross-cell bridging (non-goal) or routing the
  call to the agent's cell. Acceptable while single-cell; needs a decision before
  multi-cell. Likely answer: route by *agent/team availability* at call setup so
  the call is born in a cell that can serve it.
- **Heartbeat store = Redis.** Redis is already a hard dependency when gateway
  auth is on; using it for call liveness is consistent, but it makes Redis
  load-bearing for CDR correctness too. Acceptable, but note the dependency.
- **Drain timeout vs `max_call_seconds`.** A drain that waits for the longest
  call could block a deploy for the tenant's max call duration. Cap drain at a
  fixed window and shed the rest (P4 step 3).
