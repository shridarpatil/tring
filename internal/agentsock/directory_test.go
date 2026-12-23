package agentsock

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/presence"
)

// fakeDirectory is the agent directory with its cache: users is the
// database (sip → user id; a missing sip has no user) and cached the cache
// entries AgentID answers from when present. err, when set, fails every
// lookup. rechecked is signalled after each RecheckAgentID.
type fakeDirectory struct {
	mu        sync.Mutex
	users     map[string]uuid.UUID
	cached    map[string]uuid.UUID
	err       error
	rechecked chan string
}

// AgentID answers from the cache when it has an entry, else from the
// database, filling the cache.
func (d *fakeDirectory) AgentID(_ context.Context, _ uuid.UUID, sip string) (uuid.UUID, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return uuid.Nil, d.err
	}
	if id, ok := d.cached[sip]; ok {
		return id, nil
	}
	id := d.users[sip]
	if id != uuid.Nil {
		d.cached[sip] = id
	}
	return id, nil
}

// RecheckAgentID reads the database and corrects the cache entry.
func (d *fakeDirectory) RecheckAgentID(_ context.Context, _ uuid.UUID, sip string) (uuid.UUID, error) {
	d.mu.Lock()
	id, err := d.users[sip], d.err
	if err == nil {
		if id == uuid.Nil {
			delete(d.cached, sip)
		} else {
			d.cached[sip] = id
		}
	}
	ch := d.rechecked
	d.mu.Unlock()
	if ch != nil {
		select {
		case ch <- sip:
		default:
		}
	}
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// set changes the database and drops the cache entry, as the api does.
func (d *fakeDirectory) set(sip string, id uuid.UUID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.cached, sip)
	d.setDBLocked(sip, id)
}

// setDBOnly changes the database and leaves the cache entry as it was: the
// api's cache delete was lost.
func (d *fakeDirectory) setDBOnly(sip string, id uuid.UUID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setDBLocked(sip, id)
}

func (d *fakeDirectory) setDBLocked(sip string, id uuid.UUID) {
	if id == uuid.Nil {
		delete(d.users, sip)
		return
	}
	d.users[sip] = id
}

// cachedEntry reports the cache entry for sip, if any.
func (d *fakeDirectory) cachedEntry(sip string) (uuid.UUID, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	id, ok := d.cached[sip]
	return id, ok
}

func (d *fakeDirectory) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// directoryEnv is an env whose holder rechecks every socket against dir every
// recheck.
func directoryEnv(t *testing.T, recheck time.Duration) (*env, *fakeDirectory) {
	t.Helper()
	e := newEnv(t)
	dir := &fakeDirectory{users: map[string]uuid.UUID{}, cached: map[string]uuid.UUID{}}
	e.h.cfg.Directory = dir
	e.h.recheckEvery = recheck
	return e, dir
}

// A deleted agent whose kick was lost is closed within one recheck interval:
// the owner and the standby, and the agent goes offline. Another agent of the
// tenant stays connected.
func TestDeletedAgentClosedByRecheck(t *testing.T) {
	t.Parallel()
	const every = 150 * time.Millisecond
	e, dir := directoryEnv(t, every)
	alice, bob := uuid.New(), uuid.New()
	dir.set("alice", alice)
	dir.set("bob", bob)

	standby := e.openAs("alice", alice.String(), false)
	standby.wait(wire.MsgReady)
	owner := e.openAs("alice", alice.String(), false)
	owner.wait(wire.MsgReady)
	standby.wait(wire.MsgSuperseded)
	other := e.openAs("bob", bob.String(), false)
	other.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)

	dir.set("alice", uuid.Nil) // deleted; no kick reaches the holder
	deleted := time.Now()
	for _, c := range []*client{owner, standby} {
		select {
		case <-c.done:
		case <-time.After(every + time.Second):
			t.Fatal("a deleted agent's socket stayed open past one recheck")
		}
	}
	// Each socket fires at its own phase within the interval; the slack is
	// for a loaded race run.
	if took := time.Since(deleted); took > every+500*time.Millisecond {
		t.Fatalf("closed after %v, want within one interval (%v)", took, every)
	}
	e.waitStatus("alice", presence.StatusOffline)

	select {
	case <-other.done:
		t.Fatal("another agent's socket was closed")
	case <-time.After(2 * every):
	}
	if e.status("bob") != presence.StatusOnline {
		t.Fatalf("bob = %q, want online", e.status("bob"))
	}
}

// A SIP username that now names another user closes the old user's socket.
func TestReassignedSipClosedByRecheck(t *testing.T) {
	t.Parallel()
	const every = 100 * time.Millisecond
	e, dir := directoryEnv(t, every)
	old := uuid.New()
	dir.set("alice", old)
	c := e.openAs("alice", old.String(), false)
	c.wait(wire.MsgReady)
	dir.set("alice", uuid.New())
	select {
	case <-c.done:
	case <-time.After(every + time.Second):
		t.Fatal("a socket whose sip now names someone else stayed open")
	}
}

// A failed lookup closes nothing: the directory being down must not log every
// agent out.
func TestRecheckLookupErrorKeepsSocket(t *testing.T) {
	t.Parallel()
	const every = 50 * time.Millisecond
	e, dir := directoryEnv(t, every)
	alice := uuid.New()
	dir.set("alice", alice)
	c := e.openAs("alice", alice.String(), false)
	c.wait(wire.MsgReady)
	dir.fail(errors.New("db down"))
	select {
	case <-c.done:
		t.Fatal("a failed lookup closed the socket")
	case <-time.After(4 * every):
	}
	if e.status("alice") != presence.StatusOnline {
		t.Fatalf("alice = %q, want online", e.status("alice"))
	}
}

// A socket served without a user id (a dev token) is never rechecked.
func TestNoUserNoRecheck(t *testing.T) {
	t.Parallel()
	const every = 50 * time.Millisecond
	e, _ := directoryEnv(t, every)
	c := e.open("alice", false) // the directory has no alice
	c.wait(wire.MsgReady)
	select {
	case <-c.done:
		t.Fatal("a socket with no user id was rechecked and closed")
	case <-time.After(4 * every):
	}
}

// Close waits for the sockets' cleanup, so the online fact is gone and
// offline published when it returns, and a stalled store bounds the wait.
func TestCloseWaitsForCleanup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	c := e.open("alice", false)
	c.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)
	e.h.Close()
	if got := e.status("alice"); got != presence.StatusOffline {
		t.Fatalf("after Close alice = %q, want offline", got)
	}
	if got := e.sink.snapshot(); len(got) == 0 || got[len(got)-1] != presence.StatusOffline {
		t.Fatalf("published %v, want offline last", got)
	}

	// A clear that never returns: Close gives up after its bound.
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	e2 := newEnv(t)
	e2.h.closeTimeout = 100 * time.Millisecond
	e2.h.onlineClearHook = func() { <-gate }
	c2 := e2.open("alice", false)
	c2.wait(wire.MsgReady)
	start := time.Now()
	e2.h.Close()
	if took := time.Since(start); took < 100*time.Millisecond || took > time.Second {
		t.Fatalf("Close with a stalled cleanup took %v, want about its 100ms bound", took)
	}
}

// waitRechecks waits until n more re-checks of the directory have run.
func waitRechecks(t *testing.T, dir *fakeDirectory, n int) {
	t.Helper()
	for range n {
		select {
		case <-dir.rechecked:
		case <-time.After(2 * time.Second):
			t.Fatal("no directory re-check ran")
		}
	}
}

// A deleted user whose cache delete was lost along with the kick: the
// register-path lookup still answers the stale entry, but the re-check reads
// the database, closes the agent's sockets and drops the cache entry, so the
// register and join checks refuse them from then on.
func TestRecheckReadsDatabaseAndDropsStaleCache(t *testing.T) {
	t.Parallel()
	const every = 100 * time.Millisecond
	e, dir := directoryEnv(t, every)
	alice := uuid.New()
	dir.set("alice", alice)
	if id, _ := dir.AgentID(context.Background(), e.tenant, "alice"); id != alice {
		t.Fatalf("warm lookup = %v, want alice", id)
	}
	c := e.openAs("alice", alice.String(), false)
	c.wait(wire.MsgReady)
	e.waitStatus("alice", presence.StatusOnline)

	dir.setDBOnly("alice", uuid.Nil) // deleted; kick and cache delete both lost
	if id, _ := dir.AgentID(context.Background(), e.tenant, "alice"); id != alice {
		t.Fatalf("cached lookup = %v, want the stale entry", id)
	}
	select {
	case <-c.done:
	case <-time.After(every + time.Second):
		t.Fatal("a deleted agent's socket stayed open past one re-check")
	}
	if id, ok := dir.cachedEntry("alice"); ok {
		t.Fatalf("cache entry %v left after the re-check, want it dropped", id)
	}
	if id, _ := dir.AgentID(context.Background(), e.tenant, "alice"); id != uuid.Nil {
		t.Fatalf("lookup after the re-check = %v, want no user", id)
	}
	e.waitStatus("alice", presence.StatusOffline)
}

// A stale cache entry and a database that cannot answer: nothing closes and
// the entry is left alone.
func TestRecheckLookupErrorKeepsStaleSocket(t *testing.T) {
	t.Parallel()
	const every = 30 * time.Millisecond
	e, dir := directoryEnv(t, every)
	alice := uuid.New()
	dir.set("alice", alice)
	_, _ = dir.AgentID(context.Background(), e.tenant, "alice")
	c := e.openAs("alice", alice.String(), false)
	c.wait(wire.MsgReady)
	dir.setDBOnly("alice", uuid.Nil)
	dir.fail(errors.New("db down"))
	dir.mu.Lock()
	dir.rechecked = make(chan string, 1)
	dir.mu.Unlock()
	waitRechecks(t, dir, 3)
	select {
	case <-c.done:
		t.Fatal("a failed lookup closed the socket")
	case <-time.After(20 * time.Millisecond):
	}
	if _, ok := dir.cachedEntry("alice"); !ok {
		t.Fatal("a failed lookup dropped the cache entry")
	}
}

// A SIP username reassigned to another user: the re-check closes the old
// user's socket only. The new user's socket stays, takes the rings back, and
// the agent stays online.
func TestRecheckClosesOnlyStaleUsersSockets(t *testing.T) {
	t.Parallel()
	const every = 50 * time.Millisecond
	e, dir := directoryEnv(t, every)
	oldUser, newUser := uuid.New(), uuid.New()
	dir.set("alice", newUser)
	current := e.openAs("alice", newUser.String(), false)
	current.wait(wire.MsgReady)
	// The old user's socket, still up from before the reassignment (its kick
	// was lost): newest, so it owns the rings.
	stale := e.openAs("alice", oldUser.String(), false)
	stale.wait(wire.MsgReady)
	current.wait(wire.MsgSuperseded)

	select {
	case <-stale.done:
	case <-time.After(every + time.Second):
		t.Fatal("the old user's socket stayed open past one re-check")
	}
	dir.mu.Lock()
	dir.rechecked = make(chan string, 1)
	dir.mu.Unlock()
	for range 3 { // the current socket's own re-checks
		select {
		case <-dir.rechecked:
		case <-current.done:
			t.Fatal("the new user's socket was closed")
		case <-time.After(2 * time.Second):
			t.Fatal("no directory re-check ran")
		}
	}
	select {
	case <-current.done:
		t.Fatal("the new user's socket was closed")
	case <-time.After(20 * time.Millisecond):
	}
	e.h.mu.Lock()
	owner := e.h.owners[agentKey(e.ts(), "alice")]
	e.h.mu.Unlock()
	if owner == nil || owner.userID != newUser.String() {
		t.Fatal("the new user's socket does not own the agent's rings")
	}
	if got := e.status("alice"); got != presence.StatusOnline {
		t.Fatalf("alice = %q, want online", got)
	}
}
