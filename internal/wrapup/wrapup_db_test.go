package wrapup

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/presence"
	"github.com/shridarpatil/tring/internal/queries"
)

// wrapRow inserts an ended call of tenant wrapped up by agent (uuid.Nil = a
// deleted agent) with deadline endsAt; saved closes it as done.
func wrapRow(t *testing.T, f *dbtest.Fixture, tenant, agent uuid.UUID, endsAt time.Time, saved bool, hook *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var agentID *uuid.UUID
	if agent != uuid.Nil {
		agentID = &agent
	}
	if _, err := f.DB.Pool.Exec(context.Background(), `
		INSERT INTO calls (id, tenant_id, direction, status, from_number, to_number, leg_id, source,
		                   answered_at, ended_at, wrap_up_agent_id, wrap_up_ends_at, wrap_up_webhook_id,
		                   wrapped_up_at, wrap_up_end)
		VALUES ($1, $2, 'inbound', 'answered', '+919800000001', 'Support', $3, 'web',
		        now() - interval '2 minutes', now() - interval '1 minute', $4, $5, $6,
		        CASE WHEN $7 THEN now() END, CASE WHEN $7 THEN 'done' END)`,
		id, tenant, uuid.NewString(), agentID, endsAt, hook, saved); err != nil {
		t.Fatal(err)
	}
	return id
}

func wrapEnd(t *testing.T, f *dbtest.Fixture, id uuid.UUID) *string {
	t.Helper()
	var end *string
	if err := f.DB.Pool.QueryRow(context.Background(), `SELECT wrap_up_end FROM calls WHERE id = $1`, id).Scan(&end); err != nil {
		t.Fatal(err)
	}
	return end
}

// otherTenant adds a second tenant with an agent "bob".
func otherTenant(t *testing.T, f *dbtest.Fixture) (tenant, agent uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	if err := f.DB.Pool.QueryRow(ctx, `INSERT INTO tenants (name, api_key_hash, api_key_prefix) VALUES ('other', $1, 'x') RETURNING id`,
		"other-"+uuid.NewString()).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if err := f.DB.Pool.QueryRow(ctx, `INSERT INTO users (tenant_id, sip_username) VALUES ($1, 'bob') RETURNING id`, tenant).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	return tenant, agent
}

// Two sweeps at once close each due row once between them, across tenants,
// with its tenant and agent; a saved row and a row not yet due are left alone,
// and a row whose agent was deleted is closed with no agent.
func TestDueWrapUpsCloseOnce(t *testing.T) {
	f := dbtest.Setup(t)
	q := queries.MustLoad()
	ctx := context.Background()
	other, bob := otherTenant(t, f)
	now := time.Now()
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	due := wrapRow(t, f, f.TenantID, f.UserID, past, false, nil)
	dueOther := wrapRow(t, f, other, bob, past, false, nil)
	dueDeleted := wrapRow(t, f, f.TenantID, uuid.Nil, past, false, nil)
	saved := wrapRow(t, f, f.TenantID, f.UserID, past, true, nil)
	notDue := wrapRow(t, f, f.TenantID, f.UserID, future, false, nil)

	var mu sync.Mutex
	got := map[uuid.UUID][]Closed{}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closed, err := CloseDue(ctx, f.DB.Pool, q.TimeoutDueWrapUps, now, 10)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			for _, c := range closed {
				got[c.CallID] = append(got[c.CallID], c)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	want := map[uuid.UUID]Closed{
		due:        {Tenant: f.TenantID, CallID: due, SIP: f.UserEmail},
		dueOther:   {Tenant: other, CallID: dueOther, SIP: "bob"},
		dueDeleted: {Tenant: f.TenantID, CallID: dueDeleted, SIP: ""},
	}
	if len(got) != len(want) {
		t.Fatalf("closed %v, want %v", got, want)
	}
	for id, w := range want {
		if cs := got[id]; len(cs) != 1 || cs[0].Tenant != w.Tenant || cs[0].SIP != w.SIP {
			t.Fatalf("row %s closed as %+v, want once as %+v", id, cs, w)
		}
		if end := wrapEnd(t, f, id); end == nil || *end != "timeout" {
			t.Fatalf("row %s wrap_up_end %v, want timeout", id, end)
		}
	}
	if end := wrapEnd(t, f, saved); end == nil || *end != "done" {
		t.Fatalf("saved row wrap_up_end %v, want done", end)
	}
	if end := wrapEnd(t, f, notDue); end != nil {
		t.Fatalf("row not yet due closed as %v", *end)
	}
	if closed, err := CloseDue(ctx, f.DB.Pool, q.TimeoutDueWrapUps, now, 10); err != nil || len(closed) != 0 {
		t.Fatalf("third sweep closed %v (%v), want none", closed, err)
	}
	closed, err := CloseDue(ctx, f.DB.Pool, q.TimeoutDueWrapUps, future.Add(time.Second), 10)
	if err != nil || len(closed) != 1 || closed[0].CallID != notDue {
		t.Fatalf("sweep after its deadline closed %v (%v), want only %s", closed, err, notDue)
	}
}

// A wrap-up saved before its deadline stays done: the sweep never sees it.
func TestSaveThenSweepIsDone(t *testing.T) {
	f := dbtest.Setup(t)
	q := queries.MustLoad()
	ctx := context.Background()
	id := wrapRow(t, f, f.TenantID, f.UserID, time.Now().Add(time.Second), false, nil)
	if err := f.DB.Pool.QueryRow(ctx, q.SaveCallWrapUp, f.TenantID, id, nil, "n", f.UserID).Scan(new(*uuid.UUID)); err != nil {
		t.Fatalf("save: %v", err)
	}
	if closed, err := CloseDue(ctx, f.DB.Pool, q.TimeoutDueWrapUps, time.Now().Add(time.Minute), 10); err != nil || len(closed) != 0 {
		t.Fatalf("sweep closed %v (%v), want none", closed, err)
	}
	if end := wrapEnd(t, f, id); end == nil || *end != "done" {
		t.Fatalf("wrap_up_end %v, want done", end)
	}
}

// A pass closes what is due in batches and follows each row through: its
// webhook once, and the agent's wrap-up ended.
func TestSweepPassEndsAndNotifiesEachRow(t *testing.T) {
	f := dbtest.Setup(t)
	q := queries.MustLoad()
	hook := uuid.New()
	ids := map[uuid.UUID]bool{}
	for range 3 {
		ids[wrapRow(t, f, f.TenantID, f.UserID, time.Now().Add(-time.Second), false, &hook)] = true
	}
	store := presence.NewMem()
	bus := &captureSink{}
	var mu sync.Mutex
	emitted := map[uuid.UUID]int{}
	s := &Sweeper{
		Ender: &Ender{Presence: store, Events: &captureSink{}, Bus: bus},
		DB:    f.DB.Pool, Query: q.TimeoutDueWrapUps, Batch: 2,
		Emit: func(_ context.Context, tenant, callID uuid.UUID, wh *uuid.UUID) {
			mu.Lock()
			defer mu.Unlock()
			if tenant != f.TenantID || wh == nil || *wh != hook {
				t.Errorf("emit for %s/%s to %v", tenant, callID, wh)
			}
			emitted[callID]++
		},
	}
	if n := s.Pass(context.Background()); n != 3 {
		t.Fatalf("pass closed %d, want 3", n)
	}
	for id := range ids {
		if emitted[id] != 1 {
			t.Fatalf("webhooks %v, want one per row", emitted)
		}
	}
	if ends := bus.ends(t, f.UserEmail); len(ends) != 3 {
		t.Fatalf("wrap-up-ends %v, want 3", ends)
	}
	if n := s.Pass(context.Background()); n != 0 {
		t.Fatalf("second pass closed %d, want 0", n)
	}
}
