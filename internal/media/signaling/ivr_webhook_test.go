package signaling

import (
	"testing"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
)

// The ivr.node payload names the answering agent only when there is one, so
// the existing fields stay exactly as before for every other outcome.
func TestNodeWebhookData(t *testing.T) {
	ev := ivrdrive.NodeEvent{
		Node:    &ivr.Node{ID: "n_transfer", Type: "transfer", Label: "Sales"},
		Outcome: "answered",
		Vars:    map[string]string{"caller": "cust-42"},
	}
	data := nodeWebhookData(uuid.New(), "flow-1", ev, "alice")
	if data["agent_sip"] != "alice" {
		t.Fatalf("agent_sip = %v, want alice", data["agent_sip"])
	}
	for _, k := range []string{"call_id", "flow_id", "node_id", "node_type", "node_label", "outcome", "dtmf", "vars"} {
		if _, ok := data[k]; !ok {
			t.Fatalf("payload lost %q: %+v", k, data)
		}
	}

	ev.Outcome = "no_answer"
	if _, ok := nodeWebhookData(uuid.New(), "flow-1", ev, "")["agent_sip"]; ok {
		t.Fatal("agent_sip present with no answering agent")
	}
}

// Only an "answered" outcome looks up the agent.
func TestAnsweringAgentOnlyOnAnswer(t *testing.T) {
	s := &Server{}
	if got := s.answeringAgent("t/r", "no_answer"); got != "" {
		t.Fatalf("no_answer: got %q, want empty", got)
	}
	if got := s.answeringAgent("t/r", "answered"); got != "" { // no call log wired
		t.Fatalf("no call log: got %q, want empty", got)
	}
}
