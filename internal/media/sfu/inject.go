package sfu

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/shridarpatil/tring/internal/media/room"
)

// InjectSource publishes a NON-WebRTC participant into a room: a
// room.ParticipantSource (Opus RTP from outside WebRTC — the IVR prompt player
// in M8, the FreeSWITCH phone leg in Phase 2) appears as an ordinary
// publication, forwarded to every browser exactly like a browser publisher.
// The room can't tell the difference — that's the whole point of the seam.
//
// It runs a copy loop (src.ReadRTP → fan-out track + sinks) until the source
// errors/closes. cap is the source's codec (e.g. Opus 48k stereo); kind is
// derived from it. The returned ParticipantID is the source's id.
func (s *SFU) InjectSource(roomID room.RoomID, src room.ParticipantSource, cap webrtc.RTPCodecCapability) error {
	push, err := s.InjectPush(roomID, src.ID(), cap)
	if err != nil {
		return err
	}
	if ps, ok := src.(room.PushSource); ok {
		ps.PushTo(push) // it forwards from its own receive loop
		return nil
	}
	go func() {
		for {
			pkt, err := src.ReadRTP()
			if err != nil {
				s.log.Debug("injected source read ended", "participant", src.ID(), "err", err)
				return
			}
			push(pkt)
		}
	}()
	return nil
}

// InjectPush is InjectSource without the copy loop: it publishes pid into the
// room and returns the function that forwards one packet to every subscriber
// and sink. The caller paces it, which lets one goroutine feed many rooms (the
// shared hold-music stream) instead of one copy loop per room. push never
// mutates pkt, so the same packet may be pushed into several rooms. Tear down
// with RemoveSource.
func (s *SFU) InjectPush(roomID room.RoomID, pid room.ParticipantID, cap webrtc.RTPCodecCapability) (func(*rtp.Packet), error) {
	kind := webrtc.RTPCodecTypeAudio
	if isVideoMime(cap.MimeType) {
		kind = webrtc.RTPCodecTypeVideo
	}
	track, err := webrtc.NewTrackLocalStaticRTP(cap, "t-"+uuid.NewString(), string(pid))
	if err != nil {
		return nil, fmt.Errorf("inject track: %w", err)
	}

	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil {
		r = &sfuRoom{
			peers:    make(map[room.ParticipantID]*Peer),
			pubs:     make(map[room.ParticipantID]*publication),
			audience: make(map[room.ParticipantID]*audience),
		}
		s.rooms[roomID] = r
	}
	pub := r.pubs[pid]
	if pub == nil {
		pub = &publication{tracks: make(map[webrtc.RTPCodecType]*webrtc.TrackLocalStaticRTP)}
		r.pubs[pid] = pub
	}
	pub.tracks[kind] = track
	others := make([]*Peer, 0, len(r.peers))
	for opid, q := range r.peers {
		if opid != pid {
			others = append(others, q)
		}
	}
	// Ports (phone/WhatsApp legs) must hear injected sources too — the IVR voice
	// playing to a phone caller rides exactly this path.
	s.attachPortsLocked(r, pid, pub)
	s.mu.Unlock()

	s.log.Info("source injected", "room", roomID, "participant", pid, "codec", cap.MimeType)
	for _, q := range others {
		q.Negotiate() // subscribe existing peers to the injected source
	}
	return func(pkt *rtp.Packet) {
		// Ignored, as in onPublish's copy loop: one broken subscriber's error
		// must not stop the source reaching everyone else.
		_ = track.WriteRTP(pkt)
		teeSinks(pub, pid, pkt)
	}, nil
}

// RemoveSource tears down an injected source: drops its publication and removes
// its track from every subscriber (renegotiating them). Mirrors Leave for a
// participant that has publications but no Peer.
func (s *SFU) RemoveSource(roomID room.RoomID, pid room.ParticipantID) {
	s.Leave(roomID, pid)
}

// AddSink attaches a downstream consumer of a participant's RTP (recording, an
// STT tap, an IVR's ear). The publication is created if the participant hasn't
// published yet, so a sink can be attached before media starts.
func (s *SFU) AddSink(roomID room.RoomID, pid room.ParticipantID, sink room.TrackSink) {
	s.mu.Lock()
	r := s.rooms[roomID]
	if r == nil {
		r = &sfuRoom{
			peers:    make(map[room.ParticipantID]*Peer),
			pubs:     make(map[room.ParticipantID]*publication),
			audience: make(map[room.ParticipantID]*audience),
		}
		s.rooms[roomID] = r
	}
	pub := r.pubs[pid]
	if pub == nil {
		pub = &publication{tracks: make(map[webrtc.RTPCodecType]*webrtc.TrackLocalStaticRTP)}
		r.pubs[pid] = pub
	}
	// Answering arms the recorder and attaches the agent's sink. Request fresh
	// keyframes from both sides so cameras already running before answer can
	// start a decodable capture at the same recording boundary.
	var keyframes []func()
	if _, ok := sink.(room.VideoSink); ok {
		for _, publication := range r.pubs {
			if request := s.keyframe[publication.tracks[webrtc.RTPCodecTypeVideo]]; request != nil {
				keyframes = append(keyframes, request)
			}
		}
	}
	s.mu.Unlock()
	pub.addSink(sink)
	for _, request := range keyframes {
		request()
	}
}

// addSink appends a sink, swapping the atomic slice so the copy loop sees it
// without locking.
func (p *publication) addSink(sink room.TrackSink) {
	for {
		old := p.sinks.Load()
		var next []room.TrackSink
		if old != nil {
			next = append(next, *old...)
		}
		next = append(next, sink)
		if p.sinks.CompareAndSwap(old, &next) {
			return
		}
	}
}

// addSinkOnce is addSink unless sink is already attached (a port must never get
// a publisher's packets twice). Reports whether it added.
func (p *publication) addSinkOnce(sink room.TrackSink) bool {
	for {
		old := p.sinks.Load()
		var next []room.TrackSink
		if old != nil {
			for _, sk := range *old {
				if sk == sink {
					return false
				}
			}
			next = append(next, *old...)
		}
		next = append(next, sink)
		if p.sinks.CompareAndSwap(old, &next) {
			return true
		}
	}
}

// removeSink detaches a sink (the CAS mirror of addSink). Reports whether it was
// attached. The copy loop may still hand it one in-flight packet.
func (p *publication) removeSink(sink room.TrackSink) bool {
	for {
		old := p.sinks.Load()
		if old == nil {
			return false
		}
		next := make([]room.TrackSink, 0, len(*old))
		for _, sk := range *old {
			if sk != sink {
				next = append(next, sk)
			}
		}
		if len(next) == len(*old) {
			return false
		}
		if p.sinks.CompareAndSwap(old, &next) {
			return true
		}
	}
}

// teeSinks forwards a packet to every sink attached to a publication (no-op if
// none). Called from the hot copy loop, so it only does an atomic load.
func teeSinks(pub *publication, pid room.ParticipantID, pkt *rtp.Packet) {
	if sp := pub.sinks.Load(); sp != nil {
		for _, sk := range *sp {
			_ = sk.WriteRTP(pid, pkt)
		}
	}
}

// teeVideoSinks copies a video packet to the publication's video sinks and
// reports whether any of them needs a keyframe from the publisher.
func teeVideoSinks(pub *publication, pid room.ParticipantID, stream, codec string, pkt *rtp.Packet) (needKeyframe bool) {
	if sp := pub.sinks.Load(); sp != nil {
		for _, sink := range *sp {
			if video, ok := sink.(room.VideoSink); ok {
				if need, _ := video.WriteVideoRTP(pid, stream, codec, pkt); need {
					needKeyframe = true
				}
			}
		}
	}
	return needKeyframe
}

func endVideoSinks(pub *publication, pid room.ParticipantID, stream string) {
	if pub == nil || stream == "" {
		return
	}
	if sp := pub.sinks.Load(); sp != nil {
		for _, sink := range *sp {
			if video, ok := sink.(room.VideoSink); ok {
				video.EndVideo(pid, stream)
			}
		}
	}
}

func isVideoMime(mime string) bool {
	return mime == webrtc.MimeTypeVP8 || mime == webrtc.MimeTypeVP9 || mime == webrtc.MimeTypeH264 || mime == webrtc.MimeTypeAV1
}
