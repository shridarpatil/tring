package signaling

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"
	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

// These tests drive a real pion client through /rtc, because keeping the media
// connection across a socket drop only means something once ICE and DTLS are up.

// resumeServer is a gateway with a real SFU, reachable at the returned ws URL.
func resumeServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	cfg.SFU = s
	cfg.JWTSecret = authSecret
	srv := New(cfg)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, strings.Replace(ts.URL, "http://", "ws://", 1)
}

// mediaClient is a browser stand-in: one pion PeerConnection that outlives the
// /rtc sockets it signals over, as the SDK's does when only the socket drops.
// It publishes a silent Opus mic and counts the RTP it receives.
type mediaClient struct {
	pc       *webrtc.PeerConnection
	received atomic.Int64

	mu         sync.Mutex // guards ws, haveRemote, pending
	ws         net.Conn   // where the client's own ICE candidates go
	haveRemote bool
	pending    []webrtc.ICECandidateInit
	wmu        sync.Mutex // serializes socket writes
}

func newMediaClient(t *testing.T) *mediaClient {
	t.Helper()
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("codecs: %v", err)
	}
	se := webrtc.SettingEngine{}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client pc: %v", err)
	}
	mic, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "mic")
	if err != nil {
		t.Fatalf("mic: %v", err)
	}
	if _, err := pc.AddTrack(mic); err != nil {
		t.Fatalf("add mic: %v", err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); _ = pc.Close() })
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				_ = mic.WriteSample(media.Sample{Data: make([]byte, 160), Duration: 20 * time.Millisecond})
			}
		}
	}()
	m := &mediaClient{pc: pc}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		b, _ := json.Marshal(c.ToJSON())
		m.mu.Lock()
		cur := m.ws
		m.mu.Unlock()
		if cur != nil {
			m.write(cur, msg{Type: msgICE, Candidate: b})
		}
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := tr.ReadRTP(); err != nil {
				return
			}
			m.received.Add(1)
		}
	})
	return m
}

func (m *mediaClient) write(c net.Conn, x msg) {
	b, _ := json.Marshal(x)
	m.wmu.Lock()
	defer m.wmu.Unlock()
	_ = wsutil.WriteClientMessage(c, ws.OpText, b)
}

// dialRTC opens an /rtc socket with an agent token for sip.
func dialRTC(t *testing.T, url string, tenant uuid.UUID, sip string) net.Conn {
	t.Helper()
	c, _, _, err := ws.Dial(context.Background(), url+"/rtc?token="+mintAgentTok(t, tenant, sip))
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// attach makes c the client's socket, sends first on it, and returns every
// server message read from it. With answer set the client also answers offers
// and applies ICE with its one PeerConnection, as the SDK does; without it the
// offers are only observed (a fresh server peer can't be answered by this PC).
func (m *mediaClient) attach(c net.Conn, first msg, answer bool) <-chan msg {
	m.mu.Lock()
	m.ws = c
	m.mu.Unlock()
	ch := make(chan msg, 256)
	go func() {
		defer close(ch)
		for {
			data, err := wsutil.ReadServerText(c)
			if err != nil {
				return
			}
			var x msg
			if json.Unmarshal(data, &x) != nil {
				continue
			}
			if answer {
				switch x.Type {
				case msgOffer:
					m.answer(c, x.SDP)
				case msgICE:
					m.candidate(x.Candidate)
				}
			}
			select {
			case ch <- x:
			default: // nobody is reading this far ahead; drop
			}
		}
	}()
	m.write(c, first)
	return ch
}

func (m *mediaClient) answer(c net.Conn, sdp string) {
	if err := m.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return
	}
	m.mu.Lock()
	m.haveRemote = true
	pend := m.pending
	m.pending = nil
	m.mu.Unlock()
	for _, ci := range pend {
		_ = m.pc.AddICECandidate(ci)
	}
	ans, err := m.pc.CreateAnswer(nil)
	if err != nil {
		return
	}
	if err := m.pc.SetLocalDescription(ans); err != nil {
		return
	}
	m.write(c, msg{Type: msgAnswer, SDP: ans.SDP})
}

func (m *mediaClient) candidate(raw json.RawMessage) {
	var ci webrtc.ICECandidateInit
	if json.Unmarshal(raw, &ci) != nil {
		return
	}
	m.mu.Lock()
	if !m.haveRemote {
		m.pending = append(m.pending, ci)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	_ = m.pc.AddICECandidate(ci)
}

// nextMsg skips messages until one of type typ arrives.
func nextMsg(t *testing.T, ch <-chan msg, typ string) msg {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case x, ok := <-ch:
			if !ok {
				t.Fatalf("socket closed waiting for %q", typ)
			}
			if x.Type == typ {
				return x
			}
		case <-timeout:
			t.Fatalf("no %q within 10s", typ)
		}
	}
}

// noneFor fails if a message of type typ arrives within d.
func noneFor(t *testing.T, ch <-chan msg, typ string, d time.Duration) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case x, ok := <-ch:
			if !ok {
				return
			}
			if x.Type == typ {
				t.Fatalf("unexpected %q: %+v", typ, x)
			}
		case <-timeout:
			return
		}
	}
}

// waitSocketClosed waits for the server to close the socket behind ch.
func waitSocketClosed(t *testing.T, ch <-chan msg) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("server never closed the socket")
		}
	}
}

func waitPeerConnected(t *testing.T, srv *Server, rid room.RoomID, pid string) *sfu.Peer {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if p := srv.sfu.Current(rid, room.ParticipantID(pid)); p != nil && p.Connected() {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatal("peer never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitParticipantState(t *testing.T, srv *Server, rid room.RoomID, pid string, want room.State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if r, ok := srv.rooms.Get(rid); ok {
			for _, p := range r.Participants() {
				if string(p.ID()) == pid && p.State() == want {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("participant %s never reached %v", pid, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// callUp is one agent ("alice") in room "call" with media up.
type callUp struct {
	srv    *Server
	url    string
	tenant uuid.UUID
	rid    room.RoomID
	client *mediaClient
	sock   net.Conn
	joined msg
	peer   *sfu.Peer
}

func startCall(t *testing.T, cfg Config) *callUp {
	t.Helper()
	srv, url := resumeServer(t, cfg)
	cu := &callUp{srv: srv, url: url, tenant: uuid.New(), client: newMediaClient(t)}
	cu.rid = room.RoomID(cu.tenant.String() + "/call")
	cu.sock = dialRTC(t, url, cu.tenant, "alice")
	ch := cu.client.attach(cu.sock, msg{Type: msgJoin, Room: "call"}, true)
	cu.joined = nextMsg(t, ch, msgJoined)
	cu.peer = waitPeerConnected(t, srv, cu.rid, cu.joined.Participant)
	return cu
}

// drop closes the call socket the way a network blip does (no bye) and waits
// for the server to hold the slot.
func (cu *callUp) drop(t *testing.T) {
	t.Helper()
	_ = cu.sock.Close()
	waitParticipantState(t, cu.srv, cu.rid, cu.joined.Participant, room.StateReconnecting)
}

// rejoin opens a new socket and sends join on it.
func (cu *callUp) rejoin(t *testing.T, join msg, answer bool) <-chan msg {
	t.Helper()
	cu.sock = dialRTC(t, cu.url, cu.tenant, "alice")
	return cu.client.attach(cu.sock, join, answer)
}

func (cu *callUp) resumeJoin() msg {
	return msg{Type: msgJoin, Room: "call", Token: cu.joined.Token, ResumeMedia: true}
}

func TestRejoinKeepsMedia(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{})
	cu.drop(t)

	ch := cu.rejoin(t, cu.resumeJoin(), true)
	j := nextMsg(t, ch, msgJoined)
	if !j.MediaKept || j.Participant != cu.joined.Participant {
		t.Fatalf("joined %+v, want media_kept for participant %s", j, cu.joined.Participant)
	}
	noneFor(t, ch, msgOffer, 300*time.Millisecond)
	if got := cu.srv.sfu.Current(cu.rid, room.ParticipantID(j.Participant)); got != cu.peer {
		t.Fatal("rejoin replaced the SFU peer")
	}
	// The transport never went down, so nothing else will mark the slot back
	// connected: the rejoin has to.
	waitParticipantState(t, cu.srv, cu.rid, j.Participant, room.StateConnected)
}

func TestRejoinWithoutResumeMediaBuildsFreshPeer(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{})
	cu.drop(t)

	ch := cu.rejoin(t, msg{Type: msgJoin, Room: "call", Token: cu.joined.Token}, false)
	j := nextMsg(t, ch, msgJoined)
	if j.MediaKept || j.Participant != cu.joined.Participant {
		t.Fatalf("joined %+v, want the same participant without media_kept", j)
	}
	nextMsg(t, ch, msgOffer)
	if got := cu.srv.sfu.Current(cu.rid, room.ParticipantID(j.Participant)); got == nil || got == cu.peer {
		t.Fatal("rejoin without resume_media kept the old SFU peer")
	}
}

func TestRejoinResumeMediaButPeerDown(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{})
	cu.drop(t)
	// The media goes too: once the server side sees the transport down, there
	// is nothing to keep.
	_ = cu.client.pc.Close()
	deadline := time.Now().Add(20 * time.Second)
	for cu.peer.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("server peer still connected after the client closed its peer connection")
		}
		time.Sleep(20 * time.Millisecond)
	}

	ch := cu.rejoin(t, cu.resumeJoin(), false)
	j := nextMsg(t, ch, msgJoined)
	if j.MediaKept {
		t.Fatalf("joined %+v, want no media_kept for a peer that is down", j)
	}
	nextMsg(t, ch, msgOffer)
	if got := cu.srv.sfu.Current(cu.rid, room.ParticipantID(j.Participant)); got == nil || got == cu.peer {
		t.Fatal("rejoin kept a peer whose transport was down")
	}
}

func TestRejoinDeliversTrackAddedWhileDown(t *testing.T) {
	t.Parallel()
	// Open rooms, so a second participant can walk in while alice is away.
	cu := startCall(t, Config{DevTokens: true})
	cu.drop(t)

	bob := newMediaClient(t)
	bch := bob.attach(dialRTC(t, cu.url, cu.tenant, "bob"), msg{Type: msgJoin, Room: "call"}, true)
	bj := nextMsg(t, bch, msgJoined)
	// Bob's first packet through the SFU comes after alice's peer was asked to
	// subscribe to his track — an offer that went to her dead socket.
	tap := &firstPacket{got: make(chan struct{})}
	cu.srv.sfu.AddSink(cu.rid, room.ParticipantID(bj.Participant), tap)
	select {
	case <-tap.got:
	case <-time.After(10 * time.Second):
		t.Fatal("bob's audio never reached the SFU")
	}

	before := cu.client.received.Load()
	ch := cu.rejoin(t, cu.resumeJoin(), true)
	if j := nextMsg(t, ch, msgJoined); !j.MediaKept {
		t.Fatalf("joined %+v, want media_kept", j)
	}
	offer := nextMsg(t, ch, msgOffer)
	if !strings.Contains(offer.SDP, bj.Participant) {
		t.Fatal("offer after the rejoin does not carry bob's track")
	}
	deadline := time.Now().Add(5 * time.Second)
	for cu.client.received.Load() == before { // one packet proves the track flows
		if time.Now().After(deadline) {
			t.Fatal("alice never heard bob after the rejoin")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// firstPacket is a TrackSink that reports the first packet it is handed.
type firstPacket struct {
	once sync.Once
	got  chan struct{}
}

func (f *firstPacket) WriteRTP(room.ParticipantID, *rtp.Packet) error {
	f.once.Do(func() { close(f.got) })
	return nil
}
func (f *firstPacket) Close() error { return nil }

func TestRejoinAfterCallEnded(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{Grace: 200 * time.Millisecond})
	cu.drop(t)
	waitRoomsEmpty(t, cu.srv)

	ch := cu.rejoin(t, cu.resumeJoin(), false)
	if m := nextMsg(t, ch, msgError); m.Reason != "call ended" {
		t.Fatalf("error %q, want call ended", m.Reason)
	}
	waitSocketClosed(t, ch)
	if n := cu.srv.rooms.Len(); n != 0 {
		t.Fatalf("%d rooms left after a refused rejoin, want 0", n)
	}
}

// Without resume_media a token join to a gone call is today's fresh join: an
// agent may open a room nobody is in.
func TestRejoinWithoutResumeMediaAfterCallEnded(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{Grace: 200 * time.Millisecond})
	cu.drop(t)
	waitRoomsEmpty(t, cu.srv)

	ch := cu.rejoin(t, msg{Type: msgJoin, Room: "call", Token: cu.joined.Token}, false)
	j := nextMsg(t, ch, msgJoined)
	if j.Participant == cu.joined.Participant || j.MediaKept {
		t.Fatalf("joined %+v, want a fresh slot", j)
	}
	nextMsg(t, ch, msgOffer)
}

func waitRoomsEmpty(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.rooms.Len() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("room never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A page refresh loses the session token; the agent's JWT gets the held slot
// back, but the page's peer connection is gone with it, so media starts over.
func TestAgentRefreshIgnoresResumeMedia(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{})
	cu.drop(t)

	ch := cu.rejoin(t, msg{Type: msgJoin, Room: "call", ResumeMedia: true}, false)
	j := nextMsg(t, ch, msgJoined)
	if j.MediaKept || j.Participant != cu.joined.Participant {
		t.Fatalf("joined %+v, want the held slot without media_kept", j)
	}
	nextMsg(t, ch, msgOffer)
	if got := cu.srv.sfu.Current(cu.rid, room.ParticipantID(j.Participant)); got == nil || got == cu.peer {
		t.Fatal("agent refresh kept the old SFU peer")
	}
}

func TestRejoinDoesNotRecountAgentLeg(t *testing.T) {
	t.Parallel()
	cu := startCall(t, Config{})
	cu.drop(t)

	ch := cu.rejoin(t, cu.resumeJoin(), true)
	if j := nextMsg(t, ch, msgJoined); !j.MediaKept {
		t.Fatalf("joined %+v, want media_kept", j)
	}
	k := cu.tenant.String() + "|alice"
	cu.srv.mu.Lock()
	n := cu.srv.onCall[k]
	cu.srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("on-call count %d after the resumed rejoin, want 1", n)
	}

	cu.client.write(cu.sock, msg{Type: msgBye})
	deadline := time.Now().Add(2 * time.Second)
	for cu.srv.agentOnCall(cu.tenant.String(), "alice") {
		if time.Now().After(deadline) {
			t.Fatal("agent still on call after bye")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
