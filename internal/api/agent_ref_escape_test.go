package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/shridarpatil/tring/internal/dbtest"
)

// A CRM keying agents by email often percent-encodes the {id} path segment
// (john@x.com → john%40x.com, e.g. Python's quote(safe="")). Go keeps a
// RawPath for such URLs and chi matches on it, so {id} stayed "john%40x.com"
// and every agent route answered "agent not found".
func TestAgentRoutesUnescapeRef(t *testing.T) {
	f := dbtest.Setup(t)
	s := newTestServer(f)
	if _, err := f.DB.Pool.Exec(context.Background(),
		`INSERT INTO users (tenant_id, sip_username) VALUES ($1, 'john+1@x.com'), ($1, 'pct%40lit')`,
		f.TenantID); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/agents/john%2B1%40x.com/token", ""},
		{http.MethodGet, "/v1/agents/john+1%40x.com", ""},
		{http.MethodPost, "/v1/agents/john%2B1%40x.com/availability", `{"available":true}`},
		// Unencoded (no RawPath) must keep working.
		{http.MethodGet, "/v1/agents/john+1@x.com/token", ""},
		// A literal % is sent as %25 and must not be decoded twice.
		{http.MethodGet, "/v1/agents/pct%2540lit", ""},
	} {
		if rec := serve(t, s, f, c.method, c.path, c.body); rec.Code != http.StatusOK {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
}
