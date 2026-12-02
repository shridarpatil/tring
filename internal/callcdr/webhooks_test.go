package callcdr_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/webhook"
)

// hookSpy records every webhook the call log sends.
type hookSpy struct {
	mu   sync.Mutex
	got  []string
	ids  []uuid.UUID
	call []callrow.Call
}

func (h *hookSpy) Send(_, webhookID uuid.UUID, event string, data interface{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, event)
	h.ids = append(h.ids, webhookID)
	if m, ok := data.(map[string]interface{}); ok {
		if c, ok := m["call"].(callrow.Call); ok {
			h.call = append(h.call, c)
		}
	}
}

// waitFor waits until the spy has n events (some are sent in the background).
func (h *hookSpy) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		got := len(h.got)
		h.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("got %v, want %d events", h.got, n)
}

// only returns the last call sent with event and how many were sent.
func (h *hookSpy) only(t *testing.T, event string) (callrow.Call, int) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	var c callrow.Call
	n := 0
	for i, e := range h.got {
		if e == event {
			c, n = h.call[i], n+1
		}
	}
	return c, n
}

func (h *hookSpy) hookFor(event string) uuid.UUID {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, e := range h.got {
		if e == event {
			return h.ids[i]
		}
	}
	return uuid.Nil
}

func seedAgent(t *testing.T, fx *dbtest.Fixture, sip string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := fx.DB.Pool.QueryRow(context.Background(),
		`INSERT INTO users (tenant_id, sip_username) VALUES ($1, $2) RETURNING id`,
		fx.TenantID, sip).Scan(&id); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	return id
}

// A call whose flow has a call-events webhook sends call.ended to it, once,
// with the settled call (answering also sends call.answered; see below).
func TestEndedSendsCallEndedToFlowWebhook(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	agentID := seedAgent(t, fx, "alice")
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)
	hookID := uuid.New()

	roomID := fx.TenantID.String() + "/pstn-hooks"
	l.Started(ctx, fx.TenantID, roomID, "+919800000001", "+919800000002", "phone", "", "caller-pid")
	l.EndWebhook(roomID, hookID)
	if got := l.CallID(roomID); got == uuid.Nil {
		t.Fatal("CallID of a live call is nil")
	}
	l.Answered(roomID, "agent-pid", "alice")
	l.Ended(roomID, "caller_hangup")
	l.Ended(roomID, "again") // idempotent: no second call.ended

	spy.waitFor(t, 2) // call.answered is sent in the background
	ended, n := spy.only(t, webhook.EventCallEnded)
	if n != 1 || spy.hookFor(webhook.EventCallEnded) != hookID {
		t.Fatalf("sent %v to %v, want one call.ended to %s", spy.got, spy.ids, hookID)
	}
	if ended.Status != "ended" || ended.EndedAt == nil || ended.DurationSec == nil {
		t.Errorf("call.ended status = %q ended_at = %v duration = %v, want settled", ended.Status, ended.EndedAt, ended.DurationSec)
	}
	if ended.HangupCause == nil || *ended.HangupCause != "caller_hangup" {
		t.Errorf("call.ended hangup_cause = %v, want caller_hangup", ended.HangupCause)
	}
	if ended.AgentID == nil || *ended.AgentID != agentID || ended.TenantID != fx.TenantID {
		t.Errorf("call.ended agent = %v tenant = %s, want %s / %s", ended.AgentID, ended.TenantID, agentID, fx.TenantID)
	}
}

// A flow with no "on call end" webhook sends nothing.
func TestEndedWithoutFlowWebhookSendsNothing(t *testing.T) {
	fx := dbtest.Setup(t)
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)

	roomID := fx.TenantID.String() + "/web-hooks"
	l.Started(context.Background(), fx.TenantID, roomID, "visitor", "Support", "web", "", "caller-pid")
	l.Ended(roomID, "caller_hangup")

	if len(spy.got) != 0 {
		t.Fatalf("sent %v, want nothing", spy.got)
	}
}

// An agent answering sends call.answered to the flow's call-events webhook,
// with the agent on the call; a transfer's second agent sends another. The
// caller's own join is not an answer.
func TestAnsweredSendsCallAnswered(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	seedAgent(t, fx, "alice")
	seedAgent(t, fx, "bob")
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)
	hookID := uuid.New()
	roomID := fx.TenantID.String() + "/answered-hooks"
	l.Started(ctx, fx.TenantID, roomID, "cust-42", "Support", "web", "cust-42", "caller-pid")
	l.EndWebhook(roomID, hookID)

	l.Answered(roomID, "caller-pid", "")
	l.Answered(roomID, "alice-pid", "alice")
	spy.waitFor(t, 1)
	c, n := spy.only(t, webhook.EventCallAnswered)
	if n != 1 || spy.hookFor(webhook.EventCallAnswered) != hookID {
		t.Fatalf("sent %v to %v, want one call.answered to %s", spy.got, spy.ids, hookID)
	}
	if c.Status != "answered" || c.AgentSIP == nil || *c.AgentSIP != "alice" || c.ClientRef == nil || *c.ClientRef != "cust-42" {
		t.Fatalf("call.answered call = status %q agent %v client_ref %v", c.Status, c.AgentSIP, c.ClientRef)
	}

	l.Answered(roomID, "bob-pid", "bob") // transferred to bob
	spy.waitFor(t, 2)
	if c, n := spy.only(t, webhook.EventCallAnswered); n != 2 || c.AgentSIP == nil || *c.AgentSIP != "bob" {
		t.Fatalf("after transfer: %d call.answered, last agent %v; want 2, bob", n, c.AgentSIP)
	}
}

// No call-events webhook: answering sends nothing.
func TestAnsweredWithoutFlowWebhookSendsNothing(t *testing.T) {
	fx := dbtest.Setup(t)
	seedAgent(t, fx, "alice")
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)
	roomID := fx.TenantID.String() + "/answered-nohook"
	l.Started(context.Background(), fx.TenantID, roomID, "v", "Support", "web", "", "caller-pid")
	l.Answered(roomID, "alice-pid", "alice")
	time.Sleep(200 * time.Millisecond)
	if spy.got != nil {
		t.Fatalf("sent %v, want nothing", spy.got)
	}
}

// End to end through the real notifier: the registered endpoint receives
// call.ended, signed, with its custom headers and the call under data.call.
// A disabled webhook receives nothing.
func TestCallEndedDeliveredSignedWithHeaders(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	const secret = "whsec_test"

	type delivery struct {
		event, sig, auth string
		body             []byte
	}
	got := make(chan delivery, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- delivery{r.Header.Get("Tring-Event"), r.Header.Get("Tring-Signature"), r.Header.Get("Authorization"), b}
	}))
	defer srv.Close()
	register := func(active bool) uuid.UUID {
		var id uuid.UUID
		if err := fx.DB.Pool.QueryRow(ctx,
			`INSERT INTO webhooks (tenant_id, name, url, secret, headers, active) VALUES ($1, 'crm', $2, $3, $4, $5) RETURNING id`,
			fx.TenantID, srv.URL, secret, `{"Authorization":"Bearer crm-token"}`, active).Scan(&id); err != nil {
			t.Fatalf("register webhook: %v", err)
		}
		return id
	}
	activeID, disabledID := register(true), register(false)

	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(webhook.New(fx.DB).WithHTTPClient(srv.Client())) // srv is loopback: bypass the SSRF guard
	for i, id := range []uuid.UUID{disabledID, activeID} {
		roomID := fx.TenantID.String() + "/pstn-e2e-" + string(rune('a'+i))
		l.Started(ctx, fx.TenantID, roomID, "+919800000003", "+919800000004", "phone", "", "caller-pid")
		l.EndWebhook(roomID, id)
		l.Ended(roomID, "agent")
	}

	select {
	case d := <-got:
		// Tring-Signature: t=<unix>,v1=<hex(hmac_sha256(secret, "<unix>.<body>"))>
		parts := map[string]string{}
		for _, kv := range strings.Split(d.sig, ",") {
			k, v, _ := strings.Cut(kv, "=")
			parts[k] = v
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(parts["t"] + "." + string(d.body)))
		if !hmac.Equal([]byte(parts["v1"]), []byte(hex.EncodeToString(mac.Sum(nil)))) {
			t.Errorf("bad signature %q", d.sig)
		}
		if d.auth != "Bearer crm-token" {
			t.Errorf("Authorization = %q, want the webhook's custom header", d.auth)
		}
		var env struct {
			Event string `json:"event"`
			Data  struct {
				Call callrow.Call `json:"call"`
			} `json:"data"`
		}
		if err := json.Unmarshal(d.body, &env); err != nil || env.Event != webhook.EventCallEnded || d.event != webhook.EventCallEnded || env.Data.Call.TenantID != fx.TenantID {
			t.Errorf("body = %s (err %v)", d.body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call.ended was not delivered")
	}
	select {
	case d := <-got:
		t.Fatalf("a second delivery arrived (the disabled webhook?): %s", d.body)
	case <-time.After(300 * time.Millisecond):
	}
}

// Call loads the call record the generic webhooks carry, scoped to the tenant.
func TestCallLoadsRecord(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	seedAgent(t, fx, "alice")
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil)
	roomID := fx.TenantID.String() + "/call-record"
	l.Started(ctx, fx.TenantID, roomID, "cust-42", "Support flow", "web", "cust-42", "caller-pid")
	l.Answered(roomID, "a-pid", "alice")
	callID := l.CallID(roomID)

	c, err := l.Call(ctx, fx.TenantID, callID)
	if err != nil {
		t.Fatal(err)
	}
	if c.ClientRef == nil || *c.ClientRef != "cust-42" || c.AgentSIP == nil || *c.AgentSIP != "alice" {
		t.Fatalf("call = client_ref %v agent_sip %v, want cust-42 / alice", c.ClientRef, c.AgentSIP)
	}
	if _, err := l.Call(ctx, uuid.New(), callID); err == nil {
		t.Fatal("another tenant read the call")
	}
}
