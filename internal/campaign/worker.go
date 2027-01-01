package campaign

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Worker schedules durable attempts and forwards queued IDs to the gateway.
// Multiple API replicas share a short database allocation lock; no lock is held
// while performing network I/O. Gateway ownership is a separate durable CAS.
type Worker struct {
	Store    *Store
	Dispatch func(context.Context, uuid.UUID, uuid.UUID) error
	Log      *slog.Logger
}

// HasWork reports whether any tenant has a running or scheduled campaign or a
// queued or active attempt: everything Reserve, dispatch and stale recovery
// act on. Without it an idle install still ran the full per-tenant pass every
// tick (a transaction, the allocation lock and ~5 queries per tenant, 4x/s).
func (s *Store) HasWork(ctx context.Context) (bool, error) {
	var work bool
	err := s.Pool.QueryRow(ctx, s.Q.CampaignHasWork).Scan(&work)
	return work, err
}

func (s *Store) tenants(ctx context.Context) ([]uuid.UUID, error) {
	return s.tenantIDs(ctx, s.Pool)
}

type queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Reuse the transaction connection: taking a second pool connection while
// holding locks can starve a small pool whose other callers await those locks.
func (s *Store) tenantIDs(ctx context.Context, db queryer) ([]uuid.UUID, error) {
	rows, err := db.Query(ctx, s.Q.CampaignTenants)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Reserve makes an attempt for every pacing slot that has come due. Each
// campaign is held only to its own concurrency and calls per minute: there is
// no limit shared between campaigns or tenants.
func (s *Store) Reserve(ctx context.Context) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, s.Q.CampaignWorkerLock).Scan(&locked); err != nil || !locked {
		return err
	}
	tenants, err := s.tenantIDs(ctx, tx)
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		if _, err = tx.Exec(ctx, s.Q.CampaignComplete, tenant); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, s.Q.CampaignDue, tenant)
		if err != nil {
			return err
		}
		var due []Campaign
		for rows.Next() {
			c, e := scanJSON[Campaign](rows)
			if e != nil {
				rows.Close()
				return e
			}
			due = append(due, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, c := range due {
			if c.Prepared == nil || !c.Config.InWindow(time.Now()) {
				continue
			}
			var active int
			if err = tx.QueryRow(ctx, s.Q.CampaignOwnSlots, tenant, c.ID).Scan(&active); err != nil {
				return err
			}
			// Every slot that has come due since the last pass gets a call, so a
			// campaign's pace is not tied to how often the scheduler looks.
			for due := true; due && active < c.Config.Concurrency; active++ {
				r, err := scanJSON[Recipient](tx.QueryRow(ctx, s.Q.CampaignNextRecipient, tenant, c.ID))
				if errors.Is(err, pgx.ErrNoRows) {
					break
				}
				if err != nil {
					return err
				}
				var id uuid.UUID
				if err = tx.QueryRow(ctx, s.Q.CampaignAttemptCreate, tenant, c.ID, r.ID, r.Phone, r.ExternalRef, r.Attempts+1, JSON(Payload{c.Config, *c.Prepared})).Scan(&id); err != nil {
					return err
				}
				if _, err = tx.Exec(ctx, s.Q.CampaignReserveRecipient, tenant, r.ID); err != nil {
					return err
				}
				gap, credit := c.Config.pace()
				if err = tx.QueryRow(ctx, s.Q.CampaignDispatchAt, tenant, c.ID, gap, credit).Scan(&due); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit(ctx)
}

// Test queues a real test call with the same idempotency rules.
// Draft tests deliberately bypass delivery hours; the operator requests an immediate call.
func (s *Store) Test(ctx context.Context, tenant, id uuid.UUID, phone string, revision int) (uuid.UUID, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err = tx.QueryRow(ctx, s.Q.CampaignWorkerLock).Scan(&locked); err != nil {
		return uuid.Nil, err
	}
	if !locked {
		return uuid.Nil, errors.New("scheduler busy; retry shortly")
	}
	c, err := scanJSON[Campaign](tx.QueryRow(ctx, s.Q.CampaignLock, tenant, id))
	if err != nil {
		return uuid.Nil, err
	}
	if c.Status != "draft" || c.Prepared == nil || revision != c.Revision {
		return uuid.Nil, ErrConflict
	}
	var attempt uuid.UUID
	err = tx.QueryRow(ctx, s.Q.CampaignAttemptCreate, tenant, id, nil, phone, "Test call", 1, JSON(Payload{c.Config, *c.Prepared})).Scan(&attempt)
	if err != nil {
		return uuid.Nil, err
	}
	// A repeated test request with the same revision is rejected.
	if _, err = tx.Exec(ctx, s.Q.CampaignState, tenant, id, c.Status, c.ScheduledAt); err != nil {
		return uuid.Nil, err
	}
	return attempt, tx.Commit(ctx)
}

// paceCredit is how far behind a campaign's pacing clock may fall before the
// lost slots are dropped: two scheduler ticks, so a slow pass is caught up but
// a campaign that sat idle cannot dial a backlog at once.
const paceCredit = 0.2

// pace is the seconds between call starts and the catch-up allowance.
func (c Config) pace() (gap, credit float64) {
	gap = 60.0 / float64(c.CallsPerMinute)
	return gap, max(gap, paceCredit)
}

// Run stops dispatching when ctx is cancelled and waits for in-flight requests.
func (w *Worker) Run(ctx context.Context) {
	log := w.Log
	if log == nil {
		log = slog.Default()
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	// Dispatches in flight. A dispatch is one short control request; the cap
	// only bounds goroutines, it is far above any campaign's pace.
	slots := make(chan struct{}, 256)
	inFlight := sync.Map{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		tickCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		// One indexed EXISTS instead of the full pass when nothing is live. On
		// error, fall through: the full pass reports the problem as before.
		if work, err := w.Store.HasWork(tickCtx); err == nil && !work {
			cancel()
			continue
		}
		err := w.Store.Reserve(tickCtx)
		if err != nil {
			log.Warn("campaign scheduler failed", "err", err)
			cancel()
			continue
		}
		tenants, err := w.Store.tenants(tickCtx)
		if err != nil {
			cancel()
			continue
		}
		for _, tenant := range tenants {
			ids, err := w.Store.attemptIDs(tickCtx, w.Store.Q.CampaignStale, tenant)
			if err == nil {
				for _, id := range ids {
					if err = w.Store.Finish(tickCtx, tenant, id, "unknown", "gateway heartbeat lost; automatic retry suppressed"); err != nil {
						log.Warn("campaign recovery failed", "attempt", id, "err", err)
					}
				}
			}
			ids, err = w.Store.attemptIDs(tickCtx, w.Store.Q.CampaignQueued, tenant)
			if err != nil {
				continue
			}
			for _, id := range ids {
				if _, loaded := inFlight.LoadOrStore(id, true); loaded {
					continue
				}
				select {
				case slots <- struct{}{}:
				default:
					inFlight.Delete(id)
					continue
				}
				wg.Add(1)
				go func(tenant, id uuid.UUID) {
					defer wg.Done()
					defer func() { <-slots; inFlight.Delete(id) }()
					cctx, stop := context.WithTimeout(ctx, 3*time.Second)
					defer stop()
					if err := w.Dispatch(cctx, tenant, id); err != nil && ctx.Err() == nil {
						log.Debug("campaign dispatch deferred", "attempt", id, "err", err)
					}
				}(tenant, id)
			}
		}
		cancel()
	}
}
func (s *Store) attemptIDs(ctx context.Context, query string, tenant uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.Pool.Query(ctx, query, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
