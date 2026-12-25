package ivrdrive_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/media/ivrdrive"
)

// fakePrompts records played files and notifies a channel so the test can feed
// DTMF exactly when a prompt plays (the driver drains DTMF before each prompt,
// so feeding after the play notification is race-free). Play returns at once, so
// it models a prompt that has already finished by the time DTMF is fed — fine
// for the routing/timeout tests, but barge-in needs a prompt that's still
// playing (see blockingPrompts).
type fakePrompts struct{ played chan string }

func (f *fakePrompts) Play(_ context.Context, file string) error {
	f.played <- file
	return nil
}

func (f *fakePrompts) Stop() {}

// blockingPrompts models a prompt that is STILL PLAYING: Play blocks until Stop
// flushes it (barge-in) or ctx is cancelled. started is signalled with the file
// when each prompt begins; stops counts Stop calls. This is what lets a test
// prove a digit interrupts an in-progress prompt rather than waiting it out.
type blockingPrompts struct {
	started chan string
	mu      sync.Mutex
	cur     chan struct{} // closed by Stop to end the current Play
	stops   int
}

func newBlockingPrompts() *blockingPrompts {
	return &blockingPrompts{started: make(chan string, 8)}
}

func (b *blockingPrompts) Play(ctx context.Context, file string) error {
	b.mu.Lock()
	ch := make(chan struct{})
	b.cur = ch
	b.mu.Unlock()
	b.started <- file
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingPrompts) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stops++
	if b.cur != nil {
		select {
		case <-b.cur:
		default:
			close(b.cur)
		}
		b.cur = nil
	}
}

func (b *blockingPrompts) stopCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stops
}

var _ ivr.CallDriver = (*ivrdrive.Driver)(nil)

// runFlow walks flow with d, reactively sending DTMF: when a prompt file plays,
// it sends react[file] digits. Returns the traversed path.
func runFlow(t *testing.T, d *ivrdrive.Driver, fake *fakePrompts, flow *ivr.Flow, react map[string][]string) []ivr.Step {
	t.Helper()
	done := make(chan struct{})
	var path []ivr.Step
	go func() {
		path, _ = ivr.Walk(context.Background(), flow, flow.EntryNode, d)
		close(done)
	}()
	for {
		select {
		case file := <-fake.played:
			for _, dg := range react[file] {
				d.DTMF(dg)
			}
		case <-done:
			return path
		case <-time.After(5 * time.Second):
			t.Fatal("flow walk hung")
		}
	}
}

func ids(path []ivr.Step) []string {
	out := make([]string, len(path))
	for i, s := range path {
		out[i] = s.NodeID
	}
	return out
}
func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newDriver(fake *fakePrompts, now func() time.Time) *ivrdrive.Driver {
	return ivrdrive.New(ivrdrive.Config{Prompts: fake, Now: now})
}

// fakeAgents records the ring target and returns a scripted outcome.
type fakeAgents struct {
	outcome string
	err     error
	onRing  func() // runs as the ring starts (ordering checks)
	gotRoom string
	gotTgt  ivrdrive.Target
}

func (a *fakeAgents) Ring(_ context.Context, room string, t ivrdrive.Target) (string, error) {
	a.gotRoom = room
	a.gotTgt = t
	if a.onRing != nil {
		a.onRing()
	}
	return a.outcome, a.err
}

// menuFlow: start → greeting(greeting.ogg) → menu(menu.ogg) --digit:1--> hangup(bye.ogg)
//
//	--timeout--> hangup2(timeout.ogg)
func menuFlow() *ivr.Flow {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "g", Type: ivr.NodeGreeting, Config: map[string]interface{}{"audio_file": "greeting.ogg"}},
			{ID: "m", Type: ivr.NodeMenu, Config: map[string]interface{}{
				"audio_file": "menu.ogg", "timeout_seconds": float64(1),
				"options": map[string]interface{}{"1": "sales", "2": "support"},
			}},
			{ID: "h", Type: ivr.NodeHangup, Config: map[string]interface{}{"audio_file": "bye.ogg"}},
			{ID: "h2", Type: ivr.NodeHangup, Config: map[string]interface{}{"audio_file": "timeout.ogg"}},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "g", Condition: "default"},
			{From: "g", To: "m", Condition: "default"},
			{From: "m", To: "h", Condition: "digit:1"},
			{From: "m", To: "h2", Condition: "timeout"},
		},
	}
}

func TestMenuDigitRoutesAndPlaysPrompts(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	path := runFlow(t, d, fake, menuFlow(), map[string][]string{"menu.ogg": {"1"}})

	if want := []string{"s", "g", "m", "h"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
	if want := []string{"greeting.ogg", "menu.ogg", "bye.ogg"}; !eq(d.Played(), want) {
		t.Fatalf("played = %v, want %v", d.Played(), want)
	}
}

// bargeMenuFlow: start → menu(menu.ogg, option 1) --digit:1--> h(hangup, no
// audio) / --timeout--> h2(hangup, no audio). The hangup nodes have no prompt so
// a blocking prompt fake can't stall there — only the menu prompt blocks.
func bargeMenuFlow() *ivr.Flow {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "m", Type: ivr.NodeMenu, Config: map[string]interface{}{
				"audio_file": "menu.ogg", "timeout_seconds": float64(1),
				"options": map[string]interface{}{"1": "sales"},
			}},
			{ID: "h", Type: ivr.NodeHangup},
			{ID: "h2", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "m", Condition: "default"},
			{From: "m", To: "h", Condition: "digit:1"},
			{From: "m", To: "h2", Condition: "timeout"},
		},
	}
}

// TestMenuValidDigitBargesInDuringPrompt: a valid option pressed WHILE the menu
// prompt is still playing must stop the prompt and advance immediately, not wait
// for the prompt to finish. With a still-playing prompt fake, the flow only
// completes if the driver interrupts playback on the digit.
func TestMenuValidDigitBargesInDuringPrompt(t *testing.T) {
	b := newBlockingPrompts()
	d := ivrdrive.New(ivrdrive.Config{Prompts: b})
	pathCh := make(chan []ivr.Step, 1)
	go func() {
		p, _ := ivr.Walk(context.Background(), bargeMenuFlow(), "s", d)
		pathCh <- p
	}()

	select {
	case f := <-b.started:
		if f != "menu.ogg" {
			t.Fatalf("started %q, want menu.ogg", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("menu prompt never started playing")
	}

	d.DTMF("1") // valid option pressed mid-prompt

	select {
	case p := <-pathCh:
		if want := []string{"s", "m", "h"}; !eq(ids(p), want) {
			t.Fatalf("path = %v, want %v", ids(p), want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("barge-in did not interrupt the prompt: flow hung until prompt end")
	}
	if b.stopCount() < 1 {
		t.Fatal("Stop() never called — prompt was not interrupted on the digit")
	}
}

// TestMenuInvalidDigitDoesNotInterruptPrompt locks in the chosen semantics: an
// invalid digit pressed during the prompt is ignored (prompt keeps playing); only
// a valid option barges in. If an invalid digit wrongly interrupted, the menu
// would treat it as a bad choice and replay the prompt (menu.ogg twice) or fall
// to timeout — so a single play + the digit:1 path proves invalid was ignored.
func TestMenuInvalidDigitDoesNotInterruptPrompt(t *testing.T) {
	b := newBlockingPrompts()
	d := ivrdrive.New(ivrdrive.Config{Prompts: b})
	pathCh := make(chan []ivr.Step, 1)
	go func() {
		p, _ := ivr.Walk(context.Background(), bargeMenuFlow(), "s", d)
		pathCh <- p
	}()

	select {
	case <-b.started:
	case <-time.After(2 * time.Second):
		t.Fatal("menu prompt never started playing")
	}

	d.DTMF("9") // invalid — must NOT interrupt the prompt
	d.DTMF("1") // valid — should barge in

	select {
	case p := <-pathCh:
		if want := []string{"s", "m", "h"}; !eq(ids(p), want) {
			t.Fatalf("path = %v, want %v (invalid digit must not cause retry/timeout)", ids(p), want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flow hung")
	}
	if got := d.Played(); len(got) != 1 || got[0] != "menu.ogg" {
		t.Fatalf("played = %v, want exactly one menu.ogg (invalid digit triggered a replay)", got)
	}
}

func TestMenuTimeoutBranch(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	// no DTMF fed → menu times out (1s) → timeout branch (no retries allowed)
	flow := menuFlow()
	for i := range flow.Nodes {
		if flow.Nodes[i].ID == "m" {
			flow.Nodes[i].Config["max_retries"] = float64(0)
		}
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"s", "g", "m", "h2"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
}

func TestGatherCollectsAndStores(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	flow := &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "ga", Type: ivr.NodeGather, Config: map[string]interface{}{
				"audio_file": "pin.ogg", "num_digits": float64(3),
				"timeout_seconds": float64(1), "store_as": "pin",
			}},
			{ID: "h", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "ga", Condition: "default"},
			{From: "ga", To: "h", Condition: "default"},
		},
	}
	path := runFlow(t, d, fake, flow, map[string][]string{"pin.ogg": {"1", "2", "3"}})
	if want := []string{"s", "ga", "h"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
	if got := d.Vars()["pin"]; got != "123" {
		t.Fatalf("gathered pin = %q, want 123", got)
	}
}

// The console editor writes max_digits (not num_digits) and a terminator; a
// live gather must honor both instead of stopping after one digit.
func TestGatherHonorsEditorMaxDigitsAndTerminator(t *testing.T) {
	gatherFlow := func(cfg map[string]interface{}) *ivr.Flow {
		return &ivr.Flow{
			EntryNode: "s",
			Nodes: []ivr.Node{
				{ID: "s", Type: ivr.NodeStart},
				{ID: "ga", Type: ivr.NodeGather, Config: cfg},
				{ID: "h", Type: ivr.NodeHangup},
			},
			Edges: []ivr.Edge{
				{From: "s", To: "ga", Condition: "default"},
				{From: "ga", To: "h", Condition: "default"},
			},
		}
	}

	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	runFlow(t, d, fake, gatherFlow(map[string]interface{}{
		"audio_file": "acct.ogg", "max_digits": float64(4),
		"timeout_seconds": float64(1), "store_as": "acct",
	}), map[string][]string{"acct.ogg": {"1", "2", "3", "4", "5"}})
	if got := d.Vars()["acct"]; got != "1234" {
		t.Fatalf("max_digits gather = %q, want 1234", got)
	}

	fake = &fakePrompts{played: make(chan string, 16)}
	d = newDriver(fake, nil)
	runFlow(t, d, fake, gatherFlow(map[string]interface{}{
		"audio_file": "acct.ogg", "max_digits": float64(10), "terminator": "*",
		"timeout_seconds": float64(1), "store_as": "acct",
	}), map[string][]string{"acct.ogg": {"4", "2", "*", "9"}})
	if got := d.Vars()["acct"]; got != "42" {
		t.Fatalf("terminator gather = %q, want 42", got)
	}
}

// Fewer digits than min_digits (here 2 then '#') is treated as no valid input:
// the gather takes its timeout branch and stores nothing.
func TestGatherBelowMinDigitsTimesOut(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	flow := &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "ga", Type: ivr.NodeGather, Config: map[string]interface{}{
				"audio_file": "pin.ogg", "min_digits": float64(4), "max_digits": float64(4),
				"timeout_seconds": float64(1), "store_as": "pin",
			}},
			{ID: "ok", Type: ivr.NodeHangup},
			{ID: "retry", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "ga", Condition: "default"},
			{From: "ga", To: "ok", Condition: "default"},
			{From: "ga", To: "retry", Condition: "timeout"},
		},
	}
	path := runFlow(t, d, fake, flow, map[string][]string{"pin.ogg": {"1", "2", "#"}})
	if want := []string{"s", "ga", "retry"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
	if got, ok := d.Vars()["pin"]; ok {
		t.Fatalf("pin stored as %q, want unset", got)
	}
}

func TestTransferRoutesToAgent(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "tenant/call", ClientRef: "Ticket #42"})
	flow := &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"team": "sales"}},
			{ID: "done", Type: ivr.NodeHangup},
			{ID: "vm", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "x", Condition: "default"},
			{From: "x", To: "done", Condition: "completed"},
			{From: "x", To: "vm", Condition: "no_answer"},
		},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"s", "x", "done"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v (transfer → completed)", ids(path), want)
	}
	if agents.gotRoom != "tenant/call" {
		t.Fatalf("ring room = %q, want tenant/call", agents.gotRoom)
	}
	if agents.gotTgt.Team != "sales" || agents.gotTgt.Label != "Ticket #42" {
		t.Fatalf("ring target = %+v, want team=sales label=Ticket #42", agents.gotTgt)
	}
}

func TestTransferNoAnswerBranches(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "no_answer"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r"})
	flow := &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"agent_sip": "alice"}},
			{ID: "done", Type: ivr.NodeHangup},
			{ID: "vm", Type: ivr.NodeHangup, Config: map[string]interface{}{"audio_file": "voicemail.ogg"}},
		},
		Edges: []ivr.Edge{
			{From: "x", To: "done", Condition: "completed"},
			{From: "x", To: "vm", Condition: "no_answer"},
		},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"x", "vm"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v (no_answer → voicemail)", ids(path), want)
	}
}

// A transfer's optional announcement ("this call may be recorded") plays to the
// caller before anyone rings.
func TestTransferPlaysAnnouncementBeforeRinging(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	var playedAtRing []string
	agents := &fakeAgents{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r"})
	agents.onRing = func() { playedAtRing = d.Played() }
	flow := &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"team": "sales", "audio_file": "recorded.ogg"}},
		},
	}
	runFlow(t, d, fake, flow, nil)
	if want := []string{"recorded.ogg"}; !eq(playedAtRing, want) {
		t.Fatalf("played when the ring started = %v, want %v (announcement first)", playedAtRing, want)
	}
}

// An answered transfer whose caller then hung up records "completed" (the agent
// did answer) but stops the flow: nothing after it plays to an empty line.
func TestTransferCallEndedRecordsCompletedAndStops(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed", err: ivrdrive.ErrCallEnded}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r"})
	flow := &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"team": "sales"}},
			{ID: "survey", Type: ivr.NodeHangup, Config: map[string]interface{}{"audio_file": "survey.ogg"}},
		},
		Edges: []ivr.Edge{{From: "x", To: "survey", Condition: "completed"}},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"x"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v (flow stops once the call ended)", ids(path), want)
	}
	if path[0].Outcome != "completed" {
		t.Fatalf("transfer outcome = %q, want completed", path[0].Outcome)
	}
}

func TestTransferWithoutAgentsReportsNoAnswer(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake}) // no Agents configured
	flow := &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"team": "sales"}},
			{ID: "vm", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{{From: "x", To: "vm", Condition: "no_answer"}},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"x", "vm"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
}

func TestTimingUsesInjectedClock(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	// Sunday 03:00 — a schedule open Mon–Fri 09:00–17:00 is closed → out_of_hours.
	sunday3am := func() time.Time { return time.Date(2026, 6, 14, 3, 0, 0, 0, time.UTC) }
	d := newDriver(fake, sunday3am)
	flow := &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "tm", Type: ivr.NodeTiming, Config: map[string]interface{}{
				"schedule": []interface{}{
					map[string]interface{}{"day": "monday", "enabled": true, "start_time": "09:00", "end_time": "17:00"},
				},
			}},
			{ID: "open", Type: ivr.NodeHangup},
			{ID: "closed", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "tm", Condition: "default"},
			{From: "tm", To: "open", Condition: "in_hours"},
			{From: "tm", To: "closed", Condition: "out_of_hours"},
		},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"s", "tm", "closed"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v (timing should be out_of_hours on Sunday)", ids(path), want)
	}
}

// fakeDialer records the dial request and returns a scripted outcome.
type fakeDialer struct {
	outcome string
	calls   int
	gotRoom string
	gotNum  string
	gotCID  string
	gotRing time.Duration
}

func (f *fakeDialer) Dial(_ context.Context, room, number, callerID string, ring time.Duration, _ func()) (string, error) {
	f.calls++
	f.gotRoom, f.gotNum, f.gotCID, f.gotRing = room, number, callerID, ring
	return f.outcome, nil
}

func dialFlow(cfg map[string]interface{}) *ivr.Flow {
	return &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: cfg},
			{ID: "done", Type: ivr.NodeHangup},
			{ID: "na", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "x", To: "done", Condition: "completed"},
			{From: "x", To: "na", Condition: "no_answer"},
		},
	}
}

func TestTransferDialsNumberFromHTTPVar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"dest":"+919812345678"}`))
	}))
	defer srv.Close()

	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	dialer := &fakeDialer{outcome: "completed"}
	// srv is on 127.0.0.1, which the default SSRF-guarded client refuses —
	// use the test server's own client.
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Dialer: dialer, Room: "tenant/call", HTTP: srv.Client()})
	flow := &ivr.Flow{
		EntryNode: "h",
		Nodes: []ivr.Node{
			{ID: "h", Type: ivr.NodeHTTPCallback, Config: map[string]interface{}{"url": srv.URL}},
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"number": "{{dest}}", "ring_seconds": float64(20)}},
			{ID: "done", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "h", To: "x", Condition: "http:2xx"},
			{From: "x", To: "done", Condition: "completed"},
		},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"h", "x", "done"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
	if dialer.gotNum != "+919812345678" || dialer.gotRoom != "tenant/call" || dialer.gotRing != 20*time.Second {
		t.Fatalf("dial = %+v, want +919812345678 in tenant/call ringing 20s", dialer)
	}
	if path[1].Detail != "+919812345678" {
		t.Fatalf("trace detail = %q, want the dialed number", path[1].Detail)
	}
	if agents.gotRoom != "" {
		t.Fatal("a number transfer must not ring agents")
	}
}

func TestTransferDialDefaultsRingTo30s(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	dialer := &fakeDialer{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r"})
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678"}), nil)
	if dialer.gotRing != 30*time.Second {
		t.Fatalf("ring = %v, want 30s default", dialer.gotRing)
	}
}

func TestTransferDialNoAnswerBranches(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	dialer := &fakeDialer{outcome: "no_answer"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r"})
	path := runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678"}), nil)
	if want := []string{"x", "na"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
}

func TestTransferDialWithoutDialerOrUnresolvedVarReportsNoAnswer(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	// No Dialer configured → no_answer.
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Room: "r"})
	if path := runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678"}), nil); !eq(ids(path), []string{"x", "na"}) {
		t.Fatalf("no dialer: path = %v", ids(path))
	}
	// Var never set → the template stays unresolved → no dial, no_answer.
	dialer := &fakeDialer{outcome: "completed"}
	d = ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r"})
	if path := runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "{{dest}}"}), nil); !eq(ids(path), []string{"x", "na"}) {
		t.Fatalf("unresolved var: path = %v", ids(path))
	}
	if dialer.calls != 0 {
		t.Fatalf("dialer called %d times for an unresolved number", dialer.calls)
	}
}

func TestTransferTeamFromVar(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r"})
	d.Vars()["team"] = "sales"
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"team": "{{team}}"}), nil)
	if agents.gotTgt.Team != "sales" {
		t.Fatalf("team = %q, want sales (substituted)", agents.gotTgt.Team)
	}
}

func TestTransferBlankNumberDoesNotRingAgents(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	dialer := &fakeDialer{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Dialer: dialer, Room: "r"})
	path := runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": ""}), nil)
	if !eq(ids(path), []string{"x", "na"}) {
		t.Fatalf("path = %v, want no_answer for a blank number", ids(path))
	}
	if agents.gotRoom != "" || dialer.calls != 0 {
		t.Fatal("a blank number must neither ring agents nor dial")
	}
}

// gateDialer blocks Dial until release closes — a callee still ringing.
// gateDialer rings until release (the callee answers: it calls answered), then
// talks until hangup (the callee hangs up).
type gateDialer struct {
	release chan struct{}
	hangup  chan struct{}
	outcome string
}

func (g *gateDialer) Dial(ctx context.Context, _, _, _ string, _ time.Duration, answered func()) (string, error) {
	select {
	case <-g.release:
	case <-ctx.Done():
		return "no_answer", nil
	}
	answered()
	select {
	case <-g.hangup:
	case <-ctx.Done():
	}
	return g.outcome, nil
}

func TestTransferDialPlaysHoldAudioWhileRinging(t *testing.T) {
	prompts := newBlockingPrompts()
	dialer := &gateDialer{release: make(chan struct{}), hangup: make(chan struct{}), outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{
		Prompts: prompts, Dialer: dialer, Room: "r",
		DialAudio: func() string { return "moh.ogg" },
	})
	flow := dialFlow(map[string]interface{}{"number": "+919812345678"})
	done := make(chan []ivr.Step, 1)
	go func() { p, _ := ivr.Walk(context.Background(), flow, flow.EntryNode, d); done <- p }()

	select {
	case f := <-prompts.started:
		if f != "moh.ogg" {
			t.Fatalf("played %q while ringing, want moh.ogg", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no hold audio while the number rang")
	}
	close(dialer.release) // the callee answers
	deadline := time.Now().Add(2 * time.Second)
	for prompts.stopCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if prompts.stopCount() == 0 {
		t.Fatal("hold audio was not stopped when the callee answered")
	}
	// The flow waits out the conversation: "completed" runs after it ends.
	select {
	case p := <-done:
		t.Fatalf("walk went on while the callee was still talking: %v", ids(p))
	case <-time.After(50 * time.Millisecond):
	}
	close(dialer.hangup)
	select {
	case p := <-done:
		if !eq(ids(p), []string{"x", "done"}) {
			t.Fatalf("path = %v", ids(p))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("walk hung after the callee hung up")
	}
}

// endedDialer reports an answered call whose caller then hung up.
type endedDialer struct{}

func (endedDialer) Dial(context.Context, string, string, string, time.Duration, func()) (string, error) {
	return "completed", ivrdrive.ErrCallEnded
}

// A number transfer whose caller hung up records "completed" and stops the flow.
func TestTransferDialCallEndedStops(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: endedDialer{}, Room: "r"})
	flow := dialFlow(map[string]interface{}{"number": "+919812345678"})
	path := runFlow(t, d, fake, flow, nil)
	if !eq(ids(path), []string{"x"}) || path[0].Outcome != "completed" {
		t.Fatalf("path = %v (outcome %q), want [x] completed", ids(path), path[0].Outcome)
	}
}

func TestTransferDialWithoutDialAudioPlaysNothing(t *testing.T) {
	prompts := newBlockingPrompts()
	d := ivrdrive.New(ivrdrive.Config{
		Prompts: prompts, Dialer: &fakeDialer{outcome: "no_answer"}, Room: "r",
		DialAudio: func() string { return "" }, // tenant has no hold music file
	})
	flow := dialFlow(map[string]interface{}{"number": "+919812345678"})
	if p, _ := ivr.Walk(context.Background(), flow, flow.EntryNode, d); !eq(ids(p), []string{"x", "na"}) {
		t.Fatalf("path = %v", ids(p))
	}
	select {
	case f := <-prompts.started:
		t.Fatalf("played %q with no hold music configured", f)
	default:
	}
}

func TestTransferDialPassesCallerIDFromVar(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	dialer := &fakeDialer{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r"})
	d.Vars()["cid"] = "02240000000"
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678", "caller_id": "{{cid}}"}), nil)
	if dialer.gotCID != "02240000000" {
		t.Fatalf("caller id = %q, want 02240000000", dialer.gotCID)
	}
	// Unset caller_id → "" (the trunk's rotation picks one).
	dialer2 := &fakeDialer{outcome: "completed"}
	d = ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer2, Room: "r"})
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678"}), nil)
	if dialer2.gotCID != "" {
		t.Fatalf("caller id = %q, want empty", dialer2.gotCID)
	}
}

func TestTransferDialUnresolvedCallerIDReportsNoAnswer(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	dialer := &fakeDialer{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r"})
	path := runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "+919812345678", "caller_id": "{{cid}}"}), nil)
	if !eq(ids(path), []string{"x", "na"}) || dialer.calls != 0 {
		t.Fatalf("path = %v, dials = %d; an unresolved caller_id must not dial", ids(path), dialer.calls)
	}
}

func TestTransferLabelOverridesCallerRef(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", ClientRef: "+919812345678"})
	d.Vars()["mask"] = "456"
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"team": "sales", "label": "Customer {{mask}}"}), nil)
	if agents.gotTgt.Label != "Customer 456" {
		t.Fatalf("label = %q, want the masked label, never the caller's number", agents.gotTgt.Label)
	}
}

// A masked agent's label is the flow's label rendered with {{caller}} masked:
// the rest of it (an order date) stays as written, and without a label the
// caller ref is masked as a whole.
func TestTransferMaskedLabelMasksOnlyCaller(t *testing.T) {
	for _, tc := range []struct {
		label, ref, wantLabel, wantMasked string
	}{
		{"Customer {{caller}} order 2026-11-07", "+919812345678", "Customer +919812345678 order 2026-11-07", "Customer +91••••••5678 order 2026-11-07"},
		{"", "+919812345678", "+919812345678", "+91••••••5678"},
		{"", "", "Web Caller", "Web Caller"},
	} {
		fake := &fakePrompts{played: make(chan string, 16)}
		agents := &fakeAgents{outcome: "completed"}
		d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", ClientRef: tc.ref,
			Vars: map[string]string{"caller": "+919812345678"}})
		cfg := map[string]interface{}{"team": "sales"}
		if tc.label != "" {
			cfg["label"] = tc.label
		}
		runFlow(t, d, fake, dialFlow(cfg), nil)
		if agents.gotTgt.Label != tc.wantLabel || agents.gotTgt.MaskedLabel != tc.wantMasked {
			t.Errorf("label %q: got %q / %q, want %q / %q", tc.label, agents.gotTgt.Label, agents.gotTgt.MaskedLabel, tc.wantLabel, tc.wantMasked)
		}
		if d.Vars()["caller"] != "+919812345678" {
			t.Errorf("flow var caller changed to %q", d.Vars()["caller"])
		}
	}
}

func TestSeededVarsAreAvailableToTheFlow(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	dialer := &fakeDialer{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{
		Prompts: fake, Dialer: dialer, Room: "r",
		Vars: map[string]string{"caller": "+919812345678", "did": "02240000000"},
	})
	runFlow(t, d, fake, dialFlow(map[string]interface{}{"number": "{{caller}}", "caller_id": "{{did}}"}), nil)
	if dialer.gotNum != "+919812345678" || dialer.gotCID != "02240000000" {
		t.Fatalf("dial = %+v, want caller/did vars substituted", dialer)
	}
}

// With no client injected, http_callback goes through the SSRF guard: a
// loopback URL (stand-in for 169.254.169.254 / ESL / Redis) is never fetched
// and the node takes the http:non2xx branch.
func TestHTTPCallbackRefusesLoopbackByDefault(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = w.Write([]byte(`{"secret":"x"}`))
	}))
	defer srv.Close()

	fake := &fakePrompts{played: make(chan string, 16)}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake})
	flow := &ivr.Flow{
		EntryNode: "h",
		Nodes: []ivr.Node{
			{ID: "h", Type: ivr.NodeHTTPCallback, Config: map[string]interface{}{"url": srv.URL}},
			{ID: "ok", Type: ivr.NodeHangup},
			{ID: "blocked", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "h", To: "ok", Condition: "http:2xx"},
			{From: "h", To: "blocked", Condition: "http:non2xx"},
		},
	}
	path := runFlow(t, d, fake, flow, nil)
	if want := []string{"h", "blocked"}; !eq(ids(path), want) {
		t.Fatalf("path = %v, want %v", ids(path), want)
	}
	if hit.Load() {
		t.Fatal("default client reached a loopback server")
	}
}

// An interruptible greeting stops at the caller's first keypress and moves on.
func TestGreetingInterruptibleStopsOnKeypress(t *testing.T) {
	prompts := newBlockingPrompts()
	d := ivrdrive.New(ivrdrive.Config{Prompts: prompts})
	n := &ivr.Node{ID: "g", Type: ivr.NodeGreeting, Config: map[string]interface{}{"audio_file": "welcome.ogg", "interruptible": true}}

	got := make(chan ivr.NodeResult, 1)
	go func() {
		res, err := d.Greeting(context.Background(), n)
		if err != nil {
			t.Errorf("Greeting: %v", err)
		}
		got <- res
	}()
	<-prompts.started
	d.DTMF("1")

	select {
	case res := <-got:
		if res.Outcome != "default" || res.DTMF != "1" {
			t.Fatalf("result = %+v, want default with DTMF 1", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a keypress did not interrupt the greeting")
	}
}

// A greeting that isn't interruptible plays to the end despite a keypress.
func TestGreetingNotInterruptibleIgnoresKeypress(t *testing.T) {
	prompts := newBlockingPrompts()
	d := ivrdrive.New(ivrdrive.Config{Prompts: prompts})
	n := &ivr.Node{ID: "g", Type: ivr.NodeGreeting, Config: map[string]interface{}{"audio_file": "welcome.ogg"}}

	got := make(chan ivr.NodeResult, 1)
	go func() {
		res, _ := d.Greeting(context.Background(), n)
		got <- res
	}()
	<-prompts.started
	d.DTMF("1")
	select {
	case res := <-got:
		t.Fatalf("greeting ended early on a keypress: %+v", res)
	case <-time.After(100 * time.Millisecond):
	}
	prompts.Stop() // the prompt finishes on its own
	if res := <-got; res.Outcome != "default" {
		t.Fatalf("outcome = %q, want default", res.Outcome)
	}
}

// eventLog collects the node webhook events a driver fires.
type eventLog struct {
	mu  sync.Mutex
	got []ivrdrive.NodeEvent
}

func (e *eventLog) add(ev ivrdrive.NodeEvent) {
	e.mu.Lock()
	e.got = append(e.got, ev)
	e.mu.Unlock()
}

func (e *eventLog) outcomes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []string{}
	for _, ev := range e.got {
		out = append(out, ev.Node.ID+":"+ev.Outcome)
	}
	return out
}

// A node that names a webhook fires it once it finishes, with the digits and
// the flow vars; a node without one fires nothing.
func TestNodeWebhookFiresWhenNodeFinishes(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	log := &eventLog{}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, OnNodeEvent: log.add, Vars: map[string]string{"caller": "+919800000001"}})
	flow := &ivr.Flow{
		EntryNode: "g",
		Nodes: []ivr.Node{
			{ID: "g", Type: ivr.NodeGreeting, Config: map[string]interface{}{"audio_file": "hi.ogg"}},
			{ID: "acct", Type: ivr.NodeGather, Config: map[string]interface{}{"audio_file": "acct.ogg", "max_digits": 4, "store_as": "acct", "webhook_id": "hook-1"}},
			{ID: "bye", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "g", To: "acct", Condition: "default"},
			{From: "acct", To: "bye", Condition: "default"},
		},
	}
	runFlow(t, d, fake, flow, map[string][]string{"acct.ogg": {"1", "2", "3", "4"}})
	if got := log.outcomes(); !eq(got, []string{"acct:default"}) {
		t.Fatalf("events = %v, want only acct:default", got)
	}
	ev := log.got[0]
	if ev.DTMF != "1234" || ev.Vars["acct"] != "1234" || ev.Vars["caller"] != "+919800000001" {
		t.Fatalf("event = %+v, want dtmf 1234 and the flow vars", ev)
	}
}

// A transfer fires its webhook when the agent answers — not again when the
// conversation later ends — and with no_answer when nobody picks up.
func TestTransferWebhookFiresOnAnswer(t *testing.T) {
	for _, tc := range []struct {
		outcome string
		want    []string
	}{
		{"completed", []string{"x:answered"}},
		{"no_answer", []string{"x:no_answer"}},
	} {
		fake := &fakePrompts{played: make(chan string, 16)}
		log := &eventLog{}
		agents := &fakeAgents{outcome: tc.outcome}
		d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", OnNodeEvent: log.add})
		agents.onRing = func() {
			if tc.outcome == "completed" {
				agents.gotTgt.Answered() // the router calls this once an agent picks up
			}
		}
		flow := &ivr.Flow{
			EntryNode: "x",
			Nodes:     []ivr.Node{{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"team": "sales", "webhook_id": "hook-1"}}},
		}
		runFlow(t, d, fake, flow, nil)
		if got := log.outcomes(); !eq(got, tc.want) {
			t.Fatalf("%s: events = %v, want %v", tc.outcome, got, tc.want)
		}
	}
}

// A number transfer fires on answer, once.
func TestNumberTransferWebhookFiresOnAnswer(t *testing.T) {
	log := &eventLog{}
	dialer := &gateDialer{release: make(chan struct{}), hangup: make(chan struct{}), outcome: "completed"}
	close(dialer.release)
	close(dialer.hangup)
	fake := &fakePrompts{played: make(chan string, 16)}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Dialer: dialer, Room: "r", OnNodeEvent: log.add})
	flow := dialFlow(map[string]interface{}{"number": "+919812345678", "webhook_id": "hook-1"})
	runFlow(t, d, fake, flow, nil)
	if got := log.outcomes(); !eq(got, []string{"x:answered"}) {
		t.Fatalf("events = %v, want x:answered once", got)
	}
}

// invalidMenuFlow: a menu with one option, one retry and an invalid-input
// message; max_retries and digit:1 both hang up.
func invalidMenuFlow(extra map[string]interface{}) *ivr.Flow {
	cfg := map[string]interface{}{
		"audio_file": "menu.ogg", "timeout_seconds": float64(1), "max_retries": float64(1),
		"options": map[string]interface{}{"1": "sales"},
	}
	for k, v := range extra {
		cfg[k] = v
	}
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "m", Type: ivr.NodeMenu, Config: cfg},
			{ID: "h", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "m", Condition: "default"},
			{From: "m", To: "h", Condition: "digit:1"},
			{From: "m", To: "h", Condition: "max_retries"},
		},
	}
}

// An invalid key plays the menu's invalid-input message before the menu
// re-prompts; the last invalid attempt doesn't (max_retries routes on).
func TestMenuInvalidInputPlaysMessageBeforeReprompt(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	path := runFlow(t, d, fake, invalidMenuFlow(map[string]interface{}{"invalid_audio_file": "invalid.ogg"}),
		map[string][]string{"menu.ogg": {"9"}})

	if want := []string{"menu.ogg", "invalid.ogg", "menu.ogg"}; !eq(d.Played(), want) {
		t.Fatalf("played = %v, want %v", d.Played(), want)
	}
	if got := path[len(path)-2].Outcome; got != "max_retries" {
		t.Fatalf("menu outcome = %q, want max_retries", got)
	}
}

// Without an invalid-input message the menu just re-prompts, as before.
func TestMenuInvalidInputWithoutMessageJustReprompts(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	runFlow(t, d, fake, invalidMenuFlow(nil), map[string][]string{"menu.ogg": {"9"}})
	if want := []string{"menu.ogg", "menu.ogg"}; !eq(d.Played(), want) {
		t.Fatalf("played = %v, want %v", d.Played(), want)
	}
}

// Silence counts as a try, like an invalid key: the menu replays its prompt
// until max_retries is used up, then leaves via timeout.
func TestMenuSilenceRepromptsThenTimesOut(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	flow := invalidMenuFlow(nil)
	flow.Edges = append(flow.Edges, ivr.Edge{From: "m", To: "h", Condition: "timeout"})
	path := runFlow(t, d, fake, flow, nil)

	if want := []string{"menu.ogg", "menu.ogg"}; !eq(d.Played(), want) {
		t.Fatalf("played = %v, want the prompt replayed once after silence", d.Played())
	}
	if got := path[len(path)-2].Outcome; got != "timeout" {
		t.Fatalf("menu outcome = %q, want timeout", got)
	}
}

// Silence and invalid keys share max_retries; how the last try ended picks
// the exit: an invalid key then silence leaves via timeout.
func TestMenuInvalidThenSilenceLeavesViaTimeout(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	flow := invalidMenuFlow(map[string]interface{}{"invalid_audio_file": "invalid.ogg"})
	flow.Edges = append(flow.Edges, ivr.Edge{From: "m", To: "h", Condition: "timeout"})

	done := make(chan []ivr.Step, 1)
	go func() {
		p, _ := ivr.Walk(context.Background(), flow, flow.EntryNode, d)
		done <- p
	}()
	first := true
	for {
		select {
		case f := <-fake.played:
			if f == "menu.ogg" && first {
				first = false
				d.DTMF("9") // first try: invalid; the second try stays silent
			}
		case p := <-done:
			if want := []string{"menu.ogg", "invalid.ogg", "menu.ogg"}; !eq(d.Played(), want) {
				t.Fatalf("played = %v, want %v", d.Played(), want)
			}
			if got := p[len(p)-2].Outcome; got != "timeout" {
				t.Fatalf("menu outcome = %q, want timeout (the last try was silent)", got)
			}
			return
		case <-time.After(5 * time.Second):
			t.Fatal("flow walk hung")
		}
	}
}

// goto_flow loads the linked flow and the call carries on there — it used to
// end the call at the goto node.
func TestGotoFlowContinuesInTheLinkedFlow(t *testing.T) {
	target := &ivr.Flow{
		EntryNode: "g2",
		Nodes:     []ivr.Node{{ID: "g2", Type: ivr.NodeGreeting, Config: map[string]any{"audio_file": "second.ogg"}}},
	}
	first := &ivr.Flow{
		EntryNode: "j",
		Nodes:     []ivr.Node{{ID: "j", Type: ivr.NodeGotoFlow, Config: map[string]any{"flow_id": "flow-2"}}},
	}
	fake := &fakePrompts{played: make(chan string, 4)}
	var asked string
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, LoadFlow: func(_ context.Context, id string) (*ivr.Flow, error) {
		asked = id
		return target, nil
	}})
	path, err := ivr.Walk(context.Background(), first, first.EntryNode, d)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if asked != "flow-2" {
		t.Fatalf("loaded flow %q, want flow-2", asked)
	}
	if got := ids(path); !eq(got, []string{"j", "g2"}) {
		t.Fatalf("path = %v, want [j g2]", got)
	}
	if got := d.Played(); !eq(got, []string{"second.ogg"}) {
		t.Fatalf("played = %v, want the linked flow's greeting", got)
	}
}

// A linked flow that can't be loaded (deleted, inactive, another tenant's) is
// a flow error on the goto step, not a silent end.
func TestGotoFlowLoadFailureIsAnError(t *testing.T) {
	first := &ivr.Flow{
		EntryNode: "j",
		Nodes:     []ivr.Node{{ID: "j", Type: ivr.NodeGotoFlow, Config: map[string]any{"flow_id": "gone"}}},
	}
	d := ivrdrive.New(ivrdrive.Config{Prompts: &fakePrompts{played: make(chan string, 4)}, LoadFlow: func(context.Context, string) (*ivr.Flow, error) {
		return nil, errors.New("no rows")
	}})
	path, err := ivr.Walk(context.Background(), first, first.EntryNode, d)
	if err == nil {
		t.Fatal("walk returned no error for an unloadable flow")
	}
	if len(path) != 1 || path[0].Outcome != "error" {
		t.Fatalf("path = %+v, want one error step", path)
	}
}

func conditionFlow() *ivr.Flow {
	return &ivr.Flow{
		EntryNode: "s",
		Nodes: []ivr.Node{
			{ID: "s", Type: ivr.NodeStart},
			{ID: "ga", Type: ivr.NodeGather, Config: map[string]interface{}{
				"audio_file": "lang.ogg", "num_digits": float64(1),
				"timeout_seconds": float64(1), "store_as": "lang",
			}},
			{ID: "c", Type: ivr.NodeCondition, Config: map[string]interface{}{
				"variable": "lang",
				"rules": []interface{}{
					map[string]interface{}{"id": "en", "op": "eq", "value": "1"},
					map[string]interface{}{"id": "hi", "op": "eq", "value": "2"},
				},
			}},
			{ID: "en", Type: ivr.NodeHangup},
			{ID: "hi", Type: ivr.NodeHangup},
			{ID: "other", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{
			{From: "s", To: "ga", Condition: "default"},
			{From: "ga", To: "c", Condition: "default"},
			{From: "c", To: "en", Condition: "rule:en"},
			{From: "c", To: "hi", Condition: "rule:hi"},
			{From: "c", To: "other", Condition: "default"},
		},
	}
}

func TestConditionBranchesOnGatheredVariable(t *testing.T) {
	t.Run("matching rule", func(t *testing.T) {
		fake := &fakePrompts{played: make(chan string, 16)}
		path := runFlow(t, newDriver(fake, nil), fake, conditionFlow(), map[string][]string{"lang.ogg": {"2"}})
		if want := []string{"s", "ga", "c", "hi"}; !eq(ids(path), want) {
			t.Fatalf("path = %v, want %v", ids(path), want)
		}
		if st := path[2]; st.Action != "branch" || st.Detail != "lang equals 2" || st.Outcome != "rule:hi" {
			t.Fatalf("condition step = %+v", st)
		}
	})
	t.Run("no rule matches", func(t *testing.T) {
		fake := &fakePrompts{played: make(chan string, 16)}
		path := runFlow(t, newDriver(fake, nil), fake, conditionFlow(), map[string][]string{"lang.ogg": {"9"}})
		if want := []string{"s", "ga", "c", "other"}; !eq(ids(path), want) {
			t.Fatalf("path = %v, want %v", ids(path), want)
		}
		if st := path[2]; st.Detail != "lang: otherwise" || st.Outcome != "default" {
			t.Fatalf("condition step = %+v", st)
		}
	})
}

// menuStoreFlow is menuFlow with the menu saving its choice as "lang".
func menuStoreFlow(retries int) *ivr.Flow {
	flow := menuFlow()
	for i := range flow.Nodes {
		if flow.Nodes[i].ID == "m" {
			flow.Nodes[i].Config["store_as"] = "lang"
			flow.Nodes[i].Config["max_retries"] = float64(retries)
		}
	}
	return flow
}

func TestMenuStoresChoice(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	runFlow(t, d, fake, menuStoreFlow(0), map[string][]string{"menu.ogg": {"1"}})
	if got := d.Vars()["lang"]; got != "1" {
		t.Fatalf("stored choice = %q, want 1", got)
	}
}

func TestMenuStoresNothingOnTimeout(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	runFlow(t, d, fake, menuStoreFlow(0), nil)
	if got, ok := d.Vars()["lang"]; ok {
		t.Fatalf("a timed-out menu stored %q", got)
	}
}

func TestMenuStoresNothingOnInvalidKey(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	d := newDriver(fake, nil)
	runFlow(t, d, fake, menuStoreFlow(0), map[string][]string{"menu.ogg": {"9"}})
	if got, ok := d.Vars()["lang"]; ok {
		t.Fatalf("an invalid key was stored as %q", got)
	}
}

// A transfer aimed at {{agent}} or {{team}} must not fall back to "ring every
// agent" when the variable comes back empty (the CRM returned null or ""):
// with no target the router rings the whole tenant.
func TestTransferEmptyVariableTargetTakesNoAnswer(t *testing.T) {
	for _, key := range []string{"agent_sip", "team"} {
		t.Run(key, func(t *testing.T) {
			fake := &fakePrompts{played: make(chan string, 16)}
			agents := &fakeAgents{outcome: "completed"}
			rang := false
			agents.onRing = func() { rang = true }
			d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", Vars: map[string]string{"who": "  "}})
			flow := &ivr.Flow{
				EntryNode: "x",
				Nodes: []ivr.Node{
					{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{key: "{{who}}"}},
					{ID: "done", Type: ivr.NodeHangup},
					{ID: "vm", Type: ivr.NodeHangup},
				},
				Edges: []ivr.Edge{
					{From: "x", To: "done", Condition: "completed"},
					{From: "x", To: "vm", Condition: "no_answer"},
				},
			}
			path := runFlow(t, d, fake, flow, nil)
			if want := []string{"x", "vm"}; !eq(ids(path), want) {
				t.Fatalf("path = %v, want %v", ids(path), want)
			}
			if rang {
				t.Fatal("rang agents for an empty target")
			}
		})
	}
}

func TestTransferVariableTargetRingsThatAgent(t *testing.T) {
	fake := &fakePrompts{played: make(chan string, 16)}
	agents := &fakeAgents{outcome: "completed"}
	d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", Vars: map[string]string{"agent": "asha"}})
	flow := &ivr.Flow{
		EntryNode: "x",
		Nodes: []ivr.Node{
			{ID: "x", Type: ivr.NodeTransfer, Config: map[string]interface{}{"agent_sip": "{{agent}}", "team": ""}},
			{ID: "done", Type: ivr.NodeHangup},
		},
		Edges: []ivr.Edge{{From: "x", To: "done", Condition: "completed"}},
	}
	runFlow(t, d, fake, flow, nil)
	if agents.gotTgt.AgentSIP != "asha" || agents.gotTgt.Team != "" {
		t.Fatalf("ring target = %+v, want agent asha", agents.gotTgt)
	}
}

// A Transfer to one agent carries its own wait (max_wait, seconds) to the
// router. A team keeps its own setting, so the node's value is not sent.
func TestTransferAgentMaxWait(t *testing.T) {
	tests := []struct {
		name string
		cfg  map[string]interface{}
		vars map[string]string
		want time.Duration
	}{
		{"agent with a wait", map[string]interface{}{"agent_sip": "alice", "max_wait": float64(45)}, nil, 45 * time.Second},
		{"agent from a variable", map[string]interface{}{"agent_sip": "{{agent}}", "max_wait": float64(20)}, map[string]string{"agent": "asha"}, 20 * time.Second},
		{"agent without a wait", map[string]interface{}{"agent_sip": "alice"}, nil, 0},
		{"negative is ignored", map[string]interface{}{"agent_sip": "alice", "max_wait": float64(-5)}, nil, 0},
		{"capped at an hour", map[string]interface{}{"agent_sip": "alice", "max_wait": float64(999999)}, nil, time.Hour},
		{"team ignores it", map[string]interface{}{"team": "sales", "max_wait": float64(45)}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakePrompts{played: make(chan string, 16)}
			agents := &fakeAgents{outcome: "completed"}
			d := ivrdrive.New(ivrdrive.Config{Prompts: fake, Agents: agents, Room: "r", Vars: tt.vars})
			flow := &ivr.Flow{EntryNode: "x", Nodes: []ivr.Node{{ID: "x", Type: ivr.NodeTransfer, Config: tt.cfg}}}
			runFlow(t, d, fake, flow, nil)
			if agents.gotTgt.MaxWait != tt.want {
				t.Fatalf("MaxWait = %s, want %s", agents.gotTgt.MaxWait, tt.want)
			}
		})
	}
}
