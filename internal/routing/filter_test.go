package routing

import (
	"context"
	"slices"
	"testing"
	"time"
)

// With presence off (the common no-Redis fallback both planes rely on),
// FilterAvailable keeps unreserved candidates — routing never drops agents
// just because it cannot verify their presence. (Presence-on filtering is covered by the
// Redis-gated tests + the presence package.)
func TestFilterAvailablePassthroughWhenPresenceOff(t *testing.T) {
	sips := []string{"a", "b", "c"}
	got := FilterAvailable(context.Background(), nil, NewMemReservations(), "t1", sips)
	if len(got) != len(sips) {
		t.Fatalf("with presence off, got %v, want all of %v", got, sips)
	}
	for i := range sips {
		if got[i] != sips[i] {
			t.Fatalf("order/contents changed: got %v, want %v", got, sips)
		}
	}
}

// fakePresence answers AvailableMany with avail, or fails when down; it
// records the deadline of the context it was asked with.
type fakePresence struct {
	down     bool
	avail    map[string]bool
	deadline time.Duration // time left on the read's context; 0 = none
}

func (f *fakePresence) Enabled() bool { return true }

func (f *fakePresence) AvailableMany(ctx context.Context, _ string, _ []string) (map[string]bool, bool) {
	if d, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(d)
	}
	if f.down {
		return nil, false
	}
	return f.avail, true
}

// failingBatch is a reservation store whose batched read fails, as Redis
// down does; it counts the per-member reads it is asked for.
type failingBatch struct {
	Reservations
	single int
}

func (f *failingBatch) ReservedMany(context.Context, []string) (map[string]bool, bool) {
	return nil, false
}

func (f *failingBatch) Reserved(ctx context.Context, key string) bool {
	f.single++
	return f.Reservations.Reserved(ctx, key)
}

// A presence store that can't answer leaves no one for the pass, rather than
// one unbounded read per member; so does a failed batched reservation read.
// The batched read is bounded like every other ring-path read.
func TestFilterAvailableFailsClosed(t *testing.T) {
	ctx := context.Background()
	sips := []string{"a", "b", "c"}

	up := &fakePresence{avail: map[string]bool{"a": true, "c": true}}
	if got := FilterAvailable(ctx, up, NewMemReservations(), "t1", sips); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("presence up: got %v, want [a c]", got)
	}
	if up.deadline <= 0 || up.deadline > filterReadTimeout {
		t.Fatalf("presence read had %v left on its context, want a deadline within %v", up.deadline, filterReadTimeout)
	}

	if got := FilterAvailable(ctx, &fakePresence{down: true}, NewMemReservations(), "t1", sips); len(got) != 0 {
		t.Fatalf("presence down: got %v, want no one", got)
	}

	fb := &failingBatch{Reservations: NewMemReservations()}
	if got := FilterAvailable(ctx, up, fb, "t1", sips); len(got) != 0 {
		t.Fatalf("reservations down: got %v, want no one", got)
	}
	if fb.single != 0 {
		t.Fatalf("made %d per-member reservation reads after the batched one failed, want 0", fb.single)
	}
}
