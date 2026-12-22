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
| Single-use token jti | Redis `SetNX` | ✅ already Redis |
| Queue depth | Redis (orchestrator writes) | ✅ ephemeral, fine |
| CDR "in progress" (which calls are live) | gateway `callcdr` in-memory + `calls.status='answered'` | ⚠️ row is durable but no liveness link |
| pending rings, wrap-up timers | gateway in-memory | ❌ (derivable; acceptable) |

→ **The consistency-critical ones (presence, masking, CDR liveness) must live in
Redis/Postgres so the system view is correct across restarts and nodes.**

#### Agent state in Redis

What decides whether an agent can be rung is three separate facts, each written only by the process that owns it:

| Fact | Key | Written by | Lifetime |
|---|---|---|---|
| Online | `presence:online:<tenant>:<agent>` | the process holding the agent's presence socket | 30 s, refreshed every 10 s |
| On a call | `presence:oncall:<tenant>:<agent>`, a sorted set with one entry per gateway holding a leg | each gateway, its own entry only | each entry 30 s after its last refresh, refreshed every 10 s |
| In wrap-up | `presence:wrapup:<tenant>:<agent>` | the gateway that ended the call | the wrap-up time plus 10 s |

The status the console shows is derived from them: on a call if any entry in the on-call set is unexpired (even with no presence socket), otherwise offline if there is no online key, otherwise in wrap-up if there is a wrap-up key, otherwise online. The wrap-up key is written before the on-call entry is cleared, so there is no moment when an agent looks free between the two.

The gateway rings an agent only when all of these hold: online, not on a call, not in wrap-up, not Away, not reserved by another ring in progress, and the agent's presence socket is on this gateway. The gateway also keeps its own record of the legs and wrap-ups it holds and checks it as a second guard. Reads on the ring path are bounded at 500 ms.

- **Redis unreachable:** a fact that cannot be read means the agent is not rung, so nobody is rung until Redis is back. The 500 ms bound holds against a Redis that has stopped answering, not only one that refuses connections: the Redis client gives up at the caller's deadline instead of waiting out its own 3 s read timeout. Writes are best-effort with the same 500 ms bound. Every 10 s the gateway sets again the facts it holds (its on-call entries and running wrap-ups) and retries the on-call and wrap-up clears that did not land. A retry is dropped once the fact has expired on its own, or when the gateway has set that fact again since (a new leg or a new wrap-up for the same agent), so a retry never frees an agent who is busy again. A failed online clear is not retried: the key expires in 30 s, and no gateway rings an agent whose presence socket it does not hold.
- **Away:** read from the cache, then from the database. If neither answers, the agent is not rung. A gateway started without its database connection has no Away lookup, so it does not ring an agent whose Away flag is not cached, although the console shows that agent as online.
- **Wrap-up across a restart:** with Redis, a wrap-up outlives a gateway restart: the key stays for the remaining time plus 10 s, and only the gateway that wrote it could clear it early. Until it expires the agent is not rung, and click-to-call for that agent answers "agent busy". The restarted gateway does not have the wrap-up any more, so the agent has no form to save that would end it early. Without Redis the gateway's in-memory state, wrap-ups included, is lost on restart, and the agent is free as soon as they reconnect.
- **Without Redis:** a process that runs the gateway role keeps the same facts in memory, so the console's online badge works without Redis. An api-only process without Redis cannot read them.
- **Clock:** on-call entries expire by wall-clock time, so keep the servers' clocks within a few seconds of each other.
- **Still one gateway:** a ring is delivered only by the gateway holding the agent's presence socket, so these shared facts do not yet make a second gateway usable.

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
| API restart | every `/rtc` socket drops (the api holds the relayed sockets); live calls continue, since the gateway keeps their media, and an SDK with reconnect-with-media-kept rejoins them (see [When the connection drops](/tring/sdk/javascript-api/#when-the-connection-drops)); an older SDK closes its media and rebuilds it, with an audio gap, and the call may end | ✅ handled (newer SDK) |
| Gateway restart/crash | all its calls drop (media is in-process); the SDK's rejoin is refused (`call ended`) or times out at 28 s, and the call ends; **CDRs stuck `answered`**; presence self-heals (TTL): the dead gateway's on-call entries keep the agents who were on its calls unringable for up to 30 s, even after they reconnect to another gateway or the restarted one; a wrap-up outlives the restart for its remaining time plus 10 s (with Redis) | ⚠️ orphaned CDRs |
| Orchestrator restart | FS-path calls drop; **masking pool lost** (active masked calls misroute) | ❌ masking loss |
| Deploy (`docker compose up`) | hard kill mid-call | ❌ no drain |
| Add a 2nd gateway | the api relays each call's `/rtc` sockets to the gateway holding the call, but an agent is rung only by the gateway their presence socket is on, so this release does not yet make more than one gateway work | ❌ not yet supported |
| Gateway down, inbound phone call arrives | caller keeps ringing in FreeSWITCH (parked); answered when a gateway is back, else ends at `TRING_PARK_SECONDS` and is recorded as missed | ✅ handled (inbound queue) |
| Gateway dies holding a call it pulled but had not answered | its heartbeat expires (15 s); the api puts the call back at the front of the queue | ✅ handled |
| Redis or api down | inbound phone calls ring unanswered to the park limit (no fallback); a caller who hangs up while Redis is down leaves no missed-call record | ⚠️ accepted |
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
