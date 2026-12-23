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

// fakeDirectory maps sip → user id (a missing sip has no user); err, when set,
// fails every lookup.
type fakeDirectory struct {
	mu    sync.Mutex
	users map[string]uuid.UUID
	err   error
}

func (d *fakeDirectory) AgentID(_ context.Context, _ uuid.UUID, sip string) (uuid.UUID, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.users[sip], d.err
}

func (d *fakeDirectory) set(sip string, id uuid.UUID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id == uuid.Nil {
		delete(d.users, sip)
		return
	}
	d.users[sip] = id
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
	dir := &fakeDirectory{users: map[string]uuid.UUID{}}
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
