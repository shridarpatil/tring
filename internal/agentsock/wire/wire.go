// Package wire is the /rtc WebSocket wire contract: the one JSON envelope
// (Msg) and the message type names every /rtc socket speaks, presence
// sockets (internal/agentsock) and call sockets (internal/media/signaling)
// alike. The browser SDK mirrors it field for field (sdk/js/src/rtc-protocol.ts);
// signaling's TestWireContractFrozen pins it.
package wire

import "encoding/json"

// Wire protocol for the /rtc WebSocket. One JSON envelope type carries every
// message; unused fields are omitted. The SFU is the sole offerer, so the
// directions are:
//
//	client → server:  join, answer, ice, bye
//	server → client:  joined, offer, ice, peer-joined, peer-state, peer-left, error
//
// Trickle ICE rides `ice` in both directions. Session resumption: the client
// stores session_token from `joined` and re-sends it in a later `join`.
const (
	// client → server
	MsgJoin      = "join"           // {room, name, session_token?, flow_id?}
	MsgRegister  = "register"       // agent presence: this socket is an available agent
	MsgAnswer    = "answer"         // {sdp} — answer to a server offer
	MsgICE       = "ice"            // {candidate}
	MsgPublish   = "publish"        // {kind} — ask the server to invite an extra track (screen-share video)
	MsgUnpublish = "unpublish"      // {kind} — stop publishing that track
	MsgDTMF      = "dtmf"           // {digit} — a caller keypress, routed to the room's IVR
	MsgHold      = "hold"           // agent: put the other party on hold (they hear MOH)
	MsgResume    = "resume"         // agent: take the other party off hold
	MsgTransfer  = "transfer"       // agent: re-route the call — {to_team | to_sip}
	MsgDecline   = "decline"        // agent: reject a ring so the router advances to the next agent NOW — {room}
	MsgSupervise = "supervise-mode" // supervisor → server: switch mode — {mode: monitor|whisper|barge}
	MsgPing      = "ping"           // keepalive: a no-op frame that resets the socket read deadline
	MsgBye       = "bye"
	MsgDial      = "dial" // agent: originate an outbound PSTN call into this room — {to}

	// server → client
	MsgJoined         = "joined"          // {participant_id, session_token, ice_servers}
	MsgOffer          = "offer"           // {sdp}
	MsgPeerJoined     = "peer-joined"     // {participant_id, name}
	MsgPeerState      = "peer-state"      // {participant_id, state}
	MsgPeerLeft       = "peer-left"       // {participant_id}
	MsgIncoming       = "incoming"        // s→agent: a call is ringing — {room, from, auto, phone}
	MsgCancelRing     = "incoming-cancel" // s→agent: withdraw a ring (advanced to next agent / someone answered) — {room}
	MsgReady          = "ready"           // s→agent: presence registered
	MsgAvailability   = "availability"    // s→agent: backend Away/Break toggle — {available}; sent after ready and on every change
	MsgEnded          = "ended"           // s→client: the call is over (terminal — don't reconnect)
	MsgError          = "error"           // {reason}
	MsgTransferOK     = "transfer-ok"     // s→agent: transfer ringing; this leg waits, cut off, until answered (→ ended) or not (→ transfer-failed)
	MsgTransferFailed = "transfer-failed" // s→agent: transfer refused or not answered ("no answer") — {reason}; agent keeps the call
	MsgSupervisor     = "supervisor"      // s→agent: a supervisor is present — {present, mode, name}
	MsgRinging        = "ringing"         // s→agent: the outbound PSTN call is ringing (pre-answer progress)
	MsgAnswered       = "answered"        // s→caller: the other party accepted (web agent / click-to-call customer)
	MsgResumeCall     = "resume-call"     // s→agent presence: a call is holding your dropped slot (page refresh) — {room, phone, auto}; join it to resume
	MsgSuperseded     = "superseded"      // s→agent presence: another tab/device took over this agent's ringing; don't reconnect — a socket kept open gets `ready` again if that one closes
	MsgWrapUp         = "wrap-up"         // s→agent presence: the answered call ended; wrap it up until ends_at — {call_id, ends_at, require_disposition}
	MsgWrapUpEnd      = "wrap-up-end"     // s→agent presence: wrap-up is over (saved, timed out, or a new call) — {call_id}
)

// Msg is the single envelope for every /rtc message.
type Msg struct {
	Type string `json:"type"`

	// join
	Room   string `json:"room,omitempty"`
	Name   string `json:"name,omitempty"`
	Token  string `json:"session_token,omitempty"`
	FlowID string `json:"flow_id,omitempty"` // pins an IVR flow to run in this room

	// dtmf
	Digit string `json:"digit,omitempty"`

	// dial (agent → server): the outbound destination
	To string `json:"to,omitempty"`

	// offer / answer
	SDP string `json:"sdp,omitempty"`

	// publish / unpublish — "audio" | "video"
	Kind string `json:"kind,omitempty"`

	// ice — a webrtc.ICECandidateInit, passed through opaquely
	Candidate json.RawMessage `json:"candidate,omitempty"`

	// joined / peer-* events
	Participant string      `json:"participant_id,omitempty"`
	State       string      `json:"state,omitempty"`
	ICEServers  []ICEServer `json:"ice_servers,omitempty"`

	// incoming (s→agent): who's calling (the IVR transfer label), and whether the
	// agent's own click placed the call so the widget answers it without asking
	// (clicktocall.go)
	From string `json:"from,omitempty"`
	Auto bool   `json:"auto,omitempty"`
	// incoming / resume-call (s→agent): the other party is on a phone (carrier)
	// leg, not a browser — it can't receive a screen share.
	Phone bool `json:"phone,omitempty"`

	// transfer (agent → server): the re-route target — a team or one agent
	ToTeam string `json:"to_team,omitempty"`
	ToSip  string `json:"to_sip,omitempty"`

	// error / bye
	Reason string `json:"reason,omitempty"`

	// supervisor
	Mode    string `json:"mode,omitempty"`
	Present bool   `json:"present,omitempty"`

	// availability (s→agent): a pointer so `false` (Away) still goes on the wire
	Available *bool `json:"available,omitempty"`

	// wrap-up / wrap-up-end (s→agent): the call being wrapped up (calls.id),
	// when its timer runs out (RFC3339), and whether a disposition is mandatory
	CallID             string `json:"call_id,omitempty"`
	EndsAt             string `json:"ends_at,omitempty"`
	RequireDisposition bool   `json:"require_disposition,omitempty"`

	// join (client → server): resume the media of a dropped socket's call
	// instead of starting a fresh peer connection
	ResumeMedia bool `json:"resume_media,omitempty"`
	// joined (server → client): the resumed call's media was kept, so the
	// client keeps its peer connection rather than renegotiating
	MediaKept bool `json:"media_kept,omitempty"`
	// register (client → server): a presence socket that only stands by for
	// ringing and never takes media itself
	Standby bool `json:"standby,omitempty"`
}

// ICEServer is the browser-facing STUN/TURN entry sent in `joined` (ephemeral
// TURN creds are minted per join from the shared secret).
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}
