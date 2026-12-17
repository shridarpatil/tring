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
