// What a flow simulation really does to the outside world. By default nothing:
// HTTP callbacks take a chosen outcome and no webhook goes out. An operator can
// turn each on to test a flow end to end against their backend.

package brain

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/webhook"
)

// SimWebhooks sends a tenant's registered webhook (webhook.Notifier).
type SimWebhooks interface {
	Send(tenantID, webhookID uuid.UUID, eventType string, data interface{})
}

// simEffects carries one simulation's real effects: whether http_callback
// nodes send their request and whether nodes send their "Notify webhook".
type simEffects struct {
	http     *http.Client // SSRF-guarded client for http_callback nodes (nil = ivr's default guard)
	webhooks SimWebhooks  // nil = no webhook is ever sent
	tenant   uuid.UUID
	flowID   string
	realHTTP bool
	notify   bool
	forced   string // the http_callback outcome when requests aren't real
}

// newEffects builds the effects for one run of flowID by tenant from the
// operator's input. A nil manager (the pure SimulateFlow) has no webhooks.
func (m *SimManager) newEffects(tenant uuid.UUID, flowID string, in SimInput) *simEffects {
	return &simEffects{
		http:     m.http,
		webhooks: m.webhooks,
		tenant:   tenant,
		flowID:   flowID,
		realHTTP: in.RealHTTP,
		notify:   in.NotifyWebhooks,
		forced:   httpOutcome(in),
	}
}

// httpCallback runs an http_callback node. Real: the node's own request, as a
// live call sends it (same templating, timeout and SSRF guard), with a 2xx
// JSON body's fields stored in vars; the detail shows the response status, or
// why there was none, and the variables it set. Otherwise no request is made
// and the forced outcome is taken.
func (e *simEffects) httpCallback(ctx context.Context, n *ivrNode, vars map[string]string) (outcome, detail string) {
	method := strings.ToUpper(stringFromConfig(n.Config, "method"))
	if method == "" {
		method = "GET"
	}
	if !e.realHTTP {
		return e.forced, method + " " + stringFromConfig(n.Config, "url")
	}
	timeout := time.Duration(ivr.IntFromConfig(n.Config, "timeout_seconds", 10)) * time.Second
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The request line is rendered before the response adds its own vars.
	detail = method + " " + ivr.SubstituteVars(stringFromConfig(n.Config, "url"), vars)
	res := ivr.DoHTTPCallback(rctx, n, vars, e.http)
	switch {
	case res.Status != 0:
		detail += fmt.Sprintf(" → %d", res.Status)
	case res.Err != "":
		detail += " → failed: " + res.Err
	}
	if len(res.Stash) > 0 {
		names := make([]string, 0, len(res.Stash))
		for k, v := range res.Stash {
			vars[k] = v
			names = append(names, k)
		}
		sort.Strings(names)
		detail += "; set " + strings.Join(names, ", ")
	}
	return res.Outcome, detail
}

// nodeDone sends a finished node's "Notify webhook" (config "webhook_id") as
// ivr.node, when the operator asked for webhooks. The data is a live call's,
// with "call": null (no call exists) and "simulated": true so a receiver can
// tell a test from a call. As on a call, a transfer someone answered reports
// "answered".
func (e *simEffects) nodeDone(n *ivrNode, outcome, dtmf string, vars map[string]string) {
	if !e.notify || e.webhooks == nil {
		return
	}
	hookID, err := uuid.Parse(stringFromConfig(n.Config, "webhook_id"))
	if err != nil {
		return
	}
	if n.Type == nodeTransfer && outcome == "completed" {
		outcome = "answered"
	}
	data := webhook.IVRNodeData(nil, e.flowID, n.ID, n.Type, n.Label, outcome, dtmf, copyVars(vars))
	data["simulated"] = true
	e.webhooks.Send(e.tenant, hookID, webhook.EventIVRNode, data)
}
