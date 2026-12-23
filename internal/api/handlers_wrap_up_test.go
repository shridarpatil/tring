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

	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/webhook"
	"github.com/shridarpatil/tring/internal/wrapup"
)

type sentHook struct {
	tenant, id uuid.UUID
	event      string
	data       interface{}
}

type fakeHooks struct {
	mu     sync.Mutex
	sent   []sentHook
	onSend func() // when set, runs after each Send is recorded
}

func (h *fakeHooks) Send(tenant, id uuid.UUID, event string, data interface{}) {
	h.mu.Lock()
	h.sent = append(h.sent, sentHook{tenant, id, event, data})
	onSend := h.onSend
	h.mu.Unlock()
	if onSend != nil {
		onSend()
	}
}

func (h *fakeHooks) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sent)
}

type wrapFix struct {
	f     *dbtest.Fixture
	s     *Server
	gw    *fakeGatewayControl
	hooks *fakeHooks
	agent uuid.UUID
	tok   string
	hook  uuid.UUID
}

func newWrapFix(t *testing.T) *wrapFix {
	t.Helper()
	f := dbtest.Setup(t)
	gw := &fakeGatewayControl{status: http.StatusNoContent}
	hooks := &fakeHooks{}
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayControlURL: gw.start(t), Webhooks: hooks})
	agent := f.AddUser(t, "agent", "wrap@example.com")
	tok, _, err := s.IssueAgentToken(agent, f.TenantID, "wrap@example.com", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return &wrapFix{f: f, s: s, gw: gw, hooks: hooks, agent: agent, tok: tok, hook: uuid.New()}
}

func (w *wrapFix) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.f.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (w *wrapFix) label(t *testing.T, table string, tenant uuid.UUID, name string, archived bool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	q := `INSERT INTO ` + table + ` (tenant_id, name, archived_at) VALUES ($1, $2, CASE WHEN $3 THEN now() END) RETURNING id`
	if err := w.f.DB.Pool.QueryRow(context.Background(), q, tenant, name, archived).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// call inserts an ended call this agent is wrapping up.
func (w *wrapFix) call(t *testing.T, owner uuid.UUID, require bool, endedAgo time.Duration, wrapEnd string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	w.exec(t, `
		INSERT INTO calls (id, tenant_id, direction, status, from_number, to_number, leg_id, source, agent_id,
		                   answered_at, ended_at, wrap_up_agent_id, wrap_up_require, wrap_up_webhook_id,
		                   wrapped_up_at, wrap_up_end)
		VALUES ($1, $2, 'inbound', 'answered', '+919800000001', 'Support', $3, 'web', $4,
		        now() - interval '3 hours', now() - $5::interval, $4, $6, $7,
		        CASE WHEN $8 = '' THEN NULL ELSE now() END, NULLIF($8, ''))`,
		id, w.f.TenantID, uuid.NewString(), owner, endedAgo.String(), require, w.hook, wrapEnd)
	return id
}

func (w *wrapFix) post(t *testing.T, body string) (int, string) {
	t.Helper()
	rec := doReq(t, w.s.Router(), "POST", "/v1/sdk/calls/wrap-up", w.tok, body)
	return rec.Code, rec.Body.String()
}

func (w *wrapFix) getCall(t *testing.T, id uuid.UUID) map[string]any {
	t.Helper()
	rec := serve(t, w.s, w.f, "GET", "/v1/calls/"+id.String(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get call: %d %s", rec.Code, rec.Body)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func saveBody(call, disp uuid.UUID, notes string, tags ...uuid.UUID) string {
	ids := []string{}
	for _, tg := range tags {
		ids = append(ids, `"`+tg.String()+`"`)
	}
	d := "null"
	if disp != uuid.Nil {
		d = `"` + disp.String() + `"`
	}
	n, _ := json.Marshal(notes)
	return `{"call_id":"` + call.String() + `","disposition_id":` + d + `,"notes":` + string(n) + `,"tag_ids":[` + strings.Join(ids, ",") + `]}`
}

func TestSaveWrapUp(t *testing.T) {
	w := newWrapFix(t)
	disp := w.label(t, "dispositions", w.f.TenantID, "Resolved", false)
	t1 := w.label(t, "call_tags", w.f.TenantID, "billing", false)
	t2 := w.label(t, "call_tags", w.f.TenantID, "vip", false)
	call := w.call(t, w.agent, false, time.Minute, "")

	if code, body := w.post(t, saveBody(call, disp, "called back", t1, t2)); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	c := w.getCall(t, call)
	if c["wrap_up_end"] != "done" || c["notes"] != "called back" || c["wrapped_up_at"] == nil {
		t.Fatalf("call = %v", c)
	}
	if d := c["disposition"].(map[string]any); d["id"] != disp.String() || d["name"] != "Resolved" {
		t.Fatalf("disposition = %v", d)
	}
	if tags := c["tags"].([]any); len(tags) != 2 {
		t.Fatalf("tags = %v", tags)
	}
	if w.hooks.count() != 1 || w.hooks.sent[0].event != webhook.EventCallWrappedUp || w.hooks.sent[0].id != w.hook {
		t.Fatalf("webhooks = %+v", w.hooks.sent)
	}
	// A second save is refused: the wrap-up is closed.
	if code, _ := w.post(t, saveBody(call, disp, "again")); code != http.StatusConflict {
		t.Fatalf("second save = %d, want 409", code)
	}
}

func TestSaveRequiresDisposition(t *testing.T) {
	w := newWrapFix(t)
	call := w.call(t, w.agent, true, time.Minute, "")
	if code, body := w.post(t, saveBody(call, uuid.Nil, "x")); code != http.StatusBadRequest {
		t.Fatalf("save: %d %s, want 400", code, body)
	}
	if c := w.getCall(t, call); c["wrapped_up_at"] != nil || c["notes"] != nil {
		t.Fatalf("something was written: %v", c)
	}
}

func TestSaveRejectsForeignIDs(t *testing.T) {
	w := newWrapFix(t)
	other, _, _ := otherTenant(t, w.f)
	live := w.label(t, "dispositions", w.f.TenantID, "Live", false)
	archived := w.label(t, "dispositions", w.f.TenantID, "Old", true)
	okTag := w.label(t, "call_tags", w.f.TenantID, "ok", false)
	foreignTag := w.label(t, "call_tags", other, "theirs", false)
	call := w.call(t, w.agent, false, time.Minute, "")

	if code, _ := w.post(t, saveBody(call, archived, "x")); code != http.StatusBadRequest {
		t.Fatalf("archived disposition = %d, want 400", code)
	}
	if code, _ := w.post(t, saveBody(call, live, "x", okTag, foreignTag)); code != http.StatusBadRequest {
		t.Fatalf("foreign tag = %d, want 400", code)
	}
	var links int
	if err := w.f.DB.Pool.QueryRow(context.Background(), `SELECT count(*) FROM call_tag_links`).Scan(&links); err != nil || links != 0 {
		t.Fatalf("links = %d (%v), want none written", links, err)
	}
	if c := w.getCall(t, call); c["wrapped_up_at"] != nil {
		t.Fatalf("a rejected save closed the wrap-up: %v", c)
	}
}

func TestSaveLimits(t *testing.T) {
	w := newWrapFix(t)
	call := w.call(t, w.agent, false, time.Minute, "")
	tags := make([]uuid.UUID, 11)
	for i := range tags {
		tags[i] = w.label(t, "call_tags", w.f.TenantID, "t"+string(rune('a'+i)), false)
	}
	if code, _ := w.post(t, saveBody(call, uuid.Nil, "x", tags...)); code != http.StatusBadRequest {
		t.Fatalf("11 tags = %d, want 400", code)
	}
	if code, _ := w.post(t, saveBody(call, uuid.Nil, strings.Repeat("a", 2001))); code != http.StatusBadRequest {
		t.Fatalf("long notes = %d, want 400", code)
	}
	if code, body := w.post(t, saveBody(call, uuid.Nil, strings.Repeat("a", 2000), tags[:10]...)); code != http.StatusOK {
		t.Fatalf("at the limits = %d %s, want 200", code, body)
	}
}

func TestSaveNotMine404(t *testing.T) {
	w := newWrapFix(t)
	other := w.f.AddUser(t, "agent", "other@example.com")
	call := w.call(t, other, false, time.Minute, "")
	if code, _ := w.post(t, saveBody(call, uuid.Nil, "x")); code != http.StatusNotFound {
		t.Fatalf("not mine = %d, want 404", code)
	}
	if code, _ := w.post(t, saveBody(uuid.New(), uuid.Nil, "x")); code != http.StatusNotFound {
		t.Fatalf("unknown call = %d, want 404", code)
	}
}

func TestSaveAfterTimeout409(t *testing.T) {
	w := newWrapFix(t)
	call := w.call(t, w.agent, false, time.Minute, "timeout")
	if code, _ := w.post(t, saveBody(call, uuid.Nil, "x")); code != http.StatusConflict {
		t.Fatalf("after timeout = %d, want 409", code)
	}
}

func TestSaveTooOld409(t *testing.T) {
	w := newWrapFix(t)
	call := w.call(t, w.agent, false, 2*time.Hour, "")
	if code, _ := w.post(t, saveBody(call, uuid.Nil, "x")); code != http.StatusConflict {
		t.Fatalf("too old = %d, want 409", code)
	}
}

func TestPatchWrapUp(t *testing.T) {
	w := newWrapFix(t)
	disp := w.label(t, "dispositions", w.f.TenantID, "Resolved", false)
	tag := w.label(t, "call_tags", w.f.TenantID, "billing", false)
	call := w.call(t, w.agent, false, time.Minute, "timeout")

	rec := serve(t, w.s, w.f, "PATCH", "/v1/calls/"+call.String()+"/wrap-up",
		`{"disposition_id":"`+disp.String()+`","tag_ids":["`+tag.String()+`"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	c := w.getCall(t, call)
	if c["wrap_up_end"] != "timeout" || c["disposition"] == nil || len(c["tags"].([]any)) != 1 {
		t.Fatalf("call = %v", c)
	}
	if w.hooks.count() != 1 {
		t.Fatalf("webhooks = %d, want 1", w.hooks.count())
	}

	// Notes alone leave disposition and tags; null disposition clears just it.
	if rec := serve(t, w.s, w.f, "PATCH", "/v1/calls/"+call.String()+"/wrap-up", `{"notes":"n"}`); rec.Code != 200 {
		t.Fatalf("notes patch: %d", rec.Code)
	}
	c = w.getCall(t, call)
	if c["notes"] != "n" || c["disposition"] == nil || len(c["tags"].([]any)) != 1 {
		t.Fatalf("absent fields changed: %v", c)
	}
	if rec := serve(t, w.s, w.f, "PATCH", "/v1/calls/"+call.String()+"/wrap-up", `{"disposition_id":null,"tag_ids":[]}`); rec.Code != 200 {
		t.Fatalf("clear patch: %d", rec.Code)
	}
	c = w.getCall(t, call)
	if c["disposition"] != nil || len(c["tags"].([]any)) != 0 || c["notes"] != "n" {
		t.Fatalf("clear failed: %v", c)
	}

	// Foreign tag rejected; unknown call 404.
	other, _, _ := otherTenant(t, w.f)
	foreign := w.label(t, "call_tags", other, "theirs", false)
	if rec := serve(t, w.s, w.f, "PATCH", "/v1/calls/"+call.String()+"/wrap-up", `{"tag_ids":["`+foreign.String()+`"]}`); rec.Code != 400 {
		t.Fatalf("foreign tag patch: %d, want 400", rec.Code)
	}
	if rec := serve(t, w.s, w.f, "PATCH", "/v1/calls/"+uuid.NewString()+"/wrap-up", `{"notes":"n"}`); rec.Code != 404 {
		t.Fatalf("unknown call patch: %d, want 404", rec.Code)
	}
}

func TestListCallsFilters(t *testing.T) {
	w := newWrapFix(t)
	dA := w.label(t, "dispositions", w.f.TenantID, "A", false)
	dB := w.label(t, "dispositions", w.f.TenantID, "B", false)
	tag := w.label(t, "call_tags", w.f.TenantID, "t", false)
	c1 := w.call(t, w.agent, false, time.Minute, "")
	c2 := w.call(t, w.agent, false, time.Minute, "")
	untagged := w.call(t, w.agent, false, time.Minute, "")
	w.exec(t, `UPDATE calls SET disposition_id = $2 WHERE id = $1`, c1, dA)
	w.exec(t, `UPDATE calls SET disposition_id = $2 WHERE id = $1`, c2, dB)
	w.exec(t, `INSERT INTO call_tag_links (tenant_id, call_id, tag_id) VALUES ($1, $2, $3)`, w.f.TenantID, c2, tag)

	list := func(q string) (ids []string, total float64, raw string) {
		rec := serve(t, w.s, w.f, "GET", "/v1/calls"+q, "")
		if rec.Code != 200 {
			t.Fatalf("list %s: %d %s", q, rec.Code, rec.Body)
		}
		var env struct {
			Items []map[string]any `json:"items"`
			Total float64          `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		for _, it := range env.Items {
			ids = append(ids, it["id"].(string))
		}
		return ids, env.Total, rec.Body.String()
	}
	if ids, total, _ := list("?disposition_id=" + dA.String()); len(ids) != 1 || ids[0] != c1.String() || total != 1 {
		t.Fatalf("disposition filter = %v total %v", ids, total)
	}
	if ids, total, _ := list("?tag_id=" + tag.String()); len(ids) != 1 || ids[0] != c2.String() || total != 1 {
		t.Fatalf("tag filter = %v total %v", ids, total)
	}
	for _, q := range []string{"?disposition_id=not-a-uuid", "?tag_id=nope", "?disposition_id=" + dA.String() + "&tag_id=x"} {
		if ids, total, _ := list(q); len(ids) != 0 || total != 0 {
			t.Fatalf("malformed filter %s = %v total %v, want none", q, ids, total)
		}
	}
	ids, total, raw := list("")
	if len(ids) != 3 || total != 3 || strings.Contains(raw, `"tags":null`) || !strings.Contains(raw, `"tags":[]`) {
		t.Fatalf("unfiltered = %v total %v raw %s (untagged %s)", ids, total, raw, untagged)
	}
}

func TestWrapUpOptionsActiveOnly(t *testing.T) {
	w := newWrapFix(t)
	w.label(t, "dispositions", w.f.TenantID, "Live", false)
	w.label(t, "dispositions", w.f.TenantID, "Old", true)
	w.label(t, "call_tags", w.f.TenantID, "live-tag", false)
	w.label(t, "call_tags", w.f.TenantID, "old-tag", true)
	out := w.options(t, w.call(t, w.agent, false, time.Minute, ""))
	if len(out.Dispositions) != 1 || out.Dispositions[0].Name != "Live" || len(out.Tags) != 1 || out.Tags[0].Name != "live-tag" {
		t.Fatalf("options = %+v", out)
	}
}

func TestPatchDoesNotClobberConcurrentSave(t *testing.T) {
	w := newWrapFix(t)
	disp := w.label(t, "dispositions", w.f.TenantID, "Resolved", false)
	tag := w.label(t, "call_tags", w.f.TenantID, "billing", false)
	oldTag := w.label(t, "call_tags", w.f.TenantID, "old", false)
	call := w.call(t, w.agent, false, time.Minute, "")
	w.exec(t, `INSERT INTO call_tag_links (tenant_id, call_id, tag_id) VALUES ($1, $2, $3)`, w.f.TenantID, call, oldTag)
	// A save that committed after the PATCH handler started.
	w.exec(t, `UPDATE calls SET disposition_id = $2, notes = 'agent notes', wrapped_up_at = now(), wrap_up_end = 'done' WHERE id = $1`, call, disp)

	path := "/v1/calls/" + call.String() + "/wrap-up"
	if rec := serve(t, w.s, w.f, "PATCH", path, `{"tag_ids":["`+tag.String()+`"]}`); rec.Code != 200 {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	c := w.getCall(t, call)
	tags := c["tags"].([]any)
	if c["notes"] != "agent notes" || c["disposition"] == nil || len(tags) != 1 || tags[0].(map[string]any)["id"] != tag.String() {
		t.Fatalf("patch clobbered the save: %v", c)
	}

	// notes:null clears notes only.
	if rec := serve(t, w.s, w.f, "PATCH", path, `{"notes":null}`); rec.Code != 200 {
		t.Fatalf("clear notes: %d %s", rec.Code, rec.Body)
	}
	c = w.getCall(t, call)
	if c["notes"] != nil || c["disposition"] == nil || len(c["tags"].([]any)) != 1 {
		t.Fatalf("notes:null changed more than notes: %v", c)
	}
}

// A client that goes away once the outcome is committed (the agent's page
// navigating after Done) must not cut the post-commit side effects short. The
// request context is cancelled from inside the webhook send — the first side
// effect — so everything after it runs on a cancelled request context.
func TestWrapUpSideEffectsSurviveCancelledRequest(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		w, _, bus, _ := newEndingWrapFix(t)
		call := w.call(t, w.agent, false, time.Minute, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.hooks.onSend = cancel
		req := httptest.NewRequest("POST", "/v1/sdk/calls/wrap-up", strings.NewReader(saveBody(call, uuid.Nil, "bye"))).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+w.tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		w.s.Router().ServeHTTP(rec, req)
		if w.hooks.count() != 1 {
			t.Fatalf("webhooks = %d, want 1", w.hooks.count())
		}
		if ends := bus.wrapUpEnds("wrap@example.com"); len(ends) != 1 || ends[0] != call.String() {
			t.Fatalf("wrap-up-ends %v, want the wrap-up ended despite the cancelled request", ends)
		}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), call.String()) {
			t.Fatalf("save = %d %s, want 200 with the call row", rec.Code, rec.Body)
		}
	})
	t.Run("patch", func(t *testing.T) {
		w := newWrapFix(t)
		call := w.call(t, w.agent, false, time.Minute, "timeout")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.hooks.onSend = cancel
		req := authedRequest(t, w.s, w.f, "PATCH", "/v1/calls/"+call.String()+"/wrap-up", `{"notes":"later"}`).WithContext(ctx)
		rec := httptest.NewRecorder()
		w.s.Router().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"notes":"later"`) {
			t.Fatalf("patch = %d %s, want 200 with the call row", rec.Code, rec.Body)
		}
		if w.hooks.count() != 1 {
			t.Fatalf("webhooks = %d, want 1", w.hooks.count())
		}
	})
}

// options fetches the wrap-up options for call.
func (w *wrapFix) options(t *testing.T, call uuid.UUID) wrapUpOptions {
	t.Helper()
	rec := doReq(t, w.s.Router(), "GET", "/v1/sdk/wrap-up-options?call_id="+call.String(), w.tok, "")
	if rec.Code != 200 {
		t.Fatalf("options: %d %s", rec.Code, rec.Body)
	}
	var out wrapUpOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// teamLabel inserts a live label limited to teams.
func (w *wrapFix) teamLabel(t *testing.T, table, name string, teams ...string) uuid.UUID {
	t.Helper()
	id := w.label(t, table, w.f.TenantID, name, false)
	link := map[string]string{"dispositions": "disposition_teams (tenant_id, disposition_id, team_name)",
		"call_tags": "call_tag_teams (tenant_id, tag_id, team_name)"}[table]
	for _, tm := range teams {
		w.exec(t, `INSERT INTO `+link+` VALUES ($1, $2, $3)`, w.f.TenantID, id, tm)
	}
	return id
}

func optionNames(o []wrapUpOption) string {
	names := []string{}
	for _, x := range o {
		names = append(names, x.Name)
	}
	return strings.Join(names, ",")
}

// The form offers shared labels plus those of the call's wrap-up team; a
// teamless call gets shared only.
func TestWrapUpOptionsPerTeam(t *testing.T) {
	w := newWrapFix(t)
	w.f.AddTeam(t, "A", nil)
	w.f.AddTeam(t, "B", nil)
	w.label(t, "dispositions", w.f.TenantID, "Shared", false)
	w.teamLabel(t, "dispositions", "A only", "A")
	w.teamLabel(t, "dispositions", "B only", "B")
	w.teamLabel(t, "dispositions", "A and B", "A", "B")
	w.label(t, "call_tags", w.f.TenantID, "shared-tag", false)
	w.teamLabel(t, "call_tags", "b-tag", "B")

	aCall := w.call(t, w.agent, false, time.Minute, "")
	w.exec(t, `UPDATE calls SET wrap_up_team = 'A' WHERE id = $1`, aCall)
	out := w.options(t, aCall)
	if got := optionNames(out.Dispositions); got != "A and B,A only,Shared" {
		t.Fatalf("team A dispositions = %s", got)
	}
	if got := optionNames(out.Tags); got != "shared-tag" {
		t.Fatalf("team A tags = %s", got)
	}

	out = w.options(t, w.call(t, w.agent, false, time.Minute, ""))
	if got := optionNames(out.Dispositions); got != "Shared" {
		t.Fatalf("teamless dispositions = %s", got)
	}

	if rec := doReq(t, w.s.Router(), "GET", "/v1/sdk/wrap-up-options", w.tok, ""); rec.Code != 400 || !strings.Contains(rec.Body.String(), "call_id required") {
		t.Fatalf("no call_id = %d %s", rec.Code, rec.Body)
	}
	other := w.call(t, w.f.AddUser(t, "agent", "other@example.com"), false, time.Minute, "")
	if rec := doReq(t, w.s.Router(), "GET", "/v1/sdk/wrap-up-options?call_id="+other.String(), w.tok, ""); rec.Code != 404 {
		t.Fatalf("someone else's call = %d, want 404", rec.Code)
	}
}

// Save and PATCH accept only labels allowed for the call's wrap-up team.
func TestWrapUpTeamRuleOnSaveAndPatch(t *testing.T) {
	w := newWrapFix(t)
	w.f.AddTeam(t, "A", nil)
	w.f.AddTeam(t, "B", nil)
	aDisp := w.teamLabel(t, "dispositions", "A only", "A")
	bDisp := w.teamLabel(t, "dispositions", "B only", "B")
	bTag := w.teamLabel(t, "call_tags", "b-tag", "B")
	shared := w.label(t, "call_tags", w.f.TenantID, "shared-tag", false)

	call := w.call(t, w.agent, false, time.Minute, "")
	w.exec(t, `UPDATE calls SET wrap_up_team = 'A' WHERE id = $1`, call)
	for _, body := range []string{saveBody(call, bDisp, ""), saveBody(call, aDisp, "", bTag)} {
		if code, out := w.post(t, body); code != 400 || !strings.Contains(out, "unknown or archived disposition or tag") {
			t.Fatalf("save %s = %d %s, want 400", body, code, out)
		}
	}
	if code, out := w.post(t, saveBody(call, aDisp, "", shared)); code != 200 {
		t.Fatalf("allowed save = %d %s", code, out)
	}

	patch := func(id uuid.UUID, body string) int {
		return serve(t, w.s, w.f, "PATCH", "/v1/calls/"+id.String()+"/wrap-up", body).Code
	}
	if c := patch(call, `{"disposition_id":"`+bDisp.String()+`"}`); c != 400 {
		t.Fatalf("patch B disposition on A call = %d, want 400", c)
	}
	if c := patch(call, `{"tag_ids":["`+bTag.String()+`"]}`); c != 400 {
		t.Fatalf("patch B tag on A call = %d, want 400", c)
	}
	// Only the ids a PATCH sets are checked.
	if c := patch(call, `{"notes":"x"}`); c != 200 {
		t.Fatalf("notes patch = %d", c)
	}
	teamless := w.call(t, w.agent, false, time.Minute, "timeout")
	if c := patch(teamless, `{"disposition_id":"`+aDisp.String()+`"}`); c != 400 {
		t.Fatalf("patch A disposition on teamless call = %d, want 400", c)
	}
	if c := patch(teamless, `{"tag_ids":["`+shared.String()+`"]}`); c != 200 {
		t.Fatalf("patch shared tag on teamless call = %d, want 200", c)
	}
}

// busSink records the agent.deliver and agent.presence messages published.
type busSink struct {
	mu  sync.Mutex
	got []events.Event
}

func (b *busSink) Publish(_ context.Context, tenant, typ string, data any) {
	raw, _ := json.Marshal(data)
	b.mu.Lock()
	b.got = append(b.got, events.Event{TenantID: tenant, Type: typ, Data: raw})
	b.mu.Unlock()
}

// wrapUpEnds returns the call ids of the wrap-up-ends published for sip.
func (b *busSink) wrapUpEnds(sip string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, e := range b.got {
		if e.Type != events.TypeAgentDeliver {
			continue
		}
		d, err := events.DecodeAgentDeliver(e.Data)
		if err != nil || d.Kind != events.KindWrapUpEnd || d.SIP != sip {
			continue
		}
		var m struct {
			CallID string `json:"call_id"`
		}
		_ = json.Unmarshal(d.Msg, &m)
		out = append(out, m.CallID)
	}
	return out
}

// statuses returns the agent.presence statuses published for sip.
func (b *busSink) statuses(sip string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, e := range b.got {
		var d struct {
			SIP    string `json:"sip_username"`
			Status string `json:"status"`
		}
		if e.Type == events.TypeAgentPresence && json.Unmarshal(e.Data, &d) == nil && d.SIP == sip {
			out = append(out, d.Status)
		}
	}
	return out
}

// newEndingWrapFix is newWrapFix with the api ending wrap-ups itself: an
// in-process presence store with the agent online and wrapping up, and the
// bus and dashboard feed recorded.
func newEndingWrapFix(t *testing.T) (*wrapFix, *presence.Store, *busSink, *busSink) {
	t.Helper()
	f := dbtest.Setup(t)
	gw := &fakeGatewayControl{status: http.StatusNoContent}
	hooks := &fakeHooks{}
	store := presence.NewMem()
	bus, dash := &busSink{}, &busSink{}
	s := NewServer(Config{
		DB: f.DB, JWTSecret: "test-secret", GatewayControlURL: gw.start(t), Webhooks: hooks, Presence: store,
		WrapUps: &wrapup.Ender{Presence: store, Events: dash, Bus: bus},
	})
	agent := f.AddUser(t, "agent", "wrap@example.com")
	tok, _, err := s.IssueAgentToken(agent, f.TenantID, "wrap@example.com", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return &wrapFix{f: f, s: s, gw: gw, hooks: hooks, agent: agent, tok: tok, hook: uuid.New()}, store, bus, dash
}

// A save ends the wrap-up in the api itself: the agent's fact goes, they are
// published online, their form is told to close, and no gateway is asked.
func TestSaveEndsWrapUpWithoutGateway(t *testing.T) {
	w, store, bus, dash := newEndingWrapFix(t)
	ctx := context.Background()
	tenant := w.f.TenantID.String()
	call := w.call(t, w.agent, false, time.Minute, "")
	store.SetOnline(ctx, tenant, "wrap@example.com", "api-1")
	store.SetWrapUp(ctx, tenant, "wrap@example.com", call.String(), time.Now().Add(time.Minute), false, time.Minute)

	if code, body := w.post(t, saveBody(call, uuid.Nil, "done")); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	w.gw.mu.Lock()
	paths := append([]string(nil), w.gw.paths...)
	w.gw.mu.Unlock()
	if len(paths) != 0 {
		t.Fatalf("gateway saw %v, want no control request", paths)
	}
	if ends := bus.wrapUpEnds("wrap@example.com"); len(ends) != 1 || ends[0] != call.String() {
		t.Fatalf("wrap-up-ends %v, want [%s]", ends, call)
	}
	if st := dash.statuses("wrap@example.com"); len(st) != 1 || st[0] != presence.StatusOnline {
		t.Fatalf("presence events %v, want [online]", st)
	}
	if got := store.Status(ctx, tenant, "wrap@example.com"); got != presence.StatusOnline {
		t.Fatalf("status %q, want online", got)
	}
	if w.hooks.count() != 1 {
		t.Fatalf("webhooks = %d, want 1", w.hooks.count())
	}
}

// A wrap-up that fell due while no api ran (a restart) is ended as soon as
// the sweeper starts: the row closed as timed out, its webhook sent once, the
// agent freed. Its deadline passed 30 s ago, so its fact (written with the
// gateway's TTL, the deadline plus wrapup.FactSlack) has already expired:
// the sweep, having won the row, frees the agent all the same.
func TestSweeperEndsOverdueOnStart(t *testing.T) {
	w, store, bus, dash := newEndingWrapFix(t)
	ctx := context.Background()
	tenant := w.f.TenantID.String()
	call := w.call(t, w.agent, false, time.Minute, "")
	w.exec(t, `UPDATE calls SET wrap_up_ends_at = now() - interval '30 seconds' WHERE id = $1`, call)
	store.SetOnline(ctx, tenant, "wrap@example.com", "api-1") // no wrap-up fact: expired

	sctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { w.s.StartWrapUpSweeper(sctx); close(stopped) }()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(bus.wrapUpEnds("wrap@example.com")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the sweeper never ended the overdue wrap-up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c := w.getCall(t, call); c["wrap_up_end"] != "timeout" {
		t.Fatalf("call = %v, want wrap_up_end timeout", c)
	}
	if w.hooks.count() != 1 || w.hooks.sent[0].event != webhook.EventCallWrappedUp || w.hooks.sent[0].id != w.hook {
		t.Fatalf("webhooks = %+v, want one call.wrapped_up", w.hooks.sent)
	}
	if st := dash.statuses("wrap@example.com"); len(st) != 1 || st[0] != presence.StatusOnline {
		t.Fatalf("presence events %v, want [online]", st)
	}
	if r, ok := store.Ringable(ctx, tenant, []string{"wrap@example.com"}); !ok || !r["wrap@example.com"] {
		t.Fatalf("ringable %v (ok=%v), want the agent ringable", r, ok)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the sweeper did not stop with its context")
	}
}
