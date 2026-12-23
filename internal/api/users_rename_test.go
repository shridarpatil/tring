package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
)

type renameResponse struct {
	userRow
	FlowsReferencingOld []flowRef `json:"flows_referencing_old"`
}

// createAgentUser adds a user with the given SIP username and returns its id.
func createAgentUser(t *testing.T, h http.Handler, admin, sip string) uuid.UUID {
	t.Helper()
	rec := doReq(t, h, "POST", "/v1/users", admin,
		`{"email":"`+sip+`@example.com","password":"correct-horse","role":"agent","sip_username":"`+sip+`"}`)
	var u userRow
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &u) != nil {
		t.Fatalf("create %s: %d %s", sip, rec.Code, rec.Body)
	}
	return u.ID
}

func TestUsersRenameSip(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "bbo")

	kicked := kickRecorder(t, s)

	path := "/v1/users/" + id.String()
	if rec := doReq(t, h, "PATCH", path, admin, `{"sip_username":"bad name!"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid sip = %d, want 400", rec.Code)
	}
	rec := doReq(t, h, "PATCH", path, admin, `{"sip_username":" bob ","display_name":"Bob"}`)
	var got renameResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	if got.SipUsername != "bob" || got.DisplayName != "Bob" {
		t.Errorf("row = %+v, want sip bob / name Bob", got.userRow)
	}
	if len(*kicked) != 1 || (*kicked)[0] != "bbo" {
		t.Errorf("kicked %v, want [bbo]", *kicked)
	}

	// Unchanged name: no rename, no kick.
	if rec := doReq(t, h, "PATCH", path, admin, `{"sip_username":"bob"}`); rec.Code != http.StatusOK {
		t.Errorf("same sip = %d %s", rec.Code, rec.Body)
	}
	if len(*kicked) != 1 {
		t.Errorf("same sip kicked the agent: %v", *kicked)
	}
}

func TestUsersRenameSipCollision(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "carol")
	createAgentUser(t, h, admin, "dave")

	rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"sip_username":"dave","display_name":"Carol"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("collision = %d %s, want 409", rec.Code, rec.Body)
	}
	// The rejected request changes nothing, its other fields included.
	u, err := s.getUserRow(context.Background(), f.TenantID, id)
	if err != nil || u.SipUsername != "carol" || u.DisplayName == "Carol" {
		t.Errorf("after 409 row = %+v (%v)", u, err)
	}
}

func TestUsersRenameSipOnCall(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "erin")
	if _, err := f.DB.Pool.Exec(context.Background(), `INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, agent_id)
		VALUES ($1, 'inbound', 'answered', '+919800000001', '+919800000089', 'leg-oncall', $2)`, f.TenantID, id); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"sip_username":"erin2"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("on call = %d %s, want 409", rec.Code, rec.Body)
	}
	if u, _ := s.getUserRow(context.Background(), f.TenantID, id); u.SipUsername != "erin" {
		t.Errorf("sip = %q after refused rename", u.SipUsername)
	}
}

func TestUsersRenameSipReportsFlows(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "frank")

	var pinned uuid.UUID
	if err := f.DB.Pool.QueryRow(context.Background(), `
		INSERT INTO flows (tenant_id, name, definition) VALUES ($1, 'pinned',
		'{"version":2,"nodes":[{"id":"t","type":"transfer","config":{"agent_sip":"frank"}}],"edges":[],"entry_node":"t"}')
		RETURNING id`, f.TenantID).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.Pool.Exec(context.Background(), `
		INSERT INTO flows (tenant_id, name, definition) VALUES ($1, 'other',
		'{"version":2,"nodes":[{"id":"t","type":"transfer","config":{"agent_sip":"frankie"}},{"id":"p","type":"play","config":{"text":"frank"}}],"edges":[],"entry_node":"t"}')`,
		f.TenantID); err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"sip_username":"frank.k"}`)
	var got renameResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	if len(got.FlowsReferencingOld) != 1 || got.FlowsReferencingOld[0].ID != pinned || got.FlowsReferencingOld[0].Name != "pinned" {
		t.Errorf("flows_referencing_old = %+v, want only pinned", got.FlowsReferencingOld)
	}
}

// kickSink records what the api publishes: the SIP usernames it kicked
// (agent.kick) and, after each, the event types that followed.
type kickSink struct {
	t      *testing.T
	kicked *[]string
	types  []string
}

func (k *kickSink) Publish(_ context.Context, tenant, typ string, data any) {
	k.types = append(k.types, typ)
	if typ != events.TypeAgentKick {
		return
	}
	d, ok := data.(events.AgentKick)
	if !ok {
		k.t.Errorf("agent.kick published as %T", data)
		return
	}
	*k.kicked = append(*k.kicked, d.SIP)
}

// kickRecorder records the SIP usernames the api kicks over the events bus
// (agent.kick), and fails the test on any gateway control request: a kick
// reaches whichever process holds the agent's sockets, not one gateway.
func kickRecorder(t *testing.T, s *Server) *[]string {
	t.Helper()
	kicked := &[]string{}
	sink := &kickSink{t: t, kicked: kicked}
	s.events = sink
	s.control = failControl{t}
	t.Cleanup(func() {
		// Each kick is followed by the old name going offline.
		for i, typ := range sink.types {
			if typ == events.TypeAgentKick && (i+1 >= len(sink.types) || sink.types[i+1] != events.TypeAgentPresence) {
				t.Errorf("published %v: a kick not followed by the presence offline", sink.types)
			}
		}
	})
	return kicked
}

// failControl fails the test on any gateway control request.
type failControl struct{ t *testing.T }

func (f failControl) Any(_ context.Context, path, _ string, _ []byte) (ctlq.Reply, error) {
	f.t.Errorf("gateway control request %s", path)
	return ctlq.Reply{Status: http.StatusNoContent}, nil
}

func (f failControl) All(ctx context.Context, path, tok string, body []byte) (ctlq.Reply, error) {
	return f.Any(ctx, path, tok, body)
}

// SIP usernames are case-preserved (POST /v1/agents keeps case), so an edit
// that doesn't change the name, case included, never renames.
func TestUsersRenameSipPreservesCase(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	kicked := kickRecorder(t, s)
	rec := doReq(t, h, "POST", "/v1/agents", admin, `{"sip_username":"CRM_User42","display_name":"Old"}`)
	var a struct {
		ID uuid.UUID `json:"id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &a) != nil {
		t.Fatalf("create agent: %d %s", rec.Code, rec.Body)
	}
	path := "/v1/users/" + a.ID.String()
	sipNow := func() string {
		u, err := s.getUserRow(context.Background(), f.TenantID, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.SipUsername
	}

	for _, body := range []string{`{"display_name":"New"}`, `{"sip_username":"CRM_User42"}`, `{"sip_username":" CRM_User42 "}`} {
		if rec := doReq(t, h, "PATCH", path, admin, body); rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s = %d %s", body, rec.Code, rec.Body)
		}
		if got := sipNow(); got != "CRM_User42" || len(*kicked) != 0 {
			t.Fatalf("PATCH %s: sip = %q, kicked %v; want unchanged, no kick", body, got, *kicked)
		}
	}
	// A case-only change is a real rename.
	if rec := doReq(t, h, "PATCH", path, admin, `{"sip_username":"crm_user42"}`); rec.Code != http.StatusOK {
		t.Fatalf("case rename = %d %s", rec.Code, rec.Body)
	}
	if got := sipNow(); got != "crm_user42" || len(*kicked) != 1 || (*kicked)[0] != "CRM_User42" {
		t.Errorf("after case rename: sip = %q, kicked %v", got, *kicked)
	}
}

// Clearing a login ignores every other field, so it can't carry a rename.
func TestUsersRenameSipWithClearLogin(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "hank")
	rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"email":"","sip_username":"hank2"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("clear login + rename = %d %s, want 400", rec.Code, rec.Body)
	}
	if u, _ := s.getUserRow(context.Background(), f.TenantID, id); u.SipUsername != "hank" || !u.CanLogin {
		t.Errorf("row changed: %+v", u)
	}
}

// The gateway's on_call marker blocks a rename before the CDR is answered.
func TestUsersRenameSipOnCallPresence(t *testing.T) {
	f := dbtest.Setup(t)
	s, c := cachedTestServer(t, f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "ivy")
	ctx := context.Background()
	pres := presence.New(c)
	pres.SetOnCall(ctx, f.TenantID.String(), "ivy", "gw-test")
	t.Cleanup(func() { pres.Forget(ctx, f.TenantID.String(), "ivy") })
	if rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"sip_username":"ivy2"}`); rec.Code != http.StatusConflict {
		t.Fatalf("on_call presence = %d %s, want 409", rec.Code, rec.Body)
	}
}

// Deleting a user retires their SIP username like a rename does: cached
// lookup and presence keys dropped, live presence socket kicked.
func TestUsersDeleteCleansUp(t *testing.T) {
	f := dbtest.Setup(t)
	s, c := cachedTestServer(t, f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	kicked := kickRecorder(t, s)
	id := createAgentUser(t, h, admin, "jill")
	ctx := context.Background()
	tenant := f.TenantID.String()
	pres := presence.New(c)
	pres.SetOnline(ctx, tenant, "jill", "gw-test")
	pres.MarkFreed(ctx, tenant, "jill")
	pres.SetAvailability(ctx, tenant, "jill", true)
	c.Set(ctx, callcdr.AgentCacheKey(f.TenantID, "jill"), []byte(`{}`), 0)

	if rec := doReq(t, h, "DELETE", "/v1/users/"+id.String(), admin, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if _, ok := c.Get(ctx, callcdr.AgentCacheKey(f.TenantID, "jill")); ok {
		t.Error("agent cache entry survived")
	}
	if pres.IsOnline(ctx, tenant, "jill") {
		t.Error("presence marker survived")
	}
	if _, ok := pres.FreedAt(ctx, tenant, "jill"); ok {
		t.Error("freed stamp survived")
	}
	if _, ok := pres.CachedAvailability(ctx, tenant, "jill"); ok {
		t.Error("availability survived")
	}
	if len(*kicked) != 1 || (*kicked)[0] != "jill" {
		t.Errorf("kicked %v, want [jill]", *kicked)
	}
}

// With Redis: the gateway's cached agent lookup and the old name's presence
// keys are dropped, and the Away flag follows the agent to the new name.
func TestUsersRenameSipMovesPresence(t *testing.T) {
	f := dbtest.Setup(t)
	s, c := cachedTestServer(t, f)
	h := s.Router()
	admin := tokenFor(t, s, f, f.UserID, f.UserEmail, "admin")
	id := createAgentUser(t, h, admin, "gina")
	ctx := context.Background()
	if _, err := f.DB.Pool.Exec(ctx, `UPDATE users SET available_for_calls = false WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	tenant := f.TenantID.String()
	pres := presence.New(c)
	pres.SetOnline(ctx, tenant, "gina", "gw-test")
	pres.MarkFreed(ctx, tenant, "gina")
	pres.SetAvailability(ctx, tenant, "gina", false)
	c.Set(ctx, callcdr.AgentCacheKey(f.TenantID, "gina"), []byte(`{}`), 0)
	t.Cleanup(func() { pres.Forget(ctx, tenant, "gina2") })

	if rec := doReq(t, h, "PATCH", "/v1/users/"+id.String(), admin, `{"sip_username":"gina2"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body)
	}
	if _, ok := c.Get(ctx, callcdr.AgentCacheKey(f.TenantID, "gina")); ok {
		t.Error("old agent cache entry survived")
	}
	if pres.IsOnline(ctx, tenant, "gina") {
		t.Error("old presence marker survived")
	}
	if _, ok := pres.FreedAt(ctx, tenant, "gina"); ok {
		t.Error("old freed stamp survived")
	}
	if _, ok := pres.CachedAvailability(ctx, tenant, "gina"); ok {
		t.Error("old availability survived")
	}
	if avail, ok := pres.CachedAvailability(ctx, tenant, "gina2"); !ok || avail {
		t.Errorf("new availability = %v,%v, want false,true", avail, ok)
	}
}

// ctxSink records each publish's type and whether its context was already
// done.
type ctxSink struct {
	types []string
	done  []bool
}

func (c *ctxSink) Publish(ctx context.Context, _, typ string, _ any) {
	c.types = append(c.types, typ)
	c.done = append(c.done, ctx.Err() != nil)
}

// The rename or delete is committed before retireSip runs: an admin whose
// client went away (request context cancelled) must not leave the agent
// connected, so the kick and the offline go out on a live context.
func TestRetireSipOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	s := NewServer(Config{JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test"})
	sink := &ctxSink{}
	s.events = sink
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.retireSip(ctx, uuid.New(), "alice")
	if len(sink.types) != 2 || sink.types[0] != events.TypeAgentKick || sink.types[1] != events.TypeAgentPresence {
		t.Fatalf("published %v, want agent.kick then agent.presence", sink.types)
	}
	for i, done := range sink.done {
		if done {
			t.Errorf("%s published on a done context", sink.types[i])
		}
	}
}
