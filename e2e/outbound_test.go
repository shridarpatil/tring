//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The api's control requests (connect, click-to-call, campaign attempts and
// transfers through the REST API) reach a gateway through the Redis queues,
// never over HTTP to a gateway address. Click-to-call and connect are covered
// by the calls tests; these cover the REST transfer, which goes to every live
// gateway's own queue, and what a CRM gets when no gateway is running.

// sdkTransfer is agent one's REST blind transfer (POST /v1/sdk/calls/transfer)
// to agent sip, as the CRM's own call controls send it with the agent's token.
// The call row is written as answered just after the agent joins, so a "no
// active call" refusal is retried for a few seconds.
func sdkTransfer(f *fixture, a *Agent, sip string) {
	t := f.api.t
	t.Helper()
	token, _ := f.api.AgentToken(a.id)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, body := f.api.raw("POST", "/v1/sdk/calls/transfer", token, map[string]string{"to_sip": sip})
		switch {
		case status == http.StatusOK:
			return
		case status == http.StatusConflict && strings.Contains(body, "no active call") && time.Now().Before(deadline):
			time.Sleep(200 * time.Millisecond)
		default:
			t.Fatalf("POST /v1/sdk/calls/transfer: %d %s, want 200", status, body)
		}
	}
}

// The REST transfer runs on the gateway holding the call, reached through its
// own control queue: agent two is rung, answers, and talks to the customer.
func TestTransferThroughAPI(t *testing.T) {
	testTransfer(t, false, func(f *fixture, a1 *Agent) { sdkTransfer(f, a1, f.a2Sip) })
}

// With the gateway stopped there is no live gateway to take a new call, so
// POST /v1/calls/connect answers 502 at once instead of waiting out the
// queue's deadline. Needs the gateway in its own container (E2E_SPLIT=1).
func TestConnectWithGatewayStopped(t *testing.T) {
	f := seed(t)
	gw := theGateway(t)
	gw.Stop()
	start := time.Now()
	status, body := f.api.raw("POST", "/v1/calls/connect", "", map[string]string{
		"agent_number": connectAgentNum, "client_number": customerNumber,
	})
	took := time.Since(start)
	if status != http.StatusBadGateway {
		t.Errorf("POST /v1/calls/connect with the gateway stopped: %d %s, want 502", status, body)
	}
	if took > 2*time.Second {
		t.Errorf("POST /v1/calls/connect with the gateway stopped took %v, want under 2s", took.Round(time.Millisecond))
	}
	t.Logf("connect with the gateway stopped: %d %s in %v", status, strings.TrimSpace(body), took.Round(time.Millisecond))
}
