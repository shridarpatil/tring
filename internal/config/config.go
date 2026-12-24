// Package config loads Tring's runtime configuration with koanf:
// built-in defaults overlaid with TRING_* environment variables.
//
// Keys are flat and lowercase — the env var minus the TRING_ prefix:
//
//	TRING_DSN            -> "dsn"
//	TRING_ESL_ADDR       -> "esl_addr"
//	TRING_JWT_SECRET     -> "jwt_secret"
//
// Binaries build their own typed Config from this in main(); CLI flags
// (e.g. --dsn) take precedence by using the resolved value as the flag's
// default, so precedence is flag > env > default.
package config

import (
	"strings"

	// Embed the IANA timezone database into every binary. The Go images run on
	// distroless/static, which has no /usr/share/zoneinfo, so without this the
	// TZ env var can't resolve (time.Local silently falls back to UTC) — and the
	// IVR Timing node would evaluate business hours in the wrong zone. Imported
	// here because all three binaries import this package.
	_ "time/tzdata"

	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/v2"
)

// defaults are the dev-friendly fallbacks used when no TRING_* env var is
// set. Production overrides them via env.
var defaults = map[string]any{
	"dsn":          "postgres://tring:tring_dev@localhost:5434/tring",
	"jwt_secret":   "tring_dev_jwt_secret_change_me_in_prod",
	"esl_addr":     "127.0.0.1:8021",
	"esl_password": "ClueCon",
	// Structured logging (internal/logging). format: text (logfmt, local dev) |
	// json (log shippers — logchef/Loki). level: debug|info|warn|error.
	"log_format": "text",
	"log_level":  "info",
	// STUN is OFF by default. In the gateway model (ADR-001) the gateway is a
	// public server (TRING_PUBLIC_IP), so it discovers the browser's reflexive
	// address itself — a separate STUN server is redundant (and we don't want
	// to silently call a third party like Google). Set TRING_STUN_URL only for
	// unusual topologies. TURN (TRING_TURN_*) is the real fallback for clients
	// on UDP-blocking networks.
	"stun_url": "",
	// TURN auth. With turn_secret set, the API mints EPHEMERAL coturn REST-API
	// credentials per call-token request (HMAC over an expiry, secret stays
	// server-side) instead of handing the static turn_username/turn_password to
	// clients — important once creds ship inside mobile app binaries. coturn must
	// run `use-auth-secret` + `static-auth-secret=<turn_secret>`. The credential
	// LIFETIME is the tenant's max_call_seconds setting (so it covers the whole
	// call), not a global value — see internal/api iceServersFor / turnTTLFor.
	// The gateway is ALSO a TURN client when turn_secret is set: it mints its
	// own ephemeral credential per PeerConnection (lifetime = turn_ttl_seconds)
	// so it gathers a relay candidate — see internal/gateway newPeerConnection.
	"turn_secret": "",
	// Ephemeral-TURN credential lifetime for the gateway's own relay candidate
	// (the API uses the tenant's max_call_seconds instead). Must outlive the
	// longest call; 4h05m = 4h call + setup buffer.
	"turn_ttl_seconds": 14700,
	"api_addr":         ":8085",
	// Comma-separated CIDRs of the reverse proxies in front of the API
	// (e.g. "127.0.0.1/32,10.0.0.0/8"). Only X-Forwarded-For hops inside
	// these ranges are trusted when resolving the client IP for the access
	// log. Empty (the default) = no proxy: XFF is ignored entirely so a
	// direct caller can't forge its own address. See internal/api realIP.
	"trusted_proxies": "",
	// Comma-separated CIDRs that tenant-supplied URLs (webhooks, IVR
	// http_callback nodes) may reach even though they're non-public. By
	// default those requests are SSRF-guarded: loopback, private (RFC 1918,
	// fc00::/7), link-local (incl. cloud metadata 169.254.169.254), CGNAT,
	// multicast etc. are refused at connect time. Self-hosters whose CRM is on
	// a private network list just that range (e.g. "10.20.0.0/16"). An entry
	// overrides EVERY block — listing 127.0.0.0/8 or 169.254.0.0/16 re-opens
	// local services / cloud credentials to every tenant, so don't.
	"outbound_allow_cidrs": "",
	// dial_allow_international (both roles; internal/dial): let outbound calls
	// reach any country, for numbers written with + and their country code.
	// Off = Indian mobile numbers only. Off by default: anyone holding an API
	// key or agent login can place calls, and the carrier bills the operator.
	"dial_allow_international": false,
	// gateway_public_url is the browser-reachable base URL of /rtc, which the
	// api serves and relays to the gateway holding each call; the api hands it
	// to browsers in token and mint responses (override per environment). The
	// gateway's own gateway_addr is private: only the api reaches it.
	"gateway_public_url": "http://localhost:8085",
	// console_public_url is the browser-reachable base URL of the api/console;
	// the SSO callback is {console_public_url}/v1/console/sso/callback and must
	// match the redirect URI registered at the IdP.
	"console_public_url": "http://localhost:8085",
	"gateway_addr":       ":8087",
	"gateway_udp_min":    10000,
	"gateway_udp_max":    10100,
	// gateway_udp_mux_port, when set, serves all browser media on that one
	// port ("10000") or spread over a few ("10000-10003"), instead of a port
	// per call from gateway_udp_min–max, so idle peers can't exhaust the range.
	// Empty = per-call ports from the range.
	"gateway_udp_mux_port": "",

	// gateway_rtc_advertise is the private host:port where the api reaches this
	// gateway's /rtc to relay a socket to it. Empty (the default): the gateway
	// works it out, the port of gateway_addr on the address it reaches Redis
	// from, so every gateway announces its own without per-box config. Set it
	// only when that is not an address the api can reach (a bridge network,
	// NAT). Must be inside the api's gateway_cidrs, or the api refuses to
	// relay there.
	"gateway_rtc_advertise": "",

	// metrics_addr serves the api's capacity figures at /metrics (Prometheus
	// text): live gateways, phone slots in use and in total, calls waiting in
	// the inbound queue. It is what an autoscaler reads to add or remove
	// gateways. Empty = off. No authentication and no tenant data: bind it
	// to a private address.
	"metrics_addr": "",

	// gateway_pprof_addr serves Go runtime profiles (/debug/pprof/) for
	// profiling the gateway under load. Empty = off. Loopback only (enforced):
	// profiles expose stack traces and heap contents.
	"gateway_pprof_addr": "",

	// media_grace_seconds is the room reconnect window: how long a dropped
	// participant's slot is held for a page-refresh. The pion media-plane
	// signaling WebSocket (/rtc) is served by the gateway role on gateway_addr,
	// privately: browsers reach /rtc through the api, which relays to it.
	"media_grace_seconds": 30,
	// gateway_drain_seconds: on SIGTERM the gateway stops taking new calls and
	// waits this long for live ones to end before exiting. docker-compose's
	// gateway stop_grace_period must be longer. Negative = no limit: it waits
	// for every call to end and every recording to be stored, for a gateway
	// that is removed for good (autoscaling).
	"gateway_drain_seconds": 300,
	// rtc_dev_tokens mounts an UNAUTHENTICATED agent-token mint at /rtc/dev-token
	// so the local test client (examples/rtc-test.html) works with `make gateway`
	// alone. Dev only — never enable in production.
	"rtc_dev_tokens": false,
	// Require a valid agent token on the /webrtc/offer (visitor) endpoint.
	// Default ON: /webrtc/offer requires a (backend-minted) gateway call token,
	// so token-less floods are rejected before any port/FS is allocated — the
	// safe default. Every visitor call mints a token via /v1/guest-credentials
	// (backend, API key); guests just get one with no client_ref. Set false only
	// to allow the raw anonymous path (browser posts token-less with a flow id) —
	// those calls are still flow-pinned and can't reach a trunk, but the offer
	// endpoint is then an unauthenticated resource-allocation surface.
	// The agent path is unaffected — /agent/ws ALWAYS authenticates the agent JWT.
	"gateway_require_auth": true,
	// redis_addr enables the IVR flow cache (host:port). Empty = caching
	// disabled (every flow resolve reads Postgres). `make up` runs a Redis
	// container and sets TRING_REDIS_ADDR; host-run dev opts in via env.
	"redis_addr": "",
	// redis_password is sent as Redis AUTH (requirepass) by every Redis client
	// (api + gateway). Empty = no auth, so existing password-less deployments
	// keep working. Deliberately NOT enforced by WeakSecrets: an operator may
	// run Redis elsewhere behind network isolation instead.
	"redis_password": "",
	// audio_dir is the tenant audio library (IVR prompt uploads + synthesized
	// TTS + hold music + campaign audio). The api writes files here and stores
	// each one in the database too. The gateway plays from its own audio_dir:
	// a sound that is not there yet is read from the database into it on first
	// play, so the folder may be shared with the api or start empty on a
	// gateway box of its own. Stored sound paths begin with this value, so it
	// must be the same on both roles.
	"audio_dir":                    "/var/lib/tring/sounds",
	"campaign_max_concurrent":      50,
	"campaign_tenant_concurrent":   10,
	"campaign_starts_per_second":   5,
	"campaign_total_call_capacity": 100,
	"campaign_reserved_calls":      20,
	// recordings_dir: where the gateway (internal/callcdr) writes call
	// recordings and the API reads them back to serve (GET /v1/calls/{id}/
	// recording). A shared mount, like audio_dir; FreeSWITCH no longer writes
	// recordings.
	"recordings_dir":    "/var/lib/tring/recordings",
	"recording_workers": 1, // concurrent post-call merges/uploads per gateway

	// Text-to-speech (local Piper). On flow save, the API synthesizes IVR node
	// prompt text (with no uploaded audio) to 48 kHz mono Opus-Ogg (piper + the
	// bundled ffmpeg) into the sound library, and stamps the node's audio_file —
	// so both planes play it via the normal audio path with no call-time TTS. No
	// on/off flag: TTS auto-enables when the piper binary + model resolve (bundled
	// in the API image) and no-ops gracefully otherwise. The synthesized files
	// live under <audio_dir>/tts (derived), so a stock deploy needs zero TTS config.
	"tts_piper_bin":   "/opt/piper/piper",
	"tts_piper_model": "/usr/local/share/piper/voice.onnx",
	"tts_voice":       "", // speaker id for multi-speaker models ("" → default 0)

	// fsplug: the FreeSWITCH SIP plug (internal/fsplug), a room.Plug adapter
	// for inbound PSTN calls over FreeSWITCH. OFF by default — nothing changes
	// until a live trunk exists. fsplug_fs_sip is declared now for the later
	// outbound-leg work; unused today.
	// fsplug_sip_listen must NOT be :5080 — that's FreeSWITCH's own external
	// profile SIP port (vars.xml external_sip_port). The gateway's SIP UAS
	// convention is :5090. FreeSWITCH is told where to send each pulled call
	// (fsplug_sip_advertise on this port), so nothing else has to match it.
	// fsplug_sip_advertise is empty by default: the gateway uses the address
	// it reaches FreeSWITCH (fsplug_fs_sip) from, so gateways on separate boxes
	// each give their own without per-box config. Set it only when that is
	// not an address FreeSWITCH can reach (a bridge network, NAT).
	"fsplug_enabled":       false,
	"fsplug_sip_listen":    ":5090",
	"fsplug_sip_advertise": "",
	"fsplug_rtp_min":       12000,
	"fsplug_rtp_max":       12100,
	"fsplug_fs_sip":        "127.0.0.1:5060",
	// fsplug_allow_cidrs: extra sources the plug accepts SIP from, beyond
	// this host's own addresses. Set only when FreeSWITCH is on another host.
	"fsplug_allow_cidrs": "",
	// gateway_cidrs (api): the private addresses gateways run on, the only
	// places the inbound queue sends a call. Loopback covers a gateway on the
	// api's own box; add the gateways' subnet when they run elsewhere.
	// FreeSWITCH reads the same TRING_GATEWAY_CIDRS to trust their SIP.
	"gateway_cidrs": "127.0.0.0/8",

	// secrets_key (api only) encrypts trunk SIP passwords at rest
	// with AES-256-GCM: 64 hex chars or base64 of 32 bytes. Empty = stored in
	// plaintext (the api warns; it refuses to start keyless once any value is
	// encrypted). Not in WeakSecrets so existing deployments upgrade before
	// adding it. Losing it means re-entering every trunk password; rotation
	// is not supported yet. See internal/secretbox.
	"secrets_key": "",
	// allow_insecure_secrets lets the binaries boot with the built-in dev
	// secrets above. Local dev only — see WeakSecrets.
	"allow_insecure_secrets": false,
}

// secretMinLen is the shortest value WeakSecrets accepts per secret key.
var secretMinLen = map[string]int{
	"jwt_secret":   32,
	"esl_password": 16,
}

// WeakSecrets returns the given secret keys whose value is still the
// built-in dev default or shorter than its minimum length. Binaries refuse
// to start when this is non-empty unless allow_insecure_secrets is set.
func WeakSecrets(k *koanf.Koanf, keys ...string) []string {
	var weak []string
	for _, key := range keys {
		v := k.String(key)
		if v == defaults[key] || len(v) < secretMinLen[key] {
			weak = append(weak, key)
		}
	}
	return weak
}

// Load returns a koanf instance populated with defaults, then overlaid
// with TRING_* environment variables.
func Load() *koanf.Koanf {
	k := koanf.New(".")

	// 1. Defaults.
	_ = k.Load(confmap.Provider(defaults, "."), nil)

	// 2. Environment: TRING_ESL_ADDR -> "esl_addr" (lowercase, prefix
	//    trimmed; underscores kept — keys are flat, not nested).
	_ = k.Load(env.Provider("TRING_", ".", func(s string) string {
		return strings.ToLower(strings.TrimPrefix(s, "TRING_"))
	}), nil)

	return k
}
