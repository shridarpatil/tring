package signaling

import "github.com/shridarpatil/tring/internal/agentsock/wire"

// The /rtc wire contract is defined once, in internal/agentsock/wire: the
// presence-socket holder speaks it too. These are its local names, so the
// call code reads as it always has; TestWireContractFrozen pins the type.

// msg is the single envelope for every /rtc message (wire.Msg).
type msg = wire.Msg

// ICEServer is the browser-facing STUN/TURN entry sent in `joined`.
type ICEServer = wire.ICEServer

const (
	msgJoin           = wire.MsgJoin
	msgRegister       = wire.MsgRegister
	msgAnswer         = wire.MsgAnswer
	msgICE            = wire.MsgICE
	msgPublish        = wire.MsgPublish
	msgUnpublish      = wire.MsgUnpublish
	msgDTMF           = wire.MsgDTMF
	msgHold           = wire.MsgHold
	msgResume         = wire.MsgResume
	msgTransfer       = wire.MsgTransfer
	msgDecline        = wire.MsgDecline
	msgSupervise      = wire.MsgSupervise
	msgPing           = wire.MsgPing
	msgBye            = wire.MsgBye
	msgDial           = wire.MsgDial
	msgJoined         = wire.MsgJoined
	msgOffer          = wire.MsgOffer
	msgPeerJoined     = wire.MsgPeerJoined
	msgPeerState      = wire.MsgPeerState
	msgPeerLeft       = wire.MsgPeerLeft
	msgIncoming       = wire.MsgIncoming
	msgCancelRing     = wire.MsgCancelRing
	msgReady          = wire.MsgReady
	msgAvailability   = wire.MsgAvailability
	msgEnded          = wire.MsgEnded
	msgError          = wire.MsgError
	msgTransferOK     = wire.MsgTransferOK
	msgTransferFailed = wire.MsgTransferFailed
	msgSupervisor     = wire.MsgSupervisor
	msgRinging        = wire.MsgRinging
	msgAnswered       = wire.MsgAnswered
	msgResumeCall     = wire.MsgResumeCall
	msgSuperseded     = wire.MsgSuperseded
	msgWrapUp         = wire.MsgWrapUp
	msgWrapUpEnd      = wire.MsgWrapUpEnd
)
