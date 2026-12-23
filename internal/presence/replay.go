package presence

import (
	"context"
	"encoding/json"
	"time"
)

// The facts here are what a process needs about an agent whose call it does
// not hold: who is online in a tenant (a ring-all with no member list), the
// call a reloaded agent can rejoin, and the wrap-up form a new socket must
// show. Like the facts in facts.go, each is written by the process that knows
// it first-hand and cleared only by that writer.

func onlineSetKey(tenant string) string {
	return "presence:onlineset:" + tenant
}

func resumeKey(tenant, sip string) string {
	return "presence:resume:" + tenant + ":" + sip
}

// wrapUpFormKey names the call, so a clear for one call can drop that call's
// form without reading which call the wrap-up key is for.
func wrapUpFormKey(tenant, sip, callID string) string {
	return "presence:wrapupform:" + tenant + ":" + sip + ":" + callID
}

// OnlineAgents lists the tenant's agents whose online fact is live, for a
// ring-all with no member list. ok=false when the store could not answer.
//
// It reads the tenant's online set, whose members SetOnline and ClearOnline
// write together with each online key and score with its expiry in wall-clock
// ms, so a member lapses when its key does (give or take the clock skew
// between the writing process and Redis).
func (s *Store) OnlineAgents(ctx context.Context, tenant string) (sips []string, ok bool) {
	if !s.Enabled() {
		return nil, false
	}
	return s.b.zrangeAbove(ctx, onlineSetKey(tenant), s.now().UnixMilli())
}

// Resume is a call an agent's dropped leg is still holding a slot in.
type Resume struct {
	Room  string `json:"room"` // the room name as the SDK joins it (no tenant prefix)
	Phone bool   `json:"phone"`
	Auto  bool   `json:"auto"`
}

// resumeVal is the stored resume: the Resume plus the gateway holding the slot,
// which alone may clear it.
type resumeVal struct {
	Holder string `json:"holder"`
	Resume
}

// SetResume records, for ttl, that sip can rejoin r. holder is the gateway
// holding the slot. A non-positive ttl writes nothing: a resume without expiry
// would offer a call long gone.
func (s *Store) SetResume(ctx context.Context, tenant, sip, holder string, r Resume, ttl time.Duration) {
	if !s.Enabled() || ttl <= 0 {
		return
	}
	v, err := json.Marshal(resumeVal{Holder: holder, Resume: r})
	if err != nil {
		return
	}
	s.b.set(ctx, resumeKey(tenant, sip), v, ttl)
}

// ClearResume removes it if it is still holder's and still for room, in one
// atomic compare-and-delete, so a late clear never removes a newer resume. It
// returns an error only when the store could not be asked: another holder's
// or room's resume, or none, is not a failure.
func (s *Store) ClearResume(ctx context.Context, tenant, sip, holder, room string) error {
	if !s.Enabled() {
		return nil
	}
	_, err := s.b.compareJSONDelete(ctx, resumeKey(tenant, sip),
		map[string]string{"holder": holder, "room": room})
	return err
}

// ResumeFor returns the call sip can rejoin. ok=false when there is none or
// the store could not answer.
func (s *Store) ResumeFor(ctx context.Context, tenant, sip string) (Resume, bool) {
	if !s.Enabled() {
		return Resume{}, false
	}
	raw, ok := s.b.get(ctx, resumeKey(tenant, sip))
	if !ok {
		return Resume{}, false
	}
	var v resumeVal
	if json.Unmarshal(raw, &v) != nil || v.Room == "" {
		return Resume{}, false
	}
	return v.Resume, true
}

// WrapUpForm is what the wrap-up form needs.
type WrapUpForm struct {
	CallID string
	// EndsAt is the form's deadline, at millisecond precision.
	EndsAt  time.Time
	Require bool
}

// wrapUpFormVal is the stored form; ends_at_ms is wall-clock ms.
type wrapUpFormVal struct {
	EndsAtMS int64 `json:"ends_at_ms"`
	Require  bool  `json:"require"`
}

// WrapUpFor returns the agent's open wrap-up form: the call from the wrap-up
// key, then that call's details. ok=false when the agent is not in wrap-up,
// the details are missing, or the store could not answer.
func (s *Store) WrapUpFor(ctx context.Context, tenant, sip string) (WrapUpForm, bool) {
	if !s.Enabled() {
		return WrapUpForm{}, false
	}
	callID, ok := s.b.get(ctx, wrapUpKey(tenant, sip))
	if !ok {
		return WrapUpForm{}, false
	}
	raw, ok := s.b.get(ctx, wrapUpFormKey(tenant, sip, string(callID)))
	if !ok {
		return WrapUpForm{}, false
	}
	var v wrapUpFormVal
	if json.Unmarshal(raw, &v) != nil {
		return WrapUpForm{}, false
	}
	return WrapUpForm{CallID: string(callID), EndsAt: time.UnixMilli(v.EndsAtMS), Require: v.Require}, true
}
