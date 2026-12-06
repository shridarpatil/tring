//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

// The inbound queue with no gateway to collect the call: what a caller gets
// while every gateway is down or full. These tests stop and start the gateway,
// so they need it in its own container (E2E_SPLIT=1 e2e/up.sh) and the docker
// CLI; they skip otherwise.

// gatewayCtl stops and starts the gateway container.
type gatewayCtl struct {
	t    *testing.T
	name string
}

// theGateway returns control of the gateway container, and makes sure the
// gateway is running again when the test ends, whatever happened in it.
func theGateway(t *testing.T) *gatewayCtl {
	t.Helper()
	name := env("TRING_E2E_GATEWAY_CONTAINER", "")
	if name == "" {
		t.Skip("gateway not in its own container: bring the stack up with E2E_SPLIT=1 e2e/up.sh")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found: cannot stop and start the gateway")
	}
	g := &gatewayCtl{t: t, name: name}
	t.Cleanup(g.Start)
	return g
}

func (g *gatewayCtl) docker(args ...string) {
	g.t.Helper()
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		g.t.Fatalf("docker %v: %v: %s", args, err, out)
	}
}

// Stop shuts the gateway down and returns once it has exited.
func (g *gatewayCtl) Stop() {
	g.t.Helper()
	g.docker("stop", "-t", "30", g.name)
}

// Start starts the gateway and returns once it serves.
func (g *gatewayCtl) Start() {
	g.t.Helper()
	g.docker("start", g.name)
	url := env("TRING_E2E_GATEWAY_HEALTH", "http://127.0.0.1:8087/healthz")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if res, err := http.Get(url); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("gateway %s not serving 30s after start", g.name)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// hookSink is a webhook endpoint on loopback that keeps what it is sent.
type hookSink struct {
	URL string
	mu  sync.Mutex
	got []hookEvent
}

type hookEvent struct {
	Event string `json:"event"`
	Data  struct {
		Call CallRow `json:"call"`
	} `json:"data"`
}

func newHookSink(t *testing.T) *hookSink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &hookSink{URL: "http://" + ln.Addr().String() + "/hook"}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var e hookEvent
		if json.Unmarshal(body, &e) == nil {
			h.mu.Lock()
			h.got = append(h.got, e)
			h.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return h
}

// Ended counts the call.ended events received for the dialed number.
func (h *hookSink) Ended(did string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, e := range h.got {
		if e.Event == "call.ended" && e.Data.Call.ToNumber == did {
			n++
		}
	}
	return n
}

// queueDID makes a fresh inbound number for one test, so its call records are
// found by number.
func queueDID(t *testing.T, f *fixture, suffix string, flow any) string {
	t.Helper()
	did := "918" + runID + suffix
	f.api.CreateNumber(did, "inbound", "", f.api.CreateFlow(uniq("q"+suffix), flow))
	return did
}

// missedCalls returns did's call records once there is at least one, failing
// if none shows up in time.
func missedCalls(t *testing.T, api *API, did string, within time.Duration) []CallRow {
	t.Helper()
	var rows []CallRow
	api.waitFor(within, "a call record for "+did, func() bool {
		rows = api.Calls(did)
		return len(rows) > 0
	})
	return rows
}

func checkOneMissed(t *testing.T, rows []CallRow, did string) {
	t.Helper()
	if len(rows) != 1 {
		t.Fatalf("%d call records for %s, want exactly 1: %+v", len(rows), did, rows)
	}
	c := rows[0]
	if c.Status != "ended" || c.HangupCause == nil || *c.HangupCause != "missed" {
		cause := "<none>"
		if c.HangupCause != nil {
			cause = *c.HangupCause
		}
		t.Errorf("call %s: status %q cause %q, want ended / missed", c.ID, c.Status, cause)
	}
}

// A caller who hangs up while still parked, with no gateway running, is not
// lost: when a gateway comes back it writes one missed call and sends the
// flow's call.ended webhook once.
func TestCallerHangsUpWhileParked(t *testing.T) {
	f := seed(t)
	gw := theGateway(t)
	hook := newHookSink(t)
	flow := WithEndWebhook(TransferFlow(map[string]string{"agent_sip": f.a1Sip}), f.api.CreateWebhook(uniq("missed"), hook.URL))
	did := queueDID(t, f, "3", flow)

	gw.Stop()
	ring := TheCarrier(t).Ring(env("TRING_E2E_FS_EXTERNAL", ""), did, FreqCustomer)
	select {
	case <-ring.Rang:
	case <-time.After(5 * time.Second):
		t.Fatal("the caller never heard ringing while parked")
	}
	time.Sleep(3 * time.Second)
	ring.Cancel()
	if rows := f.api.Calls(did); len(rows) != 0 {
		t.Errorf("a call record exists with no gateway running: %+v", rows)
	}

	gw.Start()
	checkOneMissed(t, missedCalls(t, f.api, did, 15*time.Second), did)
	f.api.waitFor(15*time.Second, "the call.ended webhook", func() bool { return hook.Ended(did) > 0 })
	time.Sleep(2 * time.Second) // a duplicate record or webhook would land by now
	checkOneMissed(t, f.api.Calls(did), did)
	if n := hook.Ended(did); n != 1 {
		t.Errorf("%d call.ended webhooks, want exactly 1", n)
	}
}

// A call no gateway collects is ended by FreeSWITCH at the park limit, as
// no-answer to the carrier, and recorded as missed once a gateway runs.
func TestParkLimitEndsCall(t *testing.T) {
	f := seed(t)
	gw := theGateway(t)
	limit, err := strconv.Atoi(env("TRING_E2E_PARK_SECONDS", ""))
	if err != nil {
		t.Skip("TRING_E2E_PARK_SECONDS unset: the stack's park limit is unknown")
	}
	did := queueDID(t, f, "4", TransferFlow(map[string]string{"agent_sip": f.a1Sip}))

	gw.Stop()
	start := time.Now()
	ring := TheCarrier(t).Ring(env("TRING_E2E_FS_EXTERNAL", ""), did, FreqCustomer)
	if l, err := ring.Wait(time.Duration(limit+10) * time.Second); err == nil {
		l.Hangup()
		t.Fatal("the call was answered with no gateway running")
	}
	status, ended := ring.Status()
	if status != 480 {
		t.Errorf("the carrier got SIP %d at the park limit, want 480 (no answer)", status)
	}
	if rang := ended.Sub(start); rang < time.Duration(limit-2)*time.Second || rang > time.Duration(limit+4)*time.Second {
		t.Errorf("the call rang %v, want about the park limit of %ds", rang.Round(100*time.Millisecond), limit)
	}

	gw.Start()
	checkOneMissed(t, missedCalls(t, f.api, did, 15*time.Second), did)
}

// A caller who dials while the gateway is restarting keeps ringing and is
// answered when it is back, with audio both ways.
func TestGatewayRestartHoldsCaller(t *testing.T) {
	f := seed(t)
	gw := theGateway(t)
	// A team flow: the caller waits in the team's queue until the agent, who
	// can only connect once the gateway is back, comes online.
	did := queueDID(t, f, "5", TransferFlow(map[string]string{"team": f.team}))

	gw.Stop()
	ring := TheCarrier(t).Ring(env("TRING_E2E_FS_EXTERNAL", ""), did, FreqCustomer)
	select {
	case <-ring.Rang:
	case <-time.After(5 * time.Second):
		t.Fatal("the caller never heard ringing while parked")
	}
	time.Sleep(5 * time.Second)
	gw.Start()

	customer, err := ring.Wait(15 * time.Second)
	if err != nil {
		t.Fatalf("the parked call was not answered after the gateway came back: %v", err)
	}
	defer customer.Hangup()
	a2 := NewAgent(t, f.api, f.a2, f.a2Sip, FreqAgent2)
	room, _, _ := a2.WaitIncoming(20 * time.Second)
	if err := a2.Join(room); err != nil {
		t.Fatal(err)
	}
	from := a2.JoinedAt().Add(500 * time.Millisecond)
	checkHearsCustomer(t, "agent", waitArrivals(t, a2.Got(), from, 2*time.Second), a2.Rate(), a2.Step())
	if fq, ok := Hears(Between(customer.Got.Since(from), from, from.Add(2*time.Second)), 8000, Freqs); !ok || fq != FreqAgent2 {
		t.Errorf("customer hears %v (clear tone: %v), want agent two's %v Hz", fq, ok, FreqAgent2)
	}
	for _, c := range f.api.Calls(did) {
		if c.HangupCause != nil && *c.HangupCause == "missed" {
			t.Errorf("an answered call was also recorded as missed: %+v", c)
		}
	}
}
