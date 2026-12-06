package signaling

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/inq"
	"github.com/shridarpatil/tring/internal/media/room"
)

// Missed calls, gateway side. A caller who hangs up before any gateway took
// the call (or whose call the park limit ended) is put on the inbound queue's
// missed list by the api. A gateway writes that call's record and sends its
// call.ended, so every call record has the same writer whether or not the
// call was answered. This needs no phone slot, so it runs while the gateway
// is full and while it drains.

// missedWait is how long one pull blocks on an empty missed list.
const missedWait = 2 * time.Second

// missedRetry is the pause after a missed call could not be recorded (the
// database is down) before the next attempt.
const missedRetry = 2 * time.Second

// missedLog is the part of the call log that records missed calls
// (callcdr.Log has it).
type missedLog interface {
	Missed(ctx context.Context, m room.MissedCall) (wrote bool, err error)
}

// RunMissed records missed calls until ctx ends. It blocks.
func (s *Server) RunMissed(ctx context.Context) {
	in := s.cfg.Inbound
	if in == nil || in.Queue == nil {
		return
	}
	for ctx.Err() == nil {
		m, ok, err := in.Queue.PullMissed(ctx, in.Gateway, missedWait)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("missed calls: pull failed", "err", err)
				sleepCtx(ctx, missedRetry)
			}
			continue
		}
		if !ok {
			continue
		}
		// Finish the one in hand even if ctx ends: it is already off the list.
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err = s.recordMissedQueued(wctx, m)
		if err == nil {
			err = in.Queue.AckMissed(wctx, in.Gateway, m.ID)
		} else if rerr := in.Queue.RequeueMissed(wctx, in.Gateway, m.ID); rerr != nil {
			s.log.Warn("missed calls: could not give the call back; the sweeper will", "call", m.ID, "err", rerr)
		}
		cancel()
		if err != nil {
			s.log.Warn("missed calls: not recorded, will retry", "call", m.ID, "did", m.DID, "err", err)
			sleepCtx(ctx, missedRetry)
		}
	}
}

// recordMissedQueued writes the record of a call from the missed list. nil
// means it is dealt with (recorded, already recorded, or for a number that is
// not ours); an error means try again.
func (s *Server) recordMissedQueued(ctx context.Context, m inq.Missed) error {
	if s.pstnDID == nil {
		return errors.New("no phone plug attached")
	}
	tenant, flowID, err := s.pstnDID.ResolveDID(ctx, m.DID)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("missed calls: unknown number, dropping", "call", m.ID, "did", m.DID)
		return nil
	}
	if err != nil {
		return err
	}
	source := m.Source
	if source == "" {
		source = "phone"
	}
	return s.recordMissed(ctx, room.MissedCall{
		Tenant: tenant, LegID: m.ID, From: m.From, To: m.DID, Source: source,
		StartedAt: m.ParkedAt, EndedAt: m.EndedAt,
	}, flowID)
}

// recordMissed writes a missed call's record and sends call.ended to its
// flow's webhook. A flow that can't be loaded costs the webhook, not the
// record.
func (s *Server) recordMissed(ctx context.Context, m room.MissedCall, flowID string) error {
	ml, ok := s.cfg.Calls.(missedLog)
	if !ok {
		return nil // no call log: nothing records calls on this gateway
	}
	if flowID != "" {
		if flow, err := s.loadFlow(ctx, m.Tenant.String(), flowID); err != nil {
			s.log.Warn("missed calls: flow not loaded, no webhook", "flow", flowID, "err", err)
		} else if id, err := uuid.Parse(flow.EndWebhookID); err == nil {
			m.EndWebhook = id
		}
	}
	_, err := ml.Missed(ctx, m)
	return err
}

// sleepCtx waits d, or less if ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
