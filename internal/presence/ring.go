package presence

import (
	"context"
	"encoding/json"
	"time"
)

// The last ring published to an agent, written by the gateway ringing them,
// is what a presence socket that registers mid-ring reads to settle the popup
// the browser may still show: a ring and its cancel are bus messages, and one
// published while no process held the agent's socket (the holder restarted, a
// network blip) reached nobody.

func ringKey(tenant, sip string) string {
	return "presence:ring:" + tenant + ":" + sip
}

// Ring is the last ring published to an agent.
type Ring struct {
	// Room is the room name as the SDK sees it (no tenant prefix).
	Room string `json:"room"`
	// ExpiresMS is when a socket holder withdraws the popup by itself if no
	// cancel came, wall-clock ms (the ring's expires_ms on the bus).
	ExpiresMS int64 `json:"expires_ms"`
	// Cancelled is set once the ringing gateway published its cancel.
	Cancelled bool `json:"cancelled,omitempty"`
}

// SetRing records the last ring published to an agent. ttl = time to expiry +
// 60 s. A non-positive ttl writes nothing: a ring fact without expiry would
// outlive every popup.
func (s *Store) SetRing(ctx context.Context, tenant, sip string, r Ring, ttl time.Duration) error {
	return s.SetRings(ctx, tenant, []string{sip}, r, ttl)
}

// SetRings is SetRing for every agent in sips (a ring-all), as one write.
func (s *Store) SetRings(ctx context.Context, tenant string, sips []string, r Ring, ttl time.Duration) error {
	if !s.Enabled() || ttl <= 0 || len(sips) == 0 {
		return nil
	}
	v, err := json.Marshal(r)
	if err != nil {
		return err
	}
	vals := make(map[string][]byte, len(sips))
	for _, sip := range sips {
		vals[ringKey(tenant, sip)] = v
	}
	return s.b.setAll(ctx, vals, ttl)
}

// CancelRing marks it cancelled if it is still the ring for room, in one
// atomic compare-and-set that keeps its expiry: a late cancel for an older
// room never marks a newer ring cancelled. A ring for another room, or none,
// is not a failure.
func (s *Store) CancelRing(ctx context.Context, tenant, sip, room string) error {
	return s.CancelRings(ctx, tenant, []string{sip}, room)
}

// CancelRings is CancelRing for every agent in sips, as one write.
func (s *Store) CancelRings(ctx context.Context, tenant string, sips []string, room string) error {
	if !s.Enabled() || len(sips) == 0 {
		return nil
	}
	keys := make([]string, len(sips))
	for i, sip := range sips {
		keys[i] = ringKey(tenant, sip)
	}
	return s.b.compareJSONFlag(ctx, keys, "room", room, "cancelled")
}

// RingFor returns the last ring published to sip. ok=false when there is
// none or the store could not answer.
func (s *Store) RingFor(ctx context.Context, tenant, sip string) (Ring, bool) {
	if !s.Enabled() {
		return Ring{}, false
	}
	raw, ok := s.b.get(ctx, ringKey(tenant, sip))
	if !ok {
		return Ring{}, false
	}
	var r Ring
	if json.Unmarshal(raw, &r) != nil || r.Room == "" {
		return Ring{}, false
	}
	return r, true
}
