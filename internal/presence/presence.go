// Package presence tracks which agents are online via the media gateway.
//
// Since the ADR-001 cutover, agents connect to the gateway over a WebSocket
// instead of registering SIP with FreeSWITCH — so "is this agent online?" can
// no longer be answered by a SIP registration lookup. The gateway publishes a
// short-lived Redis key per connected agent (refreshed while the socket is up,
// gone within TTL of a disconnect/crash); the API reads it for the console's
// online badge and the orchestrator reads it to ring only connected agents on
// an IVR transfer.
//
// Whether an agent can be rung rests on three facts, each written and cleared
// only by the process that knows it first-hand (facts.go):
//
//   - online (presence:online:<tenant>:<sip>, value = holder ID): the process
//     holding the agent's presence socket. The newest socket takes it over;
//     a clear only removes the holder's own value.
//   - on a call (presence:oncall:<tenant>:<sip>, a sorted set): one member per
//     gateway holding a leg for the agent, scored with that entry's expiry
//     time. Each gateway adds, refreshes and removes only its own member, so
//     legs on two gateways never hide each other and a crashed gateway's entry
//     lapses on its own.
//   - in wrap-up (presence:wrapup:<tenant>:<sip>, value = call ID): the gateway
//     that ended the call, cleared only for that call.
//
// Ringable = online ∧ not on a call ∧ not in wrap-up, and the single status
// (Status, Facts) is derived from the three rather than stored: on_call
// whenever a live on-call entry exists (even with no online fact), else
// offline without the online fact, else wrap_up, else online.
//
// Backed by the generic internal/cache (Redis), or by an in-process store
// (NewMem) with the same semantics for a gateway without Redis. A nil *Store —
// or one built on a nil cache (Redis disabled) — reports Enabled() == false so
// callers fall back to their pre-cutover behaviour instead of treating every
// agent as offline.
package presence

import (
	"context"
	"strconv"
	"time"

	"github.com/shridarpatil/tring/internal/cache"
)

// TTL is how long an online marker survives without a refresh. The gateway
// refreshes well within this window; a crashed gateway's agents age out in TTL.
const TTL = 30 * time.Second

// FreedTTL bounds how long an agent's last-freed timestamp is retained. It
// doubles as the dashboard's "idle since", so it outlasts a working shift; past
// it the agent simply reads as "idle longest" — what longest_wait wants anyway.
const FreedTTL = 24 * time.Hour

// AvailabilityTTL bounds a cached available_for_calls. The API rewrites the key
// on every update, so this only caps drift from a missed write.
const AvailabilityTTL = 10 * time.Minute

// RefreshInterval is how often the gateway should re-mark a live agent online.
const RefreshInterval = 10 * time.Second

// Status values published per agent (the Redis key's value). Absent key = offline.
const (
	StatusOffline = "offline"
	StatusOnline  = "online"  // connected and available to ring
	StatusOnCall  = "on_call" // connected but busy on a call — don't ring
	StatusWrapUp  = "wrap_up" // connected, filling the post-call wrap-up form — don't ring
)

// Store reads/writes agent presence markers in Redis or, from NewMem, in this
// process.
type Store struct {
	b backend // nil = disabled

	// now is the clock that scores on-call entries and judges them lapsed.
	now func() time.Time
	// onCallTTL is how long an on-call entry lives without a refresh: TTL,
	// shortened only by tests.
	onCallTTL time.Duration
	// onlineTTL is how long an online fact (and its entry in the tenant's
	// online set) lives without a refresh: TTL, shortened only by tests.
	onlineTTL time.Duration
}

// New wraps a cache. A nil cache yields a disabled store (Enabled() == false).
func New(c *cache.Cache) *Store {
	s := &Store{now: time.Now, onCallTTL: TTL, onlineTTL: TTL}
	if c != nil {
		s.b = cacheBackend{c: c}
	}
	return s
}

// NewMem returns an enabled store that keeps everything in this process, for
// a gateway without Redis and for tests. It runs the same logic as New.
func NewMem() *Store {
	return NewMemAt(time.Now)
}

// NewMemAt is NewMem on the clock now, so tests (here and in the gateway) can
// let facts lapse without waiting. The store and its backend share the clock,
// so key expiry and on-call scores agree.
func NewMemAt(now func() time.Time) *Store {
	return &Store{b: newMemBackend(now), now: now, onCallTTL: TTL, onlineTTL: TTL}
}

// Enabled reports whether presence tracking is active (Redis configured, or
// the in-process store). When false, callers must NOT treat agents as offline
// — fall back to the pre-gateway behaviour (e.g. ring all agents / show
// "unknown").
func (s *Store) Enabled() bool {
	return s != nil && s.b != nil
}

func freedKey(tenant, sip string) string {
	return "presence:freed:" + tenant + ":" + sip
}

func availabilityKey(tenant, sip string) string {
	return "presence:available:" + tenant + ":" + sip
}

// CachedAvailability returns the agent's cached available_for_calls (the
// backend Away/Break flag). ok=false on a miss — read the DB and FillAvailability.
func (s *Store) CachedAvailability(ctx context.Context, tenant, sip string) (available, ok bool) {
	if !s.Enabled() {
		return false, false
	}
	v, ok := s.b.get(ctx, availabilityKey(tenant, sip))
	if !ok {
		return false, false
	}
	return string(v) == "1", true
}

// The API is the only writer that knows its value is current, so SetAvailability
// always overwrites. A DB read on a cache miss may predate an update that has
// since landed, so FillAvailability only fills an empty key: a stale fill that
// arrives after the API's write is dropped instead of overwriting it.

// SetAvailability stores the agent's new available_for_calls right after the API
// updates it.
func (s *Store) SetAvailability(ctx context.Context, tenant, sip string, available bool) {
	if !s.Enabled() {
		return
	}
	s.b.set(ctx, availabilityKey(tenant, sip), availabilityValue(available), AvailabilityTTL)
}

// FillAvailability caches available_for_calls read from the DB on a miss, unless
// the key has been written since (SETNX).
func (s *Store) FillAvailability(ctx context.Context, tenant, sip string, available bool) {
	if !s.Enabled() {
		return
	}
	_, _ = s.b.setNX(ctx, availabilityKey(tenant, sip), availabilityValue(available), AvailabilityTTL)
}

func availabilityValue(available bool) []byte {
	if available {
		return []byte("1")
	}
	return []byte("0")
}

// MarkFreed records that an agent just became free to take a call — a call
// ended, they connected, or they came back from Away — and returns the stamp
// (zero when disabled). The longest_wait ring strategy orders candidates by
// it and the dashboard shows it as idle time; an absent value sorts as "idle
// longest", so this never has to be perfectly durable.
func (s *Store) MarkFreed(ctx context.Context, tenant, sip string) time.Time {
	if !s.Enabled() {
		return time.Time{}
	}
	now := time.Now()
	s.b.set(ctx, freedKey(tenant, sip), []byte(strconv.FormatInt(now.UnixNano(), 10)), FreedTTL)
	return now
}

// FreedAt returns when an agent last became free. ok=false when unknown (never
// recorded or expired) — callers treat that as "idle longest". Only meaningful
// when Enabled().
func (s *Store) FreedAt(ctx context.Context, tenant, sip string) (time.Time, bool) {
	if !s.Enabled() {
		return time.Time{}, false
	}
	v, ok := s.b.get(ctx, freedKey(tenant, sip))
	if !ok {
		return time.Time{}, false
	}
	ns, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, ns), true
}

// Forget drops every key held for an agent's SIP username (the online,
// on-call, wrap-up and resume facts, the wrap-up form, the agent's entry in
// the tenant's online set, freed-at stamp, cached availability) once that
// name no longer exists — a rename — so nothing reads a ghost agent under
// it. Best-effort.
func (s *Store) Forget(ctx context.Context, tenant, sip string) {
	if !s.Enabled() {
		return
	}
	keys := []string{
		onlineKey(tenant, sip), onCallKey(tenant, sip), wrapUpKey(tenant, sip),
		resumeKey(tenant, sip), freedKey(tenant, sip), availabilityKey(tenant, sip),
		ringKey(tenant, sip),
	}
	// The form's key names its call, which only the wrap-up key knows.
	if callID, ok := s.b.get(ctx, wrapUpKey(tenant, sip)); ok {
		keys = append(keys, wrapUpFormKey(tenant, sip, string(callID)))
	}
	for _, k := range keys {
		_ = s.b.del(ctx, k)
	}
	_ = s.b.zrem(ctx, onlineSetKey(tenant), sip, s.now().UnixMilli())
}

// Status returns "online", "on_call", "wrap_up", or "offline", derived from
// the agent's facts (Facts). Only meaningful when Enabled().
func (s *Store) Status(ctx context.Context, tenant, sip string) string {
	return s.Facts(ctx, tenant, sip)
}

// Available reports whether an agent is a valid ring target: online, not on a
// call and not in wrap-up (Ringable). A store that cannot answer reads as not
// available. Only meaningful when Enabled().
func (s *Store) Available(ctx context.Context, tenant, sip string) bool {
	ringable, ok := s.Ringable(ctx, tenant, []string{sip})
	return ok && ringable[sip]
}

// AvailableMany reports Available for each of sips in one round trip, or
// ok=false when the store can't answer (the caller then asks one by one).
func (s *Store) AvailableMany(ctx context.Context, tenant string, sips []string) (map[string]bool, bool) {
	return s.Ringable(ctx, tenant, sips)
}

// IsOnline reports whether an agent's presence socket is held anywhere, busy
// or not. Only meaningful when Enabled().
func (s *Store) IsOnline(ctx context.Context, tenant, sip string) bool {
	if !s.Enabled() {
		return false
	}
	_, ok := s.b.get(ctx, onlineKey(tenant, sip))
	return ok
}
