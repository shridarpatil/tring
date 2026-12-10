package brain

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// lookupFlow: start → CRM lookup (webhook on it) → dial the number it returned
// on 2xx, hang up on failure.
func lookupFlow(url, hookID string) []byte {
	return []byte(`{
  "version": 2, "entry_node": "start",
  "nodes": [
    {"id":"start","type":"start","config":{}},
    {"id":"crm","type":"http_callback","label":"Lookup","config":{"method":"POST","url":"` + url + `/lookup?from={{caller}}","body_template":"{\"caller\":\"{{caller}}\"}","webhook_id":"` + hookID + `"}},
    {"id":"dial","type":"transfer","config":{"number":"{{number}}","webhook_id":"` + hookID + `"}},
    {"id":"bye","type":"hangup","config":{}}
  ],
  "edges": [
    {"from":"start","to":"crm","condition":"default"},
    {"from":"crm","to":"dial","condition":"http:2xx"},
    {"from":"crm","to":"bye","condition":"http:non2xx"},
    {"from":"dial","to":"bye","condition":"completed"}
  ]
}`)
}

type sentHook struct {
	tenant, hook uuid.UUID
	event        string
	data         map[string]any
}

// fakeHooks records webhook sends (webhook.Notifier stand-in).
type fakeHooks struct {
	mu   sync.Mutex
	sent []sentHook
}

func (f *fakeHooks) Send(tenant, hook uuid.UUID, event string, data interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentHook{tenant, hook, event, data.(map[string]any)})
}

// crmServer answers the lookup with status and a JSON body, recording what it
// was asked.
func crmServer(t *testing.T, status int) (srv *httptest.Server, hits func() []string) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []string
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"number":"+15550100","tier":"gold"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func TestSimulateSendsNoRequestByDefault(t *testing.T) {
	srv, hits := crmServer(t, 200)
	hooks := &fakeHooks{}
	m := NewSimManager().WithEffects(srv.Client(), hooks)
	res, err := m.Simulate(context.Background(), uuid.New(), "f1", lookupFlow(srv.URL, uuid.NewString()), SimInput{HTTPOutcome: "http:non2xx"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits()) != 0 || len(hooks.sent) != 0 {
		t.Fatalf("requests = %v, webhooks = %d; want none of either", hits(), len(hooks.sent))
	}
	if res.EndedAt != "bye" || res.Steps[1].Outcome != "http:non2xx" {
		t.Errorf("ended at %s via %q, want the forced failure branch", res.EndedAt, res.Steps[1].Outcome)
	}
}

func TestSimulateRealHTTPBranchesOnTheResponse(t *testing.T) {
	srv, hits := crmServer(t, 200)
	m := NewSimManager().WithEffects(srv.Client(), nil)
	// The forced outcome is ignored once requests are real.
	in := SimInput{Caller: "+15550001", RealHTTP: true, HTTPOutcome: "http:non2xx"}
	res, err := m.Simulate(context.Background(), uuid.New(), "f1", lookupFlow(srv.URL, ""), in)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{`POST /lookup?from=+15550001 {"caller":"+15550001"}`}; len(hits()) != 1 || hits()[0] != want[0] {
		t.Fatalf("requests = %q, want %q", hits(), want)
	}
	crm, dial := res.Steps[1], res.Steps[2]
	if crm.Outcome != "http:2xx" || !strings.HasSuffix(crm.Detail, "/lookup?from=+15550001 → 200; set number, tier") {
		t.Errorf("callback step = %q %q", crm.Outcome, crm.Detail)
	}
	if res.Vars["tier"] != "gold" || dial.Detail != "dial +15550100" {
		t.Errorf("tier = %q, transfer detail = %q; want the response's fields in use", res.Vars["tier"], dial.Detail)
	}
}

func TestSimulateRealHTTPFailureTakesNon2xx(t *testing.T) {
	srv, _ := crmServer(t, 503)
	m := NewSimManager().WithEffects(srv.Client(), nil)
	res, _ := m.Simulate(context.Background(), uuid.New(), "f1", lookupFlow(srv.URL, ""), SimInput{RealHTTP: true})
	if crm := res.Steps[1]; crm.Outcome != "http:non2xx" || !strings.HasSuffix(crm.Detail, "→ 503") {
		t.Errorf("callback step = %q %q, want non2xx with the status", crm.Outcome, crm.Detail)
	}
	if _, set := res.Vars["number"]; set || res.EndedAt != "bye" {
		t.Errorf("vars = %v ended at %s; a failed response must set nothing", res.Vars, res.EndedAt)
	}

	// No response at all: the reason is shown instead of a status.
	srv.Close()
	res, _ = m.Simulate(context.Background(), uuid.New(), "f1", lookupFlow(srv.URL, ""), SimInput{RealHTTP: true})
	if crm := res.Steps[1]; crm.Outcome != "http:non2xx" || !strings.Contains(crm.Detail, "→ failed: ") {
		t.Errorf("callback step = %q %q, want non2xx with the failure", crm.Outcome, crm.Detail)
	}
}

func TestSimulateNotifyWebhooks(t *testing.T) {
	hooks := &fakeHooks{}
	m := NewSimManager().WithEffects(nil, hooks)
	tenant, hook := uuid.New(), uuid.New()
	in := SimInput{NotifyWebhooks: true, Vars: map[string]string{"number": "+15550100"}}
	if _, err := m.Simulate(context.Background(), tenant, "f1", lookupFlow("http://crm.invalid", hook.String()), in); err != nil {
		t.Fatal(err)
	}
	// Only the two nodes that name a webhook send one.
	if len(hooks.sent) != 2 {
		t.Fatalf("webhooks sent = %d, want 2", len(hooks.sent))
	}
	crm, dial := hooks.sent[0], hooks.sent[1]
	if crm.tenant != tenant || crm.hook != hook || crm.event != "ivr.node" {
		t.Errorf("sent to %s/%s as %q", crm.tenant, crm.hook, crm.event)
	}
	raw, _ := json.Marshal(crm.data)
	var got struct {
		Call      any  `json:"call"`
		Simulated bool `json:"simulated"`
		Node      struct {
			FlowID, ID, Type, Label, Outcome string
			Vars                             map[string]string
		} `json:"node"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Call != nil || !got.Simulated {
		t.Errorf("call = %v simulated = %v, want null and true", got.Call, got.Simulated)
	}
	if n := got.Node; n.ID != "crm" || n.Type != "http_callback" || n.Label != "Lookup" || n.Outcome != "http:2xx" || n.Vars["caller"] == "" {
		t.Errorf("node block = %+v", n)
	}
	// As on a call, a transfer someone answered reports "answered".
	if out := dial.data["node"].(map[string]any)["outcome"]; out != "answered" {
		t.Errorf("transfer outcome = %v, want answered", out)
	}
}

func TestPureSimulateFlowNeverReachesOut(t *testing.T) {
	srv, hits := crmServer(t, 200)
	if _, err := SimulateFlow(lookupFlow(srv.URL, uuid.NewString()), SimInput{RealHTTP: true, NotifyWebhooks: true}); err != nil {
		t.Fatal(err)
	}
	if len(hits()) != 0 {
		t.Errorf("requests = %v, want none", hits())
	}
}

func TestSessionRealHTTPAndWebhooks(t *testing.T) {
	srv, hits := crmServer(t, 200)
	hooks := &fakeHooks{}
	m := NewSimManager().WithEffects(srv.Client(), hooks)
	snap, err := m.Start(context.Background(), simOwner, "f1", lookupFlow(srv.URL, uuid.NewString()), SimInput{RealHTTP: true, NotifyWebhooks: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits()) != 1 || len(hooks.sent) != 2 {
		t.Fatalf("requests = %d webhooks = %d, want 1 and 2", len(hits()), len(hooks.sent))
	}
	if snap.Status != StatusEnded || snap.Steps[1].Outcome != "http:2xx" || snap.Steps[2].Detail != "dial +15550100" {
		t.Errorf("status = %s steps = %+v", snap.Status, snap.Steps)
	}

	// Off by default, and the forced outcome is honoured in a session too.
	before := len(hits())
	hooks.sent = nil
	snap, _ = m.Start(context.Background(), simOwner, "f1", lookupFlow(srv.URL, uuid.NewString()), SimInput{HTTPOutcome: "http:non2xx"})
	if len(hits()) != before || len(hooks.sent) != 0 || snap.Steps[1].Outcome != "http:non2xx" {
		t.Errorf("requests = %d webhooks = %d outcome = %q; want no new request, no webhook, http:non2xx", len(hits())-before, len(hooks.sent), snap.Steps[1].Outcome)
	}
}
