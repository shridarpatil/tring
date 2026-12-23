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

The `tring` container (REST API and console) holds no calls. To restart or upgrade only it, leaving live calls alone, run `docker compose up -d tring`.

## One-time: rings travel on the events bus

From this release a gateway rings an agent by publishing the ring on the events bus (Redis pub/sub), and the gateway holding the agent's presence socket delivers it, also when that is the same gateway. Cancels and the wrap-up form travel the same way. See [rings on the events bus](/tring/architecture/state-and-ha/#rings-on-the-events-bus).

1. Restart the api and the gateway together, outside call hours (`docker compose pull && docker compose up -d`).
2. While old and new code run side by side, rings are lost and time out as no-answers, and a ring-all can miss agents whose presence socket is on a gateway still on the old code. This ends once both are on the new release.
3. Redis pub/sub is now on the path of every ring. A ring published during a Redis blip is lost and times out as a no-answer; nothing is retried.
4. The gateway now refuses to start when Redis is configured but only partly reachable at boot (some of the presence cache, the event publisher and the event subscriber connected, some did not). The startup error names the failed part and the process exits. (If the part that failed is the presence cache and gateway auth is on, the gateway exits earlier with the auth error, which does not name a part.) Fix Redis, or unset `TRING_REDIS_ADDR` to run a single gateway without Redis. A Redis that is wholly unreachable at boot is handled as before: see [database and cache](/tring/getting-started/configuration/#2-database-and-cache).
5. Keep the hosts' clocks within a few seconds of each other: each ring carries an expiry, its ring time plus 5 s, that the gateway holding the socket compares with its own clock. A popup is withdrawn early only when that clock is ahead of the ringing gateway's by more than 5 s.

An inbound call pulled by any gateway can now ring any agent. More than one gateway is still not supported: restarting the gateway that holds the presence sockets disconnects every agent until their widget reconnects, and click-to-call, connect, campaigns and the api's control requests still go to one gateway address.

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

   `--remove-orphans` stops the old `tring-api` and `tring-gateway` containers. Without it they keep running and the new `tring` container can't bind `:8085`, `:8087` and `:8089`.
5. Check that `curl -s localhost:8087/healthz` returns 200, then place one web call and one phone call.

Apart from `TRING_TAG`, your `.env` needs no changes.

One behaviour change: the api and the call plane now restart together, so a deploy that only changes the api also drains live calls.
