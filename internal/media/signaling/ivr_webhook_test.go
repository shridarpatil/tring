package signaling

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/campaign"
	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
)

// roundTrip marshals a webhook's data as the notifier would and decodes it
// back, so tests assert on the JSON a receiver actually gets.
func roundTrip(t *testing.T, data map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func strp(s string) *string { return &s }

func transferAnswered() ivrdrive.NodeEvent {
	return ivrdrive.NodeEvent{
		Node:    &ivr.Node{ID: "n_transfer", Type: "transfer", Label: "Sales"},
		Outcome: "answered",
		Vars:    map[string]string{"caller": "cust-42"},
	}
}

// ivr.node carries the call record as data.call and the step as data.node;
// none of the old flat fields remain.
func TestNodeWebhookData(t *testing.T) {
	call := &callrow.Call{ID: uuid.New(), AgentSIP: strp("alice"), ClientRef: strp("cust-42"), Source: "web"}
	got := roundTrip(t, nodeWebhookData(call, "flow-1", transferAnswered()))

	c, _ := got["call"].(map[string]any)
	if c["agent_sip"] != "alice" || c["client_ref"] != "cust-42" || c["id"] != call.ID.String() {
		t.Fatalf("call = %v", c)
	}
	n, _ := got["node"].(map[string]any)
	vars, _ := n["vars"].(map[string]any)
	if n["type"] != "transfer" || n["outcome"] != "answered" || n["flow_id"] != "flow-1" ||
		n["id"] != "n_transfer" || n["label"] != "Sales" || vars["caller"] != "cust-42" {
		t.Fatalf("node = %v", n)
	}
	for _, old := range []string{"call_id", "flow_id", "node_id", "node_type", "outcome", "vars", "agent_sip"} {
		if _, ok := got[old]; ok {
			t.Fatalf("old flat field %q still present: %v", old, got)
		}
	}
}

// A step before any call row exists sends "call": null with the node intact.
func TestNodeWebhookDataNoCall(t *testing.T) {
	got := roundTrip(t, nodeWebhookData(nil, "flow-1", transferAnswered()))
	if c, ok := got["call"]; !ok || c != nil {
		t.Fatalf("call = %v (present %v), want null", c, ok)
	}
	if n, _ := got["node"].(map[string]any); n["outcome"] != "answered" {
		t.Fatalf("node = %v", got["node"])
	}
}

// campaign.attempt.finished: data.call (null when the attempt never made a
// call) and the attempt's fields under data.campaign.
func TestCampaignWebhookData(t *testing.T) {
	a := campaign.Attempt{ID: uuid.New(), CampaignID: uuid.New(), ExternalRef: "lead-1"}
	got := roundTrip(t, campaignWebhookData(nil, a, "failed", "system_error", false))
	if c, ok := got["call"]; !ok || c != nil {
		t.Fatalf("call = %v, want null", c)
	}
	cp, _ := got["campaign"].(map[string]any)
	if cp["status"] != "failed" || cp["reason"] != "system_error" || cp["answered"] != false ||
		cp["test"] != true || cp["external_ref"] != "lead-1" || cp["attempt_id"] != a.ID.String() ||
		cp["campaign_id"] != a.CampaignID.String() {
		t.Fatalf("campaign = %v", cp)
	}
	if _, ok := cp["recipient_id"]; !ok {
		t.Fatalf("campaign lacks recipient_id: %v", cp)
	}

	rid := uuid.New()
	a.RecipientID = &rid
	call := &callrow.Call{ID: uuid.New()}
	got = roundTrip(t, campaignWebhookData(call, a, "completed", "", true))
	if c, _ := got["call"].(map[string]any); c["id"] != call.ID.String() {
		t.Fatalf("call = %v", got["call"])
	}
	if cp, _ := got["campaign"].(map[string]any); cp["test"] != false || cp["recipient_id"] != rid.String() {
		t.Fatalf("campaign = %v", got["campaign"])
	}
	if _, ok := got["call_id"]; ok {
		t.Fatalf("old call_id still present: %v", got)
	}
}

// callRecordStub is a call log that can load one call record.
type callRecordStub struct {
	CallLog
	c callrow.Call
}

func (s callRecordStub) Call(context.Context, uuid.UUID, uuid.UUID) (callrow.Call, error) {
	return s.c, nil
}

func TestWebhookCall(t *testing.T) {
	ctx := context.Background()
	if c := (&Server{}).webhookCall(ctx, uuid.New(), uuid.New()); c != nil {
		t.Fatalf("no call log: got %v, want nil", c)
	}
	want := callrow.Call{ID: uuid.New()}
	s := &Server{cfg: Config{Calls: callRecordStub{c: want}}}
	if c := s.webhookCall(ctx, uuid.New(), uuid.Nil); c != nil {
		t.Fatalf("nil call id: got %v, want nil", c)
	}
	if c := s.webhookCall(ctx, uuid.New(), want.ID); c == nil || c.ID != want.ID {
		t.Fatalf("got %v, want %s", c, want.ID)
	}
}

// hookRecorder records which webhook the call log was given for each purpose.
type hookRecorder struct {
	CallLog
	end, wrapUp uuid.UUID
}

func (h *hookRecorder) EndWebhook(_ string, id uuid.UUID)    { h.end = id }
func (h *hookRecorder) WrapUpWebhook(_ string, id uuid.UUID) { h.wrapUp = id }

// The flow's one call-events webhook gets every call-level event, wrap-up
// included.
func TestCallEventWebhookCoversWrapUp(t *testing.T) {
	rec := &hookRecorder{}
	s := &Server{cfg: Config{Calls: rec}}
	id := uuid.New()
	s.setCallEventWebhook("t/r", &ivr.Flow{EndWebhookID: id.String()})
	if rec.end != id || rec.wrapUp != id {
		t.Fatalf("end = %s, wrap-up = %s, want both %s", rec.end, rec.wrapUp, id)
	}
}
