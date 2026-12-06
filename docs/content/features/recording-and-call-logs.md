---
title: Recording and call logs
description: Per-tenant stereo call recording with optional S3 storage, call records, per-call event timelines and the live dashboard stream.
order: 8
label: Recording & call logs
---

Every call, from any source (web, phone, WhatsApp), gets one record in the same call log. Recording, the event timeline and the dashboard all build on it.

## Recording

Recording is a **per-tenant** setting: **Settings → Record calls** in the console, or `record_calls` on `PATCH /v1/tenants/me`. New tenants record by default.

```bash
curl -sS -X PATCH https://api.example.com/v1/tenants/me \
  -H "Authorization: Bearer $TRING_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"record_calls": false}'
```

How it works:

- The setting is read when a call **starts**; changing it does not affect calls in progress.
- Capture begins when an **agent answers** (or the number dialed by an IVR transfer answers, or, for [`POST /v1/calls`](/tring/api-reference/calls/#post-v1calls) and [`POST /v1/calls/connect`](/tring/api-reference/calls/#post-v1callsconnect), the customer answers). The IVR, ringing and queue time are not recorded, so a call nobody answered has no recording.
- Each leg is captured as-is (Opus, no re-encoding) during the call. At hangup the legs are merged into **one stereo file: agent on the left channel, customer on the right**. If a call was transferred between agents, every agent leg is placed on the left channel at the moment it joined.
- The file's **format** and **sample rate** are tenant settings: **Settings → Recording** in the console, or `recording_format` and `recording_sample_rate` (Hz) on `PATCH /v1/tenants/me`. Both are read when a call starts.

  | Format | Notes | Size at 8 kHz |
  |---|---|---|
  | `ogg` (default) | Opus. Smallest. Plays in current browsers. | about 180 KB per minute |
  | `mp3` | Plays on any device or tool. | about 180 KB per minute |
  | `wav` | Uncompressed 16-bit PCM, for tools that need raw audio. | about 1.9 MB per minute |

  The default rate, 8 kHz (`8000`), is all a phone call carries; 16 kHz or higher only helps browser and WhatsApp calls, and makes files bigger. Allowed rates: `8000`, `12000`, `16000`, `24000`, `48000`.
- Merging needs `ffmpeg` on the gateway host (it ships in the images).
- The file is named `<leg-id>.<format>` and written to `TRING_RECORDINGS_DIR`. When the tenant has a bucket set (see [Storage](#storage)), it is uploaded to `<prefix>/<tenant-id>/YYYY/MM/DD/<leg-id>.<format>` and the local copy is deleted. If `ffmpeg` fails, the caller's leg is kept as `<leg-id>.ogg`.

### Storage

Each tenant picks where finished recordings go under **Settings → Recording → Storage** (or `PUT /v1/tenants/me/recording-storage`):

- **No bucket:** recordings stay in the local spool (`TRING_RECORDINGS_DIR`) and are served from there.
- **Bucket, no keys:** uploads use the server's IAM role (EC2 instance profile, ECS task role, EKS IRSA).
- **Bucket and access key + secret:** uploads use those keys. The secret is encrypted with `TRING_SECRETS_KEY`, is never returned, and can be overwritten or removed (back to the IAM role) at any time.

Endpoint is empty for AWS S3 (region is then required), or your host for MinIO or Cloudflare R2. A private endpoint address must be listed in `TRING_OUTBOUND_ALLOW_CIDRS`. Saving writes `<prefix>/<tenant-id>/.tring-write-test`, and a failed write is returned instead of saved. The file is then deleted; if the role can't delete (no `s3:DeleteObject`), the config is still saved and a warning names the file to remove by hand. Changing the access key needs its secret entered again. A change applies to the next recording, with no restart.

When a recording is stored in S3, the [`call.recording_ready`](/tring/api-reference/webhooks/#callrecording-ready) webhook carries a pre-signed link to it, so your backend can download it without a Tring API key. **Recording link expiry** in the same settings (default 60 minutes, up to 7 days) sets how long that link works. It only limits the link: recordings stay in the bucket until you remove them (for example with an S3 lifecycle rule).

Each call stores its recording's full object key, so changing the prefix keeps older recordings playable. Moving to a different bucket does not copy older recordings, and they can't be played until the bucket is set back.

### Web video recordings

If either participant publishes camera or screen video after answer, the final recording is an **MP4 (H.264 video and AAC audio)**. It contains two panels, **agent left and client right**, with both microphones on their respective stereo channels. Each panel is 320 × 240 at 15 frames per second, for a 640 × 240 recording; that keeps the post-call encode light on the gateway, which runs it at low CPU priority so live calls always come first. Labelled avatars (Agent/Client, Camera off) fill periods when a camera is off; switching cameras, sharing a screen, and agent transfers retain their position on the call timeline.

Video calls use MP4 regardless of `recording_format`; the tenant's audio sample rate still applies. Calls without captured video keep the audio format described above. The call log automatically displays a video player for MP4 recordings.

Composition runs after hangup, so long video recordings may take longer to appear. It needs FFmpeg with the `libx264` or `libopenh264` encoder. If composition fails, all captured source files remain on disk for recovery and no incomplete recording is advertised. The same tenant recording switch, authorization, local storage, and S3 upload apply to video recordings.

Fetch a recording through the API, which streams it from local disk or S3 (no public or pre-signed URLs). Use a `.mp4` output name for a video call:

```bash
curl -sS -o call.ogg https://api.example.com/v1/calls/<call-id>/recording \
  -H "Authorization: Bearer $TRING_API_KEY"
```

`404` means the call is not yours, or no recording exists (yet). A call only advertises `recording_url` once a file was actually produced.

:::caution[Personal data]
Recordings contain personal data. Tell callers they are recorded where the law requires it, keep the S3 bucket private and encrypted, grant the role only the access it needs, and set a retention policy (for example an S3 lifecycle rule). See [Configuration](/tring/getting-started/configuration/#6-call-recording-storage).
:::

## Call records

`GET /v1/calls` lists calls, newest first; `GET /v1/calls/{id}` returns one. See the [Calls API](/tring/api-reference/calls/).

| Field | What it is |
|---|---|
| `id`, `tenant_id` | Identifiers. |
| `direction` | `inbound` or `outbound`. |
| `status` | `ringing`, `answered`, `ended` (`failed` exists in the schema). |
| `source` | `web`, `phone` or `whatsapp`. Calls arriving through the SIP plug are recorded as `phone`. |
| `from_number`, `to_number` | Caller and destination. For a web call, `from_number` is the `client_ref` from the call token. Without one the caller is anonymous: it's `Web visitor`, or `Web visitor (name: …)` when the visitor typed a name (unverified, control characters removed, at most 64 characters). In both cases `source` is `web`, and `to_number` is the flow's name. |
| `agent_id`, `agent_name` | The agent who answered. |
| `client_ref` | Your verified caller identity from `POST /v1/guest-credentials`. |
| `leg_id` | Opaque per-call leg id; also the recording file name. |
| `started_at`, `answered_at`, `ended_at`, `duration_seconds` | Timing. |
| `hangup_cause` | Who ended the call: `client` (web caller hung up or lost connection), `agent` (hung up or lost connection), `caller_hangup` (phone caller), `callee_hangup` (the dialed party on an outbound or IVR-dialed call), `system` (IVR hangup node, no answer, flow end), or `missed` (a [missed call](#missed-calls)). |
| `recording_url` | Set when a recording exists. |
| `ivr_path` | The IVR journey: an ordered list of steps with `node_id`, `node_type`, `action`, `detail`, `dtmf_input`, `outcome` and `at` (when the step ran). |
| `room_id` | The gateway room, for live calls that can be supervised. |

List options:

| Query | What it does |
|---|---|
| `status` | Only calls with this status. |
| `active=true` | Only in-progress calls, oldest first, unpaginated. |
| `page`, `limit` | Numbered pages (`limit` defaults to 25, max 200). Without `page`, the first 50 calls (or `limit`) are returned. |

Responses are an envelope: `{ "items": [...], "total": n, "limit": n, "offset": n }`.

### Missed calls

A phone or WhatsApp call that ends before Tring picks it up still gets a call record. That happens when the caller hangs up in the moment before a gateway takes the call, or when no gateway takes it within `TRING_PARK_SECONDS` (all gateways down or full).

The record has `status: "ended"`, `hangup_cause: "missed"`, no `answered_at`, no agent and no recording; `started_at` is when the call arrived and `duration_seconds` is how long it rang. If the number's flow has a "Call events" webhook, it gets one `call.ended` for the call, and no `call.started`.

A missed call never reached the IVR, so `ivr_path` is empty. Calls for a number Tring doesn't know are not recorded.

## Call events

`GET /v1/calls/{id}/events` returns the call's timeline in order, each as `{ "type", "at", "detail" }`:

| Type | When |
|---|---|
| `started` | The call record was opened. |
| `ring` | An agent (or team) was rung. Ring-all calls produce one per agent. |
| `no_answer` | A ring round ended unanswered. |
| `answered` | An agent answered (`detail` has the agent's name and id). |
| `transfer` | An agent blind-transferred the call. |
| `supervise` | A supervisor joined, switched mode, or left. |
| `ended` | The call ended (`detail` has `cause` and `duration_seconds`). |

Calls from before the timeline existed return an empty list.

## Live dashboard

The console's dashboard uses a Server-Sent Events stream, available to your own tools too:

```bash
curl -sS -N https://api.example.com/v1/stream/dashboard \
  -H "Authorization: Bearer $TRING_API_KEY"
```

1. The first frame is `snapshot`: live calls, agents with status, queues and today's stats.
2. Then live frames, each `event: <type>` with JSON `data`: `call.ringing`, `call.routing`, `call.answered`, `call.ended`, `call.transferred`, `call.supervised`, `agent.presence`, `agent.status`, plus recomputed `stats` and `queues`.
3. A `: ping` comment every 20 seconds keeps proxies from closing the connection. On reconnect you get a fresh snapshot.

The live frames travel over Redis from the gateway; without Redis you only get the snapshot. If you put nginx in front, the response already sets `X-Accel-Buffering: no`.

`GET /v1/stats/overview` returns today's figures on their own: `calls_today`, `answered_pct`, `abandoned_today`, `failed_today`, `avg_wait_seconds`, `avg_talk_seconds` and 12 `hourly` buckets. `GET /v1/queues` returns queue depth. See [Queues and stats](/tring/api-reference/queues-and-stats/).

These dashboard events are for live views. To react to calls in your systems, use [webhooks](/tring/features/webhooks/).
