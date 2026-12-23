package signaling

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pion/rtp"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/authtoken"
	"github.com/shridarpatil/tring/internal/ctlq"
	"github.com/shridarpatil/tring/internal/dial"
	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
	"github.com/shridarpatil/tring/internal/trunkselect"
)

// connectLeg is one scripted Originate result: a live leg, or err.
type connectLeg struct {
	leg  *room.Leg
	done chan struct{} // close to hang this leg up from the far end
	err  error
}

func newConnectLeg(id string) connectLeg {
	done := make(chan struct{})
	return connectLeg{
		leg: &room.Leg{
			Source: &fakeOutboundSource{id: room.ParticipantID(id), stop: make(chan struct{})},
			Write:  func(*rtp.Packet) error { return nil },
			DTMF:   make(chan string),
			Done:   done,
		},
		done: done,
	}
}

// connectOriginator answers each Originate with the next scripted result. A
// result with block set waits until the ctx ends (a ring nobody answers).
type connectOriginator struct {
	mu      sync.Mutex
	results []connectLeg
	block   map[int]bool // Originate call index → ring until ctx ends
	n       int
	dialed  chan string
	codecs  chan room.Codec
	hangups chan room.ParticipantID
}

func newConnectOriginator(results ...connectLeg) *connectOriginator {
	return &connectOriginator{results: results, block: map[int]bool{}, dialed: make(chan string, 4), codecs: make(chan room.Codec, 4), hangups: make(chan room.ParticipantID, 4)}
}

func (o *connectOriginator) Originate(ctx context.Context, req room.OriginateRequest, _ func(room.Progress)) (*room.Leg, error) {
	o.mu.Lock()
	i := o.n
	o.n++
	o.mu.Unlock()
	o.dialed <- req.To
	o.codecs <- req.Codec
	if o.block[i] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r := o.results[i]
	if r.err != nil {
		return nil, r.err
	}
	return r.leg, nil
}

func (o *connectOriginator) HangupOutbound(pid room.ParticipantID) error {
	o.hangups <- pid
	return nil
}

// connectCallLog records the connect call's CDR calls in order.
type connectCallLog struct {
	mu      sync.Mutex
	id      uuid.UUID
	events  []string
	settled bool
	end     chan string // "failed:<cause>" / "ended:<cause>"
}

func newConnectCallLog() *connectCallLog {
	return &connectCallLog{id: uuid.New(), end: make(chan string, 1)}
}

func (c *connectCallLog) add(e string) {
	c.mu.Lock()
	c.events = append(c.events, e)
	c.mu.Unlock()
}

func (c *connectCallLog) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.events...)
}

func (c *connectCallLog) Started(context.Context, uuid.UUID, string, string, string, string, string, room.ParticipantID) room.TrackSink {
	return nil
}
func (c *connectCallLog) StartedOutbound(_ context.Context, _ uuid.UUID, _, from, to, _ string, _ room.ParticipantID) room.TrackSink {
	c.add("started:" + from + ">" + to)
	return nil
}
func (c *connectCallLog) Answered(_ string, pid room.ParticipantID, _ string) room.TrackSink {
	c.add("answered:" + string(pid))
	return nil
}
func (c *connectCallLog) CarrierAnswered(string) { c.add("carrier_answered") }
func (c *connectCallLog) Customer(_ string, pid room.ParticipantID) room.TrackSink {
	c.add("customer:" + string(pid))
	return nil
}
func (c *connectCallLog) CallID(string) uuid.UUID                           { return c.id }
func (c *connectCallLog) RingStart(context.Context, string, string, string) {}
func (c *connectCallLog) RingAgent(string, string)                          {}
func (c *connectCallLog) RingStop(string)                                   {}
func (c *connectCallLog) Transferred(string, string, string)                {}
func (c *connectCallLog) Journey(string, []ivr.Step)                        {}

// Failed/Ended: the first settlement wins, like callcdr's.
func (c *connectCallLog) Failed(_, cause string) { c.settle("failed:" + cause) }
func (c *connectCallLog) Ended(_, cause string)  { c.settle("ended:" + cause) }

func (c *connectCallLog) settle(e string) {
	c.mu.Lock()
	first := !c.settled
	if first {
		c.settled = true
		c.events = append(c.events, e)
	}
	c.mu.Unlock()
	if first {
		c.end <- e
	}
}

func newConnectServer(t *testing.T, o *connectOriginator, cl CallLog) *Server {
	t.Helper()
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	trunks := fakeTrunkResolver{trunks: []trunkselect.Trunk{{E164: "+912240000000", Name: "t_0a1b2c3d4e5f"}}}
	return New(Config{SFU: s, Originator: o, Trunks: trunks, Calls: cl, JWTSecret: []byte(testControlSecret), Availability: fakeAvailability{true}})
}

func waitEnd(t *testing.T, cl *connectCallLog) string {
	t.Helper()
	select {
	case e := <-cl.end:
		return e
	case <-time.After(2 * time.Second):
		t.Fatalf("call never settled; events %v", cl.snapshot())
		return ""
	}
}

func TestConnectBridgesAgentThenClient(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)

	id, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678")
	if err != nil || id != cl.id {
		t.Fatalf("Connect = (%v, %v), want (%v, nil)", id, err, cl.id)
	}
	if got := <-o.dialed; got != "+919876543210" {
		t.Errorf("first dialed %q, want the agent +919876543210", got)
	}
	if got := <-o.dialed; got != "+919812345678" {
		t.Errorf("second dialed %q, want the client +919812345678", got)
	}

	// Connected: wait for the answer, then the client hangs up.
	deadline := time.Now().Add(2 * time.Second)
	for len(cl.snapshot()) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(client.done)
	if got := waitEnd(t, cl); got != "ended:client_hangup" {
		t.Errorf("settled %q, want ended:client_hangup", got)
	}
	want := []string{"started:+919876543210>+919812345678", "customer:out-client", "answered:out-agent", "ended:client_hangup"}
	if got := cl.snapshot(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("cdr events %v, want %v", got, want)
	}
}

// Connect is two phone legs: both are dialed in the phone codec, so the call
// is relayed end to end with no Opus leg (and no transcode) in between.
func TestConnectDialsBothLegsInPhoneCodec(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	agent.leg.Codec, client.leg.Codec = phoneCodec, phoneCodec
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678"); err != nil {
		t.Fatal(err)
	}
	for _, leg := range []string{"agent", "client"} {
		if c := <-o.codecs; c != room.PCMA {
			t.Fatalf("%s dialed in %q, want PCMA", leg, c)
		}
	}
	close(client.done)
	waitEnd(t, cl)
}

func TestConnectAgentNotAnswered(t *testing.T) {
	o := newConnectOriginator(connectLeg{err: errors.New("486 Busy Here")})
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
		t.Fatal(err)
	}
	if got := waitEnd(t, cl); got != "failed:agent_not_answered" {
		t.Errorf("settled %q, want failed:agent_not_answered", got)
	}
	select {
	case n := <-o.dialed:
		if n != "+919876543210" {
			t.Errorf("dialed %q", n)
		}
	default:
	}
	if len(o.dialed) != 0 {
		t.Error("the client was dialed although the agent never answered")
	}
}

func TestConnectClientNotAnsweredHangsUpAgent(t *testing.T) {
	agent := newConnectLeg("out-agent")
	o := newConnectOriginator(agent, connectLeg{err: errors.New("480 Temporarily Unavailable")})
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
		t.Fatal(err)
	}
	if got := waitEnd(t, cl); got != "failed:client_not_answered" {
		t.Errorf("settled %q, want failed:client_not_answered", got)
	}
	select {
	case pid := <-o.hangups:
		if pid != "out-agent" {
			t.Errorf("hung up %q, want the agent's leg", pid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("agent's leg was never hung up")
	}
}

func TestConnectAgentHangsUpWhileClientRings(t *testing.T) {
	agent := newConnectLeg("out-agent")
	o := newConnectOriginator(agent, connectLeg{})
	o.block[1] = true // the client rings until cancelled
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
		t.Fatal(err)
	}
	<-o.dialed
	<-o.dialed // client ringing
	close(agent.done)
	if got := waitEnd(t, cl); got != "failed:agent_hangup" {
		t.Errorf("settled %q, want failed:agent_hangup", got)
	}
}

func TestConnectRejectsBeforePlacing(t *testing.T) {
	o := newConnectOriginator()
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "12345", "9812345678"); !errors.Is(err, errDialInvalidNumber) {
		t.Errorf("bad agent number: err = %v, want errDialInvalidNumber", err)
	}
	srv.cfg.Trunks = fakeTrunkResolver{}
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); !errors.Is(err, errDialNoTrunk) {
		t.Errorf("no trunk: err = %v, want errDialNoTrunk", err)
	}
	if got := cl.snapshot(); len(got) != 0 {
		t.Errorf("a call row was opened for a call never placed: %v", got)
	}
}

const testControlSecret = "control-test-secret-at-least-32-bytes!!"

func controlToken(t *testing.T, aud string, tenant uuid.UUID, exp time.Duration) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, authtoken.Control{
		TenantID: tenant,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    authtoken.Issuer,
			Audience:  []string{aud},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(exp)),
		},
	}).SignedString([]byte(testControlSecret))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestControlConnect(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	h := newConnectServer(t, o, cl).ControlHandler()
	body := `{"agent_number":"9876543210","client_number":"9812345678"}`

	post := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/control/connect", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	tenant := uuid.New()
	for name, tok := range map[string]string{
		"no token":           "",
		"agent token":        controlToken(t, authtoken.AudAgent, tenant, time.Minute),
		"expired":            controlToken(t, authtoken.AudControl, tenant, -time.Minute),
		"supervisor token":   controlToken(t, authtoken.AudSupervisor, tenant, time.Minute),
		"visitor call token": controlToken(t, authtoken.AudGateway, tenant, time.Minute),
	} {
		if rec := post(tok, body); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, rec.Code)
		}
	}
	tok := controlToken(t, authtoken.AudControl, tenant, time.Minute)
	if rec := post(tok, `{"agent_number":"1","client_number":"9812345678"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad number: status %d, want 400", rec.Code)
	}
	rec := post(tok, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201: %s", rec.Code, rec.Body)
	}
	var out struct {
		CallID uuid.UUID `json:"call_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.CallID != cl.id {
		t.Errorf("body %s, want call_id %s", rec.Body, cl.id)
	}
	close(agent.done)
	waitEnd(t, cl)
}

func TestConnectRefusedWhileDraining(t *testing.T) {
	o := newConnectOriginator()
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	srv.Drain(ctx)

	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678"); !errors.Is(err, errDraining) {
		t.Fatalf("err = %v, want errDraining", err)
	}
	if ev := cl.snapshot(); len(ev) != 0 {
		t.Fatalf("a refused connect must not open a call row; events %v", ev)
	}
	select {
	case to := <-o.dialed:
		t.Fatalf("dialed %s while draining", to)
	default:
	}
}

func TestDrainWaitsForConnectCall(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	cl := newConnectCallLog()
	srv := newConnectServer(t, newConnectOriginator(agent, client), cl)
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678"); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	left := make(chan int, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		left <- srv.Drain(ctx)
	}()
	select {
	case <-left:
		t.Fatal("Drain returned while a connect call was live")
	case <-time.After(time.Second):
	}

	close(client.done)
	waitEnd(t, cl)
	select {
	case n := <-left:
		if n != 0 {
			t.Fatalf("calls left = %d, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Drain never saw the connect call end")
	}
}

// Connect's up-front trunk check is the agent leg's selection too: two
// carrier legs, two selections — not a third for the check.
func TestConnectSelectsTrunkOncePerLeg(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	rr := &rrTrunkResolver{fakeTrunkResolver: fakeTrunkResolver{trunks: []trunkselect.Trunk{
		{E164: "+912200000001", Name: "t_a"}, {E164: "+912200000002", Name: "t_b"},
	}}}
	srv.cfg.Trunks = rr
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678"); err != nil {
		t.Fatal(err)
	}
	<-o.dialed
	<-o.dialed
	rr.mu.Lock()
	calls := rr.calls
	rr.mu.Unlock()
	close(client.done)
	waitEnd(t, cl)
	if calls != 2 {
		t.Fatalf("OutboundTrunks called %d times for a two-leg connect, want 2", calls)
	}
}

func (c *connectCallLog) WrapUpWebhook(string, uuid.UUID) {}
func (c *connectCallLog) WrapUpSettings(context.Context, uuid.UUID, string) (int, bool, error) {
	return 0, false, nil
}
func (c *connectCallLog) BeginWrapUp(context.Context, uuid.UUID, uuid.UUID, string, bool, string, time.Time) error {
	return nil
}
func (c *connectCallLog) TimeoutWrapUp(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}

// Outbound numbers follow the deployment's dial rules: India only by default,
// any country once the operator turns international calls on.
func TestConnectFollowsDialRules(t *testing.T) {
	srv := newConnectServer(t, newConnectOriginator(), newConnectCallLog())
	srv.cfg.Trunks = fakeTrunkResolver{} // no trunk: a number that passes the rules stops here
	if _, err := srv.Connect(context.Background(), uuid.New(), "+972501234567", "9812345678"); !errors.Is(err, errDialInvalidNumber) {
		t.Errorf("Israeli number under the default rules: err = %v, want errDialInvalidNumber", err)
	}

	srv.cfg.Dial = dial.Rules{International: true}
	if _, err := srv.Connect(context.Background(), uuid.New(), "+972 50-123-4567", "9812345678"); !errors.Is(err, errDialNoTrunk) {
		t.Errorf("international calls on: err = %v, want the numbers accepted (errDialNoTrunk)", err)
	}
	if _, err := srv.Connect(context.Background(), uuid.New(), "050-123-4567", "9812345678"); !errors.Is(err, errDialInvalidNumber) {
		t.Errorf("a foreign number without its country code: err = %v, want errDialInvalidNumber", err)
	}
}

// TestControlThroughQueue runs the control handler behind ctlq.Serve, as the
// gateway does, and checks the api side gets the handler's own answers.
// Not parallel: it shares the signaling tests' Redis DB, which others flush.
func TestControlThroughQueue(t *testing.T) {
	rdb := testRedis(t)
	s := newConnectServer(t, newConnectOriginator(), newConnectCallLog())
	h := s.ControlHandler()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { ctlq.Serve(ctx, rdb, "gw-queue", h, s.ReserveCall, s.log) })
	wg.Go(func() {
		gwbeat.Run(ctx, rdb, func() gwbeat.Info {
			calls, draining := s.Load()
			return gwbeat.Info{ID: "gw-queue", Calls: calls, Draining: draining}
		}, s.HeldRooms)
	})
	t.Cleanup(func() { cancel(); wg.Wait() })
	deadline := time.Now().Add(3 * time.Second)
	for {
		live, _ := gwbeat.Live(context.Background(), rdb)
		if len(live) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway never listed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	tok := controlToken(t, authtoken.AudControl, uuid.New(), time.Minute)
	c := ctlq.NewClient(rdb)
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()

	rep, err := c.All(rctx, "/control/transfer", tok, []byte(`{"room":"no-such-room","sip":"agent1","to_sip":"agent2"}`))
	if err != nil || rep.Status != http.StatusNotFound {
		t.Fatalf("transfer: %+v, %v; want 404", rep, err)
	}

	bad := `{"agent_number":"1","client_number":"9812345678"}` // not a phone number
	req := httptest.NewRequest(http.MethodPost, "/control/connect", strings.NewReader(bad))
	req.Header.Set("Authorization", "Bearer "+tok)
	direct := httptest.NewRecorder()
	h.ServeHTTP(direct, req)
	if direct.Code < 400 || direct.Code >= 500 {
		t.Fatalf("direct connect status %d, want 4xx", direct.Code)
	}
	rep, err = c.Any(rctx, "/control/connect", tok, []byte(bad))
	if err != nil || rep.Status != direct.Code {
		t.Fatalf("connect: %+v, %v; want %d", rep, err, direct.Code)
	}
}

// blockedPops counts the clients blocked in BLPOP on rdb's DB. CLIENT LIST
// shows every client's last command on the whole server, so a line counts
// only when it is in this DB and flagged blocked (b).
func blockedPops(rdb *redis.Client) int {
	db := "db=" + strconv.Itoa(rdb.Options().DB)
	n := 0
	for _, line := range strings.Split(rdb.ClientList(context.Background()).Val(), "\n") {
		var inDB, blocked, blpop bool
		for _, f := range strings.Fields(line) {
			switch {
			case f == db:
				inDB = true
			case strings.HasPrefix(f, "flags="):
				blocked = strings.Contains(strings.TrimPrefix(f, "flags="), "b")
			case f == "cmd=blpop":
				blpop = true
			}
		}
		if inDB && blocked && blpop {
			n++
		}
	}
	return n
}

// A gateway waiting for control jobs holds no phone slot: with room for one
// call, an inbound pull still finds that slot free.
func TestIdleControlQueueLeavesSlotForInbound(t *testing.T) {
	rdb := testRedis(t)
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Inbound: &Inbound{Max: 1}})
	var asked atomic.Int32
	take := func(path string) (func(), bool) { asked.Add(1); return s.ReserveCall(path) }
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { ctlq.Serve(ctx, rdb, "gw-idle", s.ControlHandler(), take, s.log) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	deadline := time.Now().Add(3 * time.Second)
	for blockedPops(rdb) < 2 || asked.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the control queue's pops never blocked after asking for room")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !s.CanTakeCall() {
		t.Fatal("an idle control queue is holding the only phone slot")
	}
}

// waitPortCalls waits for the gateway's phone-port count to reach want.
func waitPortCalls(t *testing.T, s *Server, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for s.portCalls.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("port count = %d, want %d", s.portCalls.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A connect call holds two phone ports (agent and client legs) for its whole
// life: it counts two against inbound pulls and control reservations, and
// the count returns to zero when it ends.
func TestConnectCountsTwoPorts(t *testing.T) {
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	srv := newConnectServer(t, o, cl)
	srv.cfg.Inbound = &Inbound{Max: 3}
	if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "09812345678"); err != nil {
		t.Fatal(err)
	}
	<-o.dialed
	<-o.dialed
	waitPortCalls(t, srv, 2)
	if !srv.inboundSlot() {
		t.Fatal("with 2 of 3 ports in use, an inbound pull found no slot")
	}
	if _, ok := srv.ReserveCall("/control/connect"); ok {
		t.Fatal("a second connect was reserved with one port free")
	}
	srv.cfg.Inbound.Max = 2
	if srv.inboundSlot() {
		t.Fatal("a connect call counted as one port: an inbound pull found a slot at 2 of 2")
	}
	close(client.done)
	waitEnd(t, cl)
	waitPortCalls(t, srv, 0)
}

// Every way a connect call fails gives back both ports.
func TestConnectFailuresFreeBothPorts(t *testing.T) {
	t.Run("agent not answered", func(t *testing.T) {
		cl := newConnectCallLog()
		srv := newConnectServer(t, newConnectOriginator(connectLeg{err: errors.New("486 Busy Here")}), cl)
		if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
			t.Fatal(err)
		}
		waitEnd(t, cl)
		waitPortCalls(t, srv, 0)
	})
	t.Run("client not answered", func(t *testing.T) {
		cl := newConnectCallLog()
		srv := newConnectServer(t, newConnectOriginator(newConnectLeg("out-agent"), connectLeg{err: errors.New("480 Temporarily Unavailable")}), cl)
		if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
			t.Fatal(err)
		}
		waitEnd(t, cl)
		waitPortCalls(t, srv, 0)
	})
	t.Run("agent hangs up while the client rings", func(t *testing.T) {
		agent := newConnectLeg("out-agent")
		o := newConnectOriginator(agent, connectLeg{})
		o.block[1] = true
		cl := newConnectCallLog()
		srv := newConnectServer(t, o, cl)
		if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); err != nil {
			t.Fatal(err)
		}
		<-o.dialed
		<-o.dialed
		waitPortCalls(t, srv, 2)
		close(agent.done)
		waitEnd(t, cl)
		waitPortCalls(t, srv, 0)
	})
	t.Run("no call row", func(t *testing.T) {
		cl := newConnectCallLog()
		cl.id = uuid.Nil
		srv := newConnectServer(t, newConnectOriginator(), cl)
		if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); !errors.Is(err, errConnectNoCDR) {
			t.Fatalf("err = %v, want errConnectNoCDR", err)
		}
		waitPortCalls(t, srv, 0)
	})
	t.Run("draining", func(t *testing.T) {
		srv := newConnectServer(t, newConnectOriginator(), newConnectCallLog())
		srv.draining.Store(true)
		if _, err := srv.Connect(context.Background(), uuid.New(), "9876543210", "9812345678"); !errors.Is(err, errDraining) {
			t.Fatalf("err = %v, want errDraining", err)
		}
		waitPortCalls(t, srv, 0)
	})
}

// ReserveCall weighs a job by the ports its call will hold: with one port
// free it takes a click-to-call and refuses a connect.
func TestReserveCallWeighsConnect(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Config{SFU: sf, Inbound: &Inbound{Max: 4}})
	s.portCalls.Add(3)
	if _, ok := s.ReserveCall("/control/connect"); ok {
		t.Fatal("a connect was reserved with one port free")
	}
	r, ok := s.ReserveCall("/control/call")
	if !ok {
		t.Fatal("a click-to-call was refused with one port free")
	}
	r()
	s.portCalls.Add(-1)
	r, ok = s.ReserveCall("/control/connect")
	if !ok {
		t.Fatal("a connect was refused with two ports free")
	}
	if _, ok := s.ReserveCall("/control/call"); ok {
		t.Fatal("a connect's reservation counted as one port")
	}
	r()
	if _, ok := s.ReserveCall("/control/connect"); !ok {
		t.Fatal("releasing a connect's reservation did not free both ports")
	}
}

// A connect job reaching a gateway with one free port goes back unrun and is
// placed by a gateway with two.
func TestConnectJobGoesToGatewayWithTwoPorts(t *testing.T) {
	rdb := testRedis(t)
	tenant := uuid.New()
	oneFree := newConnectServer(t, newConnectOriginator(), newConnectCallLog())
	oneFree.cfg.Inbound = &Inbound{Max: 2}
	oneFree.portCalls.Add(1)
	agent, client := newConnectLeg("out-agent"), newConnectLeg("out-client")
	o := newConnectOriginator(agent, client)
	cl := newConnectCallLog()
	twoFree := newConnectServer(t, o, cl)
	twoFree.cfg.Inbound = &Inbound{Max: 2}

	var refusedA atomic.Int32
	takeA := func(path string) (func(), bool) {
		r, ok := oneFree.ReserveCall(path)
		if !ok && path != "" {
			refusedA.Add(1)
		}
		return r, ok
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { ctlq.Serve(ctx, rdb, "gw-one", oneFree.ControlHandler(), takeA, oneFree.log) })
	for _, id := range []string{"gw-one", "gw-two"} {
		wg.Go(func() {
			gwbeat.Run(ctx, rdb, func() gwbeat.Info { return gwbeat.Info{ID: id} }, func() []string { return nil })
		})
	}
	t.Cleanup(func() { cancel(); wg.Wait() })
	deadline := time.Now().Add(3 * time.Second)
	for {
		live, _ := gwbeat.Live(context.Background(), rdb)
		if len(live) == 2 && blockedPops(rdb) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateways never ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	type result struct {
		rep ctlq.Reply
		err error
	}
	res := make(chan result, 1)
	go func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		rep, err := ctlq.NewClient(rdb).Any(rctx, "/control/connect", controlToken(t, authtoken.AudControl, tenant, time.Minute),
			[]byte(`{"agent_number":"9876543210","client_number":"9812345678"}`))
		res <- result{rep, err}
	}()
	for refusedA.Load() == 0 {
		if time.Now().After(deadline.Add(3 * time.Second)) {
			t.Fatal("the one-port gateway never took the job in hand")
		}
		time.Sleep(5 * time.Millisecond)
	}
	wg.Go(func() { ctlq.Serve(ctx, rdb, "gw-two", twoFree.ControlHandler(), twoFree.ReserveCall, twoFree.log) })
	r := <-res
	if r.err != nil || r.rep.Status != http.StatusCreated {
		t.Fatalf("connect: %+v, %v; want 201 from the gateway with two free ports", r.rep, r.err)
	}
	if oneFree.portCalls.Load() != 1 {
		t.Fatalf("the one-port gateway placed the call: ports %d", oneFree.portCalls.Load())
	}
	<-o.dialed
	<-o.dialed
	close(client.done)
	waitEnd(t, cl)
}
