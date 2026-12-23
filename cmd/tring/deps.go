package main

import (
	"fmt"
	"log/slog"
	"net/netip"
	"strings"

	"github.com/knadh/koanf/v2"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/blobstore"
	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/config"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/dial"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/logging"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/queries"
	"github.com/shridarpatil/tring/internal/safehttp"
	"github.com/shridarpatil/tring/internal/secretbox"
)

// deps are built once per process and shared by both roles. The events Hub and
// the DB pool are not here: each role keeps its own (see startAPI/startGateway).
type deps struct {
	k             *koanf.Koanf
	log           *slog.Logger
	secrets       *secretbox.Box // nil when secrets_key is unset
	outboundAllow []netip.Prefix
	dial          dial.Rules        // which numbers outbound calls may reach
	cache         *cache.Cache      // nil when Redis is unreachable
	rdb           *redis.Client     // the inbound queue and gateway heartbeat; nil when cache is
	pub           *events.Publisher // nil when Redis is unreachable
	// local is the in-process bus a process running the gateway uses for
	// agent messages when it has no Redis publisher (agentBus): the gateway
	// role rings on it and the api role beside it, which holds the agents'
	// presence sockets, delivers from it. nil otherwise (an api alone without
	// Redis holds no presence sockets).
	local *events.Local
	// presence is the process's one agent presence store: the gateway role
	// writes the facts, the api role reads them.
	presence *presence.Store
}

func newDeps(k *koanf.Koanf, o options) (*deps, error) {
	gatewayOnly := o.gatewayOnly
	logger := logging.New(k.String("log_format"), k.String("log_level"))
	slog.SetDefault(logger) // so startup helpers (bootstrap) log through it too
	d := &deps{k: k, log: logger}

	if weak := config.WeakSecrets(k, weakSecretKeys(gatewayOnly)...); len(weak) > 0 && !k.Bool("allow_insecure_secrets") {
		return nil, fmt.Errorf("refusing to start with default or short secrets %v; set them in .env (or TRING_ALLOW_INSECURE_SECRETS=true for local dev)", weak)
	}

	// TRING_SECRETS_KEY seals trunk/agent SIP passwords at rest and opens sealed
	// webhook headers. Optional for now (see api.PrepareStoredSecrets for the
	// keyless upgrade path), but a set-and-malformed key is always fatal.
	if v := k.String("secrets_key"); v != "" {
		key, err := secretbox.ParseKey(v)
		if err == nil {
			d.secrets, err = secretbox.New(key)
		}
		if err != nil {
			return nil, fmt.Errorf("invalid TRING_SECRETS_KEY: %w", err)
		}
	}

	// SSRF guard for tenant-supplied URLs (IVR http_callback, webhooks, flow
	// callbacks): public internet + the operator's outbound_allow_cidrs only.
	allow, err := safehttp.ParseCIDRs(csv(k.String("outbound_allow_cidrs")))
	if err != nil {
		return nil, fmt.Errorf("invalid outbound_allow_cidrs: %w", err)
	}
	d.outboundAllow = allow

	d.dial = dial.Rules{International: k.Bool("dial_allow_international")}

	// Shared Redis: agent presence, single-use call tokens, the DID/flow cache
	// (the api invalidates what the gateway caches). Optional here: log-and-
	// disable if unreachable; the gateway role decides whether it can run without.
	d.cache, err = cache.New(k.String("redis_addr"), k.String("redis_password"))
	if err != nil {
		logger.Warn("redis unavailable, cache, presence and flow-cache invalidation disabled", "err", err)
	}
	if d.cache != nil {
		// The inbound queue needs blocking pops and scripts, which the cache
		// wrapper doesn't expose: a client of its own on the same Redis.
		d.rdb = redis.NewClient(cache.Options(k.String("redis_addr"), k.String("redis_password")))
	}

	// Without Redis, a process running the gateway keeps the presence facts in
	// memory, shared by both roles so this process's api still sees them; an
	// api-only process has no gateway to read from and stays disabled.
	switch {
	case d.cache != nil:
		d.presence = presence.New(d.cache)
	case !o.apiOnly:
		d.presence = presence.NewMem()
	default:
		d.presence = presence.New(nil)
	}

	// Dashboard live-update publisher. Best-effort: nil when Redis is off, and
	// events simply don't fire.
	d.pub, err = events.NewPublisher(k.String("redis_addr"), k.String("redis_password"), logger)
	if err != nil {
		logger.Warn("redis unavailable, event publishing disabled", "err", err)
	}
	// Without Redis, rings and their cancels still travel the same path: an
	// in-process bus between the gateway role and the api role holding the
	// agents' presence sockets in the same process. The api publishes on it
	// too (agent.kick, agent.status).
	if d.pub == nil && !o.apiOnly {
		d.local = events.NewLocal()
	}

	return d, nil
}

// agentBus is where the gateway publishes messages for agents' presence
// sockets, and the api its events: the Redis publisher (the gateway's Hub
// subscribes), or, without one, the in-process bus.
func (d *deps) agentBus() events.Sink {
	if d.local != nil {
		return d.local
	}
	return d.pub
}

// recordingStores builds a role's per-tenant S3 resolver for call recordings
// (gateway uploads, api serves), configured in the console. The endpoint is
// tenant-supplied, so S3 traffic dials through the SSRF guard.
func (d *deps) recordingStores(database *db.DB) *blobstore.Resolver {
	if database == nil {
		return nil
	}
	return blobstore.NewResolver(
		blobstore.DBLoader(database, queries.MustLoad(), d.secrets),
		safehttp.Dial(d.outboundAllow))
}

func (d *deps) close() {
	d.local.Close()
	d.pub.Close()
	d.cache.Close()
	if d.rdb != nil {
		_ = d.rdb.Close()
	}
}

// csv splits a comma-separated config value into trimmed, non-empty entries.
// koanf hands env vars through as plain strings, so list-valued settings
// (trusted_proxies, *_cidrs) are split here at the wiring layer.
func csv(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
