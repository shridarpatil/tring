package api

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/audiostore"
	"github.com/shridarpatil/tring/internal/blobstore"
	"github.com/shridarpatil/tring/internal/brain"
	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/campaign"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/dial"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/freeswitch"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/queries"
	"github.com/shridarpatil/tring/internal/safehttp"
	"github.com/shridarpatil/tring/internal/secretbox"
	"github.com/shridarpatil/tring/internal/tts"
	"github.com/shridarpatil/tring/internal/webui"
	"github.com/shridarpatil/tring/internal/widget"
	"github.com/shridarpatil/tring/internal/wrapup"
)

// GatewayControl carries the api's control requests to gateways.
type GatewayControl interface {
	Any(ctx context.Context, path, token string, body []byte) (ctlq.Reply, error)
	All(ctx context.Context, path, token string, body []byte) (ctlq.Reply, error)
}

// Config bundles the dependencies an api.Server needs at construction time.
// Wiring it explicitly (vs. picking env vars inside api/) keeps the package
// testable and lets cmd/tring drive defaults.
type Config struct {
	CampaignLimits campaign.Limits
	DB             *db.DB
	JWTSecret      string
	ESLAddr        string // FreeSWITCH ESL inbound, e.g. 127.0.0.1:8021
	ESLPassword    string // FreeSWITCH ESL password (default ClueCon)

	// WebRTC ICE servers. STUN gives the browser its srflx (public)
	// candidate. TURN relays media through a public-IP server when both
	// peers are behind symmetric NAT or CGNAT and direct paths fail.
	// All three TURN fields are required together; absent TURN means
	// the SDK gets a STUN-only iceServers list.
	STUNURL      string
	TURNURL      string
	TURNUsername string
	TURNPassword string
	// TURNSecret, when set, switches TURN auth to ephemeral coturn REST-API
	// credentials minted per request (HMAC over an expiry; the secret never
	// reaches clients) instead of the static TURNUsername/TURNPassword. The
	// credential lifetime is the tenant's max_call_seconds (see turnTTLFor).
	TURNSecret string

	// GatewayPublicURL is the browser-reachable base URL of /rtc, returned to
	// visitors in a guest mint response (ADR-001 M5). The api serves /rtc
	// itself (RTC): agents' presence sockets stay here, call sockets are
	// relayed to the gateways.
	GatewayPublicURL string
	// RTC serves /rtc (internal/rtcrelay): a register to this process's
	// agent presence-socket holder, anything else to the gateway holding the
	// socket's room. nil = /rtc is not served here (404).
	RTC http.Handler
	// Control carries control requests (connect, click-to-call, campaign
	// dispatch, transfer) to the gateways over the Redis queues. nil without
	// Redis: every control request fails, with no fallback: a REST request
	// answers 502, and a campaign dispatch (which has no HTTP answer) leaves
	// its attempt queued for the worker's next pass.
	Control GatewayControl

	// TTS synthesizes IVR node prompt text to an audio file at flow-save time
	// (so both planes play it via the normal audio_file path). nil/disabled →
	// text nodes without an uploaded audio file stay silent.
	TTS *tts.Engine
	// AudioDir is the shared-mount path where uploaded sound files + synthesized
	// TTS are written; the gateway reads + plays them on the media plane. See
	// internal/config and handlers_audio.go.
	AudioDir string
	// RecordingsDir is the shared-mount path the gateway writes call recordings
	// to and the API serves them from. See handleGetCallRecording.
	RecordingsDir string
	// Blob is the optional S3 store recordings are streamed from when uploaded.
	Blob *blobstore.Resolver

	// Cache is the shared Redis cache. The API uses it to invalidate the
	// DID routes and flow definitions the gateway caches (flowstore). May be
	// nil — invalidation becomes a no-op (the gateway then relies on
	// the TTL, or is itself uncached).
	Cache *cache.Cache

	// Presence is the process's agent presence store, shared with its gateway
	// role (which may keep it in memory without Redis). nil: one is built on
	// Cache.
	Presence *presence.Store

	// Hub fans gateway events to connected SSE dashboards (nil = live streaming
	// off; the snapshot still serves). Events publishes api-originated events
	// (agent.status, agent.kick) onto the same bus: the Redis publisher, or,
	// in one process without Redis, the gateway's in-process bus. nil → not
	// published.
	Hub    *events.Hub
	Events events.Sink

	// Webhooks delivers the call.wrapped_up webhook when an agent saves or a CRM
	// patches a wrap-up, or the sweep times one out (nil = off).
	// *webhook.Notifier implements it.
	Webhooks Webhooks

	// WrapUps ends an agent's wrap-up once the api closed its row, on a save
	// and in the sweep (StartWrapUpSweeper). nil: the row is closed and
	// nothing else is done (the wrap-up fact lapses by its TTL).
	WrapUps *wrapup.Ender

	// Logger is the structured logger; nil falls back to slog.Default().
	Logger *slog.Logger

	// TrustedProxies are the CIDR prefixes of the reverse proxies sitting in
	// front of the API (e.g. "10.0.0.0/8", "127.0.0.1/32"). Only hops inside
	// these ranges are trusted to have set X-Forwarded-For; see realIP. Empty
	// (the default) means "no proxy" — the transport address is the client
	// and XFF is ignored entirely.
	TrustedProxies []string

	// ConsolePublicURL is the browser-reachable base URL of the console, used
	// to build the SSO redirect URI.
	ConsolePublicURL string

	// Dial decides which numbers a campaign may call (the gateway applies the
	// same rules when it dials). The zero value is India only.
	Dial dial.Rules
	// OutboundAllow are private CIDRs tenant-supplied URLs (webhooks) may
	// still reach — the operator's escape hatch for an on-prem CRM. Empty (the
	// default) = public internet only. See internal/safehttp.
	OutboundAllow []netip.Prefix

	// Secrets seals trunk and agent SIP passwords at rest (TRING_SECRETS_KEY).
	// nil = no key configured: new passwords are stored as plaintext and only
	// legacy plaintext can be read. See secrets.go.
	Secrets *secretbox.Box

	// Version is the build's version (-X main.version), shown in the console.
	Version string
}

type Server struct {
	// streamKeepalive overrides the dashboard stream's keepalive / auth
	// re-check interval (0 → streamKeepalive). Tests shorten it.
	streamKeepalive time.Duration
	campaignLimits  campaign.Limits
	db              *db.DB
	q               *queries.Queries // named SQL loaded from queries.sql at startup
	jwtSecret       []byte
	fs              *freeswitch.Client
	cache           *cache.Cache    // shared Redis; invalidates the gateway's cached DIDs + flows
	presence        *presence.Store // agent online status published by the gateway

	// gwSync rescans sofia after trunk writes and retries a failed rescan in
	// the background (StartGatewaySync).
	gwSync *freeswitch.GatewaySync

	// gatewayPublicURL: browser-reachable /rtc base URL (served by the api and
	// relayed to a gateway), returned in token and guest mint responses.
	gatewayPublicURL string
	control          GatewayControl // control requests to gateways; nil = none (502)
	rtc              http.Handler   // /rtc relay; nil = not served

	// tts pre-renders IVR node prompt text to an audio file on flow save. nil →
	// text nodes stay silent (no Piper). See handlers_flows.go.
	tts *tts.Engine
	// sounds keeps the bytes of every sound the api writes under audioDir in
	// the database, where gateways read them from (they don't share the
	// folder). nil only on a Server built without a database (tests).
	sounds *audiostore.Store

	// audioDir: shared-mount path where uploaded sounds + TTS are written and
	// the gateway plays them from on the media plane. See handlers_audio.go.
	audioDir string

	// recordingsDir: where FreeSWITCH writes call recordings; the API reads them
	// back from the same shared-mount path to serve. See handleGetCallRecording.
	recordingsDir string
	// blob: optional S3 store. When a call's recording lives in S3, the serve
	// endpoint streams it from here instead of the local dir. nil = local only.
	blob *blobstore.Resolver

	// iceServers holds the STATIC ICE entries (STUN, and static TURN as a
	// fallback when no turnSecret is set), built once at startup. When turnSecret
	// is set, an ephemeral TURN entry is appended per request — see iceServersFor.
	iceServers []iceServer
	turnURL    string // for per-request ephemeral TURN entries
	turnSecret string // empty → static TURN (legacy); set → ephemeral

	// Interactive IVR simulator sessions. In-memory, process-local,
	// TTL'd on idle — they're a developer convenience, not durable
	// state. See internal/brain/sim_session.go.
	simManager *brain.SimManager

	// belowMin: since when each team has been open with fewer live agents than
	// its minimum (the dashboard's staffing alert). See staffing.go.
	belowMin belowMinTracker

	hub    *events.Hub
	events events.Sink

	// trustedProxies are the CIDRs whose X-Forwarded-For entries we believe.
	// Empty = trust none. See realIP.
	trustedProxies []string

	// loginByIP / loginByEmail throttle POST /v1/console/login (see
	// attemptLimiter). In-process: per replica.
	loginByIP    *attemptLimiter
	loginByEmail *attemptLimiter

	// ssoStartByIP throttles POST /v1/console/sso/start; ssoHTTP is the
	// SSRF-guarded client for all IdP traffic (discovery, token, JWKS).
	ssoStartByIP     *attemptLimiter
	ssoHTTP          *http.Client
	consolePublicURL string

	// outboundAllow: private CIDRs webhook URLs may target (validated on create;
	// enforced again at delivery by the notifier's safehttp client).
	outboundAllow []netip.Prefix
	// dial: which numbers a campaign may call (zero = India only).
	dial dial.Rules

	secrets *secretbox.Box // nil = plaintext mode (no TRING_SECRETS_KEY)
	hooks   Webhooks       // nil = webhooks off
	wrapUps *wrapup.Ender  // nil = wrap-ups end with their rows only

	version string

	log *slog.Logger
}

// iceServer matches the RTCIceServer JSON shape consumed by browsers.
// `urls` can be a single URL or an array of URLs; we always serialize a
// single string here for simplicity. `credential` only sent for TURN.
type iceServer struct {
	URLs       string `json:"urls"`
	Username   string `json:"username,omitempty"`
	Credential string `json:"credential,omitempty"`
}

func NewServer(cfg Config) *Server {
	if cfg.CampaignLimits.Concurrent == 0 {
		cfg.CampaignLimits = campaign.DefaultLimits()
	}
	if cfg.Events == nil {
		cfg.Events = (*events.Publisher)(nil) // publishes nothing
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger = logger.With("component", "api")
	fs := freeswitch.New(cfg.ESLAddr, cfg.ESLPassword)
	q := queries.MustLoad()
	var sounds *audiostore.Store
	if cfg.DB != nil {
		sounds = audiostore.New(cfg.DB, q)
	}
	pres := cfg.Presence
	if pres == nil {
		pres = presence.New(cfg.Cache)
	}
	return &Server{
		db:               cfg.DB,
		q:                q,
		sounds:           sounds,
		jwtSecret:        []byte(cfg.JWTSecret),
		fs:               fs,
		gwSync:           freeswitch.NewGatewaySync(fs.RescanExternalProfile, nil, logger),
		cache:            cfg.Cache,
		presence:         pres,
		gatewayPublicURL: cfg.GatewayPublicURL,
		control:          cfg.Control,
		rtc:              cfg.RTC,
		tts:              cfg.TTS,
		campaignLimits:   cfg.CampaignLimits,
		audioDir:         cfg.AudioDir,
		recordingsDir:    cfg.RecordingsDir,
		blob:             cfg.Blob,
		iceServers:       buildICEServers(cfg),
		turnURL:          cfg.TURNURL,
		turnSecret:       cfg.TURNSecret,
		simManager:       newSimManager(cfg),
		hub:              cfg.Hub,
		events:           cfg.Events,
		trustedProxies:   cfg.TrustedProxies,
		loginByIP:        newAttemptLimiter(loginAttemptLimit, loginAttemptWindow, loginLimiterKeys),
		loginByEmail:     newAttemptLimiter(loginAttemptLimit, loginAttemptWindow, loginLimiterKeys),
		ssoStartByIP:     newAttemptLimiter(ssoStartAttemptLimit, loginAttemptWindow, loginLimiterKeys),
		ssoHTTP:          safehttp.NewClient(cfg.OutboundAllow, 10*time.Second),
		consolePublicURL: strings.TrimRight(cfg.ConsolePublicURL, "/"),
		outboundAllow:    cfg.OutboundAllow,
		dial:             cfg.Dial,
		secrets:          cfg.Secrets,
		hooks:            cfg.Webhooks,
		wrapUps:          cfg.WrapUps,
		version:          cfg.Version,
		log:              logger,
	}
}

// realIP returns the middleware that makes r.RemoteAddr the real client IP.
//
// It replaces chi's middleware.RealIP, which is deprecated and spoofable
// (GHSA-3fxj-6jh8-hvhx, GHSA-rjr7-jggh-pgcp, GHSA-9g5q-2w5x-hmxf): RealIP
// believes True-Client-IP / X-Real-IP / X-Forwarded-For from ANY caller, so
// anyone who can reach the API directly forges the IP in our access log.
//
// With trustedProxies set we walk X-Forwarded-For right-to-left and skip only
// hops inside those CIDRs; the first untrusted entry is the client. With none
// set we leave RemoteAddr alone — an unproxied deployment must not let callers
// invent their own address. Panics at startup on an invalid CIDR, which is the
// right time to find out.
func realIP(trustedProxies []string) func(http.Handler) http.Handler {
	if len(trustedProxies) == 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	fromXFF := middleware.ClientIPFromXFF(trustedProxies...)
	return func(next http.Handler) http.Handler {
		return fromXFF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// chi's ClientIPFrom* deliberately never mutate RemoteAddr, but
			// middleware.Logger (and anything else reading the transport
			// address) still wants the resolved client — copy it across.
			if ip := middleware.GetClientIP(r.Context()); ip != "" {
				r.RemoteAddr = ip
			}
			next.ServeHTTP(w, r)
		}))
	}
}

// buildICEServers turns the STUN/TURN env config into the STATIC iceServers
// array. Order matters: STUN first so the client tries direct candidates before
// falling back to TURN relay (which costs the operator bandwidth). Static TURN
// is included ONLY as the legacy fallback — when a TURN URL is set but no
// turn_secret; with a secret, TURN is minted per request (iceServersFor).
func buildICEServers(cfg Config) []iceServer {
	out := []iceServer{}
	if cfg.STUNURL != "" {
		out = append(out, iceServer{URLs: cfg.STUNURL})
	}
	if cfg.TURNURL != "" && cfg.TURNSecret == "" {
		out = append(out, iceServer{
			URLs:       cfg.TURNURL,
			Username:   cfg.TURNUsername,
			Credential: cfg.TURNPassword,
		})
	}
	return out
}

// iceServersFor returns the ICE list to hand a client: the static STUN (and
// legacy static TURN) entries, plus — when turn_secret is configured — a freshly
// minted EPHEMERAL TURN entry valid for ttl. userid (a client_ref or agent id)
// is folded into the TURN username for traceability. Generated per request so
// each client gets its own short-lived, non-reusable credential. ttl should be
// the tenant's max call duration plus a setup buffer (see turnTTLFor).
func (s *Server) iceServersFor(userid string, ttl time.Duration) []iceServer {
	if s.turnSecret == "" || s.turnURL == "" {
		return s.iceServers
	}
	user, cred := turnCredential(s.turnSecret, userid, ttl)
	out := make([]iceServer, 0, len(s.iceServers)+1)
	out = append(out, s.iceServers...)
	out = append(out, iceServer{URLs: s.turnURL, Username: user, Credential: cred})
	return out
}

// turnSetupBuffer pads the TURN credential lifetime beyond the tenant's max call
// duration to cover the mint→call-start gap (and clock skew), so a credential
// minted at "talk to human" comfortably outlives a full-length call.
const turnSetupBuffer = 5 * time.Minute

// defaultMaxCallSeconds is the fallback TURN-credential lifetime basis when a
// tenant's max_call_seconds is unreadable (4h) — generous enough not to cut a
// real call short.
const defaultMaxCallSeconds = 14400

// turnTTLFor returns the ephemeral-TURN credential lifetime for a tenant: its
// configured max_call_seconds + the setup buffer. Returns 0 (and skips the DB
// read) when ephemeral TURN is off, so a static/no-TURN deploy pays nothing.
func (s *Server) turnTTLFor(ctx context.Context, tenantID uuid.UUID) time.Duration {
	if s.turnSecret == "" {
		return 0
	}
	secs := defaultMaxCallSeconds
	if err := s.db.Pool.QueryRow(ctx, s.q.GetTenantMaxCallSeconds, tenantID).Scan(&secs); err != nil || secs <= 0 {
		secs = defaultMaxCallSeconds
	}
	return time.Duration(secs)*time.Second + turnSetupBuffer
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(realIP(s.trustedProxies))
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)
	// CORS must come BEFORE the auth wall — preflight OPTIONS requests
	// from browsers don't carry `Authorization`, so they'd otherwise 401.
	r.Use(corsMiddleware)
	// After CORS so a browser can read the 413.
	r.Use(limitBody)

	r.Get("/healthz", s.handleHealthz)

	r.Route("/v1", func(r chi.Router) {
		// Tenant-scoped routes: API key auth, full access within the tenant.
		// Public console-auth endpoint: takes email+password, returns a
		// JWT. Lives outside the AuthRequired group because by definition
		// the caller has no credentials yet.
		r.With(middleware.Timeout(30*time.Second)).Post("/console/login", s.handleConsoleLogin)
		// SSO login (handlers_sso.go): public for the same reason.
		r.With(middleware.Timeout(30*time.Second)).Post("/console/login/start", s.handleSSOStart)
		r.With(middleware.Timeout(30*time.Second)).Get("/console/sso/button", s.handleSSOButton)
		r.With(middleware.Timeout(30*time.Second)).Get("/console/sso/callback", s.handleSSOCallback)
		r.With(middleware.Timeout(30*time.Second)).Post("/console/sso/exchange", s.handleSSOExchange)
		// NOTE: the public guest mint (/sdk/guest-credentials) was removed —
		// all visitor tokens are minted server-side via POST /v1/guest-credentials
		// (tenant API key, below), so there's no unauthenticated mint surface.

		r.Group(func(r chi.Router) {
			r.Use(s.AuthRequired)

			// Long-lived SSE: must NOT inherit the 30s request timeout.
			// Tenant-wide live feed: admins, API keys and supervisors only.
			r.With(s.AllowDashboardStream).Get("/stream/dashboard", s.handleDashboardStream)

			r.Group(func(r chi.Router) {
				r.Use(middleware.Timeout(30 * time.Second))

				// Every route in this group was written for tenant-wide callers
				// (API keys, admins). Non-admin console sessions are refused
				// here by default and only reach routes that check the
				// Principal themselves.
				r.Use(s.RejectSelfScope)

				// ── Any caller, including a 'calls'-scoped API key: what a CRM
				// backend needs to place and handle calls, plus read-only lookups.
				// API-key mint: integrator backend mints guest creds with a
				// trusted client_ref (the verified logged-in caller). The public
				// /sdk/guest-credentials never accepts client_ref.
				r.Post("/guest-credentials", s.handleAuthGuestCredentials)
				r.Post("/agents", s.handleCreateAgent)
				r.Get("/agents", s.handleListAgents)
				r.Get("/agents/{id}", s.handleGetAgent)
				r.Post("/agents/{id}/availability", s.handleSetAgentAvailability)
				r.Get("/agents/{id}/token", s.handleAgentToken)
				// Teams — agent groups the IVR transfer node rings as a unit.
				// Identified by name, so the path param is the team name.
				r.Get("/teams", s.handleListTeams)
				r.Get("/teams/{name}", s.handleGetTeam)
				// Live queue depth per team (orchestrator publishes → Redis → here).
				r.Get("/queues", s.handleListQueues)
				// "Today so far" aggregates for the dashboard trend strip.
				r.Get("/stats/overview", s.handleStatsOverview)
				r.Get("/numbers", s.handleListNumbers)
				r.Get("/flows", s.handleListFlows)
				r.Get("/flows/{id}", s.handleGetFlow)

				// Wrap-up lists: a 'calls' key may read them to label calls.
				r.Get("/dispositions", s.handleListDispositions)
				r.Get("/call-tags", s.handleListCallTags)

				r.Post("/calls", s.handleCreateCall)
				r.Post("/calls/connect", s.handleConnectCall)
				r.Get("/calls", s.handleListCalls)
				r.Get("/calls/{id}", s.handleGetCall)
				r.Patch("/calls/{id}/wrap-up", s.handlePatchWrapUp)
				r.Get("/calls/{id}/events", s.handleGetCallEvents)
				r.Get("/calls/{id}/recording", s.handleGetCallRecording)
				r.Get("/calls/{id}/recording-link", s.handleGetCallRecordingLink)
				// Backend-mediated call control (CRM backend, API key). ADR-001.
				r.Post("/calls/{id}/hold", s.handleHoldCall)
				r.Post("/calls/{id}/resume", s.handleResumeCall)

				// ── Full access only (console sessions, 'full' API keys): tenant
				// administration. A 'calls' key gets 403, so a leaked CRM key can't
				// mint more keys, read trunk config or repoint webhooks.
				r.Group(func(r chi.Router) {
					r.Use(s.RequireFullScope)
					r.Post("/dispositions", s.handleCreateDisposition)
					r.Patch("/dispositions/{id}", s.handleUpdateDisposition)
					r.Post("/call-tags", s.handleCreateCallTag)
					r.Patch("/call-tags/{id}", s.handleUpdateCallTag)
					r.Post("/campaigns", s.handleCreateCampaign)
					r.Get("/campaigns", s.handleListCampaigns)
					r.Get("/campaigns/{id}", s.handleGetCampaign)
					r.Put("/campaigns/{id}", s.handleUpdateCampaign)
					r.Post("/campaigns/{id}/prepare", s.handlePrepareCampaign)
					r.Post("/campaigns/{id}/test", s.handleTestCampaign)
					r.Post("/campaigns/{id}/recipients", s.handleImportCampaign)
					r.Get("/campaigns/{id}/recipients", s.handleCampaignRecipients)
					r.Get("/campaigns/{id}/attempts", s.handleCampaignAttempts)
					r.Get("/campaigns/{id}/export", s.handleExportCampaign)
					r.Post("/campaigns/{id}/{action}", s.handleCampaignAction)

					r.Get("/tenants/me", s.handleGetMyTenant)
					r.Get("/version", s.handleVersion)
					r.Patch("/tenants/me", s.handlePatchMyTenant)
					// Recording storage (S3): the secret is write-only; saving test-writes.
					r.Get("/tenants/me/recording-storage", s.handleGetRecordingStorage)
					r.Put("/tenants/me/recording-storage", s.handlePutRecordingStorage)
					r.Delete("/tenants/me/recording-storage/keys", s.handleClearRecordingStorageKeys)
					r.Get("/guest-config", s.handleGetGuestConfig)
					r.Patch("/guest-config", s.handlePatchGuestConfig)
					// Tenant API keys (tk_live_…) — issue/list/revoke. The admin
					// manages these with the console JWT; the issued keys then auth
					// server-to-server callers via AuthRequired.
					r.Post("/api-keys", s.handleCreateAPIKey)
					r.Get("/api-keys", s.handleListAPIKeys)
					r.Delete("/api-keys/{id}", s.handleRevokeAPIKey)
					r.Post("/teams", s.handleCreateTeam)
					r.Patch("/teams/{name}", s.handlePatchTeam)
					r.Delete("/teams/{name}", s.handleDeleteTeam)
					r.Post("/teams/{name}/agents", s.handleAddTeamAgent)
					r.Delete("/teams/{name}/agents/{agentID}", s.handleRemoveTeamAgent)
					// Sound library — uploaded audio reused for IVR prompts + hold music.
					r.Get("/audio", s.handleListAudio)
					r.Post("/audio", s.handleUploadAudio)
					r.Get("/audio/{id}/file", s.handleGetAudioFile)
					r.Get("/audio/preview", s.handlePreviewAudio) // play by file_path (assets + TTS prompts)
					r.Delete("/audio/{id}", s.handleDeleteAudio)
					r.Post("/numbers", s.handleCreateNumber)
					r.Patch("/numbers/{id}", s.handlePatchNumber)
					r.Delete("/numbers/{id}", s.handleDeleteNumber)

					r.Post("/webhooks", s.handleCreateWebhook)
					r.Get("/webhooks", s.handleListWebhooks)
					r.Patch("/webhooks/{id}", s.handleUpdateWebhook)
					r.Post("/webhooks/{id}/regenerate-secret", s.handleRegenerateWebhookSecret)
					r.Delete("/webhooks/{id}", s.handleDeleteWebhook)
					r.Get("/webhooks/{id}/deliveries", s.handleListDeliveries)

					r.Post("/flows", s.handleCreateFlow)
					r.Patch("/flows/{id}", s.handlePatchFlow)
					r.Delete("/flows/{id}", s.handleDeleteFlow)
					r.Post("/flows/{id}/simulate", s.handleSimulateFlow)
					r.Post("/flows/{id}/simulate/start", s.handleSimulateStart)
					r.Post("/flows/simulate/sessions/{sid}/input", s.handleSimulateInput)

					r.Post("/trunks", s.handleCreateTrunk)
					r.Get("/trunks", s.handleListTrunks)
					r.Get("/trunks/{id}", s.handleGetTrunk)
					r.Patch("/trunks/{id}", s.handlePatchTrunk)
					r.Delete("/trunks/{id}", s.handleDeleteTrunk)
					r.Post("/trunks/reload", s.handleReloadTrunks)

					// Console logins and roles: admin sessions only. API keys have
					// no principal, so a leaked full key can't mint admin logins.
					r.Group(func(r chi.Router) {
						r.Use(s.RequirePrincipal)
						r.Get("/users", s.handleListUsers)
						r.Post("/users", s.handleCreateUser)
						r.Patch("/users/{id}", s.handlePatchUser)
						r.Delete("/users/{id}", s.handleDeleteUser)

						r.Get("/sso-providers", s.handleListSSOProviders)
						r.Post("/sso-providers", s.handleCreateSSOProvider)
						r.Get("/sso-providers/callback-url", s.handleSSOCallbackURL)
						r.Patch("/sso-providers/{id}", s.handlePatchSSOProvider)
						r.Delete("/sso-providers/{id}", s.handleDeleteSSOProvider)
					})
				})
			})
		})

		// The logged-in user's own surface. Inside AuthRequired but outside
		// RejectSelfScope on purpose: non-admin console sessions land here, and
		// every handler is scoped to the Principal's own user id.
		r.Group(func(r chi.Router) {
			r.Use(s.AuthRequired)
			r.Use(middleware.Timeout(30 * time.Second))
			r.Use(s.RequirePrincipal)
			r.Get("/me", s.handleGetMe)
			r.Post("/me/token", s.handleMeToken)
			r.Post("/me/availability", s.handleMeAvailability)
			r.Post("/me/password", s.handleMePassword)
			r.Post("/me/logout", s.handleMeLogout)
			r.Get("/me/stats", s.handleMeStats)
			r.Get("/me/dashboard", s.handleMeDashboard)
			r.Get("/me/calls", s.handleMeCalls)
			r.Get("/me/calls/{id}/recording", s.handleMeCallRecording)
		})

		// Team views for any console user, scoped per handler by the
		// Principal's role and team memberships (handlers_my_teams.go). Also
		// outside RejectSelfScope on purpose.
		r.Group(func(r chi.Router) {
			r.Use(s.AuthRequired)
			r.Use(middleware.Timeout(30 * time.Second))
			r.Use(s.RequirePrincipal)
			r.Get("/my-teams", s.handleListMyTeams)
			r.Get("/my-teams/{name}", s.handleGetMyTeam)
			r.Get("/my-teams/{name}/calls/{id}/recording", s.handleMyTeamCallRecording)
			r.Get("/my-teams/{name}/candidates", s.handleMyTeamCandidates)
			r.Post("/my-teams/{name}/members", s.handleAddMyTeamMember)
			r.Delete("/my-teams/{name}/members/{userID}", s.handleRemoveMyTeamMember)
			r.Put("/my-teams/{name}/members/{userID}/manager", s.handleSetMyTeamManager)
		})

		// Console-only: supervise a live web call. Separate from AuthRequired
		// because supervise is authorized by the user's role and managed teams,
		// and an API key has no user identity to check it against.
		r.Group(func(r chi.Router) {
			r.Use(s.ConsoleAuthRequired)
			r.Post("/calls/{id}/supervise", s.handleSupervise)
		})

		// Agent-JWT scoped SDK routes. ADR-001 keeps origination backend-only,
		// but SELF call-control (hold/transfer of the agent's OWN active call) is
		// a safe agent capability — the JWT scopes it to that agent, so the widget
		// drives it directly with the token it already holds (no CRM proxy).
		r.Group(func(r chi.Router) {
			r.Use(s.AgentAuthRequired)
			r.Use(middleware.Timeout(30 * time.Second))
			r.Post("/sdk/calls/hold", s.handleSdkHold)
			r.Post("/sdk/calls/resume", s.handleSdkResume)
			r.Get("/sdk/transfer-targets", s.handleSdkTransferTargets)
			r.Post("/sdk/calls/transfer", s.handleSdkTransfer)
			r.Get("/sdk/wrap-up-options", s.handleWrapUpOptions)
			r.Post("/sdk/calls/wrap-up", s.handleSaveWrapUp)
		})
		// Outbound origination is backend-only (POST /v1/calls, API key); the
		// agent JWT authenticates the gateway WebSocket and the routes above only.
	})

	// Browser widget bundles (embedded). Served at /sdk/voice.js,
	// /sdk/agent.js, /sdk/tring.js on the same origin as the API, so a
	// self-hoster's embed snippet works with no CDN. Mounted only if
	// `make sdk` populated the bundles.
	//
	// The paths are UNversioned, so we can't cache-forever (a deploy that
	// updates a bundle would be invisible to browsers holding a stale copy).
	// http.FileServer sets ETag/Last-Modified; "no-cache" tells the browser
	// to revalidate every time — it still gets a cheap 304 when unchanged,
	// but picks up a new bundle the instant we ship one.
	if wFS, ok := widget.FS(); ok {
		sdk := staticCompress(http.StripPrefix("/sdk/", sdkHandler(wFS)))
		r.Get("/sdk/*", func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			sdk.ServeHTTP(w, req)
		})
	}

	// Console (embedded Vue dist). Mounted only if the Vue app was actually
	// built — backend-only deployments get a UI-less binary automatically (no
	// flag needed, just don't run `npm run build`). One SPA owns three URL
	// spaces: /login (everyone), /agent (non-admin users) and /admin (the admin
	// console). Built assets live only under /admin/assets; index.html links
	// them by absolute path, so it works from any of these pages.
	if uiFS, ok := webui.FS(); ok {
		admin := r.With(adminHeaders(adminCSP(s.gatewayPublicURL)), staticCompress)
		// Strip "/admin" prefix so requests for /admin/assets/foo.js
		// resolve to "assets/foo.js" within the embedded FS.
		stripped := http.StripPrefix("/admin", http.FileServer(http.FS(uiFS)))
		index := func(w http.ResponseWriter, req *http.Request) {
			indexHTML, err := uiFS.Open("index.html")
			if err != nil {
				http.Error(w, "UI not available", http.StatusNotFound)
				return
			}
			defer indexHTML.Close()
			// index.html references content-hashed asset bundles, so it MUST
			// revalidate on every load — otherwise a browser keeps a cached
			// index pointing at a stale bundle after a deploy and silently
			// shows the old UI. The hashed assets themselves are immutable, so
			// the FileServer's ETag/Last-Modified handles them. (Mirrors the
			// /sdk no-cache fix.)
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.Copy(w, indexHTML)
		}
		admin.Get("/login", index)
		admin.Get("/agent", index)
		admin.Get("/agent/*", index)
		admin.Get("/admin", func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, "/admin/", http.StatusMovedPermanently)
		})
		// Old URLs from before /login and /agent existed (bookmarks, links
		// already shared). Fixed targets only — never an open redirect.
		admin.Get("/admin/login", func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, withQuery("/login", req), http.StatusFound)
		})
		admin.Get("/admin/me", func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, withQuery("/agent", req), http.StatusFound)
		})
		admin.Get("/admin/me/teams/{name}", func(w http.ResponseWriter, req *http.Request) {
			// The escaped path, not the URL param: chi's param is already
			// escaped when the request has a RawPath, so escaping it again
			// would turn R%26D into R%2526D.
			name := strings.TrimPrefix(req.URL.EscapedPath(), "/admin/me/teams/")
			http.Redirect(w, req, withQuery("/agent/teams/"+name, req), http.StatusFound)
		})
		// Catch-all: any /admin/* path that doesn't match a static file
		// falls back to index.html so the Vue router (history mode) can
		// own the URL space client-side.
		admin.Get("/admin/*", func(w http.ResponseWriter, req *http.Request) {
			path := strings.TrimPrefix(req.URL.Path, "/admin/")
			if path != "" {
				// Directories fall through to index.html — never a listing.
				if st, err := fs.Stat(uiFS, path); err == nil && !st.IsDir() {
					stripped.ServeHTTP(w, req)
					return
				}
			}
			index(w, req)
		})
	}

	if s.rtc == nil {
		return r
	}
	// /rtc goes around the chi stack: the request logger logs the URI, which
	// carries ?token=; a WebSocket has no body to limit and must outlive the
	// 30 s timeout. realIP stays so the relay forwards the client's address.
	rtc := realIP(s.trustedProxies)(s.rtc)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/rtc" {
			rtc.ServeHTTP(w, req)
			return
		}
		r.ServeHTTP(w, req)
	})
}

// withQuery appends the request's query string to a fixed redirect path.
func withQuery(path string, req *http.Request) string {
	if req.URL.RawQuery == "" {
		return path
	}
	return path + "?" + req.URL.RawQuery
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.db.Pool.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "db unreachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleVersion reports the build version for the console footer. Behind auth
// so the exact build isn't advertised to anyone probing the API.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.version})
}

// pageEnvelope is the uniform shape every paginated list endpoint returns:
// the rows plus the total matching the query (before LIMIT) and the window
// that produced them. Items is always a non-nil slice so it marshals to [].
type pageEnvelope struct {
	Items  interface{} `json:"items"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}

// pageParams reads the optional 1-based `page` + `limit` query params. `paged`
// is false when no `page` is present, so the caller can fall back to its own
// default volume (the no-page envelope still carries a total). `limit` defaults
// to defaultPageSize and is clamped to maxPageSize.
func pageParams(r *http.Request) (limit, offset int, paged bool) {
	q := r.URL.Query()
	paged = q.Get("page") != ""
	limit = defaultPageSize
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}
	if n, err := strconv.Atoi(q.Get("page")); err == nil && n > 1 {
		offset = (n - 1) * limit
	}
	return
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeServerError answers a server-side failure (5xx) with a generic msg and
// logs the underlying err with the request id. Internal detail — Postgres
// errors, FreeSWITCH replies, file paths — must never reach the client: it
// leaks schema/infra and is useless to an integrator anyway.
func (s *Server) writeServerError(w http.ResponseWriter, r *http.Request, status int, msg string, err error) {
	s.log.Error(msg, "err", err, "status", status,
		"method", r.Method, "path", r.URL.Path,
		"req_id", middleware.GetReqID(r.Context()))
	writeError(w, status, msg)
}

// corsMiddleware reflects the request's Origin so browsers from any CRM
// (dev: localhost:9999, prod: customer's CRM domain) can hit the API. The
// browser SDK is the primary cross-origin caller; tenant backends speak
// server-to-server and don't need CORS at all.
//
// v0 is permissive (echo any Origin). Phase 2: per-tenant allowed-origins
// list to lock things down once we're confident in the abuse surface.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key")
			h.Set("Access-Control-Max-Age", "3600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// newSimManager builds the flow simulator with what it may really reach when
// an operator turns it on in the Test panel: an SSRF-guarded client for
// http_callback requests (the per-node timeout comes from the simulator, as on
// a call) and the webhook sender.
func newSimManager(cfg Config) *brain.SimManager {
	m := brain.NewSimManager()
	var hooks brain.SimWebhooks
	if cfg.Webhooks != nil {
		hooks = cfg.Webhooks
	}
	return m.WithEffects(safehttp.NewClient(cfg.OutboundAllow, 0), hooks)
}
