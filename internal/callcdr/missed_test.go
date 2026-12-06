package callcdr_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/webhook"
)

// A caller who hung up before any gateway took the call still gets a record:
// one closed row carrying the times the call actually rang, and one call.ended
// to the flow's webhook. Recording the same call again (a gateway died after
// writing, before acknowledging) writes nothing more.
func TestMissedWritesOneRecordAndWebhook(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)
	hook := uuid.New()
	start := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	end := start.Add(12 * time.Second)
	m := room.MissedCall{
		Tenant: fx.TenantID, LegID: "fs-uuid-1", From: "+919000000001", To: "+918000000001",
		Source: "phone", StartedAt: start, EndedAt: end, EndWebhook: hook,
	}

	wrote, err := l.Missed(ctx, m)
	if err != nil || !wrote {
		t.Fatalf("Missed = %v %v, want written", wrote, err)
	}
	var (
		direction, status, from, to, legID, source, cause string
		startedAt, endedAt                                time.Time
		answeredAt                                        *time.Time
		agentID                                           *uuid.UUID
		duration                                          int
	)
	if err := fx.DB.Pool.QueryRow(ctx, `
		SELECT direction::text, status::text, from_number, to_number, leg_id, source::text,
		       hangup_cause, started_at, ended_at, answered_at, agent_id, duration_seconds
		FROM calls WHERE tenant_id = $1`, fx.TenantID).
		Scan(&direction, &status, &from, &to, &legID, &source, &cause, &startedAt, &endedAt, &answeredAt, &agentID, &duration); err != nil {
		t.Fatalf("read call row: %v", err)
	}
	if direction != "inbound" || status != "ended" || cause != "missed" || source != "phone" {
		t.Errorf("direction %q status %q cause %q source %q, want inbound ended missed phone", direction, status, cause, source)
	}
	if from != m.From || to != m.To || legID != m.LegID {
		t.Errorf("from %q to %q leg %q, want %q %q %q", from, to, legID, m.From, m.To, m.LegID)
	}
	if !startedAt.Equal(start) || !endedAt.Equal(end) || duration != 12 {
		t.Errorf("started %v ended %v duration %d, want %v %v 12", startedAt, endedAt, duration, start, end)
	}
	if answeredAt != nil || agentID != nil {
		t.Errorf("answered_at %v agent %v, want neither: nobody answered", answeredAt, agentID)
	}

	spy.waitFor(t, 1)
	sent, n := spy.only(t, webhook.EventCallEnded)
	if n != 1 || spy.hookFor(webhook.EventCallEnded) != hook {
		t.Fatalf("call.ended sent %d times to %v, want once to %v", n, spy.hookFor(webhook.EventCallEnded), hook)
	}
	if sent.FromNumber != m.From || sent.ToNumber != m.To || sent.HangupCause == nil || *sent.HangupCause != "missed" {
		t.Errorf("webhook call = %+v, want the missed call", sent)
	}

	var types []string
	rows, err := fx.DB.Pool.Query(ctx, `SELECT type FROM call_events WHERE tenant_id = $1 ORDER BY at`, fx.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ string
		rows.Scan(&typ)
		types = append(types, typ)
	}
	rows.Close()
	if len(types) != 2 || types[0] != "started" || types[1] != "ended" {
		t.Errorf("timeline = %v, want started, ended", types)
	}

	if wrote, err := l.Missed(ctx, m); err != nil || wrote {
		t.Fatalf("second Missed = %v %v, want nothing written", wrote, err)
	}
	var count int
	fx.DB.Pool.QueryRow(ctx, `SELECT count(*) FROM calls WHERE tenant_id = $1`, fx.TenantID).Scan(&count)
	if _, n := spy.only(t, webhook.EventCallEnded); count != 1 || n != 1 {
		t.Fatalf("after a repeat: %d rows, %d webhooks, want 1 and 1", count, n)
	}
}

// With no webhook on the flow the record is still written.
func TestMissedWithoutWebhook(t *testing.T) {
	fx := dbtest.Setup(t)
	spy := &hookSpy{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithWebhooks(spy)
	now := time.Now()
	wrote, err := l.Missed(context.Background(), room.MissedCall{
		Tenant: fx.TenantID, LegID: "fs-uuid-2", To: "+918000000001", Source: "phone", StartedAt: now.Add(-3 * time.Second), EndedAt: now,
	})
	if err != nil || !wrote {
		t.Fatalf("Missed = %v %v, want written", wrote, err)
	}
	var from string
	fx.DB.Pool.QueryRow(context.Background(), `SELECT from_number FROM calls WHERE tenant_id = $1`, fx.TenantID).Scan(&from)
	if from != "Unknown" {
		t.Errorf("from = %q, want Unknown for a call with no caller ID", from)
	}
	if _, n := spy.only(t, webhook.EventCallEnded); n != 0 {
		t.Errorf("sent %d webhooks with none configured", n)
	}
}
