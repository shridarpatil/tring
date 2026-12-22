package sfu_test

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

// recSignaler is one signalling socket in front of a test client: it records
// every offer the SFU sends through it and, while up, hands it to the client
// to answer. Down (a dropped socket) it records the offer but fails the send,
// so the client never sees it.
type recSignaler struct {
	c      *client
	offers chan string
	down   atomic.Bool
}

func newRecSignaler(c *client) *recSignaler {
	return &recSignaler{c: c, offers: make(chan string, 16)}
}

var errSocketDown = errors.New("socket down")

func (r *recSignaler) SendOffer(sdp string) error {
	r.offers <- sdp
	if r.down.Load() {
		return errSocketDown
	}
	return r.c.SendOffer(sdp)
}

func (r *recSignaler) SendCandidate(ci webrtc.ICECandidateInit) error {
	if r.down.Load() {
		return errSocketDown
	}
	return r.c.SendCandidate(ci)
}

// joinVia joins a client to roomID as pid with signalling going through a
// recSignaler, the way the /rtc socket fronts a browser.
func joinVia(t *testing.T, s *sfu.SFU, roomID room.RoomID, pid room.ParticipantID, closers *[]func()) (*client, *recSignaler) {
	t.Helper()
	pc, err := clientAPI(t).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client pc: %v", err)
	}
	*closers = append(*closers, func() { _ = pc.Close() })
	c := &client{t: t, pc: pc}
	sig := newRecSignaler(c)
	server, err := s.Join(roomID, pid, sig)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	c.server = server
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand != nil {
			_ = server.HandleCandidate(cand.ToJSON())
		}
	})
	return c, sig
}

// waitConnected waits for the server side of p's transport to come up.
func waitConnected(t *testing.T, p *sfu.Peer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !p.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("peer never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countRTP counts the RTP packets c receives on any track.
func countRTP(c *client) *atomic.Int64 {
	var n atomic.Int64
	c.pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := tr.ReadRTP(); err != nil {
				return
			}
			n.Add(1)
		}
	})
	return &n
}

func drainOffers(ch chan string) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func expectOffer(t *testing.T, ch chan string, within time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(within):
		t.Fatalf("no offer on %s within %v", what, within)
	}
}

func expectNoOffer(t *testing.T, ch chan string, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("unexpected offer on %s", what)
	default:
	}
}

// After a rebind, the SFU's offers go to the new signaller only.
func TestRebindSendsOffersToNewSignaler(t *testing.T) {
	t.Parallel()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("new sfu: %v", err)
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()

	a, sigA := joinVia(t, s, "call", "a", &closers)
	a.publishOpus(t, &closers)
	a.connect()
	waitConnected(t, a.server)
	drainOffers(sigA.offers)

	sigB := newRecSignaler(a)
	a.server.Rebind(sigB)
	if s.Current("call", "a") != a.server {
		t.Fatal("rebind replaced the room's peer")
	}

	b := newClient(t, s, clientAPI(t), "call", "b", &closers)
	b.publishOpus(t, &closers)
	b.connect()

	expectOffer(t, sigB.offers, 10*time.Second, "the new signaller")
	expectNoOffer(t, sigA.offers, "the old signaller")
}

// An offer lost with the old socket is sent again on the new one, and once the
// client answers it the track it carried flows.
func TestRebindResendsOutstandingOffer(t *testing.T) {
	t.Parallel()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("new sfu: %v", err)
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()

	a, sigA := joinVia(t, s, "call", "a", &closers)
	got := countRTP(a)
	a.publishOpus(t, &closers)
	a.connect()
	waitConnected(t, a.server)
	drainOffers(sigA.offers)

	// The socket drops; a new publisher's subscription offer is lost with it.
	sigA.down.Store(true)
	b := newClient(t, s, clientAPI(t), "call", "b", &closers)
	b.publishOpus(t, &closers)
	b.connect()
	expectOffer(t, sigA.offers, 10*time.Second, "the dropped signaller")

	sigB := newRecSignaler(a)
	a.server.Rebind(sigB)
	expectOffer(t, sigB.offers, 2*time.Second, "the new signaller")

	deadline := time.Now().Add(5 * time.Second)
	for got.Load() == 0 { // one packet proves the track flows
		if time.Now().After(deadline) {
			t.Fatal("a received none of b's audio after the resent offer")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Connected follows the transport: down before negotiation, up once ICE and
// DTLS complete, down again after the peer connection closes.
func TestConnectedReflectsTransport(t *testing.T) {
	t.Parallel()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("new sfu: %v", err)
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()

	a, _ := joinVia(t, s, "call", "a", &closers)
	if a.server.Connected() {
		t.Fatal("connected before negotiation")
	}
	a.publishOpus(t, &closers)
	a.connect()
	waitConnected(t, a.server)

	s.Leave("call", "a") // closes the server's peer connection
	if a.server.Connected() {
		t.Fatal("still connected after the peer connection closed")
	}
	if s.Current("call", "a") != nil {
		t.Fatal("left peer is still current")
	}
}
