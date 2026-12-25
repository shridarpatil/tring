package presence

import (
	"context"
	"encoding/json"
	"time"
)

func onlineKey(tenant, sip string) string {
	return "presence:online:" + tenant + ":" + sip
}

func onCallKey(tenant, sip string) string {
	return "presence:oncall:" + tenant + ":" + sip
}

func wrapUpKey(tenant, sip string) string {
	return "presence:wrapup:" + tenant + ":" + sip
}

// SetOnline records that holder (the process with the agent's presence
// socket) has the agent online, or refreshes it, for the online TTL. It
// overwrites another holder's value: the newest presence socket owns the
// agent. The agent's entry in the tenant's online set (OnlineAgents), scored
// with the same expiry in wall-clock ms, is written in the same write, and
// lapsed entries are pruned.
func (s *Store) SetOnline(ctx context.Context, tenant, sip, holder string) {
	if !s.Enabled() {
		return
	}
	now := s.now()
	_ = s.b.setAndZAdd(ctx, onlineKey(tenant, sip), []byte(holder), s.onlineTTL,
		onlineSetKey(tenant), sip, now.Add(s.onlineTTL).UnixMilli(), now.UnixMilli(), 2*s.onlineTTL)
}

// ClearOnline removes the online fact only if holder still holds it, so an
// older socket closing never logs out the agent a newer one took over. The
// agent leaves the tenant's online set in the same atomic write, and only
// when the fact was holder's: a newer holder's SetOnline can never land
// between the two and be left without its entry. It returns an error only
// when the store could not be asked: another holder's value, or none, is not
// a failure.
func (s *Store) ClearOnline(ctx context.Context, tenant, sip, holder string) error {
	if !s.Enabled() {
		return nil
	}
	_, err := s.b.compareDeleteAndZRem(ctx, onlineKey(tenant, sip), holder,
		onlineSetKey(tenant), sip, s.now().UnixMilli())
	return err
}

// SetOnCall adds or refreshes holder's entry in the agent's on-call set; it
// lapses after the on-call TTL unless refreshed. The set itself expires at
// twice that, so one nobody writes any more disappears, and each write drops
// lapsed entries.
func (s *Store) SetOnCall(ctx context.Context, tenant, sip, holder string) {
	if !s.Enabled() {
		return
	}
	now := s.now()
	_ = s.b.zadd(ctx, onCallKey(tenant, sip), holder,
		now.Add(s.onCallTTL).UnixMilli(), now.UnixMilli(), 2*s.onCallTTL)
}

// ClearOnCall removes holder's entry only. The agent stays on a call while
// another gateway's entry is live. It returns the store's error, so the
// caller can retry a clear that did not land (removing an absent entry is
// not a failure).
func (s *Store) ClearOnCall(ctx context.Context, tenant, sip, holder string) error {
	if !s.Enabled() {
		return nil
	}
	return s.b.zrem(ctx, onCallKey(tenant, sip), holder, s.now().UnixMilli())
}

// SetWrapUp records that the agent is in wrap-up after callID until ttl
// passes, replacing an earlier call's wrap-up, together with what the form
// needs (WrapUpFor): its deadline endsAt, kept at millisecond precision as
// wall-clock ms, and whether a disposition is required. Both keys are written
// with the same ttl in one write, so a refresh re-asserts both. A non-positive
// ttl writes nothing: a wrap-up key without expiry would keep the agent
// unringable for good. It returns the store's error: a wrap-up whose fact may
// not be there must not begin.
func (s *Store) SetWrapUp(ctx context.Context, tenant, sip, callID string, endsAt time.Time, require bool, ttl time.Duration) error {
	if !s.Enabled() || ttl <= 0 {
		return nil
	}
	form, _ := json.Marshal(wrapUpFormVal{EndsAtMS: endsAt.UnixMilli(), Require: require})
	return s.b.setAll(ctx, map[string][]byte{
		wrapUpKey(tenant, sip):             []byte(callID),
		wrapUpFormKey(tenant, sip, callID): form,
	}, ttl)
}

// WrapUpCall returns the call the agent is wrapping up, "" for none. known is
// false when the store could not answer, so a caller can tell "no wrap-up"
// from "could not ask" (WrapUpFor cannot). A disabled store holds no
// wrap-ups (SetWrapUp writes nothing), so it answers none.
func (s *Store) WrapUpCall(ctx context.Context, tenant, sip string) (callID string, known bool) {
	if !s.Enabled() {
		return "", true
	}
	exists, _, ok := s.b.probe(ctx, []string{wrapUpKey(tenant, sip)}, nil, s.now().UnixMilli())
	if !ok {
		return "", false
	}
	if !exists[0] {
		return "", true
	}
	v, ok := s.b.get(ctx, wrapUpKey(tenant, sip))
	if !ok {
		// It existed a moment ago: a miss now is a lapse or a failure, and
		// the two cannot be told apart.
		return "", false
	}
	return string(v), true
}

// ClearWrapUp ends the wrap-up only if it is still for callID, so a late clear
// for an earlier call never cuts short a newer one. callID's form goes in the
// same write either way: it is that call's alone, so it is stale once the call
// is cleared, and another call's form is never touched. cleared reports
// whether this call removed the wrap-up (of two clears of the same wrap-up,
// only one does). It returns an error only when the store could not be
// asked: a wrap-up for another call, or none, is not a failure.
func (s *Store) ClearWrapUp(ctx context.Context, tenant, sip, callID string) (cleared bool, err error) {
	if !s.Enabled() {
		return false, nil
	}
	return s.b.compareDeleteWith(ctx, wrapUpKey(tenant, sip), callID, wrapUpFormKey(tenant, sip, callID))
}

// agentFacts is what the store knows about one agent.
type agentFacts struct{ online, onCall, wrapUp bool }

// readFacts reads the three facts of every agent in sips in one batched read.
// ok=false when the store could not answer.
func (s *Store) readFacts(ctx context.Context, tenant string, sips []string) ([]agentFacts, bool) {
	keys := make([]string, 0, 2*len(sips))
	zsets := make([]string, 0, len(sips))
	for _, sip := range sips {
		keys = append(keys, onlineKey(tenant, sip), wrapUpKey(tenant, sip))
		zsets = append(zsets, onCallKey(tenant, sip))
	}
	exists, above, ok := s.b.probe(ctx, keys, zsets, s.now().UnixMilli())
	if !ok {
		return nil, false
	}
	out := make([]agentFacts, len(sips))
	for i := range sips {
		out[i] = agentFacts{online: exists[2*i], wrapUp: exists[2*i+1], onCall: above[i]}
	}
	return out, true
}

// Ringable reports, for each of sips, online ∧ not on a call ∧ not in
// wrap-up. ok=false when the store could not answer: treat every agent as
// not ringable.
func (s *Store) Ringable(ctx context.Context, tenant string, sips []string) (ringable map[string]bool, ok bool) {
	if !s.Enabled() {
		return nil, false
	}
	facts, ok := s.readFacts(ctx, tenant, sips)
	if !ok {
		return nil, false
	}
	ringable = make(map[string]bool, len(sips))
	for i, sip := range sips {
		f := facts[i]
		ringable[sip] = f.online && !f.onCall && !f.wrapUp
	}
	return ringable, true
}

// Offline reports whether nobody can be rung as sip until they log in: no
// presence socket and no call leg. An agent on a call whose socket dropped (a
// tab refresh) is busy, not offline. ok=false when the store could not answer,
// so a caller can tell "logged out" from "don't know".
func (s *Store) Offline(ctx context.Context, tenant, sip string) (offline, ok bool) {
	if !s.Enabled() {
		return false, false
	}
	facts, ok := s.readFacts(ctx, tenant, []string{sip})
	if !ok {
		return false, false
	}
	return !facts[0].online && !facts[0].onCall, true
}

// Facts returns the derived status of one agent. On a call comes first, with
// or without the online fact: a call leg is busy whether or not the agent's
// presence socket is up, and the api's rename guard and dashboard rely on
// seeing it. Then offline (no online fact), wrap-up, online. A store that
// cannot answer reads as offline.
func (s *Store) Facts(ctx context.Context, tenant, sip string) string {
	if !s.Enabled() {
		return StatusOffline
	}
	facts, ok := s.readFacts(ctx, tenant, []string{sip})
	if !ok {
		return StatusOffline
	}
	switch f := facts[0]; {
	case f.onCall:
		return StatusOnCall
	case !f.online:
		return StatusOffline
	case f.wrapUp:
		return StatusWrapUp
	}
	return StatusOnline
}

// CachedAvailabilityMany is CachedAvailability for many agents in one round
// trip: known[sip] is set only for agents whose flag is cached.
func (s *Store) CachedAvailabilityMany(ctx context.Context, tenant string, sips []string) (available, known map[string]bool, ok bool) {
	if !s.Enabled() {
		return nil, nil, false
	}
	keys := make([]string, len(sips))
	for i, sip := range sips {
		keys[i] = availabilityKey(tenant, sip)
	}
	vals, ok := s.b.mget(ctx, keys)
	if !ok {
		return nil, nil, false
	}
	available, known = make(map[string]bool, len(sips)), make(map[string]bool, len(sips))
	for i, sip := range sips {
		if i >= len(vals) || vals[i] == nil {
			continue
		}
		known[sip] = true
		available[sip] = string(vals[i]) == "1"
	}
	return available, known, true
}
