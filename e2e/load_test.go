//go:build e2e && load

package e2e

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// dialLoad is Carrier.Dial returning errors instead of failing the test, so
// many calls can run from goroutines.
func dialLoad(c *Carrier, fsExternal, did string, tone float64) (*Leg, error) {
	l := newLeg(c.t, c.ip, tone)
	host, port := splitHostPort(fsExternal)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dlg, err := c.dc.Invite(ctx, sip.Uri{User: did, Host: host, Port: port}, l.sdp(), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		return l, fmt.Errorf("invite: %w", err)
	}
	c.mu.Lock()
	c.byCall[dlg.InviteRequest.CallID().Value()] = l
	c.mu.Unlock()
	if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		return l, fmt.Errorf("answer: %w", err)
	}
	ip, rport, err := parseSDP(dlg.InviteResponse.Body())
	if err != nil {
		return l, err
	}
	l.setRemote(ip, rport)
	if err := dlg.Ack(ctx); err != nil {
		return l, err
	}
	l.client = dlg
	l.answer()
	return l, nil
}

type lat struct {
	mu sync.Mutex
	d  []time.Duration
}

func (l *lat) add(d time.Duration) { l.mu.Lock(); l.d = append(l.d, d); l.mu.Unlock() }

func (l *lat) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.d) == 0 {
		return "n=0"
	}
	s := append([]time.Duration(nil), l.d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	p := func(q float64) time.Duration { return s[int(q*float64(len(s)-1))].Round(time.Millisecond) }
	return fmt.Sprintf("n=%d p50=%v p90=%v p99=%v max=%v", len(s), p(0.5), p(0.9), p(0.99), s[len(s)-1].Round(time.Millisecond))
}

// TestLoadInbound puts N concurrent carrier calls through the inbound queue
// into one team of N agents, holds them, and checks two-way audio on each.
//
//	TRING_E2E_LOAD_CALLS (50), TRING_E2E_LOAD_CPS (5), TRING_E2E_LOAD_HOLD_S (30),
//	TRING_E2E_LOAD_STRATEGY (round_robin)
func TestLoadInbound(t *testing.T) {
	n := envInt("TRING_E2E_LOAD_CALLS", 50)
	cps := envInt("TRING_E2E_LOAD_CPS", 5)
	hold := time.Duration(envInt("TRING_E2E_LOAD_HOLD_S", 30)) * time.Second
	f := seed(t) // the trunk to the carrier
	api := f.api
	team := uniq("load")
	api.CreateTeam(team)
	strategy := env("TRING_E2E_LOAD_STRATEGY", "round_robin")
	api.do("PATCH", "/v1/teams/"+team, map[string]string{"strategy": strategy}, nil)
	agents := make([]*Agent, n)
	for i := range agents {
		sip := uniq(fmt.Sprintf("ld%03d", i))
		id := api.CreateAgent(sip, "Load "+strconv.Itoa(i))
		api.AddTeamAgent(team, id)
		agents[i] = NewAgent(t, api, id, sip, FreqAgent1)
	}
	did := "918" + runID + "9"
	api.CreateNumber(did, "inbound", "", api.CreateFlow(uniq("load-flow"), TransferFlow(map[string]string{"team": team})))
	carrier := TheCarrier(t)
	fs := env("TRING_E2E_FS_EXTERNAL", "")

	var invite, ringJoin, hearAgent lat
	var mu sync.Mutex
	var fails []string
	fail := func(f string, a ...any) { mu.Lock(); fails = append(fails, fmt.Sprintf(f, a...)); mu.Unlock() }

	var agentsWG sync.WaitGroup
	for _, a := range agents {
		agentsWG.Add(1)
		go func(a *Agent) {
			defer agentsWG.Done()
			deadline := time.After(90 * time.Second)
			for {
				select {
				case m := <-a.pres.msgs:
					if m.Type != "incoming" {
						continue
					}
					at := time.Now()
					if err := a.Join(m.Room); err != nil {
						// another agent won this ring (ring_all): wait for the next
						a.t.Logf("agent %s join %s: %v", a.sip, m.Room, err)
						continue
					}
					ringJoin.add(time.Since(at))
					return
				case <-deadline:
					fail("agent %s: never rang", a.sip)
					return
				}
			}
		}(a)
	}

	t.Logf("LOAD_START %d", time.Now().Unix())
	legs := make([]*Leg, n)
	var callsWG sync.WaitGroup
	tick := time.NewTicker(time.Second / time.Duration(cps))
	for i := 0; i < n; i++ {
		<-tick.C
		callsWG.Add(1)
		go func(i int) {
			defer callsWG.Done()
			start := time.Now()
			l, err := dialLoad(carrier, fs, did, FreqCustomer)
			legs[i] = l
			if err != nil {
				fail("call %d: %v", i, err)
				return
			}
			answered := time.Now()
			invite.add(answered.Sub(start))
			for time.Since(answered) < 60*time.Second {
				time.Sleep(100 * time.Millisecond)
				now := time.Now()
				if fq, ok := Hears(Between(l.Got.Since(now.Add(-300*time.Millisecond)), now.Add(-300*time.Millisecond), now), 8000, Freqs); ok && fq == FreqAgent1 {
					hearAgent.add(now.Sub(answered))
					return
				}
			}
			fail("call %d: caller never heard an agent", i)
		}(i)
	}
	tick.Stop()
	callsWG.Wait()
	agentsWG.Wait()
	t.Logf("STEADY_START %d", time.Now().Unix())
	time.Sleep(hold)
	t.Logf("STEADY_END %d", time.Now().Unix())

	now := time.Now()
	from := now.Add(-2 * time.Second)
	okCalls, okAgents := 0, 0
	for i, l := range legs {
		if l == nil {
			continue
		}
		if fq, ok := Hears(Between(l.Got.Since(from), from, now), 8000, Freqs); ok && fq == FreqAgent1 {
			okCalls++
		} else {
			fail("call %d after hold: caller hears %v (clear %v)", i, fq, ok)
		}
	}
	for _, a := range agents {
		if fq, ok := Hears(Between(a.Got().Since(from), from, now), a.Rate(), Freqs); ok && fq == FreqCustomer {
			okAgents++
		} else {
			fail("agent %s after hold: hears %v (clear %v)", a.sip, fq, ok)
		}
	}
	for _, l := range legs {
		if l != nil {
			l.Hangup()
		}
	}
	t.Logf("RESULT strategy=%s calls=%d cps=%d hold=%v callers_hear_agent=%d agents_hear_caller=%d", strategy, n, cps, hold, okCalls, okAgents)
	t.Logf("RESULT invite→200 (queue+pull+bridge+answer): %v", &invite)
	t.Logf("RESULT ring→agent media connected: %v", &ringJoin)
	t.Logf("RESULT 200→caller hears agent: %v", &hearAgent)
	for _, f := range fails {
		t.Error(f)
	}
	// Every call was collected from the queue: none was written off as missed.
	time.Sleep(2 * time.Second)
	for _, c := range api.Calls(did) {
		if c.HangupCause != nil && *c.HangupCause == "missed" {
			t.Errorf("call %s was recorded as missed", c.ID)
		}
	}
}
