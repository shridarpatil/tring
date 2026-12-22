package signaling_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/logging"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/media/signaling"
	"github.com/shridarpatil/tring/internal/routing"
)

// This exercises the signaling protocol wiring — auth, join, room creation, the
// SFU's initial offer, and peer-joined fan-out — WITHOUT requiring ICE/DTLS to
// complete, so it's deterministic (unlike an end-to-end media test).

var testSecret = []byte("test-signaling-secret")

func mintToken(t *testing.T, tenant uuid.UUID, sip string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"tenant":   tenant.String(),
		"sip_user": sip,
		"iss":      "tring",
		"aud":      "tring.sdk",
		"exp":      time.Now().Add(5 * time.Minute).Unix(),
	})
	s, err := tok.SignedString(testSecret)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return s
}

// mintVisitorToken mints a visitor's gateway call token (aud tring.gateway) with
// the IVR flow pinned server-side, as POST /v1/guest-credentials does. Each call
// gets a fresh jti, since the server burns it on the first join.
func mintVisitorToken(t *testing.T, tenant uuid.UUID, flow string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"tenant":  tenant.String(),
		"flow_id": flow,
		"iss":     "tring",
		"aud":     "tring.gateway",
		"jti":     uuid.NewString(),
		"exp":     time.Now().Add(5 * time.Minute).Unix(),
	})
	s, err := tok.SignedString(testSecret)
	if err != nil {
		t.Fatalf("sign visitor token: %v", err)
	}
	return s
}

// memTokens is an in-memory single-use store standing in for Redis SETNX.
type memTokens struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newMemTokens() *memTokens { return &memTokens{seen: map[string]bool{}} }

func (m *memTokens) SetNX(_ context.Context, key string, _ []byte, _ time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen[key] {
		return false, nil
	}
	m.seen[key] = true
	return true, nil
}

// wsClient is a minimal /rtc client for the test.
type wsClient struct {
	t    *testing.T
	conn net.Conn
}

func dial(t *testing.T, serverURL, token string) *wsClient {
	t.Helper()
	u := strings.Replace(serverURL, "http://", "ws://", 1) + "/rtc?token=" + token
	conn, _, _, err := ws.Dial(context.Background(), u)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &wsClient{t: t, conn: conn}
}

func (c *wsClient) send(m map[string]any) {
	c.t.Helper()
	b, _ := json.Marshal(m)
	if err := wsutil.WriteClientMessage(c.conn, ws.OpText, b); err != nil {
		c.t.Fatalf("ws write: %v", err)
	}
}

// readUntil reads messages until one of the wanted type arrives or it times out.
func (c *wsClient) readUntil(wantType string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = c.conn.SetReadDeadline(deadline)
		data, err := wsutil.ReadServerText(c.conn)
		if err != nil {
			c.t.Fatalf("waiting for %q: %v", wantType, err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m["type"] == wantType {
			return m
		}
	}
}

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newServerCfg(t, signaling.Config{})
}

// newOpenRoomServer lets any agent join any room (the dev-token exemption from
// the ring-invite rule), for tests of room mechanics rather than join auth.
func newOpenRoomServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newServerCfg(t, signaling.Config{DevTokens: true})
}

// availableAgents is a backend with every agent available for calls.
type availableAgents struct{}

func (availableAgents) AgentAvailable(context.Context, uuid.UUID, string) (bool, error) {
	return true, nil
}

// newServerCfg builds a signaling server with the given extra config (SFU +
// secret are filled in).
func newServerCfg(t *testing.T, cfg signaling.Config) *httptest.Server {
	t.Helper()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("new sfu: %v", err)
	}
	cfg.SFU = s
	cfg.JWTSecret = testSecret
	if cfg.Tokens == nil {
		cfg.Tokens = newMemTokens()
	}
	// The backend has every agent available: a ring reads the flag and
	// leaves out an agent whose flag it can't read.
	if cfg.Availability == nil {
		cfg.Availability = availableAgents{}
	}
	ts := httptest.NewServer(signaling.New(cfg).Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestRejectsMissingToken(t *testing.T) {
	ts := newServer(t)
	u := strings.Replace(ts.URL, "http://", "ws://", 1) + "/rtc"
	_, _, _, err := ws.Dial(context.Background(), u)
	if err == nil {
		t.Fatal("expected dial to fail without a token")
	}
}

func TestJoinReturnsJoinedAndOffer(t *testing.T) {
	ts := newServer(t)
	tenant := uuid.New()
	c := dial(t, ts.URL, mintToken(t, tenant, "a"))
	c.send(map[string]any{"type": "join", "room": "room-1", "name": "A"})

	joined := c.readUntil("joined")
	if joined["participant_id"] == "" || joined["participant_id"] == nil {
		t.Fatalf("joined missing participant_id: %v", joined)
	}
	if joined["session_token"] == "" || joined["session_token"] == nil {
		t.Fatalf("joined missing session_token: %v", joined)
	}
	// The SFU is the sole offerer: the server sends the initial offer right after.
	offer := c.readUntil("offer")
	if sdp, _ := offer["sdp"].(string); !strings.Contains(sdp, "v=0") {
		t.Fatalf("offer missing SDP: %v", offer)
	}
}

func TestSecondJoinFansOutPeerJoined(t *testing.T) {
	ts := newOpenRoomServer(t)
	tenant := uuid.New()

	a := dial(t, ts.URL, mintToken(t, tenant, "a"))
	a.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	a.readUntil("joined")

	b := dial(t, ts.URL, mintToken(t, tenant, "b"))
	b.send(map[string]any{"type": "join", "room": "call", "name": "Bob"})
	b.readUntil("joined")

	// A must be told a peer joined, carrying B's name.
	peer := a.readUntil("peer-joined")
	if name, _ := peer["name"].(string); name != "Bob" {
		t.Fatalf("peer-joined name = %q, want Bob (msg=%v)", name, peer)
	}

	// And B, joining second, should have been told Alice is already present (sent
	// inline right after B's joined). Read past offers/ice to find it.
	got := b.readUntil("peer-joined")
	if name, _ := got["name"].(string); name != "Alice" {
		t.Fatalf("B's peer-joined name = %q, want Alice (msg=%v)", name, got)
	}
}

func TestCrossTenantRoomsAreIsolated(t *testing.T) {
	ts := newServer(t)

	a := dial(t, ts.URL, mintToken(t, uuid.New(), "a"))
	a.send(map[string]any{"type": "join", "room": "shared", "name": "Alice"})
	a.readUntil("joined")

	// Different tenant, same room name → a DIFFERENT room (namespaced by tenant),
	// so A must NOT receive a peer-joined for B. Assert by timing out the read.
	b := dial(t, ts.URL, mintToken(t, uuid.New(), "b"))
	b.send(map[string]any{"type": "join", "room": "shared", "name": "Bob"})
	b.readUntil("joined")

	_ = a.conn.SetReadDeadline(time.Now().Add(1 * time.Second))
	for {
		data, err := wsutil.ReadServerText(a.conn)
		if err != nil {
			break // timed out with no peer-joined — correct isolation
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "peer-joined" {
			t.Fatal("cross-tenant leak: A saw a peer-joined for another tenant's room")
		}
	}
}

func TestReattachKeepsSameParticipant(t *testing.T) {
	ts := newServer(t)
	tenant := uuid.New()
	tok := mintToken(t, tenant, "a")

	a := dial(t, ts.URL, tok)
	a.send(map[string]any{"type": "join", "room": "call", "name": "A"})
	joined1 := a.readUntil("joined")
	pid1, _ := joined1["participant_id"].(string)
	token, _ := joined1["session_token"].(string)
	if pid1 == "" || token == "" {
		t.Fatalf("missing pid/token: %v", joined1)
	}

	// Simulate a hard refresh: the socket drops...
	_ = a.conn.Close()
	// ...and the client reconnects within the grace window, presenting the token.
	a2 := dial(t, ts.URL, tok)
	a2.send(map[string]any{"type": "join", "room": "call", "name": "A", "session_token": token})
	joined2 := a2.readUntil("joined")
	pid2, _ := joined2["participant_id"].(string)
	if pid2 != pid1 {
		t.Fatalf("reattach gave a new participant %q, want same slot %q", pid2, pid1)
	}
}

func TestPeerSeesReconnectingOnDrop(t *testing.T) {
	ts := newOpenRoomServer(t)
	tenant := uuid.New()

	a := dial(t, ts.URL, mintToken(t, tenant, "a"))
	a.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	a.readUntil("joined")

	b := dial(t, ts.URL, mintToken(t, tenant, "b"))
	b.send(map[string]any{"type": "join", "room": "call", "name": "Bob"})
	b.readUntil("joined")
	a.readUntil("peer-joined") // A learns about B

	// B refreshes (socket drops) → A must be told B is reconnecting (grace window),
	// NOT that B left. (Skip past B's earlier `joining` peer-state.)
	_ = b.conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("A never saw B reconnecting")
		}
		st := a.readUntil("peer-state")
		if st["state"] == "reconnecting" {
			break
		}
		if st["state"] == "left" {
			t.Fatal("A saw B left, want reconnecting (grace window)")
		}
	}
}

// transferFlows is a fake FlowLoader returning start → transfer(team=sales).
type transferFlows struct{}

func (transferFlows) Load(_ context.Context, _, _ string) (*ivr.Flow, error) {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]any{"team": "sales"}},
		},
		Edges: []ivr.Edge{{From: "s", To: "x", Condition: "default"}},
	}, nil
}

func (transferFlows) FlowName(_ context.Context, _, _ string) (string, error) { return "Sales", nil }

// TestTransferRingsAgentIntoRoom is the M9 membership-change end-to-end (minus
// real media): a visitor enters a flow-pinned room whose IVR immediately
// transfers; an online agent is rung, joins the room, and the visitor sees the
// agent as a peer. No FreeSWITCH involved.
func TestTransferRingsAgentIntoRoom(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	// Agent registers presence and waits for a ring.
	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	// Visitor joins the flow-pinned room → IVR spawns → transfers → rings agents.
	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// Agent is rung for the same room.
	inc := agent.readUntil("incoming")
	if inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
	if _, phone := inc["phone"]; phone {
		t.Fatalf("incoming phone = %v for a web call, want it absent", inc["phone"])
	}

	// Agent answers by joining the room → the transfer completes and the visitor
	// sees the agent join as a peer.
	answer := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	answer.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	answer.readUntil("joined")

	pj := visitor.readUntil("peer-joined")
	if pj["name"] != "Alice" {
		t.Fatalf("visitor peer-joined name = %v, want Alice", pj["name"])
	}
}

// TestPresenceSupersededNotifiesOldSocket: an agent opening a second presence
// socket (another tab/device) takes over ringing; the old socket is told so it
// stops claiming to ring and doesn't reconnect-flap, and rings reach only the new one.
func TestPresenceSupersededNotifiesOldSocket(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	first := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	first.send(map[string]any{"type": "register"})
	first.readUntil("ready")

	second := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	second.send(map[string]any{"type": "register"})
	second.readUntil("ready")

	first.readUntil("superseded")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	if inc := second.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
	// The superseded socket stays open (old SDKs ignore the message) but must
	// not be rung.
	_ = first.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		data, err := wsutil.ReadServerText(first.conn)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			t.Fatalf("superseded socket closed: %v", err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "incoming" {
			t.Fatalf("superseded socket was rung: %s", data)
		}
	}
}

// TestPresenceStandbyTakesOverWhenOwnerCloses: closing the newer tab must not
// leave the agent offline while an older tab is still open. The superseded
// socket is told it owns presence again and gets the next ring.
func TestPresenceStandbyTakesOverWhenOwnerCloses(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	first := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	first.send(map[string]any{"type": "register"})
	first.readUntil("ready")

	second := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	second.send(map[string]any{"type": "register"})
	second.readUntil("ready")
	first.readUntil("superseded")

	// A standby's keepalive is a repeated register: it must not steal presence back.
	first.send(map[string]any{"type": "register"})

	_ = second.conn.Close()
	first.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")
	if inc := first.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
}

// fakeTeams resolves a fixed team membership (no DB). strategy/ringSeconds/maxWait
// are optional — zero values give a ring-all team with routing defaults.
type fakeTeams struct {
	members     map[string][]string
	strategy    string
	ringSeconds int
	maxWait     int
}

func (f fakeTeams) TeamSIPs(_ context.Context, _ uuid.UUID, team string) ([]string, error) {
	return f.members[team], nil
}

// TeamConfig: a team exists (with the configured strategy/timers) iff it has members.
func (f fakeTeams) TeamConfig(_ context.Context, _ uuid.UUID, team string) (routing.TeamConfig, bool, error) {
	if _, ok := f.members[team]; !ok {
		return routing.TeamConfig{}, false, nil
	}
	return routing.TeamConfig{Name: team, Strategy: f.strategy, RingSeconds: f.ringSeconds, MaxWait: f.maxWait}, true, nil
}

// TestTransferRingsOnlyTeamMembers checks team-resolution parity: a transfer to
// team "sales" rings only the team's online members, not every online agent.
func TestTransferRingsOnlyTeamMembers(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: transferFlows{},
		Teams: fakeTeams{members: map[string][]string{"sales": {"alice"}}}, // bob is NOT in sales
	})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")

	bob := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	bob.send(map[string]any{"type": "register"})
	bob.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// alice (in sales) is rung.
	if inc := alice.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("alice incoming room = %v, want call", inc["room"])
	}
	// bob (not in sales) must NOT be rung — assert by a short read that times out.
	_ = bob.conn.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	for {
		data, err := wsutil.ReadServerText(bob.conn)
		if err != nil {
			break // timed out with no incoming — correct
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "incoming" {
			t.Fatal("bob was rung but is not in team sales")
		}
	}
}

// TestTransferSkipsBusyAgentAndQueues verifies the two routing fixes together:
// a transfer must NOT ring an agent who is already on a call (no second
// incoming-call popup), and the caller waits in queue until that agent frees up
// — then gets rung — instead of immediately failing over to no_answer.
func TestTransferSkipsBusyAgentAndQueues(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: transferFlows{},
		Teams: fakeTeams{members: map[string][]string{"sales": {"alice"}}},
	})
	tenant := uuid.New()

	// alice holds a presence socket AND is already on a call (a second socket
	// joined another room → she's on_call).
	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")

	busy := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	busy.send(map[string]any{"type": "join", "room": "busyroom", "name": "Alice"})
	busy.readUntil("joined") // alice is now on_call

	// A visitor enters the flow → transfer to team sales (only member: alice).
	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// alice must NOT be rung while busy — the caller is queued instead.
	_ = alice.conn.SetReadDeadline(time.Now().Add(800 * time.Millisecond))
	for {
		data, err := wsutil.ReadServerText(alice.conn)
		if err != nil {
			break // timed out with no incoming — correct (busy agent skipped, caller queued)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "incoming" {
			t.Fatal("busy agent was rung; should have been skipped and the caller queued")
		}
	}

	// When alice frees up (hangs up the other call), the queued caller rings her.
	// A bye, as the SDK sends: a bare socket close keeps her busy through the
	// reconnect grace window, since she may still reattach to that call.
	busy.send(map[string]any{"type": "bye"})
	if inc := alice.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("freed agent not rung for the queued caller; incoming = %v", inc)
	}
}

// TestDevFlowRingsAgentWithoutDB checks the self-contained demo path: with dev
// tokens on and NO FlowLoader, joining with flow_id "dev" runs the built-in
// transfer flow and rings an online agent.
func TestDevFlowRingsAgentWithoutDB(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{DevTokens: true}) // Flows nil
	tenant := uuid.New()

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	visitor := dial(t, ts.URL, mintToken(t, tenant, "visitor"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "dev", "name": "Caller"})
	visitor.readUntil("joined")

	if inc := agent.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("agent incoming room = %v, want call", inc["room"])
	}
}

// ── Phase 4c: inbound phone call via the PSTN plug ──────────────────

// blockingSource is a ParticipantSource that yields nothing until closed (a
// silent phone caller — keeps the port attached without media in tests).
type blockingSource struct {
	id   room.ParticipantID
	stop chan struct{}
	once sync.Once
}

func (b *blockingSource) ID() room.ParticipantID { return b.id }
func (b *blockingSource) ReadRTP() (*rtp.Packet, error) {
	<-b.stop
	return nil, errSourceClosed
}
func (b *blockingSource) Close() error {
	b.once.Do(func() { close(b.stop) })
	return nil
}

var errSourceClosed = errors.New("closed")

// fakePstn is a scripted phone plug (the FS adapter stand-in).
type fakePstn struct {
	codec    room.Codec // what Answer negotiates (Opus unless a test sets it)
	inbound  func(room.InboundCall)
	src      *blockingSource
	dtmf     chan string
	done     chan struct{}
	hangups  chan room.CallID
	rejected chan room.CallID
}

func newFakePstn() *fakePstn {
	return &fakePstn{
		src:      &blockingSource{id: "pstn-leg", stop: make(chan struct{})},
		dtmf:     make(chan string, 4),
		done:     make(chan struct{}),
		hangups:  make(chan room.CallID, 2),
		rejected: make(chan room.CallID, 2),
	}
}

func (f *fakePstn) OnInbound(fn func(room.InboundCall)) { f.inbound = fn }
func (f *fakePstn) Answer(room.CallID) (*room.Leg, error) {
	return &room.Leg{
		Codec:  f.codec,
		Source: f.src,
		Write:  func(*rtp.Packet) error { return nil },
		DTMF:   f.dtmf,
		Done:   f.done,
	}, nil
}
func (f *fakePstn) Reject(id room.CallID) error { f.rejected <- id; return nil }
func (f *fakePstn) Hangup(id room.CallID) error {
	f.hangups <- id
	f.src.Close()
	close(f.done) // a real adapter fires Done after BYE
	return nil
}

type fakeDIDs struct {
	tenant uuid.UUID
	flow   string
}

func (f fakeDIDs) ResolveDID(_ context.Context, _ string) (uuid.UUID, string, error) {
	return f.tenant, f.flow, nil
}

// TestInboundPhoneCallRingsAgentAndEndsOnHangup is the 4c end-to-end (no SIP,
// no media): a phone call arrives via the plug → the IVR transfers → an agent
// is rung and joins → the carrier hangs up → the agent's call is ended.
// noMask is a NumberMaskResolver under which nobody is masked.
type noMask struct{}

func (noMask) MaskNumbers(context.Context, uuid.UUID, string) (bool, error) { return false, nil }

func TestInboundPhoneCallRingsAgentAndEndsOnHangup(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	// NumberMask says "not masked": with none the gateway fails closed and masks.
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: transferFlows{}, NumberMask: noMask{}})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)
	fp := newFakePstn()
	sig.AttachPstn(fp, fakeDIDs{tenant: tenant, flow: "f1"})

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	// The carrier delivers a call (the adapter raises OnInbound).
	fp.inbound(room.InboundCall{CallID: "c1", From: "+919900112233", To: "+916600112233"})

	// IVR runs → transfer → alice is rung; the room is the pstn call's room.
	inc := agent.readUntil("incoming")
	if inc["room"] != "pstn-c1" {
		t.Fatalf("incoming room = %v, want pstn-c1", inc["room"])
	}
	if inc["from"] != "+919900112233" {
		t.Fatalf("incoming from = %v, want the caller id", inc["from"])
	}
	if inc["phone"] != true {
		t.Fatalf("incoming phone = %v, want true for a carrier call", inc["phone"])
	}

	// Agent answers by joining the pstn room.
	ans := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	ans.send(map[string]any{"type": "join", "room": "pstn-c1", "name": "Alice"})
	ans.readUntil("joined")

	// Carrier hangs up → the leg's Done fires → the agent gets a terminal ended.
	fp.src.Close()
	close(fp.done)
	if end := ans.readUntil("ended"); end["reason"] != "caller hung up" {
		t.Fatalf("ended reason = %v", end["reason"])
	}
}

// A carrier call answered in G.711 makes its room G.711: the agent who joins is
// offered that law alone for their mic, so nothing transcodes anywhere, and the
// room's codec is cleared once the call ends.
func TestInboundPhoneRoomCarriesCarrierCodec(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: transferFlows{}, NumberMask: noMask{}})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)
	fp := newFakePstn()
	fp.codec = room.PCMA
	sig.AttachPstn(fp, fakeDIDs{tenant: tenant, flow: "f1"})

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")
	fp.inbound(room.InboundCall{CallID: "c1", From: "+919900112233", To: "+916600112233"})
	agent.readUntil("incoming")
	rid := room.RoomID(tenant.String() + "/pstn-c1")
	if c := s.RoomCodec(rid); c != room.PCMA {
		t.Fatalf("room codec = %q, want PCMA", c)
	}

	ans := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	ans.send(map[string]any{"type": "join", "room": "pstn-c1", "name": "Alice"})
	offer, _ := ans.readUntil("offer")["sdp"].(string)
	var mic string
	for _, line := range strings.Split(offer, "\r\n") {
		if strings.HasPrefix(line, "m=audio") {
			mic = line
			break
		}
	}
	if !strings.HasSuffix(mic, " 8") {
		t.Fatalf("agent mic m-line = %q, want PCMA (PT 8) alone", mic)
	}

	fp.src.Close()
	close(fp.done)
	ans.readUntil("ended")
	deadline := time.Now().Add(2 * time.Second)
	for s.RoomCodec(rid) != room.Opus {
		if time.Now().After(deadline) {
			t.Fatal("room codec not cleared after the call")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestInboundPhoneCallWithoutFlowIsRejected: a DID with no flow attached can't
// be served — the plug must reject so the carrier hears busy, not dead air.
func TestInboundPhoneCallWithoutFlowIsRejected(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret})
	fp := newFakePstn()
	sig.AttachPstn(fp, fakeDIDs{tenant: uuid.New(), flow: ""})

	fp.inbound(room.InboundCall{CallID: "c2", From: "+91", To: "+1600"})
	select {
	case id := <-fp.rejected:
		if id != "c2" {
			t.Fatalf("rejected %q, want c2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flowless DID was not rejected")
	}
}

// inactiveFlows fails every load, as flowstore does for a deactivated flow or
// one saved without an entry node.
type inactiveFlows struct{}

func (inactiveFlows) Load(context.Context, string, string) (*ivr.Flow, error) {
	return nil, errors.New("flow inactive")
}
func (inactiveFlows) FlowName(context.Context, string, string) (string, error) { return "", nil }

// A number still pointing at a deactivated (or empty) flow must be rejected
// before it is answered: answering bills the call, and with no IVR to serve it
// the caller sat in silence until they gave up.
func TestInboundPhoneCallToInactiveFlowIsRejected(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: inactiveFlows{}})
	fp := newFakePstn()
	sig.AttachPstn(fp, fakeDIDs{tenant: uuid.New(), flow: "f-off"})

	fp.inbound(room.InboundCall{CallID: "c3", From: "+91", To: "+1600"})
	select {
	case id := <-fp.rejected:
		if id != "c3" {
			t.Fatalf("rejected %q, want c3", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call to an inactive flow was not rejected")
	}
}

// fakeCallLog records CDR lifecycle hooks.
type fakeCallLog struct {
	mu       sync.Mutex
	started  []string // "room|from|to"
	answered []string // "room|pid"
	ended    []string // "room|cause"
}

func (f *fakeCallLog) Started(_ context.Context, _ uuid.UUID, roomID, from, to, source, _ string, _ room.ParticipantID) room.TrackSink {
	f.mu.Lock()
	f.started = append(f.started, roomID+"|"+from+"|"+to+"|"+source)
	f.mu.Unlock()
	return nil
}
func (f *fakeCallLog) StartedOutbound(_ context.Context, _ uuid.UUID, roomID, from, to, _ string, _ room.ParticipantID) room.TrackSink {
	f.mu.Lock()
	f.started = append(f.started, roomID+"|"+from+"|"+to+"|outbound")
	f.mu.Unlock()
	return nil
}
func (f *fakeCallLog) Answered(roomID string, pid room.ParticipantID, agentSip string) room.TrackSink {
	f.mu.Lock()
	f.answered = append(f.answered, roomID+"|"+string(pid)+"|"+agentSip)
	f.mu.Unlock()
	return nil
}
func (f *fakeCallLog) CarrierAnswered(string)                             {}
func (f *fakeCallLog) RingStart(context.Context, string, string, string)  {}
func (f *fakeCallLog) RingAgent(string, string)                           {}
func (f *fakeCallLog) RingStop(string)                                    {}
func (f *fakeCallLog) Transferred(string, string, string)                 {}
func (f *fakeCallLog) Failed(string, string)                              {}
func (f *fakeCallLog) Customer(string, room.ParticipantID) room.TrackSink { return nil }
func (f *fakeCallLog) CallID(string) uuid.UUID                            { return uuid.Nil }
func (f *fakeCallLog) Journey(string, []ivr.Step)                         {}
func (f *fakeCallLog) Ended(roomID, cause string) {
	f.mu.Lock()
	f.ended = append(f.ended, roomID+"|"+cause)
	f.mu.Unlock()
}
func (f *fakeCallLog) snapshot() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started), len(f.answered), len(f.ended)
}

// TestPstnCallWritesCDRHooks: a phone call opens a CDR, an agent joining marks
// it answered, and the carrier hangup ends it.
func TestPstnCallWritesCDRHooks(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	cl := &fakeCallLog{}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: transferFlows{}, Calls: cl, Tokens: newMemTokens()})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)
	fp := newFakePstn()
	sig.AttachPstn(fp, fakeDIDs{tenant: tenant, flow: "f1"})

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	fp.inbound(room.InboundCall{CallID: "c9", From: "+9199", To: "+1600"})
	agent.readUntil("incoming")
	if n, _, _ := cl.snapshot(); n != 1 {
		t.Fatalf("started hooks = %d, want 1", n)
	}

	ans := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	ans.send(map[string]any{"type": "join", "room": "pstn-c9", "name": "Alice"})
	ans.readUntil("joined")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, a, _ := cl.snapshot(); a >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, a, _ := cl.snapshot(); a < 1 {
		t.Fatal("agent join did not mark the call answered")
	}

	fp.src.Close()
	close(fp.done)
	ans.readUntil("ended")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, e := cl.snapshot(); e >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, e := cl.snapshot(); e < 1 {
		t.Fatal("carrier hangup did not end the CDR")
	}
}

// TestPeerLeaveEndsLoneRemaining: in a 1:1 room, when one party leaves (Bye),
// the other leg is ended PROMPTLY rather than lingering in the 30s grace window.
// The lingering case was the stale dashboard "on call" count — the room stayed
// non-empty (so the CDR never settled) until grace expired. readUntil's 5s
// deadline is well under the 30s grace, so this fails if the leg isn't ended now.
func TestPeerLeaveEndsLoneRemaining(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, DevTokens: true}) // open rooms: tests teardown, not join auth
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)

	a := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	a.send(map[string]any{"type": "join", "room": "r1", "name": "A"})
	a.readUntil("joined")

	b := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	b.send(map[string]any{"type": "join", "room": "r1", "name": "B"})
	b.readUntil("joined")

	// A hangs up cleanly (Bye → immediate Leave). B is now the lone remaining leg
	// and must be ended now (server-side endIfAlone), not after the grace window.
	a.send(map[string]any{"type": "bye"})
	if end := b.readUntil("ended"); end["type"] != "ended" {
		t.Fatalf("remaining leg not ended after peer left: %v", end)
	}
}

// orderedCallLog records the ORDER of Journey vs Ended (and the stamped steps)
// so a test can assert the abandoned-call fix: the IVR journey must be stamped
// BEFORE the CDR settles, because Ended() drops the active-call tracking that
// Journey() needs. Regression guard for the stopIVR→Journey→Ended race that left
// abandoned web calls with an empty ivr_path (so the dashboard "abandoned" metric,
// which keys on the transfer step, under-counted them).
type orderedCallLog struct {
	mu     sync.Mutex
	events []string
	steps  []ivr.Step
}

func (o *orderedCallLog) Started(context.Context, uuid.UUID, string, string, string, string, string, room.ParticipantID) room.TrackSink {
	return nil
}
func (o *orderedCallLog) StartedOutbound(context.Context, uuid.UUID, string, string, string, string, room.ParticipantID) room.TrackSink {
	return nil
}
func (o *orderedCallLog) Answered(string, room.ParticipantID, string) room.TrackSink { return nil }
func (o *orderedCallLog) CarrierAnswered(string)                                     {}
func (o *orderedCallLog) RingStart(context.Context, string, string, string)          {}
func (o *orderedCallLog) RingAgent(string, string)                                   {}
func (o *orderedCallLog) RingStop(string)                                            {}
func (o *orderedCallLog) Transferred(string, string, string)                         {}
func (o *orderedCallLog) Failed(string, string)                                      {}
func (o *orderedCallLog) Customer(string, room.ParticipantID) room.TrackSink         { return nil }
func (o *orderedCallLog) CallID(string) uuid.UUID                                    { return uuid.Nil }
func (o *orderedCallLog) Journey(_ string, steps []ivr.Step) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.steps = steps
	o.events = append(o.events, "journey")
}
func (o *orderedCallLog) Ended(string, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, "ended")
}
func (o *orderedCallLog) snap() ([]string, []ivr.Step) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...), o.steps
}

// TestAbandonedCallStampsJourneyBeforeEnded reproduces a caller who is transferred
// to a team, queued (no agent free), and hangs up. The IVR walk is in progress at
// that moment, so the caller-left path races the async journey stamp. The fix makes
// stopIVR stamp the journey (incl. the transfer step) before Ended settles the CDR.
func TestAbandonedCallStampsJourneyBeforeEnded(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	cl := &orderedCallLog{}
	sig := signaling.New(signaling.Config{
		SFU:       s,
		JWTSecret: testSecret,
		Flows:     transferFlows{},
		Teams:     fakeTeams{members: map[string][]string{"sales": {"alice"}}},
		Calls:     cl,
		Tokens:    newMemTokens(),
	})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)

	// alice is online but already on another call → the transfer can't connect, so
	// the visitor is held in the queue and the IVR walk stays IN PROGRESS.
	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	busy := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	busy.send(map[string]any{"type": "join", "room": "busyroom", "name": "Alice"})
	busy.readUntil("joined") // alice is now on_call

	// Visitor enters the flow → IVR transfers to sales → queued (alice busy).
	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// Let the walk reach the transfer/queue so leaving now races Journey vs Ended.
	time.Sleep(400 * time.Millisecond)

	// Visitor abandons while queued.
	visitor.send(map[string]any{"type": "bye"})

	// Wait for both CDR hooks to fire.
	var seq []string
	var steps []ivr.Step
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if seq, steps = cl.snap(); len(seq) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(seq) < 2 {
		t.Fatalf("expected journey + ended hooks, got %v", seq)
	}
	// THE REGRESSION: journey must be stamped before the CDR settles.
	if seq[0] != "journey" {
		t.Fatalf("journey must be stamped before ended, got order %v", seq)
	}
	// And it must carry the transfer step — the abandonment signal the dashboard
	// counts (ivr_path @> '[{"node_type":"transfer"}]').
	hasTransfer := false
	for _, st := range steps {
		if st.NodeType == "transfer" {
			hasTransfer = true
		}
	}
	if !hasTransfer {
		t.Fatalf("abandoned journey missing transfer step: %+v", steps)
	}
}

// sawIncoming reports whether the client receives an `incoming` within d.
func sawIncoming(c *wsClient, d time.Duration) bool {
	_ = c.conn.SetReadDeadline(time.Now().Add(d))
	for {
		data, err := wsutil.ReadServerText(c.conn)
		if err != nil {
			return false
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "incoming" {
			return true
		}
	}
}

// TestRoundRobinRingsOneAgentAtATime guards the web-plane strategy fix: a team
// configured round_robin must ring ONE agent at a time, not blast every agent at
// once (the ring_all bug). With three online team members, exactly one gets an
// `incoming` within a single ring window. Pre-fix, pionRing rang all three.
func TestRoundRobinRingsOneAgentAtATime(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: transferFlows{},
		Teams: fakeTeams{
			members:     map[string][]string{"sales": {"alice", "bob", "carol"}},
			strategy:    "round_robin",
			ringSeconds: 10, // long ring window so no advance happens during the check
			maxWait:     30,
		},
	})
	tenant := uuid.New()

	var agents []*wsClient
	for _, sip := range []string{"alice", "bob", "carol"} {
		a := dial(t, ts.URL, mintToken(t, tenant, sip))
		a.send(map[string]any{"type": "register"})
		a.readUntil("ready")
		agents = append(agents, a)
	}

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// Within one ring window (well under ringSeconds), exactly ONE agent rings.
	ch := make(chan bool, len(agents))
	for _, a := range agents {
		go func(c *wsClient) { ch <- sawIncoming(c, 3*time.Second) }(a)
	}
	rung := 0
	for range agents {
		if <-ch {
			rung++
		}
	}
	if rung != 1 {
		t.Fatalf("round_robin rang %d agents at once, want exactly 1", rung)
	}
}

// TestDeclineAdvancesToNextAgent guards the reject-advances-immediately fix: when
// the rung agent declines, the router must ring the next agent NOW, not wait out
// the ring timeout. sequential strategy → alice (first member) rings first; she
// declines; bob must be rung well before ringSeconds. Pre-fix, decline was a
// client-only no-op so bob only rang after the full ring window.
func TestDeclineAdvancesToNextAgent(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: transferFlows{},
		Teams: fakeTeams{
			members:     map[string][]string{"sales": {"alice", "bob"}},
			strategy:    "sequential",
			ringSeconds: 20, // long: pre-fix bob only rings after this elapses
			maxWait:     40,
		},
	})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	bob := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	bob.send(map[string]any{"type": "register"})
	bob.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	// sequential → alice (first member) rings first.
	if inc := alice.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("alice incoming room = %v, want call", inc["room"])
	}

	// alice rejects → the router must advance to bob IMMEDIATELY, not after ringSeconds.
	alice.send(map[string]any{"type": "decline", "room": "call"})

	if !sawIncoming(bob, 3*time.Second) {
		t.Fatal("bob was not rung promptly after alice declined (still waiting on the ring timeout)")
	}
}

// ensure the handler is a real http.Handler (compile guard).
var _ http.Handler = signaling.New(signaling.Config{}).Handler()

// maskFlows: an http_callback (told {{caller}} and {{did}}) returns a mask,
// then the transfer rings agents labelled with it instead of the caller's number.
type maskFlows struct{ url string }

func (m maskFlows) Load(_ context.Context, _, _ string) (*ivr.Flow, error) {
	return &ivr.Flow{
		EntryNode: "h",
		Nodes: []ivr.Node{
			{ID: "h", Type: ivr.NodeHTTPCallback, Config: map[string]any{
				"url": m.url, "method": "POST", "body_template": `{"caller":"{{caller}}","did":"{{did}}"}`,
			}},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]any{"label": "Customer {{mask}}"}},
		},
		Edges: []ivr.Edge{{From: "h", To: "x", Condition: "http:2xx"}},
	}, nil
}

func (maskFlows) FlowName(_ context.Context, _, _ string) (string, error) { return "Masked", nil }

// TestInboundPhoneCallMasksCallerForAgent: the flow learns who called which
// number ({{caller}}, {{did}}), and the agent's ring shows the masked label —
// never the caller's real number.
func TestInboundPhoneCallMasksCallerForAgent(t *testing.T) {
	gotBody := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody <- string(b)
		_, _ = w.Write([]byte(`{"mask":"456"}`))
	}))
	t.Cleanup(backend.Close)

	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	// backend is on 127.0.0.1 (refused by the default SSRF guard) — use its client.
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: maskFlows{url: backend.URL}, HTTP: backend.Client()})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)
	fp := newFakePstn()
	sig.AttachPstn(fp, fakeDIDs{tenant: tenant, flow: "f1"})

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	fp.inbound(room.InboundCall{CallID: "m1", From: "+919900112233", To: "02240000000"})

	select {
	case b := <-gotBody:
		if b != `{"caller":"+919900112233","did":"02240000000"}` {
			t.Fatalf("callback body = %s, want caller and did filled", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("http_callback never ran")
	}
	if inc := agent.readUntil("incoming"); inc["from"] != "Customer 456" {
		t.Fatalf("incoming from = %v, want the masked label", inc["from"])
	}
	fp.src.Close()
	close(fp.done)
}

// An agent that wasn't rung for a live call can't join it; the agent that was
// rung can, and once it has answered the other rung agents are locked out.
func TestOnlyRungAgentCanJoinLiveCall(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	bob := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	bob.send(map[string]any{"type": "register"})
	bob.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")
	alice.readUntil("incoming") // ring_all: both are rung
	bob.readUntil("incoming")

	// Mallory (same tenant, never rung) guesses the room name.
	mallory := dial(t, ts.URL, mintToken(t, tenant, "mallory"))
	mallory.send(map[string]any{"type": "join", "room": "call", "name": "Mallory"})
	if e := mallory.readUntil("error"); e["reason"] != "not invited to this call" {
		t.Fatalf("uninvited join error = %v", e)
	}

	answer := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	answer.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	answer.readUntil("joined")

	// Bob was rung too, but Alice answered first.
	late := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	late.send(map[string]any{"type": "join", "room": "call", "name": "Bob"})
	if e := late.readUntil("error"); e["reason"] != "not invited to this call" {
		t.Fatalf("second rung agent join error = %v", e)
	}
}

// A ring that has moved on from an agent (declined, or timed out under a
// one-at-a-time strategy) must also revoke that agent's invite. Otherwise a late
// auto-answer still joins — prod 2026-11-04: an agent answered a call that had
// already advanced to someone else, 0.1s before answering a second call.
func TestWithdrawnRingRevokesInvite(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: transferFlows{},
		Teams: fakeTeams{
			members:     map[string][]string{"sales": {"alice", "bob"}},
			strategy:    "sequential",
			ringSeconds: 20,
			maxWait:     40,
		},
	})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	bob := dial(t, ts.URL, mintToken(t, tenant, "bob"))
	bob.send(map[string]any{"type": "register"})
	bob.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	alice.readUntil("incoming")
	alice.send(map[string]any{"type": "decline", "room": "call"})
	if !sawIncoming(bob, 3*time.Second) {
		t.Fatal("bob was not rung after alice declined")
	}

	late := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	late.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	if e := late.readUntil("error"); e["reason"] != "not invited to this call" {
		t.Fatalf("withdrawn agent's late join = %v, want not invited", e)
	}
}

// Agents can still start their own (empty) room, e.g. for an outbound call.
func TestAgentCanStartNewRoom(t *testing.T) {
	ts := newServer(t)
	a := dial(t, ts.URL, mintToken(t, uuid.New(), "alice"))
	a.send(map[string]any{"type": "join", "room": "out-1", "name": "Alice"})
	a.readUntil("joined")
}

// TestWebCallCDRFromIsNotTheVisitorName: a web call without a client_ref must
// not record the visitor-typed join name as if it were the caller's identity —
// the CDR "from" is labelled "Web visitor (name: …)", control chars stripped.
func TestWebCallCDRFromIsNotTheVisitorName(t *testing.T) {
	tenant := uuid.New()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu: %v", err)
	}
	cl := &fakeCallLog{}
	sig := signaling.New(signaling.Config{SFU: s, Availability: availableAgents{}, JWTSecret: testSecret, Flows: transferFlows{}, Calls: cl, Tokens: newMemTokens()})
	ts := httptest.NewServer(sig.Handler())
	t.Cleanup(ts.Close)

	caller := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	caller.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "+919876543210\n"})
	caller.readUntil("joined")

	deadline := time.Now().Add(3 * time.Second)
	for {
		cl.mu.Lock()
		got := append([]string(nil), cl.started...)
		cl.mu.Unlock()
		if len(got) == 1 {
			want := tenant.String() + "/call|Web visitor (name: +919876543210)|Sales|web"
			if got[0] != want {
				t.Fatalf("started = %q, want %q", got[0], want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("started hooks = %v, want 1", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// syncBuf is a goroutine-safe log sink: the server logs from its own goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestJoinLogsAgentRoleAndSIP: an agent's lines name who it is — the join line
// carries role=agent and its SIP username, so a call's log reads by party.
func TestJoinLogsAgentRoleAndSIP(t *testing.T) {
	var buf syncBuf
	ts := newServerCfg(t, signaling.Config{
		Logger: slog.New(logging.WithCallIDs(slog.NewTextHandler(&buf, nil))),
	})
	c := dial(t, ts.URL, mintToken(t, uuid.New(), "alice"))
	c.send(map[string]any{"type": "join", "room": "room-1", "name": "A"})
	c.readUntil("joined")

	var line string
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, l := range strings.Split(buf.String(), "\n") {
			if strings.Contains(l, `msg="participant joined"`) {
				line = l
			}
		}
		if line != "" {
			break
		}
	}
	if !strings.Contains(line, "role=agent") || !strings.Contains(line, "sip=alice") {
		t.Fatalf("participant joined line %q lacks role=agent sip=alice", line)
	}
}

// A web caller's socket can blip while a transfer rings them to an agent (a
// Wi-Fi or mobile handover); the SDK rejoins with its session token. That
// reattach is the caller, not an agent answering: it must not resolve the ring.
// It used to — the ring was recorded as answered, its invites withdrawn, and
// the real agent's accept refused, leaving the caller with nobody.
func TestCallerReattachDoesNotAnswerTransferRing(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	agent := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	agent.send(map[string]any{"type": "register"})
	agent.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	joined := visitor.readUntil("joined")
	agent.readUntil("incoming")

	// The caller's socket drops and the SDK reattaches with its session token
	// (retrying, as the SDK does, until the server has seen the drop).
	_ = visitor.conn.Close()
	var again *wsClient
	for deadline := time.Now().Add(3 * time.Second); ; {
		again = dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
		again.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller", "session_token": joined["session_token"]})
		_ = again.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		data, err := wsutil.ReadServerText(again.conn)
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if err == nil && m["type"] == "joined" {
			if m["participant_id"] != joined["participant_id"] {
				t.Fatalf("caller rejoined as %v, want their slot %v", m["participant_id"], joined["participant_id"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("caller could not reattach: %v %v", m, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The ring is still live: the rung agent's popup is not withdrawn (the ring
	// window is 30s, so any cancel this soon is the reattach resolving it).
	_ = agent.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		data, err := wsutil.ReadServerText(agent.conn)
		if err != nil {
			break // nothing more: the ring is untouched
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "incoming-cancel" {
			t.Fatal("the caller's reattach withdrew the agent's ring")
		}
	}

	// The rung agent can still answer.
	answer := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	answer.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	for {
		_ = answer.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		data, err := wsutil.ReadServerText(answer.conn)
		if err != nil {
			t.Fatalf("agent's answer got no reply: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "error" {
			t.Fatalf("agent's answer refused after the caller reattached: %v", m["reason"])
		}
		if m["type"] == "joined" {
			break
		}
	}
	again.readUntil("peer-joined")
}

// TestAgentTokenCannotStartIVR: a flow_id in an AGENT's join must be ignored.
// Honouring it would skip the ring invite and the agent's routing reservation,
// so one agent JWT could open unlimited IVR rooms that ring the team, write
// "web visitor" CDRs and fire webhooks. Only a visitor token pins a flow.
func TestAgentTokenCannotStartIVR(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")

	for _, room := range []string{"spam-1", "spam-2"} {
		mallory := dial(t, ts.URL, mintToken(t, tenant, "mallory"))
		mallory.send(map[string]any{"type": "join", "room": room, "flow_id": "f1", "name": "Caller"})
	}
	if sawIncoming(alice, 2*time.Second) {
		t.Fatal("an agent token with flow_id started an IVR that rang the team")
	}
}

// overflowFlows is start → transfer(team=sales), whose "queue T/O" handle goes
// on to transfer(team=overflow).
type overflowFlows struct{}

func (overflowFlows) Load(_ context.Context, _, _ string) (*ivr.Flow, error) {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]any{"team": "sales"}},
			{ID: "y", Type: ivr.NodeTransfer, Config: map[string]any{"team": "overflow"}},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "x", Condition: "default"},
			{From: "x", To: "y", Condition: "queue_timeout"},
		},
	}, nil
}

func (overflowFlows) FlowName(_ context.Context, _, _ string) (string, error) { return "Sales", nil }

// An agent who took a call from the IVR transfers it to a team whose queue
// then times out: the caller goes back to the IVR's Transfer node and takes
// its "queue T/O" branch (here: on to the overflow team), instead of hearing
// the generic transfer-failed message and being hung up.
func TestTeamTransferQueueTimeoutResumesIVR(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: overflowFlows{},
		Teams: fakeTeams{
			members: map[string][]string{"sales": {"alice"}, "support": {"carol"}, "overflow": {"dave"}},
			maxWait: 1, ringSeconds: 1,
		},
	})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	dave := dial(t, ts.URL, mintToken(t, tenant, "dave"))
	dave.send(map[string]any{"type": "register"})
	dave.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	alice.readUntil("incoming")
	answer := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	answer.send(map[string]any{"type": "join", "room": "call", "name": "Alice"})
	answer.readUntil("joined")
	visitor.readUntil("peer-joined")

	// carol (support's only member) is offline: the caller queues for support
	// until its max_wait runs out.
	answer.send(map[string]any{"type": "transfer", "to_team": "support"})
	answer.readUntil("transfer-ok")
	if m := answer.readUntil("ended"); m["reason"] != "transferred" {
		t.Fatalf("alice's leg ended with %v, want transferred", m["reason"])
	}

	// The IVR takes the Transfer node's queue T/O branch: overflow rings dave.
	if inc := dave.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("dave incoming room = %v, want call", inc["room"])
	}
}

// agentNodeFlows is start → transfer(agent_sip=alice), whose no_answer goes on
// to transfer(team=overflow).
type agentNodeFlows struct{}

func (agentNodeFlows) Load(_ context.Context, _, _ string) (*ivr.Flow, error) {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]any{"agent_sip": "alice"}},
			{ID: "y", Type: ivr.NodeTransfer, Config: map[string]any{"team": "overflow"}},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "x", Condition: "default"},
			{From: "x", To: "y", Condition: "no_answer"},
		},
	}, nil
}

func (agentNodeFlows) FlowName(_ context.Context, _, _ string) (string, error) { return "Direct", nil }

// An IVR Transfer node that rings one agent takes no_answer the moment that
// agent declines, instead of holding the caller for the agent line's max_wait
// (2 minutes by default) waiting on someone who said no.
func TestIVRAgentTransferDeclineTakesNoAnswerAtOnce(t *testing.T) {
	ts := newServerCfg(t, signaling.Config{
		Flows: agentNodeFlows{},
		Teams: fakeTeams{members: map[string][]string{"overflow": {"dave"}}},
	})
	tenant := uuid.New()

	alice := dial(t, ts.URL, mintToken(t, tenant, "alice"))
	alice.send(map[string]any{"type": "register"})
	alice.readUntil("ready")
	dave := dial(t, ts.URL, mintToken(t, tenant, "dave"))
	dave.send(map[string]any{"type": "register"})
	dave.readUntil("ready")

	visitor := dial(t, ts.URL, mintVisitorToken(t, tenant, "f1"))
	visitor.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	visitor.readUntil("joined")

	alice.readUntil("incoming")
	start := time.Now()
	alice.send(map[string]any{"type": "decline", "room": "call"})

	// no_answer → overflow rings dave, well before any queue wait could end.
	if inc := dave.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("dave incoming room = %v, want call", inc["room"])
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("no_answer took %v after alice declined, want it at once", d)
	}
}

func (f *fakeCallLog) WrapUpWebhook(string, uuid.UUID) {}
func (f *fakeCallLog) WrapUpSettings(context.Context, uuid.UUID, string) (int, bool, error) {
	return 0, false, nil
}
func (f *fakeCallLog) BeginWrapUp(context.Context, uuid.UUID, uuid.UUID, string, bool, string) error {
	return nil
}
func (f *fakeCallLog) TimeoutWrapUp(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}

func (o *orderedCallLog) WrapUpWebhook(string, uuid.UUID) {}
func (o *orderedCallLog) WrapUpSettings(context.Context, uuid.UUID, string) (int, bool, error) {
	return 0, false, nil
}
func (o *orderedCallLog) BeginWrapUp(context.Context, uuid.UUID, uuid.UUID, string, bool, string) error {
	return nil
}
func (o *orderedCallLog) TimeoutWrapUp(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}

// expectSilent fails if the client receives any message within d.
func (c *wsClient) expectSilent(d time.Duration) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(d))
	data, err := wsutil.ReadServerText(c.conn)
	if err == nil {
		c.t.Fatalf("unexpected message: %s", data)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		c.t.Fatalf("socket closed: %v", err)
	}
}

// registerAlice opens a presence socket for alice (no wait for the greeting);
// standby sets the optional wire flag.
func registerAlice(t *testing.T, url string, tenant uuid.UUID, standby bool) *wsClient {
	t.Helper()
	c := dial(t, url, mintToken(t, tenant, "alice"))
	m := map[string]any{"type": "register"}
	if standby {
		m["standby"] = true
	}
	c.send(m)
	return c
}

func ringVisitor(t *testing.T, url string, tenant uuid.UUID) {
	t.Helper()
	v := dial(t, url, mintVisitorToken(t, tenant, "f1"))
	v.send(map[string]any{"type": "join", "room": "call", "flow_id": "f1", "name": "Caller"})
	v.readUntil("joined")
}

// A reconnecting tab registers with standby:true: it is told superseded, the
// owner is left alone and the rings still go to the owner.
func TestStandbyRegisterDoesNotTakeRings(t *testing.T) {
	t.Parallel()
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	a := registerAlice(t, ts.URL, tenant, false)
	a.readUntil("ready")
	b := registerAlice(t, ts.URL, tenant, true)
	b.readUntil("superseded")
	a.expectSilent(200 * time.Millisecond)

	ringVisitor(t, ts.URL, tenant)
	if inc := a.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
	b.expectSilent(200 * time.Millisecond)
}

// The standby becomes the owner when the owner closes, and gets the next ring.
func TestStandbyRegisterTakesOverWhenOwnerCloses(t *testing.T) {
	t.Parallel()
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	a := registerAlice(t, ts.URL, tenant, false)
	a.readUntil("ready")
	b := registerAlice(t, ts.URL, tenant, true)
	b.readUntil("superseded")

	_ = a.conn.Close()
	b.readUntil("ready")

	ringVisitor(t, ts.URL, tenant)
	if inc := b.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
}

// With nobody registered, standby:true registers as the owner.
func TestStandbyRegisterWithNoOwnerBecomesOwner(t *testing.T) {
	t.Parallel()
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	b := registerAlice(t, ts.URL, tenant, true)
	b.readUntil("ready")

	ringVisitor(t, ts.URL, tenant)
	if inc := b.readUntil("incoming"); inc["room"] != "call" {
		t.Fatalf("incoming room = %v, want call", inc["room"])
	}
}

// Without the flag a second register still takes the rings, as before.
func TestPlainRegisterStillSupersedes(t *testing.T) {
	t.Parallel()
	ts := newServerCfg(t, signaling.Config{Flows: transferFlows{}})
	tenant := uuid.New()

	a := registerAlice(t, ts.URL, tenant, false)
	a.readUntil("ready")
	b := registerAlice(t, ts.URL, tenant, false)
	b.readUntil("ready")
	a.readUntil("superseded")
}
