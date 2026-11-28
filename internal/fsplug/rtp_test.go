package fsplug

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/shridarpatil/tring/internal/media/room"
)

func dialUDP(t *testing.T, port int) *net.UDPConn {
	t.Helper()
	c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMediaSessionReadsOpusAndDecodesDTMF(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	fs := dialUDP(t, m.localPort())
	defer fs.Close()

	// Send one Opus packet (PT 111) → ReadRTP must return it.
	opus := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 1, Timestamp: 960, SSRC: 0x1234}, Payload: []byte{0xfc, 0x01, 0x02}}
	raw, _ := opus.Marshal()
	fs.Write(raw)

	got, err := m.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	if got.PayloadType != 111 || len(got.Payload) != 3 {
		t.Fatalf("unexpected opus packet: %+v", got.Header)
	}

	// Send a telephone-event END packet for digit '7' (PT 101) → dtmf() emits "7".
	te := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 101, SequenceNumber: 2, Timestamp: 1920, SSRC: 0x1234}, Payload: []byte{7, 0x8a, 0x00, 0xa0}}
	raw, _ = te.Marshal()
	fs.Write(raw)

	select {
	case d := <-m.dtmf():
		if d != "7" {
			t.Fatalf("dtmf = %q, want 7", d)
		}
	case <-time.After(time.Second):
		t.Fatal("no DTMF emitted")
	}
}

func TestMediaSessionWriteReStampsToRemote(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	fs := dialUDP(t, m.localPort())
	defer fs.Close()
	la := fs.LocalAddr().(*net.UDPAddr)
	m.setRemote("127.0.0.1", la.Port)

	// Write two room packets with arbitrary seq/ssrc; the session must present a
	// clean stream: our fixed SSRC and monotonically increasing sequence.
	for i := 0; i < 2; i++ {
		_ = m.write(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: uint16(9000 + i*50), SSRC: 0xdead}, Payload: []byte{0xaa}})
	}
	fs.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1500)
	var first rtp.Packet
	n, _ := fs.Read(buf)
	first.Unmarshal(buf[:n])
	n, _ = fs.Read(buf)
	var second rtp.Packet
	second.Unmarshal(buf[:n])
	if second.SequenceNumber != first.SequenceNumber+1 {
		t.Fatalf("sequence not monotonic: %d then %d", first.SequenceNumber, second.SequenceNumber)
	}
	if first.SSRC != second.SSRC {
		t.Fatalf("ssrc not stable: %d vs %d", first.SSRC, second.SSRC)
	}
}

// TestMediaSessionNoPayloadAliasingUnderQueueDepth guards against the read
// buffer in readLoop being reused across iterations: pion/rtp's Unmarshal
// sets pkt.Payload as a slice INTO the read buffer, not a copy. If that
// buffer is allocated once outside the loop and reused, a packet still
// sitting in m.in (queue depth > 0) has its payload silently overwritten by
// the next socket read. This sends two packets back-to-back before draining
// so both are queued, then asserts each ReadRTP() call still has its own
// distinct payload bytes.
func TestMediaSessionNoPayloadAliasingUnderQueueDepth(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	fs := dialUDP(t, m.localPort())
	defer fs.Close()

	pktA := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 1, Timestamp: 960, SSRC: 0x1234}, Payload: []byte{0xAA, 0xAA, 0xAA}}
	pktB := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 2, Timestamp: 1920, SSRC: 0x1234}, Payload: []byte{0xBB, 0xBB, 0xBB}}

	rawA, _ := pktA.Marshal()
	rawB, _ := pktB.Marshal()
	fs.Write(rawA)
	fs.Write(rawB)

	// Poll until both packets have been queued into m.in before reading any
	// of them, so the aliasing window (queue depth > 0) is actually hit.
	deadline := time.Now().Add(time.Second)
	for len(m.in) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for both packets to queue, got depth %d", len(m.in))
		}
		time.Sleep(time.Millisecond)
	}

	first, err := m.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(first.Payload, []byte{0xAA, 0xAA, 0xAA}) {
		t.Fatalf("first packet payload = % x, want AA AA AA (aliased by second read)", first.Payload)
	}
	if !bytes.Equal(second.Payload, []byte{0xBB, 0xBB, 0xBB}) {
		t.Fatalf("second packet payload = % x, want BB BB BB", second.Payload)
	}
}

// TestMediaSessionCloseDuringTrafficNoPanic drives readLoop's
// `case m.in <- pkt` send hard against a concurrent Close() to catch the
// send-on-closed-channel panic race: Close() must never close m.in itself
// (only doneC), otherwise a send racing the close can panic and take down
// the whole gateway process.
func TestMediaSessionCloseDuringTrafficNoPanic(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}

	fs := dialUDP(t, m.localPort())
	defer fs.Close()

	stop := make(chan struct{})
	sendDone := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(sendDone)
		opus := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 1, Timestamp: 960, SSRC: 0x1234},
			Payload: []byte{0xfc, 0x01, 0x02},
		}
		raw, _ := opus.Marshal()
		for i := 0; i < 500; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := fs.Write(raw); err != nil {
				return
			}
		}
	}()

	// Let a few packets flow before closing, so the race window is live.
	time.Sleep(2 * time.Millisecond)
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// select doesn't prefer doneC over a still-buffered m.in, so a packet
	// queued right before Close can legitimately win one more race. Drain
	// until the buffer (capacity 256) is exhausted and doneC is the only
	// ready case; if that never happens within a bounded time, the closed
	// path is broken.
	readErr := make(chan error, 1)
	go func() {
		for i := 0; i < 10000; i++ {
			if _, err := m.ReadRTP(); err != nil {
				readErr <- err
				return
			}
		}
		readErr <- nil
	}()

	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("ReadRTP never returned an error after Close (drained 10000 reads)")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadRTP did not return after Close (possible hang)")
	}

	close(stop)
	<-sendDone
	wg.Wait()
}

// FreeSWITCH running the leg's Opus below 48 kHz (maxplaybackrate) stamps its
// RTP on that rate's clock — 160 per 20 ms frame at 8 kHz. Opus RTP must run on
// 48 kHz (RFC 7587), and browsers play these packets as they arrive, so the
// session re-stamps them onto the 48 kHz clock.
func TestMediaSessionRestampsOpusOntoTheOpusClock(t *testing.T) {
	// fsStep is FreeSWITCH's timestamp step per 20 ms frame at that rate; 0 is a
	// full-band leg, already on the 48 kHz clock. Stamps start near the wrap.
	for _, tc := range []struct{ rate, fsStep int }{{8000, 160}, {16000, 320}, {0, 960}} {
		m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, tc.rate)
		if err != nil {
			t.Fatal(err)
		}
		fs := dialUDP(t, m.localPort())
		var stamps []uint32
		for i := 0; i < 3; i++ {
			ts := uint32(0xFFFFFF00) + uint32(i*tc.fsStep)
			pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: uint16(i), Timestamp: ts, SSRC: 1}, Payload: []byte{0xfc}}
			raw, _ := pkt.Marshal()
			fs.Write(raw)
			got, err := m.ReadRTP()
			if err != nil {
				t.Fatal(err)
			}
			stamps = append(stamps, got.Timestamp)
		}
		for i := 1; i < len(stamps); i++ {
			if d := stamps[i] - stamps[i-1]; d != 960 {
				t.Errorf("rate %d: timestamp stepped by %d, want 960 (stamps %v)", tc.rate, d, stamps)
			}
		}
		fs.Close()
		m.Close()
	}
}

// The carrier's ringback reaches an outbound leg's socket before anyone reads
// it (the room attaches the leg on answer). discardQueued drops that backlog so
// the room starts on live audio, not seconds of stale ringing played late.
func TestMediaSessionDiscardQueued(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.Opus, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	fs := dialUDP(t, m.localPort())
	defer fs.Close()

	send := func(seq uint16) {
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960, SSRC: 1}, Payload: []byte{0xfc}}
		raw, _ := pkt.Marshal()
		fs.Write(raw)
	}
	for seq := uint16(1); seq <= 50; seq++ { // ~1 s of early media
		send(seq)
	}
	deadline := time.Now().Add(time.Second)
	for len(m.in) < 50 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	m.discardQueued()
	send(100) // live audio after answer

	got, err := m.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	if got.SequenceNumber != 100 {
		t.Fatalf("first packet after answer is seq %d, want the live 100", got.SequenceNumber)
	}
}

// A G.711 leg passes the carrier's frames through on their own 8 kHz clock
// (no Opus re-stamp) and sends the room's frames as PT 8, stepping 160.
func TestMediaSessionG711(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.PCMA, 111, 101, 8000)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	fs, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	m.setRemote("127.0.0.1", fs.LocalAddr().(*net.UDPAddr).Port)

	in := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 8, SequenceNumber: 1, Timestamp: 160, SSRC: 1}, Payload: bytes.Repeat([]byte{0xD5}, 160)}
	raw, _ := in.Marshal()
	if _, err := fs.WriteToUDP(raw, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: m.localPort()}); err != nil {
		t.Fatal(err)
	}
	got, err := m.ReadRTP()
	if err != nil {
		t.Fatal(err)
	}
	if got.PayloadType != 8 || got.Timestamp != 160 || len(got.Payload) != 160 {
		t.Fatalf("inbound = PT %d ts %d len %d, want PT 8 ts 160 len 160", got.PayloadType, got.Timestamp, len(got.Payload))
	}

	var ts []uint32
	buf := make([]byte, 1500)
	for range 3 {
		if err := m.write(&rtp.Packet{Header: rtp.Header{PayloadType: 8}, Payload: make([]byte, 160)}); err != nil {
			t.Fatal(err)
		}
		_ = fs.SetReadDeadline(time.Now().Add(time.Second))
		n, err := fs.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		var out rtp.Packet
		if err := out.Unmarshal(buf[:n]); err != nil {
			t.Fatal(err)
		}
		if out.PayloadType != 8 {
			t.Fatalf("outbound PT = %d, want 8", out.PayloadType)
		}
		ts = append(ts, out.Timestamp)
	}
	if ts[1]-ts[0] != 160 || ts[2]-ts[1] != 160 {
		t.Fatalf("outbound timestamps %v, want steps of 160", ts)
	}
}

// Push mode: after PushTo the read loop hands audio straight to push (no copy
// goroutine), first delivering whatever was queued before, in order. DTMF
// still goes to its own channel.
func TestMediaSessionPushToForwardsDirectly(t *testing.T) {
	m, err := newMediaSession(room.ParticipantID("p1"), "127.0.0.1", 12000, 12100, room.PCMU, 111, 101, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	fs := dialUDP(t, m.localPort())
	defer fs.Close()
	send := func(seq uint16) {
		p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: seq, Timestamp: uint32(seq) * 160, SSRC: 0x1234}, Payload: []byte{byte(seq)}}
		raw, _ := p.Marshal()
		fs.Write(raw)
	}
	// Queued before the SFU attaches.
	for seq := uint16(1); seq <= 3; seq++ {
		send(seq)
	}
	time.Sleep(50 * time.Millisecond)

	var mu sync.Mutex
	var got []uint16
	m.PushTo(func(p *rtp.Packet) {
		mu.Lock()
		got = append(got, p.SequenceNumber)
		mu.Unlock()
	})
	for seq := uint16(4); seq <= 6; seq++ {
		send(seq)
	}
	te := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 101, SequenceNumber: 7, Timestamp: 1920, SSRC: 0x1234}, Payload: []byte{5, 0x8a, 0x00, 0xa0}}
	raw, _ := te.Marshal()
	fs.Write(raw)

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 6 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 6 {
		t.Fatalf("pushed %v, want sequence 1..6", got)
	}
	for i, seq := range got {
		if seq != uint16(i+1) {
			t.Fatalf("pushed %v, want 1..6 in order (queued packets first)", got)
		}
	}
	select {
	case d := <-m.dtmf():
		if d != "5" {
			t.Fatalf("dtmf = %q, want 5", d)
		}
	case <-time.After(time.Second):
		t.Fatal("DTMF not delivered in push mode")
	}
}
