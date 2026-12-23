package signaling_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
	"github.com/shridarpatil/tring/internal/media/signaling"
)

// fakeDirectory maps sip → user id; a missing sip has no user. err, when set,
// fails every lookup.
type fakeDirectory struct {
	users map[string]uuid.UUID
	err   error
}

func (d fakeDirectory) AgentID(_ context.Context, _ uuid.UUID, sip string) (uuid.UUID, error) {
	return d.users[sip], d.err
}

func (d fakeDirectory) RecheckAgentID(ctx context.Context, tenant uuid.UUID, sip string) (uuid.UUID, error) {
	return d.AgentID(ctx, tenant, sip)
}

func mintAgent(t *testing.T, tenant, user uuid.UUID, sip string) string {
	t.Helper()
	raw, err := authtoken.Sign(testSecret, authtoken.Agent{TenantID: tenant, SipUsername: sip,
		RegisteredClaims: authtoken.Registered(authtoken.AudAgent, user.String(), "", 5*time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// dialStatus connects to /rtc and returns the HTTP status of a refused
// upgrade, or 101 when the socket opened.
func dialStatus(t *testing.T, serverURL, token string) int {
	t.Helper()
	u := strings.Replace(serverURL, "http://", "ws://", 1) + "/rtc?token=" + token
	conn, _, _, err := ws.Dial(context.Background(), u)
	if err == nil {
		_ = conn.Close()
		return http.StatusSwitchingProtocols
	}
	var se ws.StatusError
	if errors.As(err, &se) {
		return int(se)
	}
	t.Fatalf("dial: %v", err)
	return 0
}

// A deleted agent's token stays valid for its remaining minutes. The gateway
// must refuse it anyway, and refuse a token whose sip now belongs to someone
// else, rather than let the agent back in to be rung.
func TestRTCRefusesAgentWithNoCurrentUser(t *testing.T) {
	tenant, alice, newcomer := uuid.New(), uuid.New(), uuid.New()
	dir := fakeDirectory{users: map[string]uuid.UUID{"alice": alice, "reused": newcomer}}
	ts := newGatewayCfg(t, signaling.Config{AgentDirectory: dir})

	cases := []struct {
		name  string
		token string
		want  int
	}{
		{"current agent", mintAgent(t, tenant, alice, "alice"), http.StatusSwitchingProtocols},
		{"deleted agent", mintAgent(t, tenant, uuid.New(), "gone"), http.StatusUnauthorized},
		{"sip now someone else's", mintAgent(t, tenant, uuid.New(), "reused"), http.StatusUnauthorized},
		{"visitor is not checked", mintVisitorToken(t, tenant, "flow-1"), http.StatusSwitchingProtocols},
	}
	for _, c := range cases {
		if got := dialStatus(t, ts.URL, c.token); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
}

// When the user can't be looked up, the agent is refused (and retries), not let
// in unchecked.
func TestRTCAgentLookupFailureFailsClosed(t *testing.T) {
	tenant, alice := uuid.New(), uuid.New()
	ts := newGatewayCfg(t, signaling.Config{AgentDirectory: fakeDirectory{err: errors.New("db down")}})
	if got := dialStatus(t, ts.URL, mintAgent(t, tenant, alice, "alice")); got != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", got)
	}
}
