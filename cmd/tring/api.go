package main

// api.go — the api role: stateless REST, admin console, token minting,
// recordings serving, outbound originate over ESL, and the /fs/* callbacks.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/api"
	"github.com/shridarpatil/tring/internal/bootstrap"
	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/campaign"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/flowstore"
	"github.com/shridarpatil/tring/internal/freeswitch"
	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/metrics"
	tringmigrate "github.com/shridarpatil/tring/internal/migrate"
	"github.com/shridarpatil/tring/internal/queries"
	"github.com/shridarpatil/tring/internal/rtcrelay"
	"github.com/shridarpatil/tring/internal/safehttp"
	"github.com/shridarpatil/tring/internal/tts"
	"github.com/shridarpatil/tring/internal/webhook"
	"github.com/shridarpatil/tring/internal/wrapup"
)

type apiRole struct {
	d            *deps
	srv          *http.Server
	hub          *events.Hub
	cancel       context.CancelFunc // stops the hub
	db           *db.DB
	campaignDone chan struct{}
	gwSyncDone   chan struct{}
	sweepDone    chan struct{}     // the wrap-up sweeper
	relay        *rtcrelay.Relay   // /rtc: call sockets relayed to the gateways
	agents       *agentsock.Holder // agents' presence sockets; nil when this api serves none
	queueDone    chan struct{}     // inbound queue work; nil without Redis
	soundsDone   chan struct{}     // one-time copy of existing sounds to the database
	metricsSrv   *http.Server      // nil unless metrics_addr is set
}

// openDB migrates, connects and runs first-boot bootstrap: what both the api
// role and --seed-tenant need before touching tenants.
func openDB(ctx context.Context, d *deps, dsn string) (*db.DB, error) {
	// Apply embedded schema migrations before opening the pool so the
	// schema is at the expected version when handlers start running.
	// Idempotent — no-op when the DB is already at the latest version.
	if err := tringmigrate.Run(dsn); err != nil {
		return nil, fmt.Errorf("migrate failed: %w", err)
	}
	database, err := db.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("db connect failed: %w", err)
	}
	// Auto-seed the initial tenant + admin user from env on first boot
	// against an empty database. No-op on every subsequent boot, and a
	// no-op if the operator hasn't set the bootstrap env vars at all.
	if err := bootstrap.Run(ctx, database, bootstrap.Config{
		TenantName:    d.k.String("bootstrap_tenant"),
		AdminEmail:    d.k.String("admin_email"),
		AdminPassword: d.k.String("admin_password"),
	}); err != nil {
		database.Close()
		return nil, fmt.Errorf("bootstrap failed: %w", err)
	}
	return database, nil
}

// runSeed creates one tenant and prints its API key. It never starts a listener.
func runSeed(d *deps, o options) error {
	ctx := context.Background()
	database, err := openDB(ctx, d, o.dsn)
	if err != nil {
		return err
	}
	defer database.Close()
	return seedTenant(ctx, database, o.seedTenant, os.Stdout)
}

func startAPI(d *deps, o options) (*apiRole, error) {
	k, logger := d.k, d.log
	// The hub outlives the signal: it runs until shutdown, so the console keeps
	// live updates while the gateway role drains.
	// Checked before anything starts: a bad list would otherwise surface as
	// every pulled call being refused.
	gatewayAllow, err := gatewayCIDRs(k.String("gateway_cidrs"))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := &apiRole{d: d, cancel: cancel}

	database, err := openDB(ctx, d, o.dsn)
	if err != nil {
		cancel()
		return nil, err
	}
	a.db = database

	// Seal legacy plaintext SIP passwords (key set), or refuse to run keyless
	// against sealed ones. Before serving: the gateway XML render needs it.
	if err := api.PrepareStoredSecrets(ctx, database, d.secrets, logger); err != nil {
		a.close()
		return nil, fmt.Errorf("stored SIP passwords: %w", err)
	}

	// Local Piper TTS: synthesizes IVR node prompt text to an audio file on flow
	// save, into <audio_dir>/tts (alongside uploaded sounds, so both planes read
	// it). Auto-enables only when piper + model resolve; otherwise a no-op.
	ttsEngine := tts.New(tts.Config{
		PiperBin: k.String("tts_piper_bin"),
		Model:    k.String("tts_piper_model"),
		Voice:    k.String("tts_voice"),
		CacheDir: filepath.Join(k.String("audio_dir"), "tts"),
		Logger:   logger,
	})

	// Dashboard live-update bus (shares the same Redis as the gateway), and
	// the subscriber the agents' presence sockets are rung through.
	a.hub, err = events.NewHub(k.String("redis_addr"), k.String("redis_password"), logger)
	if err != nil {
		logger.Warn("redis unavailable, dashboard live stream disabled", "err", err)
	}
	// This api serves agents' presence sockets on /rtc, rung over the bus and
	// decided from the presence store: both Redis, or both in-process.
	if err := checkRedisBus("api", d.cache != nil, d.pub != nil, a.hub != nil); err != nil {
		a.close()
		return nil, err
	}

	// call.wrapped_up for wrap-ups saved through the REST API; built like the
	// gateway's notifier (same SSRF-guarded client, cache and sealed headers).
	notifier := webhook.New(database).WithLogger(logger).
		WithHTTPClient(safehttp.NewClient(d.outboundAllow, webhook.DeliveryTimeout)).
		WithCache(d.cache).WithSecrets(d.secrets)

	// /rtc: browsers reach the api. An agent's presence socket stays here
	// (agentsock), every call socket is relayed to the gateway holding its
	// room. Without Redis there are no heartbeats to find a gateway by, and
	// an api alone has no gateway to ring its agents either.
	relayCfg := rtcrelay.Config{
		JWTSecret: []byte(k.String("jwt_secret")),
		Locator:   rtcLocator(d.rdb, !o.apiOnly, rtcAdvertise(k.String("gateway_rtc_advertise"), k.String("gateway_addr"), "", nil)),
		Allow:     gatewayAllow,
		Logger:    logger,
	}
	// The agents' Away flags, read on connect and when a wrap-up ends.
	availability := flowstore.New(database).WithCache(d.cache)
	if apiHoldsPresence(d.cache != nil, !o.apiOnly) {
		a.agents, err = newAPIAgents(d, availability, callcdr.NewAgents(database, d.cache))
		if err != nil {
			a.close()
			return nil, err
		}
		relayCfg.Presence = agentsock.NewRegistrar(agentsock.RegistrarConfig{
			Holder:    a.agents,
			JWTSecret: []byte(k.String("jwt_secret")),
			DevTokens: k.Bool("rtc_dev_tokens"),
			Logger:    logger,
		})
		// Rings, cancels and wrap-up forms for the sockets here, the backend's
		// Away toggles, and the kick of a renamed or deleted agent: on the Hub
		// with Redis, on the in-process bus the gateway role publishes on
		// without (a nil one ignores the call). Each handler only enqueues.
		pushAvailability := agentStatusPush(a.agents)
		a.hub.On(events.TypeAgentDeliver, a.agents.Deliver)
		a.hub.On(events.TypeAgentStatus, pushAvailability)
		a.hub.On(events.TypeAgentKick, a.agents.KickFromBus)
		d.local.On(events.TypeAgentDeliver, a.agents.Deliver)
		d.local.On(events.TypeAgentStatus, pushAvailability)
		d.local.On(events.TypeAgentKick, a.agents.KickFromBus)
	} else {
		logger.Error("redis unavailable: /rtc cannot be served (no gateway to relay calls to or ring agents from)")
	}
	a.relay = rtcrelay.New(relayCfg)

	// Ends the wrap-ups this api closes (a save, the sweep) the way the
	// holder publishes presence: agent.presence on the publisher, the form's
	// wrap-up-end on the agent bus.
	wrapUps := &wrapup.Ender{
		Presence: d.presence, Events: d.pub, Bus: d.agentBus(), Availability: availability, Logger: logger,
	}
	// Control requests reach gateways over the Redis queues (internal/ctlq);
	// there is no other way to one, so without Redis they all fail (502).
	// Set only through this if: a nil *ctlq.Client in the interface would
	// not read as nil.
	var control api.GatewayControl
	if d.rdb != nil {
		control = ctlq.NewClient(d.rdb)
	} else {
		logger.Error("redis unavailable: outbound calls, campaigns and transfers cannot reach a gateway")
	}
	apiSrv := api.NewServer(api.Config{
		DB:               database,
		CampaignLimits:   campaign.Limits{Concurrent: k.Int("campaign_max_concurrent"), PerTenant: k.Int("campaign_tenant_concurrent"), StartsPerSecond: k.Int("campaign_starts_per_second"), TotalCalls: k.Int("campaign_total_call_capacity"), ReservedCalls: k.Int("campaign_reserved_calls")},
		TTS:              ttsEngine,
		JWTSecret:        k.String("jwt_secret"),
		ESLAddr:          k.String("esl_addr"),
		ESLPassword:      k.String("esl_password"),
		STUNURL:          k.String("stun_url"),
		TURNURL:          k.String("turn_url"),
		TURNUsername:     k.String("turn_username"),
		TURNPassword:     k.String("turn_password"),
		TURNSecret:       k.String("turn_secret"),
		GatewayPublicURL: k.String("gateway_public_url"),
		Control:          control,
		RTC:              a.relay,
		ConsolePublicURL: k.String("console_public_url"),
		AudioDir:         k.String("audio_dir"),
		RecordingsDir:    k.String("recordings_dir"),
		Blob:             d.recordingStores(database),
		Cache:            d.cache,
		Presence:         d.presence,
		Hub:              a.hub,
		Events:           d.agentBus(), // agent.kick and agent.status reach this api's own holder without Redis too
		Webhooks:         notifier,
		WrapUps:          wrapUps,
		TrustedProxies:   csv(k.String("trusted_proxies")),
		OutboundAllow:    d.outboundAllow,
		Dial:             d.dial,
		Secrets:          d.secrets,
		Version:          version,
		Logger:           logger,
	})

	a.campaignDone = make(chan struct{})
	go func() { defer close(a.campaignDone); apiSrv.StartCampaignWorker(ctx) }()
	a.gwSyncDone = make(chan struct{})
	go func() { defer close(a.gwSyncDone); apiSrv.StartGatewaySync(ctx) }()
	// Wrap-ups end at the deadline on their call rows: closed here, by
	// whichever api instance gets to each first.
	a.sweepDone = make(chan struct{})
	go func() { defer close(a.sweepDone); apiSrv.StartWrapUpSweeper(ctx) }()
	// Gateways play sounds from the database, not from audio_dir. Sounds from
	// before that are copied over once; in the background, so a large library
	// doesn't hold up the listener.
	a.soundsDone = make(chan struct{})
	go func() { defer close(a.soundsDone); apiSrv.BackfillSounds(ctx) }()

	// The inbound queue's FreeSWITCH side: queue parked calls, mark the ones
	// whose caller hangs up as missed, bridge pulled calls to their gateway.
	// Every inbound phone call goes through it, so without Redis none is
	// answered: callers ring until the park limit.
	if d.rdb == nil {
		logger.Error("redis unavailable: inbound phone calls will not be answered (the inbound queue needs it)")
	} else {
		fs := freeswitch.New(k.String("esl_addr"), k.String("esl_password"))
		a.queueDone = make(chan struct{})
		go func() {
			defer close(a.queueDone)
			fs.RunInboundQueue(ctx, inq.New(d.rdb), liveGateways(d.rdb), gatewayAllow, logger)
		}()
	}

	// Register live forwards + coalesced recomputers, then start the subscriber.
	// Forward/Recompute write hub maps lock-free and MUST complete before Run
	// starts reading them.
	a.hub.Forward(
		events.TypeCallRinging, events.TypeCallRouting, events.TypeCallAnswered, events.TypeCallEnded,
		events.TypeAgentPresence, events.TypeAgentStatus, events.TypeCallSupervised, events.TypeCallTransferred,
		events.TypeQueueStint,
	)
	// Stats carries SLA breaches (today + the hourly red segment), which move
	// on queue.stint as well as on the call lifecycle.
	a.hub.Recompute(
		[]string{events.TypeCallRinging, events.TypeCallAnswered, events.TypeCallEnded, events.TypeQueueStint},
		events.TypeStats, 1500*time.Millisecond, apiSrv.StatsData,
	)
	// Queues carries on_call (answered calls with an agent), which changes on the
	// call lifecycle — so call.* must trigger this recompute too, not just
	// queue.depth. Without the call.* triggers, on_call goes stale after a call
	// ends (nothing recomputes it until the next queueing activity). It also
	// carries each team's live staffing (agent.*) and waits/breaches (queue.stint).
	a.hub.Recompute(
		[]string{
			events.TypeCallRinging, events.TypeCallAnswered, events.TypeCallEnded, events.TypeQueueDepth,
			events.TypeAgentPresence, events.TypeAgentStatus, events.TypeQueueStint,
		},
		events.TypeQueues, 800*time.Millisecond, apiSrv.QueuesData,
	)
	// Team open/closed and below-minimum change with the clock, not an event
	// (Support opens at 9:00 and nobody calls): recheck once a minute and push
	// only when the frame changed.
	a.hub.Every(60*time.Second, events.TypeQueues, apiSrv.QueuesData)
	// A waiting caller crosses the SLA with no event; recheck stats the same way
	// so "SLA breaches today" keeps up with the team cards.
	a.hub.Every(60*time.Second, events.TypeStats, apiSrv.StatsData)
	go a.hub.Run(ctx)

	// ReadTimeout bounds a slow-trickled request body (slowloris); IdleTimeout
	// reaps idle keep-alives. No WriteTimeout: /v1/stream/dashboard is a
	// long-lived SSE response. The 10 MiB audio upload already runs under a 30s
	// middleware.Timeout, so ReadTimeout doesn't tighten it further.
	a.srv = &http.Server{
		Addr:              o.addr,
		Handler:           apiSrv.Router(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// The capacity figures an autoscaler reads, on their own listener so they
	// are never reachable through the public one. They come from Redis.
	if addr := k.String("metrics_addr"); addr != "" {
		if d.rdb == nil {
			logger.Error("metrics_addr is set but redis is unavailable: no metrics are served")
		} else {
			mux := http.NewServeMux()
			mux.Handle("/metrics", metrics.Handler(d.rdb, logger))
			a.metricsSrv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
			go func() {
				logger.Info("metrics listening: no authentication, keep it on a private address", "addr", addr)
				if err := a.metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					logger.Error("metrics listen failed", "err", err)
				}
			}()
		}
	}

	go func() {
		logger.Info("api listening", "addr", a.srv.Addr)
		if err := a.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api listen failed", "err", err)
			os.Exit(1)
		}
	}()
	return a, nil
}

func (a *apiRole) shutdown(ctx context.Context) {
	a.d.log.Info("api shutting down")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// First: Shutdown neither waits for nor closes the hijacked /rtc sockets.
	// The presence sockets close through their normal path, each clearing
	// its agent's online fact and publishing them offline, bounded by
	// agentsock's close wait; the SDK reconnects to another api, or to this
	// one once it is back. Then the relayed call sockets.
	if a.agents != nil {
		a.agents.Close()
	}
	a.relay.Close()
	_ = a.srv.Shutdown(ctx)
	if a.metricsSrv != nil {
		_ = a.metricsSrv.Shutdown(ctx)
	}
	a.close()
}

func (a *apiRole) close() {
	a.cancel()
	if a.campaignDone != nil {
		<-a.campaignDone
	}
	if a.gwSyncDone != nil {
		<-a.gwSyncDone
	}
	if a.sweepDone != nil {
		<-a.sweepDone
	}
	if a.queueDone != nil {
		<-a.queueDone
	}
	if a.soundsDone != nil {
		<-a.soundsDone
	}
	a.hub.Close()
	a.db.Close()
}

// gatewayCIDRs parses gateway_cidrs, the private addresses gateways run on.
// An empty list is an error rather than "anywhere": the inbound queue sends
// calls only to addresses inside it.
func gatewayCIDRs(v string) ([]netip.Prefix, error) {
	allow, err := safehttp.ParseCIDRs(csv(v))
	if err != nil {
		return nil, fmt.Errorf("invalid gateway_cidrs: %w", err)
	}
	if len(allow) == 0 {
		return nil, errors.New("gateway_cidrs is empty: set TRING_GATEWAY_CIDRS to the addresses gateways run on")
	}
	return allow, nil
}

// rtcLocator picks where /rtc call sockets are relayed. With Redis it follows the
// gateways' heartbeats, even to this process's own gateway, so one api or
// many find gateways the same way. Without Redis there are no heartbeats: a
// process running both roles relays to its own gateway at advertise, and an
// api alone has nowhere to send them.
func rtcLocator(rdb *redis.Client, hasGateway bool, advertise string) rtcrelay.Locator {
	switch {
	case rdb != nil:
		return beatLocator{rdb}
	case hasGateway:
		return fixedLocator{addr: advertise}
	default:
		return fixedLocator{err: errors.New("redis unavailable: no gateway to relay /rtc to")}
	}
}

// locateTimeout bounds one Redis lookup for a socket being relayed.
const locateTimeout = 2 * time.Second

// beatLocator finds gateways through their heartbeats (internal/gwbeat).
type beatLocator struct{ rdb *redis.Client }

func (l beatLocator) Room(ctx context.Context, room string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, locateTimeout)
	defer cancel()
	g, err := gwbeat.Locate(ctx, l.rdb, room)
	return g.RTC, err
}

// fixedLocator sends every socket to addr, or fails every one with err.
type fixedLocator struct {
	addr string
	err  error
}

func (l fixedLocator) Room(context.Context, string) (string, error) { return l.addr, l.err }

// newAPIAgents builds the api's holder of agents' presence sockets: on the
// process's presence store, publishing the dashboard's agent.presence on the
// publisher and declines on the agent bus. Both lookups are required: without
// the Away lookup an agent's flag is unknown on connect (shown Online, never
// rung), and without the directory a deleted agent's unexpired token comes
// back.
func newAPIAgents(d *deps, availability agentsock.AvailabilityResolver, directory agentsock.AgentDirectory) (*agentsock.Holder, error) {
	if availability == nil || directory == nil {
		return nil, errors.New("api: serving agents' presence sockets needs the agent Away lookup and the agent directory")
	}
	return agentsock.New(agentsock.Config{
		Presence:     d.presence,
		HolderID:     uuid.NewString(), // new on every start: this process clears only its own online facts
		Events:       d.pub,
		Bus:          d.agentBus(),
		Availability: availability,
		Directory:    directory,
		Logger:       d.log,
	}), nil
}

// agentStatusPush turns the api's agent.status event (a backend Away/Break
// toggle) into a live push to the agent's presence socket, if it is here.
func agentStatusPush(h *agentsock.Holder) func(tenant string, data json.RawMessage) {
	return func(tenant string, data json.RawMessage) {
		var e struct {
			Sip       string `json:"sip_username"`
			Available bool   `json:"available_for_calls"`
		}
		if json.Unmarshal(data, &e) == nil && e.Sip != "" {
			h.PushAvailability(tenant, e.Sip, e.Available)
		}
	}
}

// liveGateways reports the gateways with a current heartbeat (internal/gwbeat),
// for the queue sweep that returns a dead gateway's calls to the queue.
func liveGateways(rdb *redis.Client) func(context.Context) (map[string]bool, error) {
	return func(ctx context.Context) (map[string]bool, error) {
		infos, err := gwbeat.Live(ctx, rdb)
		if err != nil {
			return nil, err
		}
		live := make(map[string]bool, len(infos))
		for _, i := range infos {
			live[i.ID] = true
		}
		return live, nil
	}
}

func seedTenant(ctx context.Context, database *db.DB, name string, out io.Writer) error {
	plaintext, hash, prefix, err := api.GenerateKey("live")
	if err != nil {
		return err
	}

	// Auth resolves keys from api_keys only; tenants.api_key_hash is legacy.
	// Without the api_keys row the printed key never authenticated. One tx so
	// a failure doesn't leave a tenant with no usable key.
	q := queries.MustLoad()
	tx, err := database.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if err := tx.QueryRow(ctx, q.InsertTenant, name, hash, prefix).Scan(&id); err != nil {
		return fmt.Errorf("insert tenant: %w", err)
	}
	var (
		keyID     string
		createdAt time.Time
	)
	if err := tx.QueryRow(ctx, q.CreateAPIKey, id, "Seed key", hash, prefix, "full").Scan(&keyID, &createdAt); err != nil {
		return fmt.Errorf("insert api key: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	fmt.Fprintf(out, `
Tenant created.

  ID:         %s
  Name:       %s

API key (save this — it will not be shown again):

  %s

Use it as: Authorization: Bearer %s

`, id, name, plaintext, plaintext)
	return nil
}
