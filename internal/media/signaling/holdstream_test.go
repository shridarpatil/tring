package signaling

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/media/room"
)

// recorder collects what one subscriber's push receives.
type recorder struct {
	mu   sync.Mutex
	pkts []rtp.Packet
}

func (r *recorder) push(p *rtp.Packet) {
	r.mu.Lock()
	r.pkts = append(r.pkts, *p)
	r.mu.Unlock()
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pkts)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func testFrames(n int) [][]byte {
	frames := make([][]byte, n)
	for i := range frames {
		frames[i] = []byte{byte(i), byte(i), byte(i)}
	}
	return frames
}

// Two rooms on the same clip share one stream: each tick both get the very
// same frame, and the stream keeps one continuous RTP numbering.
func TestHoldStreamSharedAcrossRooms(t *testing.T) {
	h := &holdStreams{frameDur: time.Millisecond}
	key := holdKey{file: "moh.ogg", codec: room.PCMU}
	frames := testFrames(5)
	a, b := &recorder{}, &recorder{}
	stopA := h.subscribe(key, frames, "hold-a", a.push)
	stopB := h.subscribe(key, frames, "hold-b", b.push)
	waitFor(t, "packets for both rooms", func() bool { return a.count() >= 20 && b.count() >= 20 })
	stopA()
	stopB()

	if n := h.running(); n != 0 {
		t.Fatalf("%d streams still running after the last room left", n)
	}
	a.mu.Lock()
	b.mu.Lock()
	defer a.mu.Unlock()
	defer b.mu.Unlock()
	// Find a packet both received (b joined a tick or so after a) and check
	// they then advance in lockstep.
	byTS := map[uint32]rtp.Packet{}
	for _, p := range a.pkts {
		byTS[p.Timestamp] = p
	}
	shared := 0
	for _, p := range b.pkts {
		if q, ok := byTS[p.Timestamp]; ok {
			shared++
			if q.SequenceNumber != p.SequenceNumber || string(q.Payload) != string(p.Payload) {
				t.Fatalf("rooms got different packets at ts %d", p.Timestamp)
			}
		}
	}
	if shared < 15 {
		t.Fatalf("only %d packets shared between the rooms", shared)
	}
	for i := 1; i < len(a.pkts); i++ {
		prev, cur := a.pkts[i-1], a.pkts[i]
		if cur.SequenceNumber != prev.SequenceNumber+1 || cur.Timestamp != prev.Timestamp+uint32(room.PCMU.FrameSamples()) {
			t.Fatalf("packet %d not continuous: seq %d→%d ts %d→%d", i, prev.SequenceNumber, cur.SequenceNumber, prev.Timestamp, cur.Timestamp)
		}
		if cur.Payload[0] != byte((int(prev.Payload[0])+1)%len(frames)) {
			t.Fatalf("packet %d: frame %d after %d, want the clip looping in order", i, cur.Payload[0], prev.Payload[0])
		}
		if cur.PayloadType != room.PCMU.PayloadType() {
			t.Fatalf("payload type %d, want %d", cur.PayloadType, room.PCMU.PayloadType())
		}
	}
}

// Different clips (or codecs) get separate streams; a room that leaves stops
// receiving while the others carry on; the stream restarts for a new room.
func TestHoldStreamLifecycle(t *testing.T) {
	h := &holdStreams{frameDur: time.Millisecond}
	moh := holdKey{file: "moh.ogg", codec: room.PCMU}
	other := holdKey{file: "moh.ogg", codec: room.PCMA}
	a, b := &recorder{}, &recorder{}
	stopA := h.subscribe(moh, testFrames(3), "hold-a", a.push)
	stopB := h.subscribe(other, testFrames(3), "hold-b", b.push)
	if n := h.running(); n != 2 {
		t.Fatalf("%d streams, want 2 (one per codec)", n)
	}
	waitFor(t, "both streams", func() bool { return a.count() > 0 && b.count() > 0 })

	stopA()
	stopA() // idempotent
	got := a.count()
	time.Sleep(20 * time.Millisecond)
	if a.count() != got {
		t.Fatal("room kept receiving after leaving")
	}
	if n := h.running(); n != 1 {
		t.Fatalf("%d streams after one clip lost its last room, want 1", n)
	}
	before := b.count()
	waitFor(t, "the other stream to keep going", func() bool { return b.count() > before+5 })
	stopB()

	c := &recorder{}
	stopC := h.subscribe(moh, testFrames(3), "hold-c", c.push)
	defer stopC()
	waitFor(t, "a restarted stream", func() bool { return c.count() > 0 })
}

func TestHoldStreamEmptyClipIsSilent(t *testing.T) {
	h := &holdStreams{frameDur: time.Millisecond}
	r := &recorder{}
	stop := h.subscribe(holdKey{file: "x", codec: room.PCMU}, nil, "hold-x", r.push)
	defer stop()
	time.Sleep(10 * time.Millisecond)
	if r.count() != 0 || h.running() != 0 {
		t.Fatalf("empty clip: %d packets, %d streams; want none", r.count(), h.running())
	}
}
