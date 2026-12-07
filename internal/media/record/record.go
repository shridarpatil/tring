// Package record captures a call's media to disk: each participant's audio RTP
// is written losslessly to its own file (no transcode) — Ogg/Opus, or an
// A-law/µ-law WAV for a phone room's G.711 (wav.go) — and the per-leg
// files are merged into one stereo recording (agent left, customer right) at
// finalize (MergeStereo).
//
// A Recorder implements room.TrackSink. Attach it to the participants to record
// via SFU.AddSink(room, pid, rec); it demuxes by participant id. This is the ONE
// recorder for every call type (web / WhatsApp / phone-as-pion-leg) — the
// orchestrator owns when to start/stop and the resulting CDR reference. See
// docs/content/architecture/overview.md (Phase 1).
package record

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"

	"github.com/shridarpatil/tring/internal/media/room"
)

// opusRate / opusChannels are the WebRTC Opus parameters the SFU forwards. They
// go in the Ogg/Opus header; the RTP payload is written untouched, so the file
// is a lossless capture of exactly what flowed (no decode/re-encode).
const (
	opusRate     = 48000
	opusChannels = 2
)

// Recording caps. Every byte here comes from a caller's RTP, and a modified
// client can send far beyond normal bitrates, or toggle video to create a new
// segment each time (each segment adds a decode/overlay chain to the composite
// ffmpeg run). Past a cap the recording keeps what it has and drops the rest;
// the call itself is unaffected.
const (
	// maxAudioBytes per leg: Opus tops out at 510 kbps, ~0.9 GiB over 4 h.
	maxAudioBytes = 1 << 30
	// maxVideoBytes across all video in one recording: ~4 h of 2 Mbps.
	maxVideoBytes = 4 << 30
	// maxVideoSegments per recording: camera/screen on-off intervals.
	maxVideoSegments = 32
)

// Track is one recorded participant leg.
type Track struct {
	PID    room.ParticipantID
	Role   string        // "agent" / "customer" / … — drives the stereo channel mapping
	Path   string        // <dir>/<callID>-<pid>.ogg|.wav (unique per participant, not per role)
	Offset time.Duration // when this leg's first packet landed, relative to Arm — so a
	// later-joining agent (transfer) is placed at its real position on the customer
	// timeline instead of at t=0. ~0 for the caller and the first agent.
}

// Recorder writes each participant's audio RTP to its own file. Its WriteRTP
// is safe to call from the SFU copy loops (one goroutine per publisher).
type Recorder struct {
	dir    string
	callID string

	mu         sync.Mutex
	roles      map[room.ParticipantID]string
	writers    map[room.ParticipantID]legWriter
	paths      map[room.ParticipantID]string
	offsets    map[room.ParticipantID]time.Duration // first-packet offset from armedAt
	armed      bool
	armedAt    time.Time
	closed     bool
	closedAt   time.Time
	videos     map[string]*videoCapture
	endedVideo map[string]bool
	videoAsked map[string]time.Time // last keyframe request per video stream
	audioBytes map[room.ParticipantID]int64
	videoBytes int64
	videoFull  bool // a video cap was hit: no further video is recorded

	// caps, from the max* consts (fields so tests can lower them)
	capAudioBytes, capVideoBytes int64
	capVideoSegments             int
}

// legWriter is one participant's audio file: *oggwriter.OggWriter or *wavWriter.
type legWriter interface {
	WriteRTP(*rtp.Packet) error
	Close() error
}

// New builds a recorder that writes <dir>/<callID>-<pid>.ogg (or .wav) per
// participant.
func New(dir, callID string) *Recorder {
	return &Recorder{
		dir:        dir,
		callID:     callID,
		roles:      map[room.ParticipantID]string{},
		writers:    map[room.ParticipantID]legWriter{},
		paths:      map[room.ParticipantID]string{},
		offsets:    map[room.ParticipantID]time.Duration{},
		videos:     map[string]*videoCapture{},
		endedVideo: map[string]bool{},
		videoAsked: map[string]time.Time{},
		audioBytes: map[room.ParticipantID]int64{},

		capAudioBytes:    maxAudioBytes,
		capVideoBytes:    maxVideoBytes,
		capVideoSegments: maxVideoSegments,
	}
}

// Label sets a participant's role (used for the file name + stereo mapping). Set
// it before media flows; an unlabelled participant falls back to its id.
func (r *Recorder) Label(pid room.ParticipantID, role string) {
	r.mu.Lock()
	r.roles[pid] = role
	r.mu.Unlock()
}

// Arm starts capture. Until it's called, WriteRTP drops every packet, so a
// recorder attached to the caller's leg at call start records NOTHING during the
// pre-answer phase (IVR menus, ringing, queue hold). callcdr arms the recorder
// when an agent answers — so the recording begins at answer, and both legs share
// one timeline. Idempotent.
func (r *Recorder) Arm() {
	r.mu.Lock()
	if !r.armed {
		r.armed = true
		r.armedAt = time.Now()
	}
	r.mu.Unlock()
}

// WriteRTP implements room.TrackSink: it lazily opens the participant's writer
// (by the first packet's codec — a room carries one) and appends the packet. Packets before Arm (pre-answer) and after Close
// are dropped.
func (r *Recorder) WriteRTP(pid room.ParticipantID, pkt *rtp.Packet) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !r.armed {
		return nil
	}
	if r.audioBytes[pid]+int64(len(pkt.Payload)) > r.capAudioBytes {
		return nil // leg is at its cap: keep what's recorded
	}
	w := r.writers[pid]
	if w == nil {
		if err := os.MkdirAll(r.dir, 0o755); err != nil {
			return err
		}
		codec := room.CodecForPayloadType(pkt.PayloadType)
		path := filepath.Join(r.dir, r.fileName(pid, codec))
		var nw legWriter
		var err error
		if codec.G711() {
			nw, err = newWAVWriter(path, codec)
		} else {
			nw, err = newOggWriter(path)
		}
		if err != nil {
			return err
		}
		w, r.writers[pid], r.paths[pid] = nw, nw, path
		// Record where this leg begins relative to the recording start, so a leg that
		// joins mid-call (an agent answering a transfer) is placed at its real time on
		// the merged timeline. Clamp negative skew to 0.
		if off := time.Since(r.armedAt); off > 0 {
			r.offsets[pid] = off
		}
	}
	r.audioBytes[pid] += int64(len(pkt.Payload))
	return w.WriteRTP(pkt)
}

// Close flushes and closes every participant writer. Idempotent.
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.closedAt = time.Now()
	var firstErr error
	for _, v := range r.videos {
		if v.end.IsZero() {
			v.end = r.closedAt
		}
		if err := v.writer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, w := range r.writers {
		if err := w.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Tracks returns the recorded legs (after writes have started). Order is
// unspecified; callers select by Role.
func (r *Recorder) Tracks() []Track {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Track, 0, len(r.paths))
	for pid, path := range r.paths {
		out = append(out, Track{PID: pid, Role: r.roleOf(pid), Path: path, Offset: r.offsets[pid]})
	}
	return out
}

// fileName keys the per-leg file on the PARTICIPANT id, not the role: a call that
// passes through more than one agent (a blind transfer) has two legs with role
// "agent", and a role-keyed name would make the second overwrite the first — the
// bug that left only the last agent in the recording. The role still drives the
// stereo channel mapping (via Track.Role), it just no longer names the file.
func (r *Recorder) fileName(pid room.ParticipantID, c room.Codec) string {
	ext := "ogg"
	if c.G711() {
		ext = "wav"
	}
	return fmt.Sprintf("%s-%s.%s", r.callID, sanitize(string(pid)), ext)
}

// roleOf must be called with r.mu held.
func (r *Recorder) roleOf(pid room.ParticipantID) string {
	if role := r.roles[pid]; role != "" {
		return role
	}
	return string(pid)
}

func sanitize(s string) string {
	return strings.Map(func(rn rune) rune {
		switch {
		case rn >= 'a' && rn <= 'z', rn >= 'A' && rn <= 'Z', rn >= '0' && rn <= '9', rn == '-', rn == '_':
			return rn
		default:
			return '_'
		}
	}, s)
}

var _ room.TrackSink = (*Recorder)(nil)

// newOggWriter is oggwriter.New behind a write buffer (oggFile), so a web
// leg's Opus pages don't each cost a write(2).
func newOggWriter(path string) (*oggwriter.OggWriter, error) {
	of, err := newOggFile(path)
	if err != nil {
		return nil, err
	}
	w, err := oggwriter.NewWith(of, opusRate, opusChannels)
	if err != nil {
		_ = of.Close()
		return nil, err
	}
	return w, nil
}
