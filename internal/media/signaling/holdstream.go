package signaling

import (
	"sync"
	"time"

	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/media/room"
)

// holdStreams plays each hold-music clip ONCE, like FreeSWITCH's local_stream:
// one paced loop per clip and codec, and every room on hold with that clip
// tunes in wherever the music is. A per-room player meant one 20 ms timer and
// copy loop per held caller (~15k wake-ups/s at 300 queued, most of the
// gateway's scheduler cost); a shared stream wakes once per tick and pushes
// the same packet into each room (sfu.InjectPush), whose phone-leg port
// re-stamps it onto that caller's own RTP stream. It lives in the gateway, not
// the SIP edge, so the edge stays replaceable.
//
// The zero value is ready to use.
type holdStreams struct {
	frameDur time.Duration // 0 = 20 ms; tests shorten it

	mu      sync.Mutex
	streams map[holdKey]*holdStream
}

// holdKey is one clip as decoded for one room codec.
type holdKey struct {
	file  string
	codec room.Codec
}

type holdStream struct {
	frames [][]byte
	codec  room.Codec
	stop   chan struct{}

	mu   sync.Mutex
	subs map[room.ParticipantID]func(*rtp.Packet)
}

// subscribe adds a room's hold source (pid, fed through push) to key's stream,
// starting the stream for its first listener. The returned func unsubscribes
// (idempotent) and stops the stream when the last listener leaves. An empty
// clip plays nothing.
func (h *holdStreams) subscribe(key holdKey, frames [][]byte, pid room.ParticipantID, push func(*rtp.Packet)) func() {
	if len(frames) == 0 {
		return func() {}
	}
	h.mu.Lock()
	if h.streams == nil {
		h.streams = map[holdKey]*holdStream{}
	}
	st := h.streams[key]
	if st == nil {
		st = &holdStream{frames: frames, codec: key.codec, stop: make(chan struct{}), subs: map[room.ParticipantID]func(*rtp.Packet){}}
		h.streams[key] = st
		go st.run(h.tick())
	}
	st.mu.Lock()
	st.subs[pid] = push
	st.mu.Unlock()
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			st.mu.Lock()
			delete(st.subs, pid)
			last := len(st.subs) == 0
			st.mu.Unlock()
			// h.mu orders this against subscribe: a stream is never found in
			// the map after its last listener stopped it.
			if last && h.streams[key] == st {
				delete(h.streams, key)
				close(st.stop)
			}
		})
	}
}

func (h *holdStreams) tick() time.Duration {
	if h.frameDur > 0 {
		return h.frameDur
	}
	return 20 * time.Millisecond
}

// running is the number of live streams (for tests).
func (h *holdStreams) running() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

// run loops the clip in real time, pushing each frame to every listener. One
// packet per tick is shared by all rooms: push never mutates it.
func (st *holdStream) run(every time.Duration) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	var (
		seq  uint16
		ts   uint32
		i    int
		subs []func(*rtp.Packet)
	)
	for {
		select {
		case <-st.stop:
			return
		case <-tk.C:
		}
		pkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: st.codec.PayloadType(), SequenceNumber: seq, Timestamp: ts},
			Payload: st.frames[i],
		}
		seq++
		ts += uint32(st.codec.FrameSamples())
		i = (i + 1) % len(st.frames)

		st.mu.Lock()
		subs = subs[:0]
		for _, push := range st.subs {
			subs = append(subs, push)
		}
		st.mu.Unlock()
		for _, push := range subs {
			push(pkt)
		}
	}
}
