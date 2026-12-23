package events

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Bus message types between the gateway that owns a call and the process that
// holds an agent's presence socket. They are never added to a Hub Forward list:
// they are addressed to one agent's sockets, not to dashboards.
//
// Both roles may run different releases during a rollout, so these names and
// the JSON field names below are a frozen contract (TestAgentBusContractFrozen).
const (
	TypeAgentDeliver = "agent.deliver"
	TypeAgentDecline = "agent.decline"
	// TypeAgentKick is the api telling whichever process holds an agent's
	// presence sockets to close them: the agent was renamed or deleted.
	TypeAgentKick = "agent.kick"
)

// Kinds of message a gateway asks a socket holder to deliver.
const (
	KindRing      = "ring"
	KindCancel    = "cancel"
	KindWrapUp    = "wrap-up"
	KindWrapUpEnd = "wrap-up-end"
)

const (
	maxAgentFieldLen = 256
	maxDeliverMsgLen = 16 << 10
)

// AgentDeliver asks whoever holds sip's presence socket to send Msg on it. The
// tenant is the bus channel's, never a field here. ExpiresMS (rings only,
// wall-clock ms) is when the holder withdraws the popup if no cancel arrived.
type AgentDeliver struct {
	SIP       string          `json:"sip"`
	Kind      string          `json:"kind"`
	Msg       json.RawMessage `json:"msg"`
	ExpiresMS int64           `json:"expires_ms,omitempty"`
}

// AgentDecline tells the gateway ringing Room that sip declined.
type AgentDecline struct {
	SIP  string `json:"sip"`
	Room string `json:"room"`
}

// AgentKick asks whoever holds sip's presence sockets to close them all, the
// owner and its standbys.
type AgentKick struct {
	SIP string `json:"sip"`
}

// DecodeAgentDeliver parses and validates data: a known kind, a non-empty sip
// of at most 256 bytes, a msg of at most 16 KiB. The bus is not trusted, so
// every consumer decodes through here.
func DecodeAgentDeliver(data json.RawMessage) (AgentDeliver, error) {
	var d AgentDeliver
	if err := json.Unmarshal(data, &d); err != nil {
		return AgentDeliver{}, fmt.Errorf("agent.deliver: %w", err)
	}
	switch d.Kind {
	case KindRing, KindCancel, KindWrapUp, KindWrapUpEnd:
	default:
		return AgentDeliver{}, errors.New("agent.deliver: unknown kind")
	}
	if d.SIP == "" || len(d.SIP) > maxAgentFieldLen {
		return AgentDeliver{}, errors.New("agent.deliver: bad sip")
	}
	if len(d.Msg) > maxDeliverMsgLen {
		return AgentDeliver{}, errors.New("agent.deliver: msg too large")
	}
	return d, nil
}

// DecodeAgentDecline parses and validates data: sip and room non-empty, each at
// most 256 bytes.
func DecodeAgentDecline(data json.RawMessage) (AgentDecline, error) {
	var d AgentDecline
	if err := json.Unmarshal(data, &d); err != nil {
		return AgentDecline{}, fmt.Errorf("agent.decline: %w", err)
	}
	if d.SIP == "" || len(d.SIP) > maxAgentFieldLen || d.Room == "" || len(d.Room) > maxAgentFieldLen {
		return AgentDecline{}, errors.New("agent.decline: bad sip or room")
	}
	return d, nil
}

// DecodeAgentKick parses and validates data: sip non-empty, at most 256 bytes.
func DecodeAgentKick(data json.RawMessage) (AgentKick, error) {
	var k AgentKick
	if err := json.Unmarshal(data, &k); err != nil {
		return AgentKick{}, fmt.Errorf("agent.kick: %w", err)
	}
	if k.SIP == "" || len(k.SIP) > maxAgentFieldLen {
		return AgentKick{}, errors.New("agent.kick: bad sip")
	}
	return k, nil
}
