package signaling

import (
	"context"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/campaign"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/webhook"
)

// Every webhook's data carries the call record as "call" (the object
// GET /v1/calls/{id} returns, null when there is no call), so a receiver finds
// the caller, agent and channel in one place for every event. Event-specific
// fields sit beside it in one named block. call.ended and call.wrapped_up are
// built by callcdr; ivr.node and campaign.attempt.finished here.

// webhookCall loads callID's record for a webhook, or nil: no call yet, a call
// log that can't load records, or a failed read (logged; the webhook still
// goes out, with "call": null).
func (s *Server) webhookCall(ctx context.Context, tenant, callID uuid.UUID) *callrow.Call {
	if callID == uuid.Nil {
		return nil
	}
	cl, ok := s.cfg.Calls.(interface {
		Call(context.Context, uuid.UUID, uuid.UUID) (callrow.Call, error)
	})
	if !ok {
		return nil
	}
	c, err := cl.Call(ctx, tenant, callID)
	if err != nil {
		s.log.Warn("webhook: call record lookup failed", "call", callID, "err", err)
		return nil
	}
	return &c
}

// nodeWebhookData is ivr.node's data: the call record and the step that
// finished. On an answered transfer call.agent_sip names who picked up: the
// agent's join stamps the call row before the ring resolves.
func nodeWebhookData(call *callrow.Call, flowID string, ev ivrdrive.NodeEvent) map[string]any {
	// A nil *callrow.Call must go out as "call": null, not a typed nil the
	// builder can't tell from a record.
	var rec any
	if call != nil {
		rec = call
	}
	return webhook.IVRNodeData(rec, flowID, ev.Node.ID, ev.Node.Type, ev.Node.Label, ev.Outcome, ev.DTMF, ev.Vars)
}

// campaignWebhookData is campaign.attempt.finished's data: the call record
// (null when the attempt never placed a call) and the attempt's result.
func campaignWebhookData(call *callrow.Call, a campaign.Attempt, status, reason string, answered bool) map[string]any {
	return map[string]any{
		"call": call,
		"campaign": map[string]any{
			"campaign_id":  a.CampaignID,
			"recipient_id": a.RecipientID,
			"attempt_id":   a.ID,
			"status":       status,
			"reason":       reason,
			"answered":     answered,
			"external_ref": a.ExternalRef,
			"test":         a.RecipientID == nil,
		},
	}
}
