package presence

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/events"
)

// Publish emits an agent.presence event for the dashboard live feed: the
// agent's status and, when idleSince is not zero (the freed-at stamp), the
// moment the dashboard's idle timer restarts from. The frontend matches agents
// by sip_username. A nil sink or an empty sip publishes nothing. Both the
// presence-socket holder and the gateway's call code publish through here, so
// the event has one shape.
func Publish(ctx context.Context, sink events.Sink, tenant, sip, status string, idleSince time.Time) {
	if sink == nil || sip == "" {
		return
	}
	data := map[string]any{
		"sip_username": sip,
		"status":       status,
	}
	if !idleSince.IsZero() {
		data["idle_since"] = idleSince
	}
	sink.Publish(ctx, tenant, events.TypeAgentPresence, data)
}

// AvailabilityResolver reads an agent's available_for_calls (the backend
// Away/Break flag) from the database by SIP username (internal/flowstore
// implements it).
type AvailabilityResolver interface {
	AgentAvailable(ctx context.Context, tenantID uuid.UUID, sip string) (bool, error)
}

// availabilityFillTimeout bounds caching a flag read from the database.
const availabilityFillTimeout = 500 * time.Millisecond

// LookupAvailability reads an agent's available_for_calls through the cache,
// falling back to the database (DBAvailability). ok=false when it can't be
// known in ctx's time; err is the database's error, for the caller to log.
func (s *Store) LookupAvailability(ctx context.Context, db AvailabilityResolver, tenant, sip string) (available, ok bool, err error) {
	if available, ok := s.CachedAvailability(ctx, tenant, sip); ok {
		return available, true, nil
	}
	return s.DBAvailability(ctx, db, tenant, sip)
}

// DBAvailability reads available_for_calls from the database, for an agent
// whose flag is known not to be cached, and fills the cache. ok=false when it
// can't be known in ctx's time, including with no database to read (a nil
// db): a missing flag is never taken as available, or an Away agent would be
// rung once their cached flag expired. err is the database's error.
func (s *Store) DBAvailability(ctx context.Context, db AvailabilityResolver, tenant, sip string) (available, ok bool, err error) {
	if db == nil {
		return false, false, nil
	}
	tid, err := uuid.Parse(tenant)
	if err != nil {
		return false, false, nil
	}
	available, err = db.AgentAvailable(ctx, tid, sip)
	if err != nil {
		return false, false, err
	}
	// A fresh deadline: an answer that came late in ctx's budget must still be
	// cached, or the next read queries the database again.
	fctx, cancel := context.WithTimeout(context.Background(), availabilityFillTimeout)
	defer cancel()
	s.FillAvailability(fctx, tenant, sip, available)
	return available, true, nil
}
