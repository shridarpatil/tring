package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/dbtest"
)

// placedReply is a gateway's 201 for a call it opened.
func placedReply(t *testing.T, callID uuid.UUID) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]uuid.UUID{"call_id": callID})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestConnectCallViaGateway: POST /v1/calls/connect hands the call to a
// gateway with a tenant-scoped control token and answers with the call row
// the gateway opened; the gateway's 4xx pass through and an unreachable
// gateway is a 502.
func TestConnectCallViaGateway(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	var callID uuid.UUID
	if err := f.DB.Pool.QueryRow(ctx, `INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, source)
		VALUES ($1, 'outbound', 'ringing', '+919876543210', '+919812345678', 'leg-connect', 'phone') RETURNING id`, f.TenantID).Scan(&callID); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s := newTestServer(f)
	gw := &fakeGatewayControl{status: http.StatusCreated, reply: placedReply(t, callID)}
	s.control = gw

	post := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls/connect",
			`{"agent_number":"9876543210","client_number":"9812345678"}`))
		return rec
	}

	rec := post()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201: %s", rec.Code, rec.Body)
	}
	var c Call
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil || c.ID != callID || c.Status != "ringing" {
		t.Errorf("body %s, want call %s ringing", rec.Body, callID)
	}
	gw.mu.Lock()
	if len(gw.paths) != 1 || gw.paths[0] != "POST /control/connect" {
		t.Errorf("gateway saw %v, want one POST /control/connect", gw.paths)
	} else if b := gw.bodies[0]; b["agent_number"] != "9876543210" || b["client_number"] != "9812345678" {
		t.Errorf("gateway got %v", b)
	}
	gw.mu.Unlock()

	gw.mu.Lock()
	gw.status, gw.errMsg = http.StatusBadRequest, "agent_number: bad format"
	gw.mu.Unlock()
	if rec := post(); rec.Code != http.StatusBadRequest || errorOf(t, rec) != "agent_number: bad format" {
		t.Errorf("gateway 400: %d %s, want 400 with the gateway's error", rec.Code, rec.Body)
	}

	// The queue gave up waiting: the outcome is unknown, and the client is
	// told the gateway is unavailable, as for an HTTP timeout before.
	gw.mu.Lock()
	gw.err = ctlq.ErrNoReply
	gw.mu.Unlock()
	if rec := post(); rec.Code != http.StatusBadGateway || errorOf(t, rec) != "media gateway unavailable" {
		t.Errorf("no reply: %d %s, want 502 media gateway unavailable", rec.Code, rec.Body)
	}
}

// TestCreateCallViaGateway: POST /v1/calls resolves agent_id (UUID or
// sip_username) to the agent's SIP and hands the call to a gateway's
// /control/call; the gateway's 409 (agent offline) passes through, and an
// unknown agent is a 404 that never reaches a gateway.
func TestCreateCallViaGateway(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	var agentID, callID uuid.UUID
	if err := f.DB.Pool.QueryRow(ctx, `INSERT INTO users (tenant_id, sip_username)
		VALUES ($1, 'Administrator') RETURNING id`, f.TenantID).Scan(&agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if err := f.DB.Pool.QueryRow(ctx, `INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, source)
		VALUES ($1, 'outbound', 'ringing', '+912240000000', '+919812345678', 'leg-call', 'phone') RETURNING id`, f.TenantID).Scan(&callID); err != nil {
		t.Fatalf("seed call: %v", err)
	}

	s := newTestServer(f)
	gw := &fakeGatewayControl{status: http.StatusCreated, reply: placedReply(t, callID)}
	s.control = gw
	last := func() (string, map[string]string, int) {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		if len(gw.paths) == 0 {
			return "", nil, 0
		}
		return gw.paths[len(gw.paths)-1], gw.bodies[len(gw.bodies)-1], len(gw.paths)
	}

	post := func(agent string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls",
			`{"agent_id":"`+agent+`","to":"9812345678","agent_label":"Lead 42","caller_id":"+912240000002"}`))
		return rec
	}

	for _, agent := range []string{agentID.String(), "Administrator"} {
		rec := post(agent)
		if rec.Code != http.StatusCreated {
			t.Fatalf("agent_id %q: status %d, want 201: %s", agent, rec.Code, rec.Body)
		}
		var c Call
		if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil || c.ID != callID {
			t.Errorf("agent_id %q: body %s, want call %s", agent, rec.Body, callID)
		}
		gotPath, gotBody, _ := last()
		want := map[string]string{"agent_sip": "Administrator", "to": "9812345678", "agent_label": "Lead 42", "caller_id": "+912240000002"}
		if gotPath != "POST /control/call" || len(gotBody) != len(want) {
			t.Errorf("agent_id %q: gateway got %s %v, want /control/call %v", agent, gotPath, gotBody, want)
		}
		for k, v := range want {
			if gotBody[k] != v {
				t.Errorf("agent_id %q: gateway %s = %q, want %q", agent, k, gotBody[k], v)
			}
		}
	}

	_, _, before := last()
	if rec := post("nobody"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown agent: status %d, want 404", rec.Code)
	}
	if _, _, n := last(); n != before {
		t.Errorf("unknown agent reached the gateway")
	}

	gw.mu.Lock()
	gw.status, gw.errMsg = http.StatusConflict, "agent is not connected"
	gw.mu.Unlock()
	if rec := post("Administrator"); rec.Code != http.StatusConflict {
		t.Errorf("agent offline: status %d, want 409", rec.Code)
	}
}

// errorOf decodes a writeError body.
func errorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Error
}

// TestControlRouting: connect, call and a campaign dispatch (new calls) go to
// whichever gateway has room ("any"); a transfer (an existing call) asks
// every gateway ("all").
func TestControlRouting(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	gw := &fakeGatewayControl{status: http.StatusAccepted}
	s.control = gw
	ctx := context.Background()
	for _, path := range []string{"/control/connect", "/control/call", "/control/campaign", "/control/transfer"} {
		if _, err := s.gatewayPost(ctx, f.TenantID, path, map[string]string{"k": "v"}); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	gw.mu.Lock()
	via := append([]string(nil), gw.via...)
	gw.mu.Unlock()
	if want := []string{"any", "any", "any", "all"}; len(via) != len(want) || via[0] != want[0] || via[1] != want[1] || via[2] != want[2] || via[3] != want[3] {
		t.Fatalf("via = %v, want %v", via, want)
	}

	// Any other path is a programming error, refused without sending.
	if _, err := s.gatewayPost(ctx, f.TenantID, "/control/kick", nil); err == nil {
		t.Fatal("unknown path: no error")
	}
	gw.mu.Lock()
	n := len(gw.paths)
	gw.mu.Unlock()
	if n != 4 {
		t.Fatalf("unknown path was sent: %d requests", n)
	}

	// The campaign worker's dispatch goes the same way, within its own
	// deadline.
	if err := s.gatewayControl(ctx, f.TenantID, "/control/campaign", map[string]any{"attempt_id": uuid.New()}); err != nil {
		t.Fatalf("campaign dispatch: %v", err)
	}
	gw.mu.Lock()
	gw.status, gw.errMsg = http.StatusServiceUnavailable, "gateway restarting"
	gw.mu.Unlock()
	if err := s.gatewayControl(ctx, f.TenantID, "/control/campaign", map[string]any{"attempt_id": uuid.New()}); err == nil {
		t.Fatal("campaign dispatch answered 503: no error")
	}
}

// deadlineControl records the time left on each request's deadline, by
// path.
type deadlineControl struct {
	fakeGatewayControl
	mu   sync.Mutex
	left map[string]time.Duration // path → time left; absent: no deadline
}

func (d *deadlineControl) note(ctx context.Context, path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		d.left[path] = time.Until(dl)
	}
}

func (d *deadlineControl) Any(ctx context.Context, path, token string, body []byte) (ctlq.Reply, error) {
	d.note(ctx, path)
	return d.fakeGatewayControl.Any(ctx, path, token, body)
}

func (d *deadlineControl) All(ctx context.Context, path, token string, body []byte) (ctlq.Reply, error) {
	d.note(ctx, path)
	return d.fakeGatewayControl.All(ctx, path, token, body)
}

// TestControlDeadline: every control request is bounded to 10 s, even inside
// the REST routes' 30 s request timeout (connect, click-to-call, transfer,
// through the real router); a caller's shorter deadline (the campaign
// worker's 3 s) is kept.
func TestControlDeadline(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := f.DB.Pool.Exec(ctx, `INSERT INTO users (tenant_id, sip_username) VALUES ($1, 'Administrator')`, f.TenantID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	me := f.AddUser(t, "agent", "me@example.com")
	if _, err := f.DB.Pool.Exec(ctx, `
		INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, source, room_id, agent_id, answered_at)
		VALUES ($1, 'inbound', 'answered', '+919800000001', 'Support', $2, 'web', $3, $4, now())`,
		f.TenantID, uuid.NewString(), f.TenantID.String()+"/room-1", me); err != nil {
		t.Fatalf("seed call: %v", err)
	}
	s := newTestServer(f)
	gw := &deadlineControl{fakeGatewayControl: fakeGatewayControl{status: http.StatusCreated, reply: placedReply(t, uuid.New())}, left: map[string]time.Duration{}}
	s.control = gw

	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls/connect",
		`{"agent_number":"9876543210","client_number":"9812345678"}`))
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls",
		`{"agent_id":"Administrator","to":"9812345678"}`))
	tok, _, err := s.IssueAgentToken(me, f.TenantID, "me@example.com", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Not doReq: it gives the request its own 2 s deadline.
	req := httptest.NewRequest("POST", "/v1/sdk/calls/transfer", strings.NewReader(`{"to_team":"sales"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	s.Router().ServeHTTP(httptest.NewRecorder(), req)

	gw.mu.Lock()
	for _, path := range []string{"/control/connect", "/control/call", "/control/transfer"} {
		left, ok := gw.left[path]
		if !ok || left <= 9*time.Second || left > 10*time.Second {
			t.Errorf("%s: deadline %v away (set %v), want about 10s", path, left, ok)
		}
	}
	gw.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := s.gatewayPost(cctx, f.TenantID, "/control/campaign", nil); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if left, ok := gw.left["/control/campaign"]; !ok || left > 3*time.Second {
		t.Fatalf("campaign: deadline %v away (set %v), want at most 3s", left, ok)
	}
}

// TestControlTokenCarriesTenant: each request carries a fresh control token
// naming the request's tenant.
func TestControlTokenCarriesTenant(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	gw := &fakeGatewayControl{status: http.StatusAccepted}
	s.control = gw
	if _, err := s.gatewayPost(context.Background(), f.TenantID, "/control/connect", nil); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	tok := gw.token
	gw.mu.Unlock()
	c, err := authtoken.ParseControl(tok, s.jwtSecret)
	if err != nil {
		t.Fatalf("control token: %v", err)
	}
	if c.TenantID != f.TenantID {
		t.Fatalf("control token tenant %s, want %s", c.TenantID, f.TenantID)
	}
}

// TestControlNoRedis: without Redis the api has no way to a gateway, so a
// placed call answers 502, never a fallback.
func TestControlNoRedis(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f) // Control nil
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls/connect",
		`{"agent_number":"9876543210","client_number":"9812345678"}`))
	if rec.Code != http.StatusBadGateway || errorOf(t, rec) != "media gateway unavailable" {
		t.Fatalf("got %d %s, want 502 media gateway unavailable", rec.Code, rec.Body)
	}
}

// TestControlNoGateway: no live gateway to take the request is a 502 with
// the same body.
func TestControlNoGateway(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	s.control = &fakeGatewayControl{err: ctlq.ErrNoGateway}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls/connect",
		`{"agent_number":"9876543210","client_number":"9812345678"}`))
	if rec.Code != http.StatusBadGateway || errorOf(t, rec) != "media gateway unavailable" {
		t.Fatalf("got %d %s, want 502 media gateway unavailable", rec.Code, rec.Body)
	}
}

// TestControlEveryGatewayFull: gateways are up but all at their phone limit.
// Nothing was dialled, so the answer is a 503 the caller can retry on, and it
// names the reason.
func TestControlEveryGatewayFull(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	s.control = &fakeGatewayControl{err: ctlq.ErrFull}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, "POST", "/v1/calls/connect",
		`{"agent_number":"9876543210","client_number":"9812345678"}`))
	if rec.Code != http.StatusServiceUnavailable || errorOf(t, rec) != "all phone lines are busy, try again" {
		t.Fatalf("got %d %s, want 503 all phone lines are busy, try again", rec.Code, rec.Body)
	}
}
