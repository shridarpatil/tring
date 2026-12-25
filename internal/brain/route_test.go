package brain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/routing"
)

type fakeTeams struct {
	sips    []string
	maxWait int  // seconds; 0 → 30
	missing bool // the team doesn't exist
}

func (f fakeTeams) TeamSIPs(context.Context, uuid.UUID, string) ([]string, error) { return f.sips, nil }
func (f fakeTeams) TeamConfig(context.Context, uuid.UUID, string) (routing.TeamConfig, bool, error) {
	if f.missing {
		return routing.TeamConfig{}, false, nil
	}
	mw := f.maxWait
	if mw == 0 {
		mw = 30
	}
	return routing.TeamConfig{Strategy: "ring_all", RingSeconds: 5, MaxWait: mw, SLASeconds: 300}, true, nil
}

// answerEffects answers on the first Ring.
type answerEffects struct{ got []string }

func (e *answerEffects) Ring(_ context.Context, ordered []string, _ time.Duration) (routing.RingOutcome, error) {
	e.got = ordered
	return routing.RingOutcome{Answered: true}, nil
}
func (e *answerEffects) Hold(context.Context, time.Duration, func() bool) {}
func (e *answerEffects) Answered() (bool, string)                         { return false, "" }
func (e *answerEffects) CallerAlive(context.Context) bool                 { return true }

type fakeTransport struct{ eff *answerEffects }

func (f *fakeTransport) Prepare(_ context.Context, _ string, _ ivrdrive.Target, _ bool, members func(context.Context) []string, _, _ string) (func(context.Context) []string, routing.Effects, func()) {
	return members, f.eff, func() {}
}

// handoffTransport is a fakeTransport that also implements brain.HandoffWaiter,
// recording whether the wait was invoked and forcing its result.
type handoffTransport struct {
	fakeTransport
	resumeToCaller bool
	waited         bool
}

func (h *handoffTransport) AwaitHandoffEnd(context.Context, string) (string, bool) {
	h.waited = true
	return "completed", h.resumeToCaller
}

func newRouter(tport RingTransport) *AgentRouter {
	return NewAgentRouter(
		fakeTeams{sips: []string{"alice", "bob"}},
		routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil),
		tport, nil, nil,
	)
}

// When the transport waits for the handoff and the caller is still present after
// the agent leaves, the transfer reports "completed" so the flow continues.
func TestAgentRouterWaitsForHandoffThenCompletes(t *testing.T) {
	tp := &handoffTransport{fakeTransport: fakeTransport{eff: &answerEffects{}}, resumeToCaller: true}
	out, err := newRouter(tp).Ring(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{Team: "sales"})
	if err != nil {
		t.Fatalf("Ring err: %v", err)
	}
	if !tp.waited {
		t.Fatal("AwaitHandoffEnd was not invoked after the agent answered")
	}
	if out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
}

// When the caller leaves during the handoff, the transfer still reports
// "completed" (an agent answered) with ErrCallEnded, so the flow stops instead
// of playing a post-call node to an empty room.
func TestAgentRouterHandoffCallerGoneIsTerminal(t *testing.T) {
	tp := &handoffTransport{fakeTransport: fakeTransport{eff: &answerEffects{}}, resumeToCaller: false}
	out, err := newRouter(tp).Ring(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{Team: "sales"})
	if !errors.Is(err, ivrdrive.ErrCallEnded) {
		t.Fatalf("Ring err = %v, want ErrCallEnded", err)
	}
	if out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
}

// RingNoHandoff reports "completed" on an answer WITHOUT invoking the handoff wait,
// even when the transport implements HandoffWaiter (used by agent-initiated transfer,
// which must not resume any IVR flow).
func TestRingNoHandoffSkipsHandoffWait(t *testing.T) {
	tp := &handoffTransport{fakeTransport: fakeTransport{eff: &answerEffects{}}, resumeToCaller: true}
	got, err := newRouter(tp).RingNoHandoff(context.Background(), "11111111-1111-1111-1111-111111111111/room", ivrdrive.Target{Team: "sales"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "completed" {
		t.Fatalf("outcome = %q, want completed", got)
	}
	if tp.waited {
		t.Fatal("RingNoHandoff must not call AwaitHandoffEnd")
	}
}

// A team that stays empty for the whole max_wait is "queue_timeout".
func TestRingNoHandoffNoCandidates(t *testing.T) {
	tp := effTransport{eff: noAnswerEffects{}}
	r := NewAgentRouter(fakeTeams{sips: nil, maxWait: 1}, routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil), tp, nil, nil)
	got, _ := r.RingNoHandoff(context.Background(), "11111111-1111-1111-1111-111111111111/room", ivrdrive.Target{Team: "sales"})
	if got != "queue_timeout" {
		t.Fatalf("outcome = %q, want queue_timeout", got)
	}
}

// A transfer whose max_wait runs out reports "queue_timeout" — the Transfer
// node's "queue T/O" handle — so a flow wired to it runs. It used to be folded
// into "no_answer", leaving that handle dead.
func TestAgentRouterRingReportsQueueTimeout(t *testing.T) {
	tp := effTransport{eff: noAnswerEffects{}}
	r := NewAgentRouter(fakeTeams{sips: []string{"alice"}, maxWait: 1}, routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil), tp, nil, nil)
	got, err := r.Ring(context.Background(), uuid.New().String()+"/room", ivrdrive.Target{Team: "sales"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "queue_timeout" {
		t.Fatalf("outcome = %q, want queue_timeout", got)
	}
}

// A transfer to a team that doesn't exist (a typo, a deleted team, a bad
// {{var}}) fails over to no_answer at once instead of holding the caller for
// the default 2-minute max_wait; nobody can ever be added to it.
func TestAgentRouterUnknownTeamFailsFast(t *testing.T) {
	tp := effTransport{eff: noAnswerEffects{}}
	r := NewAgentRouter(fakeTeams{missing: true}, routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil), tp, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	got, err := r.Ring(ctx, uuid.New().String()+"/room", ivrdrive.Target{Team: "no-such-team"})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("unknown team held the caller %v, want immediate failover", took)
	}
	if got != "no_answer" {
		t.Fatalf("outcome = %q, want no_answer", got)
	}
}

func TestAgentRouterRoutesTeamTransfer(t *testing.T) {
	tenant := uuid.New()
	eff := &answerEffects{}
	ar := NewAgentRouter(
		fakeTeams{sips: []string{"alice", "bob"}},
		routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil),
		&fakeTransport{eff: eff},
		nil, nil,
	)
	out, err := ar.Ring(context.Background(), tenant.String()+"/call", ivrdrive.Target{Team: "sales", Label: "Caller"})
	if err != nil {
		t.Fatalf("Ring err: %v", err)
	}
	if out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
	if len(eff.got) == 0 {
		t.Fatalf("router was not driven with candidates")
	}
}

// Ring calls the target's Answered once an agent picks up (a transfer node's
// webhook fires then), before waiting out the call.
func TestAgentRouterCallsAnswered(t *testing.T) {
	tp := &handoffTransport{fakeTransport: fakeTransport{eff: &answerEffects{}}, resumeToCaller: true}
	answered := false
	target := ivrdrive.Target{Team: "sales", Answered: func() { answered = !tp.waited }}
	if _, err := newRouter(tp).Ring(context.Background(), uuid.New().String()+"/call", target); err != nil {
		t.Fatalf("Ring err: %v", err)
	}
	if !answered {
		t.Fatal("Answered was not called before the handoff wait")
	}
}

// fakeStints records QueueEnter/QueueLeave calls; enterID is what QueueEnter returns.
type fakeStints struct {
	enterID uuid.UUID
	enters  []stintCall
	leaves  []stintCall
}

type stintCall struct {
	id                  uuid.UUID
	room, team, outcome string
	sla                 int
}

func (f *fakeStints) QueueEnter(_ context.Context, roomID, team string, slaSeconds int) uuid.UUID {
	f.enters = append(f.enters, stintCall{room: roomID, team: team, sla: slaSeconds})
	return f.enterID
}

func (f *fakeStints) QueueLeave(_ context.Context, stintID uuid.UUID, roomID, team, outcome string) {
	f.leaves = append(f.leaves, stintCall{id: stintID, room: roomID, team: team, outcome: outcome})
}

// noAnswerEffects never answers; Hold sleeps out the window (bounded by ctx).
type noAnswerEffects struct{}

func (noAnswerEffects) Ring(context.Context, []string, time.Duration) (routing.RingOutcome, error) {
	return routing.RingOutcome{}, nil
}
func (noAnswerEffects) Hold(ctx context.Context, d time.Duration, _ func() bool) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
func (noAnswerEffects) Answered() (bool, string)         { return false, "" }
func (noAnswerEffects) CallerAlive(context.Context) bool { return true }

type effTransport struct{ eff routing.Effects }

func (f effTransport) Prepare(_ context.Context, _ string, _ ivrdrive.Target, _ bool, members func(context.Context) []string, _, _ string) (func(context.Context) []string, routing.Effects, func()) {
	return members, f.eff, func() {}
}

func newStintRouter(teams fakeTeams, tport RingTransport, stints QueueStints) *AgentRouter {
	return NewAgentRouter(teams,
		routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil),
		tport, stints, nil)
}

// An answered team transfer records one stint: enter with the team's SLA, leave "answered".
func TestAgentRouterRecordsTeamStint(t *testing.T) {
	st := &fakeStints{enterID: uuid.New()}
	room := uuid.New().String() + "/call"
	ar := newStintRouter(fakeTeams{sips: []string{"alice"}}, &fakeTransport{eff: &answerEffects{}}, st)
	if out, _ := ar.RingNoHandoff(context.Background(), room, ivrdrive.Target{Team: "support"}); out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
	if len(st.enters) != 1 || st.enters[0] != (stintCall{room: room, team: "support", sla: 300}) {
		t.Fatalf("enters = %+v", st.enters)
	}
	if len(st.leaves) != 1 || st.leaves[0] != (stintCall{id: st.enterID, room: room, team: "support", outcome: "answered"}) {
		t.Fatalf("leaves = %+v", st.leaves)
	}
}

// No answer within max wait closes the stint as "timeout".
func TestAgentRouterStintTimeout(t *testing.T) {
	st := &fakeStints{enterID: uuid.New()}
	ar := newStintRouter(fakeTeams{sips: []string{"alice"}, maxWait: 1}, effTransport{eff: noAnswerEffects{}}, st)
	if out, _ := ar.RingNoHandoff(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{Team: "support"}); out != "queue_timeout" {
		t.Fatalf("outcome = %q, want queue_timeout", out)
	}
	if len(st.leaves) != 1 || st.leaves[0].outcome != "timeout" {
		t.Fatalf("leaves = %+v, want one timeout", st.leaves)
	}
}

// A single-agent target is not a queue: no stint.
func TestAgentRouterNoStintForAgentTarget(t *testing.T) {
	st := &fakeStints{enterID: uuid.New()}
	ar := newStintRouter(fakeTeams{}, &fakeTransport{eff: &answerEffects{}}, st)
	if out, _ := ar.RingNoHandoff(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{AgentSIP: "a1"}); out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
	if len(st.enters) != 0 || len(st.leaves) != 0 {
		t.Fatalf("enters = %+v leaves = %+v, want none", st.enters, st.leaves)
	}
}

// Without a stint recorder a team transfer routes as before.
func TestAgentRouterNilStints(t *testing.T) {
	ar := newStintRouter(fakeTeams{sips: []string{"alice"}}, &fakeTransport{eff: &answerEffects{}}, nil)
	if out, _ := ar.RingNoHandoff(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{Team: "support"}); out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
}

// A failed enter (uuid.Nil) doesn't change routing; leave still runs with uuid.Nil.
func TestAgentRouterStintWhenEnterFails(t *testing.T) {
	st := &fakeStints{enterID: uuid.Nil}
	ar := newStintRouter(fakeTeams{sips: []string{"alice"}}, &fakeTransport{eff: &answerEffects{}}, st)
	if out, _ := ar.RingNoHandoff(context.Background(), uuid.New().String()+"/call", ivrdrive.Target{Team: "support"}); out != "completed" {
		t.Fatalf("outcome = %q, want completed", out)
	}
	if len(st.leaves) != 1 || st.leaves[0].id != uuid.Nil || st.leaves[0].outcome != "answered" {
		t.Fatalf("leaves = %+v, want one answered with uuid.Nil", st.leaves)
	}
}

// A single-agent transfer waits as long as its node says (the Transfer's
// max_wait), not the router's 2-minute default: with nobody answering, a
// 1-second wait reports queue_timeout straight after it.
func TestAgentRouterAgentTargetHonoursMaxWait(t *testing.T) {
	tp := effTransport{eff: noAnswerEffects{}}
	r := NewAgentRouter(fakeTeams{}, routing.NewRouter(routing.NewMemQueue(), routing.NewMemReservations(), routing.NewMemRR(), nil, nil, nil, nil), tp, nil, nil)
	start := time.Now()
	got, err := r.Ring(context.Background(), uuid.New().String()+"/room", ivrdrive.Target{AgentSIP: "alice", MaxWait: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if got != "queue_timeout" {
		t.Fatalf("outcome = %q, want queue_timeout", got)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("waited %s, want about the node's 1s max_wait", took)
	}
}
