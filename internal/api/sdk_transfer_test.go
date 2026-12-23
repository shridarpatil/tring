package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/dbtest"
)

// fakeGatewayControl stands in for the control queues: it records each
// request and answers with status; for status >= 300 the body is
// {"error": errMsg}, otherwise reply. A non-nil err is returned instead of a
// reply (ctlq.ErrNoGateway, ctlq.ErrNoReply).
type fakeGatewayControl struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]string
	via    []string // "any" or "all", per request
	token  string   // the last request's control token
	status int
	errMsg string
	reply  []byte
	err    error
}

func (g *fakeGatewayControl) Any(_ context.Context, path, token string, body []byte) (ctlq.Reply, error) {
	return g.record("any", path, token, body)
}

func (g *fakeGatewayControl) All(_ context.Context, path, token string, body []byte) (ctlq.Reply, error) {
	return g.record("all", path, token, body)
}

func (g *fakeGatewayControl) record(via, path, token string, body []byte) (ctlq.Reply, error) {
	var decoded map[string]string
	_ = json.Unmarshal(body, &decoded)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paths = append(g.paths, "POST "+path)
	g.bodies = append(g.bodies, decoded)
	g.via = append(g.via, via)
	g.token = token
	if g.err != nil {
		return ctlq.Reply{}, g.err
	}
	if g.status >= 300 {
		b, _ := json.Marshal(map[string]string{"error": g.errMsg})
		return ctlq.Reply{Status: g.status, Body: b}, nil
	}
	return ctlq.Reply{Status: g.status, Body: g.reply}, nil
}

// The agent-token transfer endpoint used to send uuid_setvar/uuid_transfer to
// FreeSWITCH for calls.leg_id, which is a random id for every media-plane call,
// so it always failed with 502. It must hand the call's room to the gateway.
func TestSdkTransferGoesThroughGateway(t *testing.T) {
	f := dbtest.Setup(t)
	gw := &fakeGatewayControl{status: http.StatusNoContent}
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", Control: gw})
	me := f.AddUser(t, "agent", "me@example.com")
	roomID := f.TenantID.String() + "/room-1"
	if _, err := f.DB.Pool.Exec(context.Background(), `
		INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, source, room_id, agent_id, answered_at)
		VALUES ($1, 'inbound', 'answered', '+919800000001', 'Support', $2, 'web', $3, $4, now())`,
		f.TenantID, uuid.NewString(), roomID, me); err != nil {
		t.Fatal(err)
	}
	tok, _, err := s.IssueAgentToken(me, f.TenantID, "me@example.com", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, s.Router(), "POST", "/v1/sdk/calls/transfer", tok, `{"to_team":"sales"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("transfer: %d %s, want 200", rec.Code, rec.Body)
	}
	gw.mu.Lock()
	if len(gw.paths) != 1 || gw.paths[0] != "POST /control/transfer" || gw.via[0] != "all" {
		t.Fatalf("gateway saw %v via %v, want one POST /control/transfer to all", gw.paths, gw.via)
	}
	if b := gw.bodies[0]; b["room"] != roomID || b["sip"] != "me@example.com" || b["to_team"] != "sales" {
		t.Fatalf("gateway body = %v", b)
	}
	gw.mu.Unlock()

	// The gateway's refusals map through: busy target → 409, gone room → 404.
	for _, tc := range []struct{ gw, want int }{
		{http.StatusConflict, http.StatusConflict},
		{http.StatusNotFound, http.StatusNotFound},
		{http.StatusInternalServerError, http.StatusBadGateway},
	} {
		gw.mu.Lock()
		gw.status, gw.errMsg = tc.gw, "nope"
		gw.mu.Unlock()
		if rec := doReq(t, s.Router(), "POST", "/v1/sdk/calls/transfer", tok, `{"to_sip":"bob"}`); rec.Code != tc.want {
			t.Errorf("gateway %d: got %d %s, want %d", tc.gw, rec.Code, rec.Body, tc.want)
		}
	}

	// No gateway, or no reply in time (the outcome is unknown): 502, as for
	// an unreachable gateway before.
	for _, err := range []error{ctlq.ErrNoGateway, ctlq.ErrNoReply} {
		gw.mu.Lock()
		gw.err = err
		gw.mu.Unlock()
		if rec := doReq(t, s.Router(), "POST", "/v1/sdk/calls/transfer", tok, `{"to_sip":"bob"}`); rec.Code != http.StatusBadGateway || errorOf(t, rec) != "media gateway unavailable" {
			t.Errorf("%v: got %d %s, want 502 media gateway unavailable", err, rec.Code, rec.Body)
		}
	}

	// No answered call for this agent → 409 without reaching the gateway.
	other := f.AddUser(t, "agent", "other@example.com")
	otok, _, _ := s.IssueAgentToken(other, f.TenantID, "other@example.com", time.Hour)
	if rec := doReq(t, s.Router(), "POST", "/v1/sdk/calls/transfer", otok, `{"to_team":"sales"}`); rec.Code != http.StatusConflict {
		t.Errorf("no active call: %d %s, want 409", rec.Code, rec.Body)
	}
}
