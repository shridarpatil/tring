package agentsock

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/authtoken"
)

var registerSecret = []byte("agentsock-register-secret-0123456789")

func agentToken(t *testing.T, tenant, user uuid.UUID, sip string) string {
	t.Helper()
	tok, err := authtoken.Sign(registerSecret, authtoken.Agent{TenantID: tenant, SipUsername: sip,
		RegisteredClaims: authtoken.Registered(authtoken.AudAgent, user.String(), "", time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// serveRegister runs ServePresence over a pipe for token and first, and
// returns the client end and a channel closed when ServePresence returns.
func serveRegister(t *testing.T, r *Registrar, token, first string) (net.Conn, <-chan struct{}) {
	t.Helper()
	srv, cli := net.Pipe()
	done := make(chan struct{})
	go func() { r.ServePresence(srv, nil, token, []byte(first)); close(done) }()
	t.Cleanup(func() { _ = cli.Close() })
	return cli, done
}

// refusedWith reads the one message a refused register gets and checks the
// socket is closed after it.
func refusedWith(t *testing.T, cli net.Conn, done <-chan struct{}, reason string) {
	t.Helper()
	if m := readMsg(t, cli); m.Type != wire.MsgError || m.Reason != reason {
		t.Fatalf("got %+v, want error %q", m, reason)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := wsutil.ReadServerText(cli); err == nil {
		t.Fatal("socket still open after the refusal")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServePresence did not return after refusing")
	}
}

func TestRegistrarServesCheckedAgent(t *testing.T) {
	t.Parallel()
	e, dir := directoryEnv(t, time.Hour)
	alice := uuid.New()
	dir.set("alice", alice)
	r := NewRegistrar(RegistrarConfig{Holder: e.h, JWTSecret: registerSecret})

	cli, _ := serveRegister(t, r, agentToken(t, e.tenant, alice, "alice"), `{"type":"register"}`)
	if m := readMsg(t, cli); m.Type != wire.MsgReady {
		t.Fatalf("got %+v, want ready", m)
	}
	// A standby register is parsed from the first message: it stands behind
	// the owner instead of superseding it.
	sb, _ := serveRegister(t, r, agentToken(t, e.tenant, alice, "alice"), `{"type":"register","standby":true}`)
	if m := readMsg(t, sb); m.Type != wire.MsgSuperseded {
		t.Fatalf("standby got %+v, want superseded", m)
	}
}

func TestRegistrarRefusals(t *testing.T) {
	t.Parallel()
	tenant, alice := uuid.New(), uuid.New()
	visitor, err := authtoken.Sign(registerSecret, authtoken.GatewayCall{TenantID: tenant, FlowID: uuid.NewString(),
		RegisteredClaims: authtoken.Registered(authtoken.AudGateway, "", uuid.NewString(), time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, token, first, reason string
		lookupErr                  error
	}{
		{"visitor token", visitor, `{"type":"register"}`, ReasonNotAgent, nil},
		{"not a register", agentToken(t, tenant, alice, "alice"), `{"type":"hello"}`, ReasonNotRegister, nil},
		{"deleted user", agentToken(t, tenant, uuid.New(), "gone"), `{"type":"register"}`, ReasonAgentGone, nil},
		{"sip names someone else", agentToken(t, tenant, uuid.New(), "alice"), `{"type":"register"}`, ReasonAgentGone, nil},
		{"lookup failed", agentToken(t, tenant, alice, "alice"), `{"type":"register"}`, ReasonLookupFailed, errors.New("db down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, dir := directoryEnv(t, time.Hour)
			e.tenant = tenant
			dir.set("alice", alice)
			dir.fail(tc.lookupErr)
			r := NewRegistrar(RegistrarConfig{Holder: e.h, JWTSecret: registerSecret})
			cli, done := serveRegister(t, r, tc.token, tc.first)
			refusedWith(t, cli, done, tc.reason)
			if got := e.status("alice"); got != "offline" {
				t.Fatalf("refused register left alice %q", got)
			}
		})
	}
}

// Dev tokens name no user: with rtc_dev_tokens they register unchecked, as
// they join unchecked on the gateway.
func TestRegistrarDevTokensSkipDirectory(t *testing.T) {
	t.Parallel()
	e, _ := directoryEnv(t, time.Hour) // the directory has nobody
	tok, err := authtoken.Sign(registerSecret, authtoken.Agent{TenantID: e.tenant, SipUsername: "dev",
		RegisteredClaims: authtoken.Registered(authtoken.AudAgent, "", "", time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRegistrar(RegistrarConfig{Holder: e.h, JWTSecret: registerSecret, DevTokens: true})
	cli, _ := serveRegister(t, r, tok, `{"type":"register"}`)
	if m := readMsg(t, cli); m.Type != wire.MsgReady {
		t.Fatalf("got %+v, want ready", m)
	}
}
