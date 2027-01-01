package campaign

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shridarpatil/tring/internal/dbtest"
)

func testConfig() Config {
	return Config{Type: "tts", Text: "Hello", CallerID: "+912240000000", Timezone: "UTC", WindowStart: "00:00", WindowEnd: "23:59", Concurrency: 3, CallsPerMinute: 300, MaxAttempts: 2, RetryMinutes: 1, RingSeconds: 10, MaxSeconds: 30}
}
func TestWindowsAndValidation(t *testing.T) {
	c := testConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Timezone = "America/New_York"
	c.WindowStart = "09:00"
	c.WindowEnd = "17:00"
	for _, tc := range []struct {
		at   string
		want bool
	}{{"2026-03-07T13:59:00Z", false}, {"2026-03-07T14:00:00Z", true}, {"2026-03-08T13:00:00Z", true}, {"2026-03-08T21:00:00Z", false}} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		if got := c.InWindow(at); got != tc.want {
			t.Errorf("%s: got %v", tc.at, got)
		}
	}
	for _, change := range []func(*Config){func(c *Config) { c.Type = "unknown" }, func(c *Config) { c.Text = "{{name}}" }, func(c *Config) { c.Concurrency = 0 }, func(c *Config) { c.MaxAttempts = 6 }, func(c *Config) { c.Timezone = "bad/zone" }, func(c *Config) { c.WindowEnd = "08:00" }} {
		bad := c
		change(&bad)
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
func fixtureCampaign(t *testing.T) (*Store, *dbtest.Fixture, uuid.UUID) {
	t.Helper()
	f := dbtest.Setup(t)
	s := New(f.DB.Pool)
	ctx := context.Background()
	id, err := s.Create(ctx, f.TenantID, "Reminders", testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Prepare(ctx, f.TenantID, id, Prepared{AudioFile: "/audio/prepared.ogg"}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Import(ctx, f.TenantID, id, []Recipient{{Phone: "+919876543210"}, {Phone: "+919876543211"}, {Phone: "+919876543212"}}); err != nil {
		t.Fatal(err)
	}
	return s, f, id
}
func startFixture(t *testing.T, s *Store, f *dbtest.Fixture, id uuid.UUID) {
	t.Helper()
	c, err := s.Get(context.Background(), f.TenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Transition(context.Background(), f.TenantID, id, "start", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
}
func TestConcurrentReservationAndClaim(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	startFixture(t, s, f, id)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Reserve(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	attempts, total, err := s.Attempts(ctx, f.TenantID, id, 25, 0)
	if err != nil || total != 1 {
		t.Fatalf("attempts=%d err=%v", total, err)
	}
	attempt := attempts[0].ID
	var claims atomic.Int32
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, claimed, err := s.Claim(ctx, f.TenantID, attempt)
			if err != nil {
				t.Error(err)
			}
			if claimed {
				claims.Add(1)
				if a.Payload.Prepared.AudioFile != "/audio/prepared.ogg" {
					t.Error("lost immutable payload")
				}
			}
		}()
	}
	wg.Wait()
	if claims.Load() != 1 {
		t.Fatalf("%d claims", claims.Load())
	}
	if err = s.Finish(ctx, f.TenantID, attempt, "completed", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, f.TenantID, attempt, "busy", "busy"); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Get(ctx, f.TenantID, id)
	if c.Counts["completed"] != 1 || c.Counts["pending"] != 2 {
		t.Fatalf("late event changed outcome: %v", c.Counts)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, attempt); err != nil || claimed {
		t.Fatalf("redialed settled attempt: %v %v", claimed, err)
	}
}
func TestPauseCancelAndRetry(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	ctx := context.Background()
	startFixture(t, s, f, id)
	if err := s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, _, _ := s.Attempts(ctx, f.TenantID, id, 25, 0)
	a := attempts[0]
	c, _ := s.Get(ctx, f.TenantID, id)
	if err := s.Transition(ctx, f.TenantID, id, "pause", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, a.ID); err != nil || claimed {
		t.Fatalf("claimed while paused: %v %v", claimed, err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if err := s.Transition(ctx, f.TenantID, id, "resume", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, a.ID); err != nil || !claimed {
		t.Fatalf("resume: %v %v", claimed, err)
	}
	if err := s.Finish(ctx, f.TenantID, a.ID, "busy", "busy"); err != nil {
		t.Fatal(err)
	}
	recipients, _, _ := s.Recipients(ctx, f.TenantID, id, 25, 0, "")
	for _, r := range recipients {
		if r.ID == *a.RecipientID && (r.Status != "pending" || r.Attempts != 1 || !r.NextAttemptAt.After(time.Now())) {
			t.Fatalf("bad retry: %+v", r)
		}
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if err := s.Transition(ctx, f.TenantID, id, "cancel", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if c.Counts["cancelled"] != 3 {
		t.Fatalf("not cancelled: %v", c.Counts)
	}
	if err := s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	_, total, _ := s.Attempts(ctx, f.TenantID, id, 25, 0)
	if total != 1 {
		t.Fatal("cancelled campaign dialed")
	}
}
func TestSnapshotsTestIdempotencyAndIsolation(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	ctx := context.Background()
	c, _ := s.Get(ctx, f.TenantID, id)
	testID, err := s.Test(ctx, f.TenantID, id, "+919876543213", c.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Test(ctx, f.TenantID, id, "+919876543213", c.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("repeated test request: %v", err)
	}
	if _, err = s.Get(ctx, uuid.New(), id); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cross-tenant get: %v", err)
	}
	if _, _, err = s.Claim(ctx, uuid.New(), testID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cross-tenant claim: %v", err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	cfg := c.Config
	cfg.Text = "Updated"
	if err = s.Update(ctx, f.TenantID, id, c.Name, cfg, c.Revision); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if c.Prepared != nil {
		t.Fatal("edit retained stale preparation")
	}
	attempt, claimed, err := s.Claim(ctx, f.TenantID, testID)
	if err != nil || !claimed || attempt.Payload.Config.Text != "Hello" {
		t.Fatalf("test content mutated: %+v %v", attempt, err)
	}
	if err = s.Finish(ctx, f.TenantID, testID, "incomplete", "recipient_hangup"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if c.Counts["pending"] != 3 {
		t.Fatal("test altered recipients")
	}
}
func TestRecoveryDoesNotRedial(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	ctx := context.Background()
	startFixture(t, s, f, id)
	if err := s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, _, _ := s.Attempts(ctx, f.TenantID, id, 25, 0)
	a := attempts[0]
	if _, _, err := s.Claim(ctx, f.TenantID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.Pool.Exec(ctx, "UPDATE campaign_attempts SET heartbeat_at=now()-interval '3 minutes' WHERE id=$1", a.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := s.attemptIDs(ctx, s.Q.CampaignStale, f.TenantID)
	if err != nil || len(stale) != 1 {
		t.Fatalf("stale: %v %v", stale, err)
	}
	if err = s.Finish(ctx, f.TenantID, a.ID, "unknown", "gateway lost"); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Get(ctx, f.TenantID, id)
	if c.Counts["unknown"] != 1 {
		t.Fatal(c.Counts)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, a.ID); err != nil || claimed {
		t.Fatal("recovery redialed uncertain attempt")
	}
	if err = s.Heartbeat(ctx, f.TenantID, a.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale gateway retained ownership: %v", err)
	}
}

// The gateway paces a campaign's queued calls by its own calls per minute, so
// a backlog built up during an outage is not dialled in one burst.
func TestGatewayPacesQueuedCallsAfterOutage(t *testing.T) {
	f := dbtest.Setup(t)
	s := New(f.DB.Pool)
	ctx := context.Background()
	cfg := testConfig()
	cfg.CallsPerMinute = 6 // one call every 10 s
	id, err := s.Create(ctx, f.TenantID, "Reminders", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Prepare(ctx, f.TenantID, id, Prepared{AudioFile: "/audio/prepared.ogg"}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Import(ctx, f.TenantID, id, []Recipient{{Phone: "+919876543210"}, {Phone: "+919876543211"}}); err != nil {
		t.Fatal(err)
	}
	startFixture(t, s, f, id)
	for range 2 { // the scheduler kept reserving while the gateway was away
		if err = s.Reserve(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err = f.DB.Pool.Exec(ctx, "UPDATE campaigns SET next_dispatch_at=now() WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
	}
	list, n, err := s.Attempts(ctx, f.TenantID, id, 25, 0)
	if err != nil || n != 2 {
		t.Fatalf("attempts=%d err=%v", n, err)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, list[0].ID); err != nil || !claimed {
		t.Fatalf("first claim %v %v", claimed, err)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, list[1].ID); err != nil || claimed {
		t.Fatalf("burst after outage: %v %v", claimed, err)
	}
	if _, err = f.DB.Pool.Exec(ctx, "UPDATE campaigns SET next_start_at=now() WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, list[1].ID); err != nil || !claimed {
		t.Fatalf("next slot %v %v", claimed, err)
	}
}

func TestSchedulerUsesOneConnectionPerTransaction(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	startFixture(t, s, f, id)
	cfg := f.DB.Pool.Config()
	cfg.MaxConns = 1
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	single := New(pool)
	if err = single.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, _, err := single.Attempts(ctx, f.TenantID, id, 25, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := single.Claim(ctx, f.TenantID, attempts[0].ID); err != nil || !claimed {
		t.Fatalf("claim with one connection: %v %v", claimed, err)
	}
	// A stale recovery candidate must be rechecked after locking, in case a
	// heartbeat arrived between selection and settlement.
	if err = single.Finish(ctx, f.TenantID, attempts[0].ID, "unknown", "stale selection"); err != nil {
		t.Fatal(err)
	}
	if err = single.Heartbeat(ctx, f.TenantID, attempts[0].ID); err != nil {
		t.Fatalf("fresh heartbeat was overwritten by recovery: %v", err)
	}
}

func TestFutureScheduleAndCancellationLeaveActiveCallAlone(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	ctx := context.Background()
	c, _ := s.Get(ctx, f.TenantID, id)
	at := time.Now().Add(time.Hour)
	if err := s.Transition(ctx, f.TenantID, id, "schedule", &at, c.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	_, total, err := s.Attempts(ctx, f.TenantID, id, 25, 0)
	if err != nil || total != 0 {
		t.Fatalf("dialed before scheduled start: %d %v", total, err)
	}
	if _, err = f.DB.Pool.Exec(ctx, "UPDATE campaigns SET scheduled_at=now()-interval '1 minute' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err = s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, _, err := s.Attempts(ctx, f.TenantID, id, 25, 0)
	if err != nil || len(attempts) != 1 {
		t.Fatal(attempts, err)
	}
	a := attempts[0]
	if _, claimed, err := s.Claim(ctx, f.TenantID, a.ID); err != nil || !claimed {
		t.Fatal(claimed, err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if err = s.Transition(ctx, f.TenantID, id, "cancel", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
	if err = s.Heartbeat(ctx, f.TenantID, a.ID); err != nil {
		t.Fatalf("cancel interrupted active call: %v", err)
	}
	if err = s.Finish(ctx, f.TenantID, a.ID, "busy", "busy"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if c.Status != "cancelled" || c.Counts["cancelled"] != 2 || c.Counts["busy"] != 1 || c.Counts["pending"] != 0 {
		t.Fatalf("cancelled call retried: %+v", c)
	}
}

func TestAgentCampaignValidation(t *testing.T) {
	c := testConfig()
	c.Type, c.Text, c.Team, c.AgentWaitSeconds = "agent", "", "sales", 120
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Config){func(c *Config) { c.Team = " " }, func(c *Config) { c.AgentWaitSeconds = 0 }, func(c *Config) { c.AgentWaitSeconds = 3601 }} {
		bad := c
		change(&bad)
		if bad.Validate() == nil {
			t.Fatalf("accepted invalid agent campaign: %+v", bad)
		}
	}
}

// The worker skips a tick when nothing needs it: only running or scheduled
// campaigns and queued or active attempts count as work.
func TestHasWorkOnlyForLiveCampaignState(t *testing.T) {
	s, f, id := fixtureCampaign(t)
	ctx := context.Background()
	want := func(step string, expect bool) {
		t.Helper()
		got, err := s.HasWork(ctx)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got != expect {
			t.Fatalf("%s: HasWork = %v, want %v", step, got, expect)
		}
	}
	finish := func(attempt uuid.UUID) {
		t.Helper()
		if _, claimed, err := s.Claim(ctx, f.TenantID, attempt); err != nil || !claimed {
			t.Fatalf("claim: %v %v", claimed, err)
		}
		if err := s.Finish(ctx, f.TenantID, attempt, "completed", "test"); err != nil {
			t.Fatal(err)
		}
	}
	want("draft campaign", false)

	// A draft's test call queues an attempt without starting the campaign.
	c, _ := s.Get(ctx, f.TenantID, id)
	testCall, err := s.Test(ctx, f.TenantID, id, "+919876500000", c.Revision)
	if err != nil {
		t.Fatal(err)
	}
	want("draft with a queued test call", true)
	finish(testCall)
	want("draft, test call finished", false)

	startFixture(t, s, f, id)
	want("running campaign", true)
	if err := s.Reserve(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, _, _ := s.Attempts(ctx, f.TenantID, id, 25, 0)
	var attempt uuid.UUID
	for _, a := range attempts {
		if a.ID != testCall {
			attempt = a.ID
		}
	}
	if attempt == uuid.Nil {
		t.Fatal("no attempt reserved")
	}
	if _, claimed, err := s.Claim(ctx, f.TenantID, attempt); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	c, _ = s.Get(ctx, f.TenantID, id)
	if err := s.Transition(ctx, f.TenantID, id, "pause", nil, c.Revision); err != nil {
		t.Fatal(err)
	}
	want("paused campaign with an active attempt", true) // stale recovery still needs it

	if err := s.Finish(ctx, f.TenantID, attempt, "completed", "test"); err != nil {
		t.Fatal(err)
	}
	want("paused campaign, attempts finished", false)
}

// A campaign dials at the concurrency set on it. A per-tenant cap of 10 used to
// hold it below that without saying so: 30 on the form ran as 10.
func TestCampaignRunsAtItsOwnConcurrency(t *testing.T) {
	f := dbtest.Setup(t)
	s := New(f.DB.Pool)
	ctx := context.Background()
	cfg := testConfig()
	cfg.Concurrency, cfg.CallsPerMinute = 12, 300
	id, err := s.Create(ctx, f.TenantID, "Reminders", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Prepare(ctx, f.TenantID, id, Prepared{AudioFile: "/audio/prepared.ogg"}, 1); err != nil {
		t.Fatal(err)
	}
	var people []Recipient
	for i := range 14 {
		people = append(people, Recipient{Phone: fmt.Sprintf("+9198765432%02d", i)})
	}
	if _, err = s.Import(ctx, f.TenantID, id, people); err != nil {
		t.Fatal(err)
	}
	startFixture(t, s, f, id)
	total := 0
	reserve := func() {
		t.Helper()
		if err = s.Reserve(ctx); err != nil {
			t.Fatal(err)
		}
		if _, total, err = s.Attempts(ctx, f.TenantID, id, 25, 0); err != nil {
			t.Fatal(err)
		}
	}
	// One attempt per pass, 200 ms apart at 300 a minute.
	for deadline := time.Now().Add(8 * time.Second); total < 12 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		reserve()
	}
	// Two more due passes, with recipients still waiting, must add nothing.
	for range 2 {
		time.Sleep(250 * time.Millisecond)
		reserve()
	}
	if total != 12 {
		t.Fatalf("campaign set to 12 concurrent calls had %d in progress", total)
	}
}

// Calls per minute is met, not just approached: at 300 a minute a campaign
// gets a call every 200 ms on average even though the scheduler only looks
// every 100 ms. Slots used to be counted from the moment of each pass, which
// stretched every gap to the next tick (300 ran as 240, or 200 at this tick).
func TestCallsPerMinuteIsMet(t *testing.T) {
	f := dbtest.Setup(t)
	s := New(f.DB.Pool)
	ctx := context.Background()
	cfg := testConfig()
	cfg.Concurrency, cfg.CallsPerMinute = 100, 300
	id, err := s.Create(ctx, f.TenantID, "Fast", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Prepare(ctx, f.TenantID, id, Prepared{AudioFile: "/audio/prepared.ogg"}, 1); err != nil {
		t.Fatal(err)
	}
	var people []Recipient
	for i := range 40 {
		people = append(people, Recipient{Phone: fmt.Sprintf("+9198765432%02d", i)})
	}
	if _, err = s.Import(ctx, f.TenantID, id, people); err != nil {
		t.Fatal(err)
	}
	startFixture(t, s, f, id)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); <-tick.C {
		if err = s.Reserve(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, n, err := s.Attempts(ctx, f.TenantID, id, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 3 s at 5 a second is 15, plus the first call and the catch-up allowance.
	if n < 14 || n > 17 {
		t.Fatalf("%d calls started in 3 s at 300 a minute, want about 15", n)
	}
}

// A pace faster than the scheduler's tick is met too: every slot that came due
// since the last pass gets a call, so 3,000 a minute is 50 a second, not the 10
// a second that one call per pass would give. The gateway then claims them at
// that pace without waiting for the scheduler's lock.
func TestFastCampaignIsNotHeldToTheSchedulerTick(t *testing.T) {
	f := dbtest.Setup(t)
	s := New(f.DB.Pool)
	ctx := context.Background()
	cfg := testConfig()
	cfg.Concurrency, cfg.CallsPerMinute = 1000, 3000
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	id, err := s.Create(ctx, f.TenantID, "Large", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Prepare(ctx, f.TenantID, id, Prepared{AudioFile: "/audio/prepared.ogg"}, 1); err != nil {
		t.Fatal(err)
	}
	var people []Recipient
	for i := range 300 {
		people = append(people, Recipient{Phone: fmt.Sprintf("+919876543%03d", i)})
	}
	if _, err = s.Import(ctx, f.TenantID, id, people); err != nil {
		t.Fatal(err)
	}
	startFixture(t, s, f, id)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	claimed := 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); <-tick.C {
		if err = s.Reserve(ctx); err != nil {
			t.Fatal(err)
		}
		ids, err := s.attemptIDs(ctx, s.Q.CampaignQueued, f.TenantID)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range ids {
			_, ok, err := s.Claim(ctx, f.TenantID, a)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				claimed++
			}
		}
	}
	_, n, err := s.Attempts(ctx, f.TenantID, id, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 2 s at 50 a second is 100, plus the catch-up allowance of 0.2 s.
	if n < 90 || n > 115 {
		t.Fatalf("%d calls reserved in 2 s at 3,000 a minute, want about 100", n)
	}
	if claimed < 80 || claimed > n {
		t.Fatalf("gateway dialled %d of %d reserved calls in 2 s, want about 100", claimed, n)
	}
}
