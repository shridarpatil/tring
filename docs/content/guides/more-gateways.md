---
title: Running more gateways
description: Add gateway instances on their own machines to take more calls, and what an autoscaler needs to add and remove them.
order: 3
label: More gateways
---

A gateway holds calls: their audio, IVR, recording and call records. One gateway has a fixed number of phone slots, so to take more calls you run more gateways. Every gateway runs the same image with the same settings except one (its public IP). A new one needs no registration: it announces itself in Redis and starts pulling calls.

The api and FreeSWITCH stay single: run one of each. More than one api is not supported yet.

This has been run with two gateways on one machine. Gateways on separate machines follow from the same design but have not been tested by us end to end, so try it with test calls before sending real traffic.

## What a gateway needs to reach

| From the gateway | To | Why |
|---|---|---|
| TCP | Redis | Call queues, events, agent state, its heartbeat |
| TCP | Postgres | Call records, flows, sounds |
| UDP | FreeSWITCH's private SIP port (`TRING_FSPLUG_FS_SIP`) | Outbound calls |

| To the gateway | From | Why |
|---|---|---|
| TCP `8087` (`TRING_GATEWAY_ADDR`) | the api only | The api relays each call's `/rtc` socket here |
| UDP `5090` (`TRING_FSPLUG_SIP_LISTEN`) | FreeSWITCH only | Phone calls bridged to this gateway |
| UDP `TRING_FSPLUG_RTP_MIN`..`TRING_FSPLUG_RTP_MAX` | FreeSWITCH only | Phone audio, one port per call |
| UDP `TRING_GATEWAY_UDP_MUX_PORT`, or `TRING_GATEWAY_UDP_MIN`..`MAX` | the internet | Browser audio and video |

A gateway never talks to FreeSWITCH's control port (ESL); only the api does.

## Settings

Give every gateway the same `.env` as the api (the same secrets, `TRING_DSN`, `TRING_REDIS_ADDR`), started with `tring --gateway`. Then:

| Setting | Where | Value |
|---|---|---|
| `TRING_PUBLIC_IP` | each gateway | **That machine's own public IP.** The only value that differs per gateway. Have the instance's start script fill it in from the cloud's instance metadata. |
| `TRING_FSPLUG_ENABLED` | each gateway | `true` |
| `TRING_FSPLUG_FS_SIP` | each gateway | FreeSWITCH's private address and SIP port, for example `10.0.0.10:5060`. |
| `TRING_FSPLUG_ALLOW_CIDRS` | each gateway | FreeSWITCH's private address: the gateway accepts SIP only from itself and from these. |
| `TRING_FSPLUG_SIP_ADVERTISE` | each gateway | Leave empty. The gateway uses the address it reaches FreeSWITCH from. |
| `TRING_GATEWAY_RTC_ADVERTISE` | each gateway | Leave empty. The gateway uses the address it reaches Redis from. |
| `TRING_GATEWAY_CIDRS` | the api and FreeSWITCH | The private network the gateways run in, for example `10.0.0.0/24`. Calls and sockets are sent only to addresses inside it. |
| `TRING_INTERNAL_IP` | FreeSWITCH | Its private address, not `127.0.0.1`, so gateways on other machines can reach it. |

Check each new gateway's startup log: `gateway listening` shows `rtc_advertise`, and `fsplug enabled` shows `advertise`. Both must be the machine's private address, not `127.0.0.1`.

Recordings need the tenant's S3 storage to be configured. A gateway uploads each finished recording to S3 itself, and the api hands out a link. Without S3 a recording stays on the gateway's own disk, where the api on another machine cannot serve it. Sounds need nothing: each gateway fetches them from Postgres.

## Stopping a gateway

A gateway that gets SIGTERM takes no new calls and lets its live calls finish. On a gateway that will be removed for good, set `TRING_GATEWAY_DRAIN_SECONDS=-1`: it then waits for every call to end and every recording to be stored, and exits by itself. Set your orchestrator's kill timeout to the longest call you are willing to wait for, because that is then the only limit. See [`TRING_GATEWAY_DRAIN_SECONDS`](/tring/getting-started/configuration/).

A gateway that is killed or crashes drops its calls. It stays listed for up to 15 seconds, and calls it had pulled but not answered go back to the queue for another gateway.

## Scaling by numbers

Set `TRING_METRICS_ADDR` on the api, for example `10.0.0.5:9100`, to serve capacity figures at `/metrics` in the Prometheus text format. The listener has no authentication and carries no tenant data; bind it to a private address.

| Metric | Meaning |
|---|---|
| `tring_gateways{state="taking"}` | Gateways taking new calls |
| `tring_gateways{state="draining"}` | Gateways shutting down |
| `tring_phone_slots_used` | Phone slots in use on the gateways taking calls. A two-number connect call holds two. |
| `tring_phone_slots_max` | Phone slots on the gateways taking calls |
| `tring_inbound_queue_waiting` | Inbound phone calls no gateway has pulled yet |

Add a gateway when `tring_phone_slots_used / tring_phone_slots_max` stays high, or when `tring_inbound_queue_waiting` stays above zero. Remove one when the ratio stays low. Draining gateways are left out of both slot figures, so removing one does not make the rest look fuller.

The figures cover phone slots only. Browser-to-browser calls use no phone slot and are not counted; if those are most of your traffic, scale on the gateways' CPU instead. Each gateway reports every 5 seconds, so the figures are up to 5 seconds old. A scrape that cannot read Redis answers `503`, not zeros.
