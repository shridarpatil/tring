package main

// gateway.go — the gateway role: the call plane. Browsers join rooms on /rtc
// (WebSocket signaling, relayed by the api) and the pion SFU fans media between
// participants, with the brain (IVR + team routing + CDR) embedded in-process.
// Phone legs arrive through the FreeSWITCH plug (internal/fsplug) when
// fsplug_enabled is set. Agents' presence sockets are the api's, not the
// gateway's: a gateway can restart or be added without dropping idle agents.
//
// Env: TRING_GATEWAY_ADDR, TRING_STUN_URL, TRING_TURN_URL, and either
//
//	TRING_TURN_USERNAME/_PASSWORD (static creds) or TRING_TURN_SECRET (the
//	gateway mints its own ephemeral coturn creds, lifetime TRING_TURN_TTL_SECONDS),
//	TRING_TURN_RELAY_ONLY, TRING_PUBLIC_IP, TRING_GATEWAY_UDP_MIN/_MAX.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/audiostore"
	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/campaign"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/flowstore"
	"github.com/shridarpatil/tring/internal/fsplug"
	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/media/signaling"
	"github.com/shridarpatil/tring/internal/outboundtrunks"
	"github.com/shridarpatil/tring/internal/queries"
	"github.com/shridarpatil/tring/internal/safehttp"
	"github.com/shridarpatil/tring/internal/webhook"
)

type gatewayRole struct {
	d         *deps
	sig       *signaling.Server
	srv       *http.Server
	pprofSrv  *http.Server // nil unless gateway_pprof_addr is set
	hub       *events.Hub
	cdr       *callcdr.Log
	hooks     *webhook.Notifier  // nil without a database
	stopQueue context.CancelFunc // stops the inbound queue loops and the heartbeat
	queueDone sync.WaitGroup
}

func startGateway(d *deps) (*gatewayRole, error) {
	k, logger, redisCache := d.k, d.log, d.cache
	g := &gatewayRole{d: d}

	// Redis is a HARD dependency for single-use gateway-call-token enforcement:
	// without it consumeToken can't prove a token is fresh and the gateway fails
	// closed on every authed offer. So when auth is required, refuse to boot
	// without a reachable Redis rather than serve 503s — the operator must set
	// TRING_REDIS_ADDR (or explicitly disable auth for an open/dev gateway).
	if k.Bool("gateway_require_auth") && redisCache == nil {
		return nil, errors.New("gateway_require_auth is set but Redis is unavailable — " +
			"set TRING_REDIS_ADDR to a reachable Redis (single-use token enforcement " +
			"needs it), or set TRING_GATEWAY_REQUIRE_AUTH=false for an open gateway")
	}

	ivrHTTP := safehttp.NewClient(d.outboundAllow, 0) // per-node timeout via ctx (ivrdrive)
	webhookHTTP := safehttp.NewClient(d.outboundAllow, webhook.DeliveryTimeout)

	turnURL := k.String("turn_url")
	turnSecret := k.String("turn_secret")

	// Pion SFU media plane (internal/media) — the N-party web-calling path,
	// served on /rtc.
	var sfuICE []sfu.ICEServer
	if stun := k.String("stun_url"); stun != "" {
		sfuICE = append(sfuICE, sfu.ICEServer{URLs: []string{stun}})
	}
	if turnURL != "" && turnSecret == "" {
		sfuICE = append(sfuICE, sfu.ICEServer{
			URLs:       []string{turnURL},
			Username:   k.String("turn_username"),
			Credential: k.String("turn_password"),
		})
	}
	muxMin, muxMax, err := sfu.ParsePortRange(k.String("gateway_udp_mux_port"))
	if err != nil {
		return nil, fmt.Errorf("gateway_udp_mux_port: %w", err)
	}
	mediaSFU, err := sfu.New(sfu.Config{
		ICEServers:    sfuICE,
		UDPPortMin:    uint16(k.Int("gateway_udp_min")),
		UDPPortMax:    uint16(k.Int("gateway_udp_max")),
		UDPMuxPortMin: muxMin,
		UDPMuxPortMax: muxMax,
		PublicIP:      k.String("public_ip"),
		RelayOnly:     k.Bool("turn_relay_only"),
		TURNURL:       turnURL,
		TURNSecret:    turnSecret,
		TURNTTL:       time.Duration(k.Int("turn_ttl_seconds")) * time.Second,
		Logger:        logger,
	})
	if err != nil {
		return nil, fmt.Errorf("sfu init failed: %w", err)
	}
	// Read-only DB for loading IVR flows (web-to-web IVR runs on the media plane).
	// Best-effort: if the DB is unreachable, web calls are plain peer-to-peer
	// (no IVR) rather than failing the gateway.
	var flows signaling.FlowLoader
	var teams signaling.TeamResolver
	var holdMusic signaling.HoldMusicResolver
	var transferMessage signaling.TransferMessageResolver
	var transferTimeouts signaling.TransferTimeoutResolver
	var calls signaling.CallLog
	var campaignStore *campaign.Store
	var supervisors signaling.SupervisorLog
	var webhooks signaling.Webhooks
	var didResolver signaling.DIDResolver
	var availability signaling.AvailabilityResolver
	var numberMask signaling.NumberMaskResolver
	var agentDirectory signaling.AgentDirectory
	var trunkRes *outboundtrunks.Resolver
	var sounds signaling.SoundStore
	if database, dberr := db.Connect(context.Background(), k.String("dsn")); dberr != nil {
		logger.Warn("gateway DB unavailable, IVR on web calls disabled", "err", dberr)
	} else {
		campaignStore = campaign.New(database.Pool)
		campaignStore.Limits = campaign.Limits{Concurrent: k.Int("campaign_max_concurrent"), PerTenant: k.Int("campaign_tenant_concurrent"), StartsPerSecond: k.Int("campaign_starts_per_second"), TotalCalls: k.Int("campaign_total_call_capacity"), ReservedCalls: k.Int("campaign_reserved_calls")}
		store := flowstore.New(database).WithCache(redisCache) // DID + flow reads on every inbound call
		flows, teams, holdMusic, didResolver = store, store, store, store
		transferMessage = store
		transferTimeouts = store
		availability = store
		numberMask = store
		trunkRes = outboundtrunks.New(database)
		// A sound missing from this gateway's audio folder is read from the
		// database into it, so the folder need not be shared with the api.
		sounds = audiostore.NewCache(audiostore.New(database, queries.MustLoad()), k.String("audio_dir"))
		// One *callcdr.Log satisfies both CallLog and SupervisorLog; assign it into
		// each interface-typed var from its concrete type so a nil DB leaves BOTH
		// unset (a typed-nil stored in an interface would compare != nil and break
		// the "Calls != nil"/"Supervisors != nil" best-effort checks downstream).
		// IVR flows send their webhooks from here: the gateway runs every flow
		// and sees each media-plane call end (call.ended to a flow's "on call
		// end" webhook), so each fires once however many api replicas run.
		notifier := webhook.New(database).WithLogger(logger).WithHTTPClient(webhookHTTP).
			WithCache(redisCache).WithSecrets(d.secrets)
		webhooks = notifier
		g.hooks = notifier
		// CDRs + recordings for media-plane calls (web + phone): same calls
		// table, spool dir, and S3 scheme. S3 stays opt-in.
		cdrLog := callcdr.New(database, d.recordingStores(database), k.String("recordings_dir"), logger, d.pub,
			callcdr.WithRecordingWorkers(k.Int("recording_workers"))).
			WithWebhooks(notifier).WithCache(redisCache)
		g.cdr = cdrLog
		calls = cdrLog
		supervisors = cdrLog
		agentDirectory = cdrLog
	}

	// Inbound phone calls are pulled from the inbound queue (internal/inq):
	// FreeSWITCH parks each one and this gateway collects it when it has a
	// free slot. The ID is new on every start, so a restarted gateway never
	// inherits what a dead one held; the api returns those calls to the queue.
	gatewayID := gwbeat.NewID()
	// Where the api reaches this gateway's /rtc; worked out when not set.
	redisAddr := ""
	if d.rdb != nil {
		redisAddr = k.String("redis_addr")
	}
	rtcAddr := rtcAdvertise(k.String("gateway_rtc_advertise"), k.String("gateway_addr"), redisAddr, nil)
	sipAddr := sipAdvertise(k.String("fsplug_sip_advertise"), k.String("fsplug_fs_sip"), nil)
	phoneMax := k.Int("fsplug_rtp_max") - k.Int("fsplug_rtp_min") + 1 // one RTP port per call
	var inbound *signaling.Inbound
	if k.Bool("fsplug_enabled") && didResolver != nil {
		if d.rdb == nil {
			logger.Error("redis unavailable: this gateway takes no inbound phone calls (the inbound queue needs it)")
		} else {
			target, terr := sipTarget(sipAddr, k.String("fsplug_sip_listen"))
			if terr != nil {
				return nil, terr
			}
			inbound = &signaling.Inbound{Queue: inq.New(d.rdb), Gateway: gatewayID, Target: target, Max: phoneMax}
		}
	}

	// Rooms this gateway rings agents into are recorded in Redis at once, so
	// the api relays an answer here before the next heartbeat lists the room.
	var rooms signaling.RoomHolder
	if d.rdb != nil {
		rooms = roomHolder{rdb: d.rdb, id: gatewayID, log: logger}
	}

	sig := signaling.New(signaling.Config{
		Rooms:            rooms,
		Inbound:          inbound,
		SFU:              mediaSFU,
		JWTSecret:        []byte(k.String("jwt_secret")),
		STUNURL:          k.String("stun_url"),
		TURNURL:          turnURL,
		TURNSecret:       turnSecret,
		TURNTTL:          time.Duration(k.Int("turn_ttl_seconds")) * time.Second,
		Grace:            time.Duration(k.Int("media_grace_seconds")) * time.Second,
		DevTokens:        k.Bool("rtc_dev_tokens"),
		Dial:             d.dial,
		Flows:            flows,
		Teams:            teams,
		HoldMusic:        holdMusic,       // tenant hold music for agent-initiated hold (msgHold)
		TransferMessage:  transferMessage, // tenant no-answer prompt for blind transfer
		TransferTimeouts: transferTimeouts,
		AudioDir:         k.String("audio_dir"),
		Sounds:           sounds,
		Tokens:           redisCache, // single-use burn for visitor /rtc tokens (anti-replay)
		Presence:         d.presence, // publish agent online/offline for the dashboard
		HolderID:         gatewayID,  // names this gateway's presence facts
		Calls:            calls,
		Campaigns:        campaignStore, // CDRs + recordings (one path for web + phone)
		Cache:            redisCache,    // publish web team-queue depth for the dashboard
		Events:           d.pub,
		Bus:              d.agentBus(),   // rings, cancels and wrap-up forms for agents' presence sockets (the api's)
		Supervisors:      supervisors,    // supervisor session audit (nil DB → nil, no audit)
		HTTP:             ivrHTTP,        // SSRF-guarded client for IVR http_callback nodes
		Webhooks:         webhooks,       // IVR node webhooks (nil without a DB)
		Availability:     availability,   // agent's Away flag, read by rings when uncached (nil without a DB)
		NumberMask:       numberMask,     // masks the caller number on masked agents' rings (nil without a DB)
		AgentDirectory:   agentDirectory, // refuses a deleted or renamed agent's token (nil without a DB)
		Logger:           logger,
	})
	g.sig = sig

	// The gateway's own Hub, not the api role's: this one only uses On, and
	// each Hub's registrations must finish before its Run. Every On handler
	// runs on the Hub's one read loop, so none may block.
	g.hub, err = events.NewHub(k.String("redis_addr"), k.String("redis_password"), logger)
	if err != nil {
		logger.Warn("redis unavailable for the gateway's event subscriber", "err", err)
	}
	// Rings travel the bus and are decided from the presence store: both must
	// be Redis, or both in-process. A half-connected Redis would let this
	// gateway pick agents it can never ring.
	if err := checkRedisBus("gateway", d.cache != nil, d.pub != nil, g.hub != nil); err != nil {
		g.hub.Close()
		return nil, err
	}
	// Team member lookups filter on available_for_calls (and a SIP rename
	// publishes agent.status too), and a member added to or removed from a
	// team changes it: queued callers must re-read their team. It only bumps
	// a counter under a short lock, so it cannot hold up the bus's one
	// handler goroutine. The agents' sockets are the api's: it pushes the
	// Away toggle to them, and handles agent.deliver and agent.kick.
	membersChanged := func(tenant string, _ json.RawMessage) { sig.TeamMembersChanged(tenant) }
	// On the Hub with Redis; without it the api in this process publishes on
	// the in-process bus (agentBus), a nil one ignoring the call.
	g.hub.On(events.TypeAgentStatus, membersChanged)
	g.hub.On(events.TypeTeamMembers, membersChanged)
	d.local.On(events.TypeAgentStatus, membersChanged)
	d.local.On(events.TypeTeamMembers, membersChanged)
	// Declines read on the api's presence sockets, back to the gateway
	// ringing the agent.
	g.hub.On(events.TypeAgentDecline, sig.DeclineFromBus)
	d.local.On(events.TypeAgentDecline, sig.DeclineFromBus)
	go g.hub.Run(context.Background())

	// FreeSWITCH SIP plug (internal/fsplug) — inbound PSTN calls over
	// FreeSWITCH, routed through the room.Plug seam. OFF by default; needs
	// the flowstore DID resolver, so it's also a no-op without a reachable DB.
	if k.Bool("fsplug_enabled") {
		if didResolver == nil {
			logger.Warn("fsplug enabled but DB/flowstore unavailable — inbound phone calls disabled")
		} else {
			fsAllow, aerr := safehttp.ParseCIDRs(strings.Split(k.String("fsplug_allow_cidrs"), ","))
			if aerr != nil {
				g.hub.Close()
				return nil, fmt.Errorf("invalid fsplug_allow_cidrs: %w", aerr)
			}
			plug, perr := fsplug.New(fsplug.Config{
				SIPListen:    k.String("fsplug_sip_listen"),
				SIPAdvertise: sipAddr,
				RTPMin:       k.Int("fsplug_rtp_min"),
				RTPMax:       k.Int("fsplug_rtp_max"),
				OpusPT:       111,
				DTMFPT:       101,
				FSSIP:        k.String("fsplug_fs_sip"),
				AllowFrom:    fsAllow,
			}, logger)
			if perr != nil {
				g.hub.Close()
				return nil, fmt.Errorf("fsplug init failed: %w", perr)
			}
			sig.AttachPstn(plug, didResolver)
			if trunkRes != nil {
				sig.AttachOriginator(plug, trunkRes)
			}
			go func() {
				if rerr := plug.Run(context.Background()); rerr != nil {
					logger.Error("fsplug SIP server stopped", "err", rerr)
				}
			}()
			logger.Info("fsplug enabled", "sip", k.String("fsplug_sip_listen"), "advertise", sipAddr)
		}
	}

	// The heartbeat tells the api this gateway is alive; the queue loops pull
	// parked calls and write the records of calls that ended before pickup;
	// the control queues bring the api's requests (new calls from the shared
	// list, transfers from this gateway's own). All run until shutdown, which
	// comes after the drain: a draining gateway pulls nothing new (ReserveCall
	// and CanTakeCall refuse) but still beats, still records missed calls and
	// still serves its own control list, so its remaining calls can be
	// transferred until the last one ends. Both queues pull a new call only
	// while a phone slot is free and take the slot as soon as the call is in
	// hand (ReserveCall, inbound pulls): one limit for both. The presence
	// refresh runs until shutdown too: it keeps the agents on draining calls
	// busy.
	qctx, stopQueue := context.WithCancel(context.Background())
	g.stopQueue = stopQueue
	g.queueDone.Go(func() { sig.RunPresenceRefresh(qctx) })
	if d.rdb != nil {
		g.queueDone.Go(func() {
			gwbeat.Run(qctx, d.rdb, func() gwbeat.Info {
				calls, draining := sig.Load()
				return gwbeat.Info{ID: gatewayID, Calls: calls, Phone: sig.PhoneSlots(), Max: phoneMax, Draining: draining, RTC: rtcAddr}
			}, sig.HeldRooms)
		})
		g.queueDone.Go(func() {
			ctlq.Serve(qctx, d.rdb, gatewayID, sig.ControlHandler(), sig.ReserveCall, logger)
		})
		logger.Info("control queues: pulling", "gateway", gatewayID)
	}
	if inbound != nil {
		g.queueDone.Go(func() { sig.RunInbound(qctx) })
		g.queueDone.Go(func() { sig.RunMissed(qctx) })
		logger.Info("inbound queue: pulling", "gateway", gatewayID, "target", inbound.Target, "max", phoneMax)
	}

	sigHandler := sig.Handler()
	root := http.NewServeMux()
	root.Handle("/rtc", sigHandler)
	root.Handle("/rtc/", sigHandler)
	root.Handle("/healthz", sigHandler) // 503 while draining

	// ReadTimeout/IdleTimeout only govern the HTTP upgrade request: Hijack
	// (inside ws.UpgradeHTTP) clears the conn deadlines, and the signaling
	// layer sets its own per-read deadlines on the socket. No WriteTimeout —
	// it would be meaningless for (and is likewise cleared on) hijacked conns.
	g.srv = &http.Server{
		Addr:              k.String("gateway_addr"),
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if addr := k.String("gateway_pprof_addr"); addr != "" {
		ps, err := newPprofServer(addr)
		if err != nil {
			return nil, err
		}
		g.pprofSrv = ps
		go func() {
			logger.Warn("gateway pprof listening: profiles expose internals, keep it loopback-only", "addr", ps.Addr)
			if err := ps.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("gateway pprof serve failed", "err", err)
			}
		}()
	}
	go func() {
		// Both addresses, so a gateway the api can't reach (another box, a
		// custom port, a stale advertise) is diagnosable from this one line.
		logger.Info("gateway listening", "addr", g.srv.Addr, "rtc_advertise", rtcAddr)
		if err := g.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("gateway serve failed", "err", err)
			os.Exit(1)
		}
	}()
	if g.cdr != nil {
		g.cdr.ResumeRecordings()
	}
	return g, nil
}

// sipTarget is where FreeSWITCH reaches this gateway's SIP plug for a pulled
// call: its private IP (fsplug_sip_advertise) on fsplug_sip_listen's port.
func sipTarget(advertise, listen string) (string, error) {
	ip, err := netip.ParseAddr(advertise)
	if err != nil || ip.IsUnspecified() {
		return "", fmt.Errorf("fsplug_sip_advertise %q must be an IP", advertise)
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return "", fmt.Errorf("fsplug_sip_listen %q has no port", listen)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

// endCallsTimeout bounds the teardown of the calls a timed-out drain ends: BYEs,
// CDR settles and webhook dispatch, before the HTTP servers stop.
const endCallsTimeout = 10 * time.Second

// drain takes no new calls and lets the live ones finish, up to
// gateway_drain_seconds, then ends whatever is still up. A negative
// gateway_drain_seconds sets no limit: it returns only when the last call has
// ended, which is what a gateway that is being removed for good wants. Keep
// compose's stop_grace_period (or the orchestrator's kill timeout) above
// gateway_drain_seconds + endCallsTimeout + the recording flush in shutdown,
// or the gateway is killed mid-drain. It returns the calls still live when it
// gave up.
func (g *gatewayRole) drain(ctx context.Context) int {
	secs := g.d.k.Int("gateway_drain_seconds")
	if secs < 0 {
		g.d.log.Info("draining with no time limit: waiting for every call to end")
		g.sig.Drain(ctx)
		g.d.log.Info("drained, shutting down")
		return 0
	}
	dctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second)
	defer cancel()
	left := g.sig.Drain(dctx)
	if left == 0 {
		g.d.log.Info("drained, shutting down")
		return 0
	}
	g.d.log.Warn("drain timed out, ending live calls", "calls", left)
	ectx, ecancel := context.WithTimeout(ctx, endCallsTimeout)
	defer ecancel()
	if left = g.sig.EndAll(ectx); left > 0 {
		g.d.log.Warn("calls still up after ending them", "calls", left)
	}
	return left
}

// recordingFlush is how long a stopping gateway with a drain limit waits for
// recordings still being merged or uploaded.
const recordingFlush = 20 * time.Second

func (g *gatewayRole) shutdown(ctx context.Context) {
	// Stop pulling and drop the heartbeat first: the api then returns any call
	// still on its way here to the queue for another gateway.
	g.stopQueue()
	g.queueDone.Wait()
	httpCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = g.srv.Shutdown(httpCtx)
	if g.pprofSrv != nil {
		_ = g.pprofSrv.Shutdown(httpCtx)
	}
	g.hub.Close()
	if g.cdr != nil {
		// With no drain limit the gateway may be going away for good (an
		// autoscaled instance), so every recording is finished, retries
		// included, before it exits: what is left on its disk is lost.
		recordingCtx, stop := ctx, context.CancelFunc(func() {})
		if g.d.k.Int("gateway_drain_seconds") >= 0 {
			recordingCtx, stop = context.WithTimeout(ctx, recordingFlush)
		}
		defer stop()
		if err := g.cdr.CloseRecordings(recordingCtx); err != nil {
			g.d.log.Warn("recordings left on disk for next startup", "err", err)
		}
	}
	// Let webhooks queued while calls ended and recordings drained (above all
	// call.recording_ready) finish before exiting; 45 s covers one delivery's
	// retry schedule (1+2+4+8+16 s) plus slow responses.
	if g.hooks != nil {
		hooksCtx, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		if err := g.hooks.Wait(hooksCtx); err != nil {
			g.d.log.Warn("webhook deliveries still in flight at exit", "err", err)
		}
	}
}

// roomHolder records a room this gateway is about to ring an agent into
// (signaling.RoomHolder). It runs on the ring path, so a slow Redis costs the
// ring at most holdRoomTimeout; a failed write is only logged, since the next
// heartbeat lists the room anyway.
type roomHolder struct {
	rdb *redis.Client
	id  string
	log *slog.Logger
}

// holdRoomTimeout bounds the Redis write a ring waits on.
const holdRoomTimeout = 500 * time.Millisecond

// Hold records room as held by this gateway.
func (h roomHolder) Hold(room string) {
	ctx, cancel := context.WithTimeout(context.Background(), holdRoomTimeout)
	defer cancel()
	if err := gwbeat.HoldRoom(ctx, h.rdb, h.id, room); err != nil {
		h.log.Warn("could not record held room", "room", room, "err", err)
	}
}
