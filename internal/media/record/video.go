package record

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media/ivfwriter"

	"github.com/shridarpatil/tring/internal/media/room"
)

// VideoTrack is one continuous camera/screen interval, on the recording's
// answer-relative timeline. Turning video off/on creates separate intervals.
type VideoTrack struct {
	PID              room.ParticipantID
	Role, Path       string
	Offset, Duration time.Duration
}

// Reordering limits. A packet that arrives ahead of a missing one is held
// until the gap fills, or until this many packets or this much time has passed;
// then the missing packet is treated as lost. Short, because the SFU does not
// ask for retransmissions: a gap that is not plain reordering never fills.
const (
	videoReorderPackets = 32
	videoReorderWait    = 100 * time.Millisecond
	// maxVideoFramePackets bounds one frame held in memory before it is written;
	// a sender that never ends a frame cannot grow it without limit.
	maxVideoFramePackets = 4096
	// videoKeyframeAskEvery spaces keyframe requests while a capture waits.
	videoKeyframeAskEvery = 500 * time.Millisecond
)

type heldVideoPacket struct {
	pkt     *rtp.Packet
	arrived time.Time
}

type videoCapture struct {
	pid        room.ParticipantID
	codec      string
	path       string
	writer     *ivfwriter.IVFWriter
	start, end time.Time
	frames     int

	// RTP arrives over UDP: packets can be lost or out of order, and VP8/VP9
	// predict each picture from the one before. A frame missing a packet decodes
	// to garbage, and so does every frame after it until a keyframe. So packets
	// are put back in sequence (next, pending), a frame is written only once all
	// of it has arrived (frame), and after a loss nothing is written until the
	// next keyframe (needKey).
	next     uint16
	pending  map[uint16]heldVideoPacket
	gapSince time.Time
	frame    []*rtp.Packet
	frameRTP uint32
	framePTS uint32
	lastPTS  uint32
	needKey  bool
}

func videoKeyframe(codec string, pkt *rtp.Packet) bool {
	switch codec {
	case "video/VP8":
		p := codecs.VP8Packet{}
		_, err := p.Unmarshal(pkt.Payload)
		return err == nil && p.S == 1 && p.PID == 0 && len(p.Payload) > 0 && p.Payload[0]&1 == 0
	case "video/VP9":
		p := codecs.VP9Packet{}
		_, err := p.Unmarshal(pkt.Payload)
		return err == nil && p.B && !p.P
	}
	return false
}

// videoFrameStart reports whether pkt is the first packet of a frame.
func videoFrameStart(codec string, pkt *rtp.Packet) bool {
	switch codec {
	case "video/VP8":
		p := codecs.VP8Packet{}
		_, err := p.Unmarshal(pkt.Payload)
		return err == nil && p.S == 1 && p.PID == 0
	case "video/VP9":
		p := codecs.VP9Packet{}
		_, err := p.Unmarshal(pkt.Payload)
		return err == nil && p.B
	}
	return false
}

// WriteVideoRTP records one video packet. needKeyframe asks the caller to
// request a keyframe from the publisher: the capture has not started yet, or a
// packet was lost and nothing more can be recorded until one arrives.
func (r *Recorder) WriteVideoRTP(pid room.ParticipantID, stream, codec string, pkt *rtp.Packet) (needKeyframe bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !r.armed || r.endedVideo[stream] || r.videoFull {
		return false, nil
	}
	if codec != "video/VP8" && codec != "video/VP9" {
		return false, fmt.Errorf("unsupported video recording codec %q", codec)
	}
	// A packet with no RTP payload is padding (bandwidth probing). It carries no
	// picture but does use a sequence number, so it still goes through ordering.
	padding := len(pkt.Payload) == 0
	// IVFWriter indexes VP8 Payload[0] after depacketization. An empty frame
	// must never reach it, including after a valid capture has already started.
	if !padding {
		if codec == "video/VP8" {
			p := codecs.VP8Packet{}
			if _, err := p.Unmarshal(pkt.Payload); err != nil || len(p.Payload) == 0 {
				return false, fmt.Errorf("invalid VP8 recording packet")
			}
		} else {
			p := codecs.VP9Packet{}
			if _, err := p.Unmarshal(pkt.Payload); err != nil || len(p.Payload) == 0 {
				return false, fmt.Errorf("invalid VP9 recording packet")
			}
		}
	}
	now := time.Now()
	v := r.videos[stream]
	if v == nil {
		// Start at a keyframe; an already-running camera can join the recording
		// only once its picture can be decoded independently.
		if padding || !videoKeyframe(codec, pkt) {
			return r.askKeyframe(stream, now), nil
		}
		if len(r.videos) >= r.capVideoSegments {
			r.stopVideo()
			return false, nil
		}
		if err := os.MkdirAll(r.dir, 0755); err != nil {
			return false, err
		}
		path := filepath.Join(r.dir, fmt.Sprintf("%s-%s-%s.ivf", r.callID, sanitize(string(pid)), uuid.NewString()))
		// Buffered: unbuffered, every RTP packet of a camera or screen share
		// was its own write(2). bufferedFile flushes before ivfwriter's Close
		// seeks back to patch the frame count.
		bf, err := newBufferedFile(path, videoBufSize)
		if err != nil {
			return false, err
		}
		writer, err := ivfwriter.NewWith(bf, ivfwriter.WithCodec(codec), ivfwriter.WithFrameRate(1, 90000), ivfwriter.WithDirectPTS())
		if err != nil {
			_ = bf.Close()
			return false, err
		}
		v = &videoCapture{pid: pid, codec: codec, path: path, writer: writer, start: now, next: pkt.SequenceNumber, pending: map[uint16]heldVideoPacket{}}
		r.videos[stream] = v
	}
	if r.videoBytes += int64(len(pkt.Payload)); r.videoBytes > r.capVideoBytes {
		r.stopVideo()
		return false, nil
	}
	if err := v.order(pkt, now); err != nil {
		return false, err
	}
	if v.needKey {
		return r.askKeyframe(stream, now), nil
	}
	return false, nil
}

// askKeyframe rate-limits keyframe requests per stream. r.mu held.
func (r *Recorder) askKeyframe(stream string, now time.Time) bool {
	if last, ok := r.videoAsked[stream]; ok && now.Sub(last) < videoKeyframeAskEvery {
		return false
	}
	r.videoAsked[stream] = now
	return true
}

// order feeds packets to accept in sequence-number order, holding the ones
// that arrive early and giving up on a missing one once a limit is passed.
func (v *videoCapture) order(pkt *rtp.Packet, now time.Time) error {
	switch d := int16(pkt.SequenceNumber - v.next); {
	case d < 0:
		return nil // duplicate, or later than the wait allows
	case d > 0:
		if len(v.pending) == 0 {
			v.gapSince = now
		}
		v.pending[pkt.SequenceNumber] = heldVideoPacket{pkt: pkt.Clone(), arrived: now}
		if len(v.pending) <= videoReorderPackets && now.Sub(v.gapSince) <= videoReorderWait {
			return nil
		}
		// Lost: skip ahead to the oldest held packet.
		oldest, first := uint16(0), true
		for seq := range v.pending {
			if first || int16(seq-oldest) < 0 {
				oldest, first = seq, false
			}
		}
		v.next = oldest
		v.frame = v.frame[:0]
		v.needKey = true
	default:
		if err := v.accept(pkt, now); err != nil {
			return err
		}
		v.next++
	}
	for {
		held, ok := v.pending[v.next]
		if !ok {
			break
		}
		delete(v.pending, v.next)
		if err := v.accept(held.pkt, held.arrived); err != nil {
			return err
		}
		v.next++
	}
	if len(v.pending) > 0 {
		v.gapSince = now // what is still held waits on a later gap
	}
	return nil
}

// accept takes the next packet in sequence and writes its frame once the last
// packet of that frame is in.
func (v *videoCapture) accept(pkt *rtp.Packet, arrived time.Time) error {
	if len(pkt.Payload) == 0 {
		return nil
	}
	newFrame := len(v.frame) == 0 || pkt.Timestamp != v.frameRTP
	if newFrame && len(v.frame) > 0 {
		// The previous frame never ended.
		v.frame = v.frame[:0]
		v.needKey = true
	}
	if v.needKey {
		if !newFrame || !videoKeyframe(v.codec, pkt) {
			return nil
		}
		v.needKey = false
	}
	if newFrame {
		if !videoFrameStart(v.codec, pkt) {
			v.needKey = true
			return nil
		}
		// Each frame uses its arrival time relative to the capture, keeping both
		// cameras aligned with audio even if sender RTP clocks restart on reconnect.
		v.frameRTP = pkt.Timestamp
		v.framePTS = uint32(arrived.Sub(v.start).Nanoseconds() * 90000 / int64(time.Second))
		if v.frames > 0 && v.framePTS <= v.lastPTS {
			v.framePTS = v.lastPTS + 1
		}
	}
	if len(v.frame) >= maxVideoFramePackets {
		v.frame = v.frame[:0]
		v.needKey = true
		return nil
	}
	v.frame = append(v.frame, pkt)
	if !pkt.Marker {
		return nil
	}
	for _, p := range v.frame {
		out := *p
		out.Timestamp = v.framePTS
		if err := v.writer.WriteRTP(&out); err != nil {
			v.frame = v.frame[:0]
			return err
		}
	}
	v.frame = v.frame[:0]
	v.lastPTS = v.framePTS
	v.frames++
	return nil
}

// stopVideo ends video recording for the rest of the call after a cap is hit:
// open captures are closed at now and kept, new ones are refused. r.mu held.
func (r *Recorder) stopVideo() {
	r.videoFull = true
	now := time.Now()
	for _, v := range r.videos {
		if v.end.IsZero() {
			v.end = now
			_ = v.writer.Close()
		}
	}
}

func (r *Recorder) EndVideo(_ room.ParticipantID, stream string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endedVideo[stream] = true
	if v := r.videos[stream]; v != nil && v.end.IsZero() {
		v.end = time.Now()
		_ = v.writer.Close()
	}
}

func (r *Recorder) VideoTracks() []VideoTrack {
	r.mu.Lock()
	defer r.mu.Unlock()
	var tracks []VideoTrack
	for _, v := range r.videos {
		if v.frames == 0 {
			continue
		}
		end := v.end
		if end.IsZero() {
			end = time.Now()
		}
		tracks = append(tracks, VideoTrack{PID: v.pid, Role: r.roleOf(v.pid), Path: v.path, Offset: v.start.Sub(r.armedAt), Duration: end.Sub(v.start)})
	}
	sort.Slice(tracks, func(i, j int) bool { return tracks[i].Offset < tracks[j].Offset })
	return tracks
}

func (r *Recorder) Duration() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.armed {
		return 0
	}
	end := r.closedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(r.armedAt)
}

var _ room.VideoSink = (*Recorder)(nil)
