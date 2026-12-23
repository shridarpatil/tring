package events

import (
	"encoding/json"
	"strings"
	"testing"
)

// Both roles may run different releases during a rollout, so the type names,
// kinds and JSON shapes below must never change.
func TestAgentBusContractFrozen(t *testing.T) {
	for got, want := range map[string]string{
		TypeAgentDeliver: "agent.deliver",
		TypeAgentDecline: "agent.decline",
		TypeAgentKick:    "agent.kick",
		KindRing:         "ring",
		KindCancel:       "cancel",
		KindWrapUp:       "wrap-up",
		KindWrapUpEnd:    "wrap-up-end",
	} {
		if got != want {
			t.Errorf("constant = %q, want %q", got, want)
		}
	}
	b, _ := json.Marshal(AgentDeliver{SIP: "a1", Kind: KindRing, Msg: json.RawMessage(`{"type":"incoming"}`), ExpiresMS: 1700000000000})
	if want := `{"sip":"a1","kind":"ring","msg":{"type":"incoming"},"expires_ms":1700000000000}`; string(b) != want {
		t.Errorf("deliver = %s", b)
	}
	b, _ = json.Marshal(AgentDecline{SIP: "a1", Room: "r1"})
	if want := `{"sip":"a1","room":"r1"}`; string(b) != want {
		t.Errorf("decline = %s", b)
	}
	b, _ = json.Marshal(AgentKick{SIP: "a1"})
	if want := `{"sip":"a1"}`; string(b) != want {
		t.Errorf("kick = %s", b)
	}
}

func TestDecodeAgentDeliverRejects(t *testing.T) {
	msg := func(n int) string { return `"` + strings.Repeat("a", n-2) + `"` }
	cases := map[string]string{
		"unknown kind": `{"sip":"a","kind":"nope","msg":{}}`,
		"empty sip":    `{"sip":"","kind":"ring","msg":{}}`,
		"long sip":     `{"sip":"` + strings.Repeat("a", 257) + `","kind":"ring","msg":{}}`,
		"big msg":      `{"sip":"a","kind":"ring","msg":` + msg(16<<10+1) + `}`,
		"malformed":    `{"sip":`,
	}
	for name, in := range cases {
		if _, err := DecodeAgentDeliver(json.RawMessage(in)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	okSIP := strings.Repeat("a", 256)
	got, err := DecodeAgentDeliver(json.RawMessage(`{"sip":"` + okSIP + `","kind":"wrap-up-end","msg":` + msg(16<<10) + `,"expires_ms":5}`))
	if err != nil || got.SIP != okSIP || got.Kind != KindWrapUpEnd || got.ExpiresMS != 5 {
		t.Fatalf("valid: %+v, %v", got, err)
	}
}

func TestDecodeAgentDeclineRejects(t *testing.T) {
	for name, in := range map[string]string{
		"empty sip":  `{"sip":"","room":"r"}`,
		"empty room": `{"sip":"a","room":""}`,
		"long sip":   `{"sip":"` + strings.Repeat("a", 257) + `","room":"r"}`,
		"long room":  `{"sip":"a","room":"` + strings.Repeat("r", 257) + `"}`,
		"malformed":  `[`,
	} {
		if _, err := DecodeAgentDecline(json.RawMessage(in)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	got, err := DecodeAgentDecline(json.RawMessage(`{"sip":"a","room":"r"}`))
	if err != nil || got != (AgentDecline{SIP: "a", Room: "r"}) {
		t.Fatalf("valid: %+v, %v", got, err)
	}
}

func TestDecodeAgentKick(t *testing.T) {
	for name, in := range map[string]string{
		"empty sip":   `{"sip":""}`,
		"missing sip": `{}`,
		"long sip":    `{"sip":"` + strings.Repeat("a", 257) + `"}`,
		"malformed":   `{"sip":`,
		"not object":  `"a"`,
	} {
		if _, err := DecodeAgentKick(json.RawMessage(in)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	okSIP := strings.Repeat("a", 256)
	got, err := DecodeAgentKick(json.RawMessage(`{"sip":"` + okSIP + `"}`))
	if err != nil || got != (AgentKick{SIP: okSIP}) {
		t.Fatalf("valid: %+v, %v", got, err)
	}
}

// The api's Forward list (cmd/tring/api.go) is every type dashboards receive;
// the agent types must stay out of it and so reach no SSE client.
func TestHubDoesNotForwardAgentTypes(t *testing.T) {
	h := NewTestHub()
	h.Forward(
		TypeCallRinging, TypeCallRouting, TypeCallAnswered, TypeCallEnded,
		TypeAgentPresence, TypeAgentStatus, TypeCallSupervised, TypeCallTransferred,
		TypeQueueStint,
	)
	sub := h.Subscribe("t1")
	h.handle("t1", Event{Type: TypeAgentDeliver, Data: json.RawMessage(`{"sip":"a","kind":"ring","msg":{}}`)})
	h.handle("t1", Event{Type: TypeAgentDecline, Data: json.RawMessage(`{"sip":"a","room":"r"}`)})
	h.handle("t1", Event{Type: TypeAgentKick, Data: json.RawMessage(`{"sip":"a"}`)})
	select {
	case f := <-sub.Frames():
		t.Fatalf("agent event reached an SSE subscriber: %q", f)
	default:
	}
}
