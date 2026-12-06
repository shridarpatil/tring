package callcdr

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/webhook"
)

// MissedCause is the hangup_cause of a call nobody took: the caller hung up
// (or the park limit ended the call) while it waited for a gateway.
const MissedCause = "missed"

// Missed writes the record of a call that never reached a gateway and sends
// its call.ended. The call was never live here, so unlike Started → Ended the
// row is written closed in one statement. wrote is false when the call was
// already recorded (the caller retried after a crash): nothing is sent again.
// An error means nothing was written and the caller should try again.
func (l *Log) Missed(ctx context.Context, m room.MissedCall) (wrote bool, err error) {
	if m.From == "" {
		m.From = "Unknown" // never log a blank caller, as Started
	}
	duration := max(int(m.EndedAt.Sub(m.StartedAt).Seconds()), 0)
	var callID uuid.UUID
	err = l.db.Pool.QueryRow(ctx, l.q.CreateCallMissed,
		m.Tenant, m.From, m.To, m.LegID, m.Source, m.StartedAt, m.EndedAt, duration).Scan(&callID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cdr: create missed call: %w", err)
	}
	l.log.Info("cdr: call missed", "call", callID, "leg", m.LegID, "did", m.To, "rang_s", duration)
	l.timelineEvent(m.Tenant, callID, "started", map[string]any{
		"from": m.From, "to": m.To, "source": m.Source, "direction": "inbound",
	})
	l.timelineEvent(m.Tenant, callID, "ended", map[string]any{
		"cause": MissedCause, "duration_seconds": duration,
	})
	if l.events != nil {
		l.events.Publish(ctx, m.Tenant.String(), events.TypeCallEnded, endedEvent(callID, duration, MissedCause, m.EndedAt))
	}
	l.emitCallID(ctx, m.Tenant, callID, m.EndWebhook, webhook.EventCallEnded)
	return true, nil
}
