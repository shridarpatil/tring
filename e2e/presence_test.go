//go:build e2e

package e2e

import (
	"net/url"
	"testing"
	"time"
)

// What an agent keeps while the gateway is down: the api holds agents'
// presence sockets and ends wrap-ups, so neither depends on the gateway
// process. These tests stop and start the gateway container, so they need
// E2E_SPLIT=1 e2e/up.sh and the docker CLI; they skip otherwise.

// presenceOnAPI fails unless agents' sockets go to the api: the URL their
// token hands out is the api's, not the gateway's.
func presenceOnAPI(t *testing.T, f *fixture, agentID string) {
	t.Helper()
	_, gw := f.api.AgentToken(agentID)
	u, err := url.Parse(gw)
	if err != nil {
		t.Fatalf("agent token gateway_url %q: %v", gw, err)
	}
	if want := env("TRING_E2E_API_PORT", "8085"); u.Port() != want {
		t.Fatalf("agents connect to %s, want the api on port %s", u.Host, want)
	}
}

// stillOpen fails if the agent's presence socket has closed.
func stillOpen(t *testing.T, a *Agent, when string) {
	t.Helper()
	select {
	case <-a.pres.done:
		t.Fatalf("agent %s: presence socket closed %s", a.sip, when)
	default:
	}
}

// An agent connected to the api stays connected and online while the gateway
// restarts, and the next inbound call rings them on that same socket.
func TestGatewayRestartKeepsAgentOnline(t *testing.T) {
	f := seed(t)
	gw := theGateway(t)
	presenceOnAPI(t, f, f.a1)
	a1 := NewAgent(t, f.api, f.a1, f.a1Sip, FreqAgent1)

	gw.Stop()
	stillOpen(t, a1, "when the gateway stopped")
	if s := f.api.AgentStatus(f.a1); s != "online" {
		t.Errorf("agent status %q with the gateway stopped, want online", s)
	}
	gw.Start()
	stillOpen(t, a1, "across the gateway restart")
	f.api.WaitAgentOnline(f.a1)

	ring := TheCarrier(t).Ring(env("TRING_E2E_FS_EXTERNAL", ""), f.did, FreqCustomer)
	defer ring.Cancel()
	room, _, _ := a1.WaitIncoming(20 * time.Second)
	if room == "" {
		t.Error("the ring after the restart named no room")
	}
	stillOpen(t, a1, "after the ring")
}

// A wrap-up that is open when the gateway stops still ends at its deadline:
// the api closes the row as timed out, tells the agent's socket, and the agent
// is online again, all with no gateway running.
func TestWrapUpEndsWithGatewayStopped(t *testing.T) {
	const wrapSeconds = 15
	f := seed(t)
	gw := theGateway(t)
	team := uniq("wrap")
	f.api.CreateTeam(team)
	f.api.SetTeamWrapUp(team, wrapSeconds)
	sip := uniq("aw")
	agent := f.api.CreateAgent(sip, "Wrap-up Agent")
	f.api.AddTeamAgent(team, agent)
	did := queueDID(t, f, "6", TransferFlow(map[string]string{"team": team}))
	presenceOnAPI(t, f, agent)

	// The agent belongs to the whole test, not to one attempt: its presence
	// socket must outlive the call.
	aw := NewAgent(t, f.api, agent, sip, FreqAgent1)
	live(t, func(t *testing.T) error {
		customer := TheCarrier(t).Dial(env("TRING_E2E_FS_EXTERNAL", ""), did, FreqCustomer)
		room, _, _ := aw.WaitIncoming(15 * time.Second)
		if err := aw.Join(room); err != nil {
			customer.Hangup()
			return err
		}
		customer.Hangup()
		return nil
	})
	form := aw.next(aw.pres, "wrap-up", 15*time.Second)
	endsAt, err := time.Parse(time.RFC3339Nano, form.EndsAt)
	if err != nil || form.CallID == "" {
		t.Fatalf("wrap-up form call %q ends_at %q: %v", form.CallID, form.EndsAt, err)
	}
	if s := f.api.AgentStatus(agent); s != "wrap_up" {
		t.Errorf("agent status %q in the wrap-up, want wrap_up", s)
	}

	gw.Stop()
	if left := time.Until(endsAt); left < time.Second {
		t.Fatalf("the gateway took until %v before the deadline to stop: the test proved nothing", left)
	}
	end := aw.next(aw.pres, "wrap-up-end", time.Until(endsAt)+10*time.Second)
	ended := time.Now()
	if end.CallID != form.CallID {
		t.Errorf("wrap-up-end for call %q, want %q", end.CallID, form.CallID)
	}
	if ended.Before(endsAt.Add(-500 * time.Millisecond)) {
		t.Errorf("the wrap-up ended %v before its deadline", endsAt.Sub(ended))
	}
	stillOpen(t, aw, "during the wrap-up")
	f.api.WaitAgentOnline(agent)

	var row *CallRow
	for _, c := range f.api.Calls(did) {
		if c.ID == form.CallID {
			row = &c
		}
	}
	switch {
	case row == nil:
		t.Fatalf("no call record %s for %s", form.CallID, did)
	case row.WrapUpEnd == nil || *row.WrapUpEnd != "timeout":
		t.Errorf("call %s wrap_up_end %v, want timeout", row.ID, deref(row.WrapUpEnd))
	case row.WrappedUpAt == nil || row.WrappedUpAt.Before(endsAt.Add(-500*time.Millisecond)):
		t.Errorf("call %s wrapped_up_at %v, want at or after the deadline %v", row.ID, row.WrappedUpAt, endsAt)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}
