package signaling

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/rtcrelay"
)

// Agents' presence sockets are the api's (internal/agentsock), never a
// gateway's. A test that needs one builds the holder beside its server, on
// the server's bus and presence store, the way cmd/tring wires the api role:
// agentsOf gives each server one, and apiFront serves /rtc the way the api
// does, register to that holder and everything else relayed to the server.

// testAgents is the holder built beside each test server.
var testAgents = struct {
	sync.Mutex
	m map[*Server]*agentsock.Holder
}{m: map[*Server]*agentsock.Holder{}}

// busSubscriber is the subscribe side of an in-process bus (*events.Local,
// and the test buses embedding one).
type busSubscriber interface {
	On(typ string, fn func(tenant string, data json.RawMessage))
}

// agentsOf returns the holder beside s, building it on first use from s's
// config: the same presence store, bus, dashboard sink, Away lookup and agent
// directory. Its bus handlers (agent.deliver, agent.kick) go on s's bus.
func agentsOf(s *Server) *agentsock.Holder {
	testAgents.Lock()
	defer testAgents.Unlock()
	if h := testAgents.m[s]; h != nil {
		return h
	}
	cfg := agentsock.Config{
		Presence: s.cfg.Presence, HolderID: s.cfg.HolderID, Events: s.cfg.Events,
		Bus: s.cfg.Bus, Availability: s.cfg.Availability, Logger: s.cfg.Logger,
	}
	if d, ok := s.cfg.AgentDirectory.(agentsock.AgentDirectory); ok {
		cfg.Directory = d
	}
	h := agentsock.New(cfg)
	attachLocked(s, h)
	return h
}

// setAgents makes h the holder beside s (a test that builds it differently
// from agentsOf), and puts its bus handlers on s's bus.
func setAgents(s *Server, h *agentsock.Holder) {
	testAgents.Lock()
	defer testAgents.Unlock()
	attachLocked(s, h)
}

func attachLocked(s *Server, h *agentsock.Holder) {
	testAgents.m[s] = h
	if bus, ok := s.cfg.Bus.(busSubscriber); ok {
		bus.On(events.TypeAgentDeliver, h.Deliver)
		bus.On(events.TypeAgentKick, h.KickFromBus)
	}
}

// fixedGateway locates every room on one gateway.
type fixedGateway string

func (g fixedGateway) Room(context.Context, string) (string, error) { return string(g), nil }

// apiFront serves /rtc in front of s as the api does: a register is served by
// the holder beside s (agentsOf), every other socket is relayed to s. Other
// paths (healthz, the dev-token mint) go to s directly.
func apiFront(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	return apiFrontWith(t, s, agentsOf(s))
}

// apiFrontWith is apiFront with holder h serving the registers.
func apiFrontWith(t *testing.T, s *Server, h *agentsock.Holder) *httptest.Server {
	t.Helper()
	gw := httptest.NewServer(s.Handler())
	t.Cleanup(gw.Close)
	relay := rtcrelay.New(rtcrelay.Config{
		JWTSecret: s.cfg.JWTSecret,
		Locator:   fixedGateway(gw.Listener.Addr().String()),
		Allow:     []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		Presence: agentsock.NewRegistrar(agentsock.RegistrarConfig{
			Holder: h, JWTSecret: s.cfg.JWTSecret, DevTokens: s.cfg.DevTokens, Logger: s.cfg.Logger,
		}),
	})
	mux := http.NewServeMux()
	mux.Handle("/rtc", relay)
	mux.Handle("/", s.Handler())
	front := httptest.NewServer(mux)
	t.Cleanup(func() {
		relay.Close()
		front.Close()
	})
	return front
}
