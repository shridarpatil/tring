---
title: Upgrading
description: How to upgrade a Docker Compose install, and the one-time changes some releases need.
order: 4
---

Set `TRING_TAG` in `.env` to the release you want, then:

```bash
docker compose pull
docker compose up -d
```

The `tring-gateway` container drains on restart: it stops taking new calls and lets live ones finish, for up to `TRING_GATEWAY_DRAIN_SECONDS` (300 by default). Upgrade outside call hours when you can.

The `tring` container (REST API and console) holds no calls. To restart or upgrade only it, leaving live calls alone, run `docker compose up -d tring`. It does hold agents' presence sockets: a restart disconnects every agent for a few seconds. Their widgets reconnect by themselves, and nobody is rung until they have. A `tring-gateway` restart leaves idle agents connected.

## One-time: campaigns run at the concurrency set on them

A campaign now runs at its own **Concurrent calls** and **Calls per minute**. Before, the server silently held it to 10 calls per tenant, 50 across all campaigns and 5 new calls a second, and stopped starting calls once 80 calls of any kind were up.

Five settings are no longer read, so remove them from `.env`: `TRING_CAMPAIGN_TENANT_CONCURRENT`, `TRING_CAMPAIGN_MAX_CONCURRENT`, `TRING_CAMPAIGN_STARTS_PER_SECOND`, `TRING_CAMPAIGN_TOTAL_CALL_CAPACITY` and `TRING_CAMPAIGN_RESERVED_CALLS`.

Before upgrading, check saved and scheduled campaigns. One saved with 30 concurrent calls will now really place 30, and nothing reserves lines for inbound callers any more. Lower **Concurrent calls** on any whose value your trunk cannot carry; several campaigns running at once add up.

## One-time: a full fleet answers 503

From this release a two-number connect or click-to-call that finds every gateway at its phone limit answers `503` `all phone lines are busy, try again` at once. Before, it waited up to 10 s and answered `502` `media gateway unavailable`. Nothing was dialled, so a CRM can send the request again. A request that finds a gateway with room but loses the slot still waits and answers `502` as before. No settings change; if your integration treats only `502` as "call not placed", add `503`.

## One-time: control requests go through Redis

From this release the api's requests to a gateway (two-number connect, click-to-call, campaign attempts and transferring a live call through the API) go through queues in Redis instead of the gateway's control port. See [control requests from the api](/tring/getting-started/configuration/#control-requests-from-the-api).

What changes:

- **Port `8089` is gone**, with `TRING_GATEWAY_CONTROL_ADDR` and `TRING_GATEWAY_CONTROL_URL`. Remove them from `.env`; a leftover one is ignored. The api no longer needs a network path to the gateway's control port, so a firewall rule you opened for `8089` between the two can go. The api still reaches the gateway's `/rtc` on `8087` to relay call sockets.
- **Redis is required for these requests**, version 6 or newer. Without it every connect, click-to-call, campaign attempt and transfer through the API answers `502`, and campaign attempts stay queued; there is no fallback.
- **No gateway running:** these requests answer `502` at once. A request no gateway answers within 10 s (3 s for a campaign attempt) answers `502` too, and its outcome is unknown: a gateway may have taken it at the last moment, as with a timeout before. Statuses and bodies are otherwise unchanged.
- **Phone limit:** outbound calls in progress now count against a gateway's phone limit (one slot per port of `TRING_FSPLUG_RTP_MIN`..`TRING_FSPLUG_RTP_MAX`) together with inbound calls. A connect call holds two ports and counts as two; legs an IVR dial node or an agent's dial-out from the widget places are still not counted. Before, connect and click-to-call calls were not counted, and a campaign call only once answered, so a gateway busy with outbound calls now pulls fewer inbound ones.
- **At the phone limit, connect and click-to-call wait:** a request that finds every gateway full waits for a slot for up to 10 s, then answers `502` `media gateway unavailable`. A connect needs two free slots, and while it waits, other calls are not held behind it. Before, it was attempted regardless of the limit.

Upgrade both roles together, outside call hours: `docker compose pull && docker compose up -d`. While old and new code run side by side, connect, click-to-call, campaign attempts and transfers through the API answer `502`. An old api sends them to a port a new gateway no longer has, so they fail at once. A new api queues them for an old gateway, which does not read the queues, so each waits its full deadline (10 s, 3 s for a campaign attempt) before answering `502`. Campaign attempts stay queued and go out once both roles are on the new release. There is no migration. Afterwards, place one click-to-call or connect call.

To roll back, go back to the previous image of **both** roles together. If you had set `TRING_GATEWAY_CONTROL_ADDR` or `TRING_GATEWAY_CONTROL_URL` to something other than their defaults and removed them, put them back first.

More than one gateway is still not a supported setup: recordings are written to a folder the api shares, and each gateway's media and SIP addresses are configured by hand.

## One-time: the api holds agents' presence sockets

From this release an agent's presence socket (the `/rtc` socket that sends `register`) stays on the api instead of being relayed to a gateway, and the api ends post-call wrap-ups. See [agent state in Redis](/tring/architecture/state-and-ha/#agent-state-in-redis) and [wrap-ups](/tring/architecture/state-and-ha/#wrap-ups).

What changes:

- **Restarts.** A gateway restart leaves idle agents connected and online. An api restart disconnects every agent for a few seconds: the console shows them offline, they are not rung, and their widgets reconnect by themselves. Each reconnect registers the agent again, which restarts the idle clock of every agent who is free and available: after an api restart the longest-idle order starts over. What happens to live calls is unchanged: an api restart leaves them running, and a gateway restart ends that gateway's calls after its drain.
- **`register` on a gateway.** A gateway answers `register` with an `/rtc` `error` message and closes the socket. Browsers reach `/rtc` on the api (`TRING_GATEWAY_PUBLIC_URL`), so this only matters for a client pointed at port `8087`.
- **Refused agents.** An agent the api refuses after the WebSocket opens (deleted, renamed, or the user lookup failed) gets an `error` message and a close, where the gateway used to answer HTTP 401 or 503 before the upgrade. The SDK retries with backoff either way. A token that is missing or invalid is still refused with HTTP 401.
- **Kick.** Renaming or deleting an agent closes their sockets through the `agent.kick` message on the events bus. The gateway control request `POST /control/agent-kick` is gone. About once a minute the api also checks each connected agent against the user directory and disconnects one whose user is gone or now has another SIP username.
- **Wrap-ups.** A wrap-up's deadline is stored on the call row, and the api ends the wrap-up on the agent's save or once the deadline passes, up to about a second late. No process keeps a timer, so a wrap-up survives a restart of either role. The gateway control request `POST /control/wrap-up-done` is gone. If Redis cannot take the wrap-up fact when a call ends, the agent gets no wrap-up.
- **Clocks.** The gateway writes a wrap-up's deadline with its clock and the api compares it with its own: keep the hosts' clocks within a few seconds of each other, as rings already need.
- **Redis.** The api now refuses to start when Redis is configured but only partly reachable at boot, with an error naming the failed part, as the gateway already did. An api-only process (`tring --api`) without Redis refuses `register`. Each ring now writes the agents' last-ring fact before it is published: one more Redis round trip per batch of rings, so with Redis stalled a batch can be held up for about 1 s.
- **The gateway control port** (`TRING_GATEWAY_CONTROL_URL`) now carries only click-to-call, two-number connect, campaign calls and live-call transfer through the API. [Control requests go through Redis](#one-time-control-requests-go-through-redis) later removed the port.

The api applies migration `0044_wrap_up_deadline` when it starts. It adds the column `calls.wrap_up_ends_at` and a partial index. Wrap-ups left open for more than an hour after their call ended, or on a call that never got an end time and started more than an hour ago (lost to a gateway restart or crash on an older release), are closed as `timeout`, with no `call.wrapped_up` webhook. The other open wrap-ups get a deadline from their team's or tenant's setting, counted from the call's end, and the api ends them with their webhook once it passes. Those whose deadline has already passed (a wrap-up from the last hour that the old release never closed) are closed by the api's first sweep after it starts, each sending `call.wrapped_up` at once, so a CRM may see a short burst of them. To see how many wrap-ups are open before you deploy:

```sql
SELECT count(*) FROM calls WHERE wrap_up_agent_id IS NOT NULL AND wrapped_up_at IS NULL;
```

 The migration reads `calls` twice and builds the index (not concurrently) in one transaction, and `calls` is locked for reads and writes until it finishes. If your `calls` table is large, time the migration on a copy of the database first.

Upgrade both roles together, outside call hours, the api first:

1. `docker compose pull && docker compose up -d`. The api applies the migration as it starts. A new gateway waits until the schema has it (`waiting for the main node to migrate` in its log), then starts. If you run the roles on separate hosts, start the new api before the new gateway.
2. While old and new code run side by side, agents may not connect: an old api relays `register` to a gateway, and a new gateway refuses it. Kicks can be lost, and a wrap-up saved through an old api frees the agent only about 10 s after its deadline. A wrap-up begun by an old gateway has no stored deadline; if that gateway stops before its own timer ends it, the call log keeps it open. With a new gateway and an old api, nothing ends wrap-ups at their deadline, since the old api does not sweep: the agent becomes ringable when the wrap-up fact expires, 10 s after the deadline, and the call row stays open until a new api starts, whose first sweep closes it and sends its `call.wrapped_up` late. This ends once both roles are on the new release.
3. Place one web call and one phone call.

To roll back, go back to the previous image of **both** roles together; an old api with a new gateway refuses every agent's `register`. The previous api refuses to start on a database that has migration 44 (`no migration found for version 44`), so undo the migration first, with both roles stopped:

```sql
BEGIN;
DROP INDEX calls_wrap_up_due;
ALTER TABLE calls DROP COLUMN wrap_up_ends_at;
UPDATE schema_migrations SET version = 43, dirty = false;
COMMIT;
```

Take a database backup before you run it. Wrap-ups the migration closed stay closed. Wrap-ups still open when you roll back are not ended by the previous release: the undo drops their deadline, and the previous gateway does not know them. The agent becomes ringable 10 s after the old deadline, when the wrap-up fact expires, but the call row stays open, with no `call.wrapped_up`. Roll back at a quiet moment, when few or no wrap-ups are open (the query above counts them).

In that release more than one gateway was still not a supported setup: click-to-call, connect, campaigns and live-call transfer through the API went to the one gateway in `TRING_GATEWAY_CONTROL_URL`, and recordings and per-gateway media and SIP addresses were separate work. [Control requests go through Redis](#one-time-control-requests-go-through-redis) changes the first of these.

## One-time: rings travel on the events bus

From this release a gateway rings an agent by publishing the ring on the events bus (Redis pub/sub), and the gateway holding the agent's presence socket delivers it, also when that is the same gateway. Cancels and the wrap-up form travel the same way. See [rings on the events bus](/tring/architecture/state-and-ha/#rings-on-the-events-bus).

1. Restart the api and the gateway together, outside call hours (`docker compose pull && docker compose up -d`).
2. While old and new code run side by side, rings are lost and time out as no-answers, and a ring-all can miss agents whose presence socket is on a gateway still on the old code. This ends once both are on the new release.
3. Redis pub/sub is now on the path of every ring. A ring published during a Redis blip is lost and times out as a no-answer; nothing is retried.
4. The gateway now refuses to start when Redis is configured but only partly reachable at boot (some of the presence cache, the event publisher and the event subscriber connected, some did not). The startup error names the failed part and the process exits. (If the part that failed is the presence cache and gateway auth is on, the gateway exits earlier with the auth error, which does not name a part.) Fix Redis, or unset `TRING_REDIS_ADDR` to run a single gateway without Redis. A Redis that is wholly unreachable at boot is handled as before: see [database and cache](/tring/getting-started/configuration/#2-database-and-cache).
5. Keep the hosts' clocks within a few seconds of each other: each ring carries an expiry, its ring time plus 5 s, that the gateway holding the socket compares with its own clock. A popup is withdrawn early only when that clock is ahead of the ringing gateway's by more than 5 s.

An inbound call pulled by any gateway can now ring any agent. In that release more than one gateway was still not supported: restarting the gateway that held the presence sockets disconnected every agent until their widget reconnected, and click-to-call, connect, campaigns and the api's control requests went to one gateway address. [The api holds agents' presence sockets](#one-time-the-api-holds-agents-presence-sockets) changes the first of these: a gateway restart no longer disconnects agents. [Control requests go through Redis](#one-time-control-requests-go-through-redis) changes the second.

## One-time: agent state moves to three keys in Redis

From this release the gateway decides whether to ring an agent from three Redis facts (online, on a call, in wrap-up) instead of its own memory. See [agent state in Redis](/tring/architecture/state-and-ha/#agent-state-in-redis).

1. Restart the api and the gateway together, outside call hours (`docker compose pull && docker compose up -d`).
2. For up to 30 s after the restart the console can show agents offline, until their sockets reconnect and write the new keys. An agent is rung again as soon as their socket reconnects.
3. The old `presence:agent:*` keys are no longer read and expire by themselves.
4. With Redis, a wrap-up now survives a gateway restart: the agent stays in wrap-up for the remaining time plus 10 s, click-to-call for them answers "agent busy" meanwhile, and they have no form to save that would end it early.
5. If Redis is unreachable, nobody is rung until it is back.

In that release a second gateway was not yet usable: a ring was delivered only by the gateway holding the agent's presence socket. [Rings on the events bus](#one-time-rings-travel-on-the-events-bus) changes that.

## One-time: the api serves `/rtc`

From this release browsers connect to `/rtc` on the api (`:8085`), and the api relays each socket to a gateway. They no longer connect to the gateway's port `8087`. Media is unchanged: it still goes straight from the browser to the gateway's UDP ports. See [the call path](/tring/architecture/overview/).

Do this outside call hours:

1. Upgrade the api and the gateway together (`docker compose pull && docker compose up -d`). An old gateway does not announce the address the api relays to.
2. Set `TRING_GATEWAY_PUBLIC_URL` in `.env` to the api's public URL, for example `https://tring.example.com`. A `.env` written before this release has it on port `8087`, which makes browsers skip the relay.
3. If a gateway runs on another machine than the api, make sure `TRING_GATEWAY_CIDRS` on the api covers its private address. The gateway announces that address itself: its `/rtc` port on the address it reaches Redis from. Its startup log line `gateway listening` shows it as `rtc_advertise`. Set `TRING_GATEWAY_RTC_ADVERTISE` on the gateway only when the api cannot reach that address, for example `10.0.0.5:8087` for a gateway in a bridge network or behind NAT.
4. In your reverse proxy, move the `/rtc` upstream from `8087` to `8085`. Keep the WebSocket upgrade headers (`Upgrade` and `Connection`) and the long read timeout. The token is in the query string of `/rtc`, so make sure the proxy's own access log does not record it.
5. Keep port `8087` private. The gateway listens on every interface by default, so close it in the firewall or bind `TRING_GATEWAY_ADDR` to a private address. Only the api should reach it.
6. Place one web call and one phone call.

To roll back, go back to the previous image for both and revert the proxy line to `8087` (and `TRING_GATEWAY_PUBLIC_URL`).

Your integrations should be on an SDK release that keeps a call's audio when its socket drops (see [When the connection drops](/tring/sdk/javascript-api/#when-the-connection-drops)). From now on an api restart drops every `/rtc` socket. Live calls continue, and only that SDK rejoins them. With an older SDK, an api restart cuts the audio and may end live calls.

## One-time: the app and the gateway in separate containers

From this release `docker-compose.yml` runs the one `tring` image as two containers: `tring` (the app: REST API, console) and `tring-gateway` (the call plane). Before, one `tring` container ran both.

1. Fetch the new `docker-compose.yml` (see step 2 under [the single `tring` image](#one-time-the-single-tring-image) below).
2. Outside call hours, run `docker compose pull && docker compose up -d`. The old `tring` container drains its calls and stops, then both new ones start.
3. Check that `curl -s localhost:8087/healthz` returns 200, then place one web call and one phone call.

`.env` needs no changes, and both containers read it. Call-plane logs (calls, `/rtc`, recordings) are now in `docker logs -f tring-gateway`; API and console logs stay in `docker logs -f tring`.

## One-time: sounds move into Postgres

From this release every sound (uploads, synthesized prompts, campaign audio) is also stored in Postgres, and the gateway reads a sound that is missing from its sounds folder from there. Nothing to configure.

- On its first start the new api copies the sounds already in `TRING_AUDIO_DIR` into the database, once. Look for `audio: existing sounds copied to the database` with a `copied` count in the api log; a failure is logged as an error and retried on the next start.
- Database backups now include the sound library, so the database grows by its size.
- After that log line, the sounds folder is only a local copy: a file removed from it comes back from the database the next time it is played or previewed. Files larger than 64 MB and leftover temporary files are not copied.

## One-time: the inbound queue

From this release inbound phone and WhatsApp calls are no longer sent straight to the gateway: FreeSWITCH holds each call ringing and the gateway pulls it (see [the inbound queue](/tring/getting-started/configuration/#the-inbound-queue)). Both images change, and they must be upgraded together:

- The new `tring-freeswitch` image only works with the new `tring`. With an old `tring`, every inbound phone call rings and is never answered.
- `docker compose pull && docker compose up -d` upgrades both. FreeSWITCH restarts, which drops calls in progress, so do it outside call hours.
- Redis is now required for inbound phone calls, not only for web-call tokens.
- `TRING_GATEWAY_ADVERT_IP` and `TRING_GATEWAY_SIP_PORT` are no longer read; remove them from `.env`. Two new optional settings exist, `TRING_PARK_SECONDS` and `TRING_GATEWAY_CIDRS`; the defaults are right for a single host.
- Afterwards, place one inbound phone call. To roll back, go back to the previous tag for both images together.

One new thing your CRM may see: a call that ends before Tring picks it up is now recorded, with `hangup_cause: "missed"`, and sends `call.ended` without a `call.started` first (see [missed calls](/tring/features/recording-and-call-logs/#missed-calls)).

## One-time: the single `tring` image

From this release Tring ships as one image, `shridh0r/tring`, which runs both the api role (REST API, console) and the gateway role (call plane). The old `tring-api` and `tring-gateway` images get no new versions.

If you track `:develop`, `docker compose pull` with the old `docker-compose.yml` still succeeds but keeps the old version, with no error. (With a pinned release tag the old images don't exist, so the pull fails loudly.) You have to switch to the new `docker-compose.yml` once:

1. Back up `docker-compose.yml`.
2. Fetch the new `docker-compose.yml` for the version you're moving to. Either run the installer with that version, `TRING_VERSION=<new tag> sh install.sh` (`develop` for `:develop`), or copy `docker-compose.yml` from the repository at that tag. Running `install.sh` without `TRING_VERSION` re-fetches the version already in `.env`, which is the old compose.
3. Set `TRING_TAG` in `.env` to the same version.
4. Outside call hours, run:

   ```bash
   docker compose pull
   docker compose up -d --remove-orphans
   ```

   `--remove-orphans` stops the old `tring-api` and `tring-gateway` containers. Without it they keep running and hold the ports the new `tring` container needs (`:8085`, `:8087`), so it can't start.
5. Check that `curl -s localhost:8087/healthz` returns 200, then place one web call and one phone call.

Apart from `TRING_TAG`, your `.env` needs no changes.

One behaviour change: the api and the call plane now restart together, so a deploy that only changes the api also drains live calls.
