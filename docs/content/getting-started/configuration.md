---
title: Configuration
description: Every TRING_* environment variable in .env, what it does, its default, and what to set in production.
order: 3
---

Tring is configured with environment variables. Docker Compose loads `.env` into every container. The `tring` binary reads `TRING_*` variables over built-in defaults, and FreeSWITCH reads a few of the same variables from its `vars.xml`.

```bash
make .env   # or install.sh: copies .env.example and generates random secrets
```

The values in `.env.example` are tuned for **local development on one machine**. Delete a line to fall back to the built-in default. The sections below follow the sections of `.env.example`.

:::caution[Secrets]
`.env` holds credentials. Keep it out of version control, readable only by the deploy user (`chmod 600 .env`), and prefer a secret manager in production. The placeholder values shown on this page are not real secrets; replace every one of them.
:::

## 0. Timezone

| Variable | Default | What it does |
|---|---|---|
| `TZ` | `Asia/Kolkata` | IANA timezone for **every** container (api, gateway, FreeSWITCH, Postgres, Redis). The Go binaries embed the timezone database, so this works on the distroless images. It decides business hours for the IVR [Timing node](/tring/features/ivr-flows/#timing). |

## 1. Secrets

`make .env` and `install.sh` generate random values for `TRING_JWT_SECRET`, `TRING_SECRETS_KEY`, `TRING_ESL_PASSWORD` and `TRING_ADMIN_PASSWORD`. The api and gateway **refuse to start** while any of their secrets is still the built-in placeholder or too short (`TRING_JWT_SECRET` at least 32 characters, the others at least 16).

| Variable | Default | What it does |
|---|---|---|
| `TRING_JWT_SECRET` | dev placeholder | HMAC-SHA256 key that signs **every** token Tring issues: console sessions, agent tokens, visitor call tokens and supervisor tokens. The api and the gateway must share the same value. |
| `TRING_SECRETS_KEY` | empty | api only. AES-256-GCM key that encrypts the SIP trunk passwords stored in Postgres. Exactly 32 bytes, written as **64 hex characters** (`openssl rand -hex 32`; note `-hex 16` gives only 32 characters and is rejected) or base64. See [Encryption at rest](#encryption-at-rest) below. |
| `TRING_ALLOW_INSECURE_SECRETS` | `false` | Skip the startup secret check. Local development only. |

:::danger[Production]
- Anyone who knows `TRING_JWT_SECRET` can mint valid tokens for any tenant. Rotating it signs everyone out and invalidates every agent and visitor token in flight.
- FreeSWITCH reads `TRING_ESL_PASSWORD` from the same `.env`, so changing it only needs a restart of the `freeswitch` and `api` containers.
:::

### Encryption at rest

FreeSWITCH needs the plaintext SIP passwords to register with carriers, so Tring can't hash them. Instead the api encrypts `trunks.sip_password` with `TRING_SECRETS_KEY` (AES-256-GCM, stored as `enc:v1:…`). It decrypts them only to write the FreeSWITCH gateway XML.

- **Key set:** on every start the api encrypts any plaintext passwords left in the database (one transaction; it logs how many, never the values). Setting the key on an existing install is how you migrate.
- **Key empty:** the api starts with a warning and keeps storing passwords in plaintext, so existing deployments keep working after an upgrade until you add the key. If the database already holds encrypted passwords, the api **refuses to start** without the key.
- **Malformed key** (not 32 bytes of hex or base64): the api refuses to start.
- **Wrong key:** the api starts, but each trunk whose password it can't decrypt is left out of the FreeSWITCH config with an error in the log (`trunk not rendered: cannot decrypt its sip_password`). Agent directory lookups for those agents fail the same way.

:::danger[Back up TRING_SECRETS_KEY]
Store the key in a password manager or secret store, **separately from your database backups** (a stolen DB dump alone doesn't reveal the passwords). If you lose it, the stored passwords can't be recovered: you must re-enter every trunk password in the console. Rotating the key is **not supported yet**, so don't change it once set.
:::

## 2. Database and cache

| Variable | Default | What it does |
|---|---|---|
| `TRING_DSN` | `postgres://tring:<password>@127.0.0.1:5434/tring` | Postgres connection string, used by the api and the gateway. The dev Compose stack publishes Postgres on port `5434`. The api applies schema migrations on startup. |
| `TRING_REDIS_ADDR` | `127.0.0.1:6379` in `.env.example`; empty built-in | Redis `host:port`, shared by the api and the gateway: flow cache, agent presence, delivery of rings to agents' sockets (pub/sub), queue depth, reservations, single-use call tokens, the dashboard live stream, and the api's requests to gateways (connect, click-to-call, campaign attempts, transfers). Both binaries **must** use the same Redis. It carries the short-lived control tokens and jobs that place calls, so keep it private to the deployment and password-protected (`TRING_REDIS_PASSWORD`). Empty disables all of these (connect, click-to-call, campaign attempts and transfers through the API then answer `502`), except that one `tring` process running both roles keeps agent state in memory, carries rings on an in-process bus and holds agents' presence sockets itself; an api-only process without Redis refuses agents' presence sockets (`register`) and cannot show who is online. |
| `TRING_REDIS_PASSWORD` | empty | Redis `AUTH` password, sent by every Redis client in the api and the gateway. The Compose `redis` service sets `requirepass` to the same value when it is non-empty. `make .env` / `install.sh` generate one; empty means no authentication. Use letters and digits only. |
| `TRING_LOG_FORMAT` | `text` | `text` (logfmt, readable locally) or `json` (for log shippers). |
| `TRING_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |

:::note
Redis is a **hard dependency** of the gateway when `TRING_GATEWAY_REQUIRE_AUTH=true` (the default): the gateway refuses to start without a reachable Redis, because it needs Redis to burn visitor call tokens single-use.

The api and the gateway each refuse to start when Redis is set but only partly reachable at boot: some of the agent presence cache, the event publisher and the event subscriber connected and some did not. Presence and rings must both use Redis or both run in-process. The startup error names the role and the failed part, and the process exits. (If the part that failed is the presence cache and gateway auth is on, the gateway exits earlier with the auth error described above, which does not name a part.) A Redis that is set but wholly unreachable at boot is not a partial connection: each part logs a warning and falls back as if `TRING_REDIS_ADDR` were empty. With `TRING_GATEWAY_REQUIRE_AUTH=true` (the default) the gateway then refuses to start, as above. With it `false`, a `tring` process running both roles starts with presence and rings in-process, as one process that other processes cannot see. A gateway-only process starts too but rings no agent, since agents' presence sockets are on the api; an api-only process starts and refuses `register`. None of them switches to Redis when Redis comes back, so restart it.
:::

In production, use a strong Postgres password, enable TLS on the connection where the database is remote (`?sslmode=require` or stricter), and bind Postgres and Redis to private interfaces only. The Compose stack publishes Redis on `127.0.0.1` only, but any process on the host can still reach that port, so set `TRING_REDIS_PASSWORD`. The startup secret check does not require it, because you may run Redis elsewhere behind network isolation instead.

To turn on Redis authentication for an existing deployment, add `TRING_REDIS_PASSWORD` to `.env`, then recreate Redis and both tring containers together: `docker compose up -d --force-recreate redis tring tring-gateway`. A Redis that requires a password the binaries don't send (or the reverse) makes them start with Redis-backed features disabled, and the gateway refuses to start when `TRING_GATEWAY_REQUIRE_AUTH=true`. Redis here is a cache with no persistence, so the restart only loses cached data, presence and in-flight queue state.

## 3. First-boot bootstrap

Seeds one tenant and one console admin the first time the api starts against an **empty** database. On every later start this is a no-op, and changing these values does **not** rotate any credential.

| Variable | Default | What it does |
|---|---|---|
| `TRING_BOOTSTRAP_TENANT` | `Default` | Name of the first tenant. |
| `TRING_ADMIN_EMAIL` | `admin@tring.local` | Console login email for the first admin. |
| `TRING_ADMIN_PASSWORD` | dev placeholder | Console password for the first admin (stored bcrypt-hashed). |

All three must be set for the seed to run. The seeded admin can supervise live calls. Set a strong password before the first start; after that, the value in `.env` is no longer used.

## 4. FreeSWITCH ESL

The api commands FreeSWITCH over its event socket (ESL) to place outbound phone calls, control FreeSWITCH-side legs and reload trunks. Browser calls do not use FreeSWITCH.

| Variable | Default | What it does |
|---|---|---|
| `TRING_ESL_ADDR` | `127.0.0.1:8021` | FreeSWITCH event socket address. |
| `TRING_ESL_PASSWORD` | FreeSWITCH's stock default (rejected at startup) | ESL password. FreeSWITCH reads it from `.env` and binds ESL to `127.0.0.1` only. |

:::danger
Never expose the ESL port to the internet. ESL gives full control of FreeSWITCH, including placing billable calls. Keep it on loopback or a private network and change the stock password.
:::

## 5. Call-plane gateway

The gateway role runs browser WebRTC, the IVR, agent routing and call records. Browsers do not connect to it directly for signalling: they open the `/rtc` WebSocket on the api (`:8085`). The api holds agents' presence sockets itself (so a gateway restart leaves idle agents connected) and relays each call socket to a gateway. Media still goes straight from the browser to the gateway's UDP ports.

### Browser-facing

| Variable | Default | What it does |
|---|---|---|
| `TRING_GATEWAY_PUBLIC_URL` | `http://localhost:8085` | The base URL of `/rtc` that the api hands to browsers in agent tokens and visitor credentials. It is the **api's** public URL, not the gateway's: the api serves `/rtc` and relays it. Use `https://` in production. Despite the name, do not point it at port `8087`: browsers would skip the relay. |
| `TRING_PUBLIC_IP` | empty | Public IP of the gateway, written into its ICE candidates so internet browsers can reach it. Required for internet-facing deployments. Empty means no rewrite (LAN or loopback only). FreeSWITCH also advertises it on the trunk profile unless `TRING_TRUNK_IP` is set. |
| `TRING_GATEWAY_ADDR` | `:8087` | The gateway's HTTP/WebSocket listen address. Only the api should reach it. It listens on every interface by default, so keep it private yourself: close the port in the firewall, or bind it to a private address (for example `10.0.0.5:8087`). |
| `TRING_GATEWAY_RTC_ADVERTISE` | _(empty)_ | Read by the gateway. The private `host:port` it announces in its heartbeat, where the api reaches its `/rtc` to relay a socket. Empty: the gateway works it out, the port of `TRING_GATEWAY_ADDR` on the local address it reaches Redis from (the host of `TRING_GATEWAY_ADDR` when that names one interface; loopback without Redis). That is `127.0.0.1:8087` when the api and gateway share a machine and the gateway's private address when they do not, so gateways started from one config each announce their own. The gateway logs it at start as `rtc_advertise`. Set it only when the api cannot reach that address, for example a gateway in a bridge network or behind NAT. It must be inside the api's `TRING_GATEWAY_CIDRS`, or the api refuses to relay there. |
| `TRING_GATEWAY_UDP_MIN` / `TRING_GATEWAY_UDP_MAX` | `10000` / `10100` | UDP port range for browser media when `TRING_GATEWAY_UDP_MUX_PORT` is not set: about one port per call, so the default caps you at roughly 100 concurrent calls. Open this range on the firewall. |
| `TRING_GATEWAY_UDP_MUX_PORT` | empty | Serve all browser media on shared UDP ports instead of a port per call: one port (`10000`) or a small range (`10000-10003`, at most 64). Recommended: with per-call ports, a few dozen idle connections can use up the range and block new calls. One port carries a few thousand calls; each port in a range adds its own socket and reader, and calls are spread across them in turn, so use a range if one port drops packets under load. Open just these ports. Two gateways on one host need different ports. The gateway asks for an 8 MB receive buffer on each; Linux caps that at `net.core.rmem_max` (default about 208 KB), so raise it on the gateway host: `sysctl -w net.core.rmem_max=8388608` (persist it in `/etc/sysctl.d/`). If `RcvbufErrors` in `/proc/net/snmp` keeps rising under load, packets are being dropped. |
| `TRING_GATEWAY_REQUIRE_AUTH` | `true` | When `true`, the gateway will not start without Redis (see the note above). `/rtc` always requires a signed token regardless of this setting. Keep it `true`. |
| `TRING_MEDIA_GRACE_SECONDS` | `30` | How long a dropped participant's slot is held so a page refresh can rejoin the same call. See [page-refresh grace](/tring/features/web-calling/#page-refresh-grace). |
| `TRING_GATEWAY_DRAIN_SECONDS` | `300` | On `docker stop` (SIGTERM) the gateway stops taking new calls and waits up to this long for live calls to end. Calls still up after that are ended (callers and agents get a hangup, call records settle as a system end, recordings are finalized) before it exits. Meanwhile it takes no new web call, inbound phone call, connect, click-to-call or campaign attempt (a transfer of one of its live calls still works), and `/healthz` returns 503. Keep the gateway's `stop_grace_period` in `docker-compose.yml` (`345s`) about 40s above it, or Docker kills it before the remaining calls are ended. Set `-1` for no limit, on a gateway that is removed for good (an autoscaled instance): it waits for every live call to end and for every recording to be merged and stored, retries included, and only then exits. What decides how long it may take is then the orchestrator's kill timeout (Docker's `stop_grace_period`, Nomad's `kill_timeout` with the client's `max_kill_timeout` raised to match), so set that to the longest call you are willing to wait for. A second SIGTERM ends the wait at once. |
| `TRING_METRICS_ADDR` | empty | Read by the api. Serves capacity figures at `/metrics` (Prometheus text format) for an autoscaler: live gateways, phone slots in use and in total, inbound calls waiting. Empty is off. No authentication and no tenant data: bind it to a private address, for example `10.0.0.5:9100`. Needs Redis. See [Running more gateways](/tring/guides/more-gateways/#scaling-by-numbers). |
| `TRING_GATEWAY_PPROF_ADDR` | empty | Serves Go runtime profiles (`/debug/pprof/`) for finding where the gateway's CPU and memory go. Empty is off. Only a loopback address is accepted (`127.0.0.1:6060`); the gateway refuses to start with anything else. Idle until a profile is requested, so it can stay set. See [Profiling the gateway](#profiling-the-gateway). |
| `TRING_RTC_DEV_TOKENS` | `false` | Mounts an **unauthenticated** token mint at `/rtc/dev-token` for the local test client. It stays on the gateway port (`:8087`), not the api. |
| `TRING_TRUSTED_PROXIES` | empty | Comma-separated CIDRs of the reverse proxies in front of the **api**. Only `X-Forwarded-For` hops inside these ranges are trusted when logging the client IP and rate limiting console login. Empty ignores `X-Forwarded-For` entirely. |
| `TRING_OUTBOUND_ALLOW_CIDRS` | empty | Comma-separated CIDRs that tenant-supplied URLs (webhooks, IVR `http_callback` nodes) may reach even though they aren't public. By default the **api** and **gateway** refuse to connect to loopback, private (`10/8`, `172.16/12`, `192.168/16`, `fc00::/7`), link-local (including cloud metadata `169.254.169.254`), CGNAT (`100.64/10`), multicast and reserved addresses, on every redirect too. List only your CRM's range, for example `10.20.0.0/16`. |

:::danger
- Never set `TRING_RTC_DEV_TOKENS=true` in production. Anyone could mint agent tokens.
- Set `TRING_TRUSTED_PROXIES` only to ranges you control (for example `127.0.0.1/32` for a proxy on the same host). A range that is too wide lets anyone in it forge client IPs in your logs.
- An entry in `TRING_OUTBOUND_ALLOW_CIDRS` overrides every block, loopback and metadata included. Listing `127.0.0.0/8` or `169.254.0.0/16` lets any tenant reach ESL, Redis, Postgres or your cloud credentials from a webhook or IVR flow.
:::

### Control requests from the api

The calls the api starts through the REST API reach a gateway through Redis, not over a port: two-number connect, click-to-call (`POST /v1/calls`), campaign attempts, and transferring a live call. The api puts each request on a queue in Redis and waits for the gateway's reply there, so it needs no gateway address and no network path to a gateway for them. Both roles only need the same Redis (6 or newer) and Postgres; the api still reaches a gateway's `/rtc` on `8087` to relay call sockets. There is nothing to configure.

A gateway that is not draining and has a free phone slot pulls each new-call request; outbound calls in progress count against its phone limit (one slot per port of the `TRING_FSPLUG_RTP_MIN`..`TRING_FSPLUG_RTP_MAX` range) together with inbound ones. A connect call holds two ports, one per leg, and counts as two; legs an IVR dial node or an agent's dial-out from the widget places are not counted. When every gateway reports itself at its limit, a connect or click-to-call answers `503` `all phone lines are busy, try again` at once, with nothing dialled, and a campaign attempt stays queued for the next try. Gateways report every 5 seconds, so a slot freed in the last few seconds can be missed. A request that was let through but then finds no free slot (the last one was just taken, or a connect needs two and one is free) waits for a slot for up to 10 seconds, then answers `502` `media gateway unavailable`; while it waits, other calls are not held behind it. If no gateway is running, the request answers `502` at once; if no gateway replies in time (10 seconds, 3 seconds for a campaign attempt), it answers `502` too, and a campaign attempt stays queued for the next try. Without Redis every one of these requests answers `502`; an api started without Redis logs an error saying so.

Port `8089`, `TRING_GATEWAY_CONTROL_ADDR` and `TRING_GATEWAY_CONTROL_URL` are gone; a leftover setting is ignored.

### Trunk and WhatsApp interfaces (FreeSWITCH)

| Variable | Default | What it does |
|---|---|---|
| `TRING_TRUNK_IP` | empty | IP the FreeSWITCH trunk (external) profile binds **and** advertises. Empty uses the primary interface and advertises `TRING_PUBLIC_IP`. Set it when the carrier reaches you on a private circuit on another interface. |
| `TRING_SIP_RELAYS` | empty | Shares this server's carrier trunk with other Tring servers (a UAT box, a dedicated instance). `name=ipv4:port:numbers` entries separated by `;`, where `numbers` is a comma-separated list of E.164 numbers and `A-B` ranges (at most 1000 per relay). Calls to a relay's numbers are sent to that server; calls from that server's IP go out over the carrier, keeping their caller ID only if it is one of the relay's numbers (otherwise the relay's first number). Each relay's IP is added to the carrier ACL. Malformed entries are skipped and logged. See [Sharing a trunk with another server](#sharing-a-trunk-with-another-server). |
| `TRING_SIP_RELAY_GATEWAY` | empty | Gateway name of **this** server's carrier trunk, which relays' calls go out on (`t_…`, shown in the FreeSWITCH log and `sofia status` here). Unset rejects relays' outbound calls. |
| `TRING_WHATSAPP_ENABLED` | `false` | Loads the TLS-only `whatsapp` SIP profile for inbound WhatsApp calls. Off binds nothing. Needs the certificates described in the [WhatsApp guide](/tring/guides/whatsapp-sip/). |
| `TRING_WHATSAPP_IP` | empty | IP the `whatsapp` profile binds. Empty uses the primary interface. |
| `TRING_WHATSAPP_PUBLIC_IP` | empty | IP advertised to Meta in SIP/SDP. Empty falls back to `TRING_PUBLIC_IP`, then the bind IP. |
| `TRING_WHATSAPP_TLS_PORT` | `5061` | TLS port Meta connects to (the port set on the business number). |

### Sharing a trunk with another server

When a second Tring server (UAT, or a dedicated instance for one client) can't have its own carrier connection, the server that holds the trunk relays calls for it:

```
TRING_SIP_RELAYS=uat=10.0.5.20:5080:+912240000001-+912240000030
TRING_SIP_RELAY_GATEWAY=t_0a1b2c3d4e5f
```

- **On the trunk server:** set the two variables above and restart the `freeswitch` container. Store the numbers in the format the carrier sends (for Tata, `+91…`).
- **On the relayed server:** add a trunk pointing at the trunk server's trunk profile (IP authentication), set that IP as the trunk's carrier source IPs (`auth_acl_cidr`), and add the relayed numbers as inbound numbers. It also needs `TRING_FSPLUG_ENABLED=true`, like any server that takes phone calls.
- **Network:** the two servers must reach each other over UDP on their trunk profile ports and the RTP range. Open them between those two hosts only. The trunk server stays in the audio path.

A relay's IP can place calls over your carrier, so only list hosts you control.

#### Which address and port to use

Each side must name the other's **trunk profile**: the address and port in the `external` line of `sofia status` on that server.

| Setting | Where | Value |
|---|---|---|
| `ip:port` in `TRING_SIP_RELAYS` | trunk server | The relayed server's trunk profile: its `TRING_TRUNK_IP` (the primary interface when unset) and `TRING_EXTERNAL_SIP_PORT` (`5080` when unset). |
| The trunk's proxy, in the console | relayed server | The trunk server's trunk profile, as `ip:port`: its `TRING_TRUNK_IP` and `TRING_EXTERNAL_SIP_PORT`. A server on a carrier circuit often uses `5060`, not `5080`. |
| The trunk's carrier source IPs | relayed server | The same trunk server IP. |

The relayed server's address is used twice on the trunk server: calls to its numbers are sent there, and only calls from it are accepted. If the relayed server's trunk profile moves (you set or change its `TRING_TRUNK_IP`), update `TRING_SIP_RELAYS` and restart `freeswitch` on the trunk server.

#### When the servers share the carrier subnet

If the relayed server has its own interface on the trunk server's carrier subnet, set `TRING_TRUNK_IP` on the relayed server to its address on that subnet, and use that address in `TRING_SIP_RELAYS`:

```
# relayed server: 10.0.0.20 (primary), 10.0.9.6 (carrier subnet)
TRING_TRUNK_IP=10.0.9.6

# trunk server: carrier subnet address 10.0.9.5
TRING_SIP_RELAYS=uat=10.0.9.6:5080:+912240000001-+912240000030
```

Without it, FreeSWITCH on the relayed server sends from its primary address through the carrier-subnet interface, and cloud networks drop packets whose source address doesn't belong to the interface they leave from. A `telnet` or `nc` test from the same server still connects, because the operating system picks the right source address for it. Only FreeSWITCH's own traffic is lost.

#### Checking it

The trunk's **online** badge on the relayed server only shows that the trunk server answers its SIP ping. It does not show that the trunk server routes the numbers or accepts calls, so place one call each way.

| Symptom | Likely cause |
|---|---|
| Trunk shows offline with "no ping reply" on the relayed server, though `telnet` to the trunk server's port connects | The relayed server sends from the wrong address (see above), or UDP is blocked where TCP is not. |
| Trunk is online, but calls to the relayed numbers never reach the relayed server | `TRING_SIP_RELAYS` names an address or port the relayed server's trunk profile doesn't listen on, or the numbers aren't in the format the carrier sends. |
| Outbound calls from the relayed server get `403` | Its sending address isn't the one in `TRING_SIP_RELAYS`, or `freeswitch` on the trunk server wasn't restarted after the change. |
| The caller hears ringing and the call is logged as missed on the relayed server | No gateway there takes phone calls: set `TRING_FSPLUG_ENABLED=true`. |

To see the SIP messages on either server, run `sofia global siptrace on` in `fs_cli` (and `off` afterwards).

### Inbound phone calls (SIP plug)

The SIP plug is a SIP endpoint inside the gateway. FreeSWITCH holds each inbound carrier call ringing; the gateway pulls it when it has a free slot (see [the inbound queue](#the-inbound-queue)), and the call then runs the same IVR and routing as a web call. It also places outbound calls that the IVR or an agent dials. It is **off** by default; turn it on once a trunk is live.

| Variable | Default | What it does |
|---|---|---|
| `TRING_FSPLUG_ENABLED` | `false` | Turns the SIP plug on. Needs the gateway's database connection to map dialed numbers to flows. |
| `TRING_FSPLUG_SIP_LISTEN` | `:5090` | The plug's SIP bind address. Must not be `:5080` (FreeSWITCH's trunk profile). |
| `TRING_FSPLUG_ALLOW_CIDRS` | *(empty)* | Extra IPs/CIDRs (comma-separated) the plug accepts SIP from. It always accepts this host's own addresses, which covers FreeSWITCH on the same host; anything else gets `403`. Set this only when FreeSWITCH runs on another host. Keep port 5090 closed in the firewall either way. |
| `TRING_FSPLUG_SIP_ADVERTISE` | *(empty)* | The gateway's IP as FreeSWITCH reaches it: the gateway asks for each call it pulls to be sent here, on the port in `TRING_FSPLUG_SIP_LISTEN`, and phone audio comes to this IP too. Empty: the gateway uses the address it reaches FreeSWITCH (`TRING_FSPLUG_FS_SIP`) from, which is `127.0.0.1` when they share a machine and the gateway's private IP when they do not. Set it only when that is not an address FreeSWITCH can reach (a bridge network, NAT). Must be an IP inside `TRING_GATEWAY_CIDRS`. The gateway logs the address it chose at start (`fsplug enabled … advertise=`). |
| `TRING_FSPLUG_FS_SIP` | `127.0.0.1:5060` | Where the gateway sends outbound calls (click-to-call, campaigns, numbers a flow or agent dials): the IP and port of FreeSWITCH's private profile. It must be the address FreeSWITCH listens on, which is `TRING_INTERNAL_IP` and `TRING_INTERNAL_SIP_PORT`. The defaults don't match: FreeSWITCH binds the primary interface, not loopback. Set `TRING_INTERNAL_IP=127.0.0.1` on a single machine, or point this at FreeSWITCH's private IP. |
| `TRING_FSPLUG_RTP_MIN` / `TRING_FSPLUG_RTP_MAX` | `12000` / `12100` | UDP range for the FreeSWITCH-to-gateway audio leg (separate from the browser range). Open it on the host firewall. |

#### Outbound calls that never leave

If every outbound call fails after about 32 seconds and FreeSWITCH never sends anything to the carrier, the gateway's INVITE is not reaching FreeSWITCH. The gateway log says `no SIP response from FreeSWITCH` with the address it tried (`fs_sip`), and a campaign attempt ends as `originate_failed`.

Check where FreeSWITCH's `internal` profile listens:

```bash
fs_cli -x "sofia status"
```

`TRING_FSPLUG_FS_SIP` must be that IP and port. If it is, check that FreeSWITCH is running and that no firewall drops UDP on that port between the two. A reachable FreeSWITCH that refuses the gateway answers with a rejection (`403` or `407`) instead of silence: then add the gateway's address to `TRING_GATEWAY_CIDRS`.

#### The inbound queue

An inbound phone or WhatsApp call is not sent straight to a gateway. FreeSWITCH answers the carrier with ringing and holds the call; the api puts it on a queue in Redis; a gateway with a free slot pulls it and FreeSWITCH connects the caller to that gateway. It takes a few tens of milliseconds, and the caller hears normal ringing throughout.

| Variable | Default | What it does |
|---|---|---|
| `TRING_PARK_SECONDS` | `60` | Read by FreeSWITCH: how long a call may ring waiting for a gateway. A call nobody collects in that time ends (the carrier gets "no answer") and is recorded as a [missed call](/tring/features/recording-and-call-logs/#missed-calls). Keep it under your carrier's own ring limit. |
| `TRING_GATEWAY_CIDRS` | `127.0.0.0/8` | Read by the api and FreeSWITCH: the private addresses gateways run on, comma-separated. The api sends a queued call only to a gateway inside them, and FreeSWITCH places outbound calls only for gateways inside them. Loopback is right while the gateway shares the host; with a gateway on another host, add its subnet (`127.0.0.0/8,10.0.2.0/24`) and keep that subnet for gateways only. The api also relays `/rtc` only to an address inside it (see `TRING_GATEWAY_RTC_ADVERTISE`). The api refuses to start if it is empty or invalid. |

:::caution
Inbound phone calls need Redis and the api. While either is down, callers ring and nobody answers; calls still ringing when it comes back are answered, and the rest end at `TRING_PARK_SECONDS` as missed calls. There is no fallback path.
:::

### Outbound number rules

This decides which numbers Tring will dial, for every kind of outbound call: `POST /v1/calls`, `POST /v1/calls/connect`, campaigns, and numbers a flow or agent dials. Set it the same on the **api** and the **gateway**. Inbound calls are not affected.

| Variable | Default | What it does |
|---|---|---|
| `TRING_DIAL_ALLOW_INTERNATIONAL` | `false` | `false`: only Indian mobile numbers can be called. `true`: numbers in any country can be called, written with `+` and their country code. |

With it off, a number must be an Indian mobile: `+91…`, `91…`, `0…` or the bare 10 digits, starting 6 to 9. Anything else is rejected with `400`.

With it on:

- **Starts with `+` or `00`:** it carries its country code and is dialed as written. It must be 8 to 15 digits.
- **No country code:** taken as an Indian number, in the forms above. Anything else is rejected with "write the number with + and its country code". Tring does not guess another country's local format: a leading `0` or a missing country code means different things in different countries, and a wrong guess dials a wrong number.
- **Indian numbers** must still be mobiles. Landlines are rejected.
- Spaces, dashes, dots and brackets are ignored.

Outside India only the length is checked, not the country's numbering plan; a number that doesn't exist is rejected by the carrier.

:::caution
With international calls on, Tring does not limit which countries can be called. Anyone holding a tenant API key or an agent login can place calls, and your carrier bills you for them. If you only call a few countries, ask your carrier to restrict the trunk to those.
:::

## 6. Call recording storage

Recording, its sample rate and its S3 bucket are per-tenant settings (see [Recording and call logs](/tring/features/recording-and-call-logs/#storage)). These variables control the local spool every recording passes through.

| Variable | Default | What it does |
|---|---|---|
| `TRING_RECORDINGS_DIR` | `/var/lib/tring/recordings` | Local spool shared by the gateway (writes) and the api (serves). Compose bind-mounts `./recordings` here. |
| `TRING_RECORDING_WORKERS` | `1` | Maximum concurrent post-call merges/uploads per gateway, including video. Start with one on a two-core server. |

Merges run through a queue persisted in `TRING_RECORDINGS_DIR/.pending-recordings`.
Audio decoders, filters and encoders use explicit single-thread settings; codec
quality, bitrate and stereo channel mapping are unchanged. This bounds parallel
work, not CPU usage as a percentage. A burst of hangups can delay recording
availability. Logs report queue depth, wait time and processing time.

A merge or upload that fails is tried again after 5, 20 and 60 seconds. A job
that fails all of those keeps its job file and source files and is retried on
the next gateway start; monitor `recording job retained for restart recovery`
errors and spool disk space. On a gateway that will not start again on the same
disk (an autoscaled instance), such a job is lost with the instance.

The gateway drains recordings for up to 20 seconds during shutdown, then cancels
active work; unfinished jobs resume on startup. With
`TRING_GATEWAY_DRAIN_SECONDS=-1` there is no 20-second limit: it waits until
every job has finished or used up its retries.
Use one gateway writer per spool (the API can share it for serving recordings).
No database schema change is required.

:::tip[Least privilege for S3]
Recordings are personal data. Prefer an IAM role over static keys, scope it to `s3:PutObject` and `s3:GetObject` on this bucket and prefix only (add `s3:DeleteObject` if you want the save test to clean up its test file), keep the bucket private (Block Public Access on), and turn on default encryption and access logging.
:::

## 6b. IVR audio library and text-to-speech

| Variable | Default | What it does |
|---|---|---|
| `TRING_AUDIO_DIR` | `/var/lib/tring/sounds` | The sounds folder: uploaded audio, synthesized prompts (`<audio_dir>/tts`) and prepared campaign audio. The api writes each file here and also stores it in Postgres. The gateway plays from its own copy of this folder and reads a file that is missing from Postgres on first play, so the folder can be shared with the api or start empty on a gateway host of its own. It must be writable, and the value must be the same for the api and the gateway. |
| `TRING_TTS_PIPER_BIN` | `/opt/piper/piper` | Piper binary. |
| `TRING_TTS_PIPER_MODEL` | `/usr/local/share/piper/voice.onnx` | Piper voice model. Its `.onnx.json` must sit next to it. |
| `TRING_TTS_VOICE` | empty | Speaker id for multi-speaker models (empty = speaker 0). |

Piper, a default English voice and ffmpeg ship in the api image, so TTS needs no configuration. If the binary, the model or ffmpeg is missing, TTS turns itself off and text-only prompts stay silent. See [Sounds and hold music](/tring/features/sounds-and-hold-music/).

## 7. WebRTC ICE (STUN and TURN)

STUN is off on purpose: the gateway is the public endpoint and learns each browser's address itself. TURN is the fallback for networks that block UDP.

| Variable | Default | What it does |
|---|---|---|
| `TRING_STUN_URL` | empty | Optional STUN server. Only for unusual topologies. |
| `TRING_TURN_URL` | empty | TURN server URL, for example `turns:turn.example.com:443`. |
| `TRING_TURN_USERNAME` / `TRING_TURN_PASSWORD` | empty | Static TURN credentials, handed to every client. Only for closed dev setups. Ignored when `TRING_TURN_SECRET` is set. |
| `TRING_TURN_SECRET` | empty | Shared secret for coturn's REST API (`use-auth-secret`, `static-auth-secret=<secret>`). The api mints short-lived TURN credentials per token request; the secret never reaches clients. Credential lifetime is the tenant's max call duration plus 5 minutes. |
| `TRING_TURN_RELAY_ONLY` | `false` | Force all gateway media through TURN. |

In production use `TRING_TURN_SECRET` (ephemeral credentials) with TURNS on port 443, and never ship static TURN credentials in a mobile app.

## 8. Image tag

| Variable | Default | What it does |
|---|---|---|
| `TRING_TAG` | `develop` | Docker image tag for `tring` and `tring-freeswitch`. `develop` tracks the latest `main`. Pin a release tag in production; `install.sh` writes the latest release here. |

## Other variables

These are not in `.env.example` but are read by the binaries, Compose or FreeSWITCH. Most deployments never need them.

| Variable | Default | What it does |
|---|---|---|
| `TRING_API_ADDR` | `:8085` | The api's listen address (also `--addr`). |
| `TRING_TURN_TTL_SECONDS` | `14700` | Lifetime of the TURN credential the gateway mints for its own relay candidate. Must outlive the longest call. |
| `TRING_GATEWAY_DIR` | `/etc/freeswitch/sip_profiles/external/dynamic` | Where the api writes trunk gateway XML. Must be the directory FreeSWITCH includes. |
| `TRING_INTERNAL_IP` | primary interface | FreeSWITCH: IP of the private profile the gateway talks to. `127.0.0.1` for single-machine dev. The gateway's `TRING_FSPLUG_FS_SIP` must point at this IP, or outbound calls get no answer from FreeSWITCH. |
| `TRING_EXTERNAL_SIP_PORT` | `5080` | FreeSWITCH: trunk profile SIP port. Set to the port your carrier signals on. |
| `TRING_INTERNAL_SIP_PORT` | `5060` | FreeSWITCH: private profile SIP port. |
| `TRING_RTP_START_PORT` / `TRING_RTP_END_PORT` | `16384` / `32768` | FreeSWITCH RTP range. Narrow it on a VPS and open only that range. |
| `TRING_API_UID` / `TRING_API_GID` | `1000` / `1000` | Compose: user the api and gateway containers run as, so they can write the bind-mounted directories. |

## Production checklist

- Replace every secret: `TRING_JWT_SECRET`, `TRING_ESL_PASSWORD`, `TRING_ADMIN_PASSWORD` (before first boot). `make .env` / `install.sh` generate these. The Postgres password in `TRING_DSN` is not generated; the compose file publishes Postgres on `127.0.0.1` only.
- Set `TRING_SECRETS_KEY` so SIP passwords are encrypted at rest, and back it up outside the database backups. The api logs a warning on every start while it is empty.
- Serve the api over HTTPS behind a TLS proxy (the gateway's `8087` stays private); set `TRING_GATEWAY_PUBLIC_URL=https://…` and `TRING_TRUSTED_PROXIES` to the proxy's address.
- Set `TRING_PUBLIC_IP`, set `TRING_GATEWAY_UDP_MUX_PORT`, and open only the media ports you use.
- Keep `TRING_GATEWAY_REQUIRE_AUTH=true` and `TRING_RTC_DEV_TOKENS=false`.
- Keep ESL (`8021`), Postgres and Redis off the public internet.
- Set each trunk's carrier source IPs (`auth_acl_cidr`) to your carriers' signalling addresses.
- Set `TRING_REDIS_PASSWORD` (generated by `make .env` / `install.sh` for new installs; add it by hand to older `.env` files) unless Redis runs on an isolated network.
- Use ephemeral TURN (`TRING_TURN_SECRET`) and TURNS on 443.
- Store recordings in a private, encrypted bucket with an IAM role.
- Pin `TRING_TAG` to a release.
- Turn on MFA for your cloud and registry accounts, keep audit logging on, and rotate secrets on a schedule (except `TRING_SECRETS_KEY`, which can't be rotated yet).

## Carrier-leg codec

A G.711 call uses about 80 kbps each way on the carrier link. When the trunk's bandwidth, not its channel count, is the limit, set the trunk's **Carrier codec** (console → Trunks → edit; API `carrier_codec`) to a compressed codec the carrier offers. Each trunk has its own setting, and a change applies to new calls without a restart:

| Value | Each way | Quality | Image |
|---|---|---|---|
| `g711` (default) | ~80 kbps | Best; inbound reaches Tring with no transcode | any |
| `amr` | ~29 kbps | AMR 12.2 (mode 7), close to G.711; mobile callers' audio is often AMR already | any (`mod_amr` + opencore-amrnb) |
| `g729` | ~24 kbps | Noticeably more compressed; degrades faster under packet loss | `--target g729` |

G.711 stays in the list as a fallback, so a carrier that doesn't offer the chosen codec still negotiates G.711. Outbound calls use the codec of the trunk they go out on. Inbound calls are matched to a trunk by the source address, so the codec applies to calls from the trunk's **Carrier source IPs**. With none set, inbound calls stay G.711. Negotiation becomes greedy (our order wins) because carriers usually list G.711 first. FreeSWITCH transcodes the carrier leg to G.711 for Tring, so agents' browsers, prompts and recordings are unchanged. Transcoding is cheap: bcg729 measured about 0.12% of one core per call.

Check what the carrier offers in an inbound INVITE's SDP, e.g. `m=audio … RTP/AVP 8 0 18 123 124 101` with `a=rtpmap:123 AMR/8000`: `18` is G.729 and the `AMR/8000` payload is AMR. Use RFC 2833 DTMF (`telephone-event`), since in-band tones don't survive compressed codecs.

### G.729 image

The G.729 transcoder is the open-source [bcg729](https://github.com/BelledonneCommunications/bcg729) library, which is GPLv3. FreeSWITCH is MPL 1.1, so the published `tring-freeswitch` image doesn't include it. Build the image yourself and keep it in a private registry:

```bash
docker build --target g729 -t <your-registry>/tring-freeswitch:g729 -f freeswitch/Dockerfile freeswitch
docker push <your-registry>/tring-freeswitch:g729
```

Point the `freeswitch` service's `image:` in `docker-compose.yml` at it, recreate the container, and set the trunk's carrier codec to G.729. Rebuild only when `freeswitch/` changes. On the published image `g729` falls back to G.711, since no G.729 codec is loaded.

### Checking a live call

`fs_cli -x "show channels"`: the carrier leg reads `G729` or `AMR`, and the leg to Tring reads `PCMA` or `PCMU`. Our SDP answer to the carrier carries the same codec, e.g. `m=audio … RTP/AVP 18 101` for G.729.

## Profiling the gateway

Set `TRING_GATEWAY_PPROF_ADDR=127.0.0.1:6060` in `.env` and recreate the `tring-gateway` container (at a quiet time: it drains live calls first). The listener costs nothing until you ask for a profile, so you can leave it set and profile whenever you need to.

Profiles contain stack traces and heap contents, so the address must be loopback and port 6060 must never be opened in a firewall or security group. Reach it through an SSH tunnel:

```bash
ssh -N -L 6060:127.0.0.1:6060 <user>@<server>     # keep running
go tool pprof -http=:8081 "http://localhost:6060/debug/pprof/profile?seconds=30"
```

The second command records 30 seconds of CPU and opens a web UI at `http://localhost:8081` (flame graph, top functions, call graph, source; the graph view needs Graphviz). Capture during real load and note the number of live calls.

| Path | Shows |
|---|---|
| `/debug/pprof/profile?seconds=30` | CPU: where the time goes |
| `/debug/pprof/heap` | Memory in use |
| `/debug/pprof/allocs` | Allocation hot spots (garbage-collector pressure) |
| `/debug/pprof/goroutine?debug=1` | Goroutine count and where they wait |

A CPU profile adds a few percent of CPU only while it records. Avoid `goroutine?debug=2` (a full stack dump) at peak: with thousands of goroutines it briefly pauses the gateway.
