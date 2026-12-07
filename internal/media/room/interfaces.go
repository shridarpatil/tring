package room

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/pion/rtp"
)

// The extension interfaces below are the seams that keep every channel's
// participants indistinguishable to the room. The core defines them and stays
// free of any channel-specific concept (FreeSWITCH/SIP, WhatsApp, WebRTC) — that
// is what lets each channel be a swappable Plug adapter. See
// docs/superpowers/specs/2026-06-24-plug-architecture-design.md.

// ParticipantID identifies a participant within its room. Stable across a
// transport drop + reattach, so the slot (and the peer's subscription to it)
// survives a refresh.
type ParticipantID string

// RoomID identifies a call/room.
type RoomID string

// CallID identifies a channel-side call leg (Plug scope), distinct from the
// room-side ParticipantID it maps to.
type CallID string

// TrackSink receives a participant's RTP for a downstream consumer — call
// recording and the Sarvam STT tap (Phase 3) implement it. The room tees each
// publisher's packets to any attached sinks; a sink never affects forwarding.
type TrackSink interface {
	WriteRTP(p ParticipantID, pkt *rtp.Packet) error
	Close() error
}

// VideoSink optionally receives video separately from an audio TrackSink.
// stream identifies one publication lifetime; EndVideo excludes late packets
// after camera-off and preserves the gap before the next publication.
// needKeyframe asks the forwarder to request a keyframe from the publisher: the
// sink cannot use the stream until one arrives (it joined mid-stream, or lost a
// packet). The sink rate-limits this itself.
type VideoSink interface {
	WriteVideoRTP(p ParticipantID, stream, codec string, pkt *rtp.Packet) (needKeyframe bool, err error)
	EndVideo(p ParticipantID, stream string)
}

// ParticipantSource injects a participant whose media originates OUTSIDE WebRTC.
// The IVR prompt player and a channel's phone/PSTN leg both implement it: they
// appear in the room as ordinary participants publishing the room's Codec (Opus,
// or G.711 in a phone room). The media plane never transcodes: a source yields
// frames already in the room's codec.
type ParticipantSource interface {
	ID() ParticipantID
	ReadRTP() (*rtp.Packet, error)
	Close() error
}

// PushSource is a ParticipantSource that can hand each packet straight to the
// room from its own receive loop, instead of being drained by a copy goroutine
// calling ReadRTP: one goroutine hop and wake-up less per packet. The media
// plane calls PushTo once when it publishes the source; from then on the
// source calls push for every audio packet (never concurrently), in order, and
// ReadRTP is no longer used. push never mutates the packet.
type PushSource interface {
	ParticipantSource
	PushTo(push func(*rtp.Packet))
}

// Supervisor is a participant that subscribes to a room's tracks WITHOUT
// publishing — the basis for barge/whisper (Phase 4).
type Supervisor interface {
	Subscribe(room RoomID) error
}

// InboundCall is the notification a Plug raises for an incoming PSTN call
// before it becomes a room participant.
type InboundCall struct {
	CallID CallID
	From   string // caller line identity (E.164)
	To     string // dialed number (the DID — resolves the tenant + IVR flow)
	// Pulled is the queued call this gateway pulled and asked to be sent
	// (the inbound queue, internal/inq): its FreeSWITCH UUID. "" for a call
	// FreeSWITCH bridged straight here.
	Pulled string
}

// MissedCall is an inbound call that ended before it was answered here: the
// caller hung up while it waited for a gateway (the inbound queue), or before
// the plug could answer. It was never a room, so its record is written closed.
type MissedCall struct {
	Tenant     uuid.UUID
	LegID      string    // the carrier leg's id at the plug (FreeSWITCH UUID): one record per leg
	From, To   string    // caller and dialled number
	Source     string    // 'phone' | 'whatsapp'
	StartedAt  time.Time // when it started ringing
	EndedAt    time.Time // when the caller hung up
	EndWebhook uuid.UUID // the flow's "Call events" webhook; uuid.Nil = none
}

// Leg is one ANSWERED call's media + events, ready to plug into a room
// (sfu.AttachPort): the caller's audio enters as Source, the room's audio goes
// back via Write, keypresses arrive on DTMF, and Done closes when the far side
// hangs up. Codec is what Source yields and Write expects; it must match the
// room the leg is attached to (the media plane never transcodes).
type Leg struct {
	Codec  Codec
	Source ParticipantSource
	Write  func(pkt *rtp.Packet) error
	DTMF   <-chan string
	Done   <-chan struct{}
}

// Plug is the control contract for a voice channel — THE PLUG. FreeSWITCH is the
// first adapter, never a dependency: all channel-specific code lives in one
// adapter package that nothing in internal/media imports. Web and WhatsApp
// implement the same contract. Adding a channel = writing a sibling adapter,
// never touching the core.
type Plug interface {
	// OnInbound registers the single consumer for incoming calls. The consumer
	// must Answer or Reject promptly (the plug times the call out otherwise).
	OnInbound(func(InboundCall))
	Answer(id CallID) (*Leg, error)
	Reject(id CallID) error
	Hangup(id CallID) error
}

// OriginateRequest describes an outbound call the media plane asks a channel to
// place. Trunks is an ordered preference list (the plug/edge tries them in
// order or hands the whole set to the edge for failover).
type OriginateRequest struct {
	To       string   // E.164 destination
	CallerID string   // presented caller line (an allocated DID)
	Trunks   []string // ordered provider/gateway names
	// Codec is the audio codec to negotiate for the leg: the room's, so the
	// answered leg plugs into it without a transcode.
	Codec Codec
	// CarrierCodec is the codec Trunks[0] leads its carrier leg with, as the
	// carrier side names it (AMR, G729); "" = G.711. The carrier side
	// transcodes it to Codec.
	CarrierCodec string
}

// Progress is an outbound call's pre-answer state, reported on the Originate
// callback so the caller (an agent) hears ringback.
type Progress struct {
	State string // "ringing" | "early_media"
}

// Originator is the outbound half of a voice channel — optional; a channel may
// implement Plug (inbound), Originator (outbound), or both. The FreeSWITCH plug
// implements both. Originate blocks until the call is answered (returns a Leg),
// fails, or ctx is cancelled; ring/early-media progress arrives on onProgress.
type Originator interface {
	Originate(ctx context.Context, req OriginateRequest, onProgress func(Progress)) (*Leg, error)
}
