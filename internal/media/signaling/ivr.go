package signaling

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/logging"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/media/prompt"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/webhook"
)

// devFlowID is the magic flow id that, with dev tokens on, runs the built-in
// dev transfer flow (no DB needed) so the example clients demo a call→agent ring.
const devFlowID = "dev"

// errNoFlowLoader is logged when a flow is pinned but no loader is configured.
var errNoFlowLoader = errors.New("no flow loader configured")

// errNoFlow is returned when a loader finds no flow for the id.
var errNoFlow = errors.New("flow not found")

// devTransferFlow is start → transfer (ring all online agents). Dev only.
func devTransferFlow() *ivr.Flow {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]any{}}, // no team/agent → ring all online
		},
		Edges: []ivr.Edge{{From: "s", To: "x", Condition: "default"}},
	}
}

// startIVR loads the pinned flow and runs it as a participant in the room. Once
// per room — a second flow-pinned join is a no-op (brain.Runner enforces this).
// The IVR's prompt player is injected via the SFU so the caller hears it; the
// caller's DTMF (routeDTMF) drives menus. callerRef is what a transfer ring shows
// the agent (a phone caller's number / a trusted client_ref; "" → generic). vars
// seed the flow's variables ({{caller}}, {{did}}). When the flow ends (or the
// caller leaves) the IVR is torn down.
func (s *Server) startIVR(roomID room.RoomID, flowID, callerRef string, vars map[string]string) {
	if s.brain.Running(roomID) {
		return // an IVR is already running for this room
	}

	pid := room.ParticipantID("ivr-" + uuid.NewString())
	codec := s.sfu.RoomCodec(roomID)
	player := prompt.NewPlayer(pid, codec, 0)
	tagParticipant(pid, "ivr")
	driver := ivrdrive.New(ivrdrive.Config{
		Prompts: &filePrompts{
			dir:       s.cfg.AudioDir,
			tenant:    roomTenant(roomID),
			player:    player,
			codec:     codec,
			g711:      &s.g711,
			waitFirst: func() { s.waitForConnected(roomID, ivrConnectWait) },
		},
		Agents: s.agentRouter, // brain.AgentRouter drives team-resolution + routing loop
		Dialer: ivrDialer{s},  // transfer-to-number (ivrdial.go)
		// While a dialed number rings, the caller hears the tenant's hold music
		// (silence when it isn't a playable file — see holdFile).
		DialAudio: func() string { return holdFile(s.tenantHoldMusic(roomID)) },
		Room:      string(roomID),
		ClientRef: callerRef,
		Vars:      vars,
		HTTP:      s.cfg.HTTP,
		Logger:    s.log,
		OnNodeEvent: func(ev ivrdrive.NodeEvent) {
			s.sendNodeWebhook(roomID, flowID, ev)
		},
	})

	tenant, _, _ := strings.Cut(string(roomID), "/") // rooms are tenant-namespaced
	flow, err := s.loadFlow(context.Background(), tenant, flowID)
	if err != nil {
		s.log.Warn("ivr: flow load failed, ending the call", "room", roomID, "flow", flowID, "err", err)
		_ = player.Close()
		// Nothing will ever serve this caller (the flow was deactivated or
		// emptied after the call was accepted): end it rather than leave it in
		// silence. Web caller: terminal `ended`; phone caller: hang up the leg.
		s.endIfAlone(roomID)
		s.hangupPstnIfAbandoned(roomID)
		return
	}

	s.setEndWebhook(roomID, flow.EndWebhookID)
	s.setWrapUpWebhook(roomID, flow.WrapUpWebhookID)

	onJourney := func(path []ivr.Step) {
		if s.cfg.Calls != nil {
			s.cfg.Calls.Journey(string(roomID), path)
		}
	}
	onDone := func() {
		s.sfu.RemoveSource(roomID, pid)
		_ = player.Close()
		s.clearCaller(roomID) // drop caller/handoff tracking (handoff.go)
		s.log.Info("ivr stopped", "room", roomID)
		// Flow ended with no agent → end the caller's call (else they're stranded in
		// an empty room). Web caller: terminal `ended` + remove. Phone caller: hang
		// up the leg. Both no-ops if an agent is present / the room is already empty.
		s.endIfAlone(roomID)
		s.hangupPstnIfAbandoned(roomID)
	}

	// Inject the IVR's voice into the room as the setup step. By passing this
	// inside setup, brain.Runner claims the room slot first — so a concurrent
	// startIVR that also races past the Running() check above will lose the slot
	// race and never inject, preventing a leaked orphaned player/source.
	setup := func() error {
		return s.sfu.InjectSource(roomID, player, sfu.AudioCapability(codec))
	}
	s.log.Info("ivr started", "room", roomID, "flow", flowID, "entry", flow.EntryNode)
	if !s.brain.Start(context.Background(), roomID, flow, driver, setup, onJourney, onDone) {
		_ = player.Close() // lost the race or setup failed — nothing injected for us to remove
		logging.ClearParticipant(string(pid))
		return
	}
}

// loadFlow resolves the flow an IVR for tenant would run. Only an active flow
// with an entry node loads (FlowLoader.Load), so an error means no IVR can serve
// the call.
func (s *Server) loadFlow(ctx context.Context, tenant, flowID string) (*ivr.Flow, error) {
	switch {
	case flowID == devFlowID && s.cfg.DevTokens:
		return devTransferFlow(), nil // built-in: ring an agent, no DB needed
	case s.cfg.Flows != nil:
		flow, err := s.cfg.Flows.Load(ctx, tenant, flowID)
		if err == nil && flow == nil {
			err = errNoFlow
		}
		return flow, err
	default:
		return nil, errNoFlowLoader
	}
}

// routeDTMF delivers a caller keypress to the room's IVR, if one is running.
// Anything but a single DTMF key is dropped: collected digits are substituted
// into tenant callback URLs/bodies, so a browser must not smuggle arbitrary
// text in through a "digit".
func (s *Server) routeDTMF(roomID room.RoomID, digit string) {
	if !validDTMF(digit) {
		return
	}
	s.brain.DTMF(roomID, digit)
}

// validDTMF reports whether d is exactly one DTMF key: 0-9, *, # or A-D.
func validDTMF(d string) bool {
	return len(d) == 1 && strings.IndexByte("0123456789*#ABCD", d[0]) >= 0
}

// stopIVR tears down a room's IVR. Delegates to brain.Runner which cancels the
// walk, waits for the path (stamps the journey BEFORE onDone fires), then runs
// teardown. Idempotent.
func (s *Server) stopIVR(roomID room.RoomID) {
	s.brain.Stop(roomID)
}

// filePrompts plays prompt files (from AudioDir) through the IVR's player, in
// the room's codec, caching decoded frames so a repeated prompt isn't re-read.
type filePrompts struct {
	dir    string
	tenant uuid.UUID // whose sounds the flow may play
	player *prompt.Player
	codec  room.Codec // the player's (the room's)
	g711   *g711Cache // shared server-wide: decoding to G.711 runs ffmpeg
	// waitFirst runs once before the first prompt (used to wait for the caller's
	// media to connect). nil → no wait. Gated here so prompt-less flows (a bare
	// transfer) never block.
	waitFirst func()
	once      sync.Once

	mu    sync.Mutex
	cache map[string][][]byte
}

// Play streams the named prompt file and blocks until it finishes (or ctx ends).
func (p *filePrompts) Play(ctx context.Context, file string) error {
	if p.waitFirst != nil {
		p.once.Do(p.waitFirst)
	}
	frames, err := p.load(file)
	if err != nil {
		return err
	}
	done := p.player.Play(frames)
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop halts the prompt currently playing (IVR barge-in): it flushes the player's
// queued audio so a Play in flight returns at once. Safe to call when nothing is
// playing. Leaves the player usable for the next prompt (unlike Close).
func (p *filePrompts) Stop() { p.player.Flush() }

func (p *filePrompts) load(file string) ([][]byte, error) {
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[string][][]byte{}
	}
	if frames, ok := p.cache[file]; ok {
		p.mu.Unlock()
		return frames, nil
	}
	p.mu.Unlock()

	// audio_file is an absolute file_path from the sound library or a path
	// relative to AudioDir; loadAudio confines either to the tenant's sounds.
	frames, err := loadAudio(p.g711, p.dir, p.tenant, file, p.codec)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.cache[file] = frames
	p.mu.Unlock()
	return frames, nil
}

// sendNodeWebhook sends ivr.node to the webhook a node names. Best-effort: an
// unparseable id or no webhook sender skips it.
func (s *Server) sendNodeWebhook(roomID room.RoomID, flowID string, ev ivrdrive.NodeEvent) {
	if s.cfg.Webhooks == nil {
		return
	}
	tenantStr, _, _ := strings.Cut(string(roomID), "/")
	tenant, err := uuid.Parse(tenantStr)
	if err != nil {
		return
	}
	hookID, err := uuid.Parse(ivr.StringFromConfig(ev.Node.Config, "webhook_id"))
	if err != nil {
		return
	}
	callID := uuid.Nil
	if cl, ok := s.cfg.Calls.(interface{ CallID(string) uuid.UUID }); ok {
		callID = cl.CallID(string(roomID))
	}
	s.cfg.Webhooks.Send(tenant, hookID, webhook.EventIVRNode, nodeWebhookData(callID, flowID, ev, s.answeringAgent(roomID, ev.Outcome)))
}

// nodeWebhookData is the ivr.node payload. agentSIP names who answered a
// transfer (its "answered" outcome); it is omitted when empty: other outcomes,
// or a transfer to a phone number.
func nodeWebhookData(callID uuid.UUID, flowID string, ev ivrdrive.NodeEvent, agentSIP string) map[string]any {
	data := map[string]any{
		"call_id":    callID,
		"flow_id":    flowID,
		"node_id":    ev.Node.ID,
		"node_type":  ev.Node.Type,
		"node_label": ev.Node.Label,
		"outcome":    ev.Outcome,
		"dtmf":       ev.DTMF,
		"vars":       ev.Vars,
	}
	if agentSIP != "" {
		data["agent_sip"] = agentSIP
	}
	return data
}

// answeringAgent is the sip_username of the agent who answered roomID's
// transfer, for an "answered" outcome; "" otherwise. The agent's join stamps
// the call log (Calls.Answered) before it resolves the ring, so by the time the
// transfer reports "answered" the call log already holds who it was.
func (s *Server) answeringAgent(roomID room.RoomID, outcome string) string {
	if outcome != "answered" {
		return ""
	}
	if cl, ok := s.cfg.Calls.(interface{ AgentSIP(string) string }); ok {
		return cl.AgentSIP(string(roomID))
	}
	return ""
}

// setEndWebhook records the flow's "on call end" webhook on the room's CDR.
func (s *Server) setEndWebhook(roomID room.RoomID, webhookID string) {
	id, err := uuid.Parse(webhookID)
	if err != nil {
		return // none set
	}
	if cl, ok := s.cfg.Calls.(interface{ EndWebhook(string, uuid.UUID) }); ok {
		cl.EndWebhook(string(roomID), id)
	}
}

// setWrapUpWebhook records the flow's wrap-up webhook on the room's CDR.
func (s *Server) setWrapUpWebhook(roomID room.RoomID, webhookID string) {
	id, err := uuid.Parse(webhookID)
	if err != nil {
		return // none set
	}
	s.cfg.Calls.WrapUpWebhook(string(roomID), id)
}
