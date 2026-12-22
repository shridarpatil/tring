package gwbeat

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// gw writes a beat for a gateway with an address, as Run would, and removes
// its keys when the test ends.
func gw(t *testing.T, rdb *redis.Client, calls int, draining bool, rooms ...string) Info {
	t.Helper()
	i := Info{ID: NewID(), Calls: calls, Draining: draining, RTC: "10.0.0.1:8087"}
	beatFor(t, rdb, i, rooms...)
	return i
}

func beatFor(t *testing.T, rdb *redis.Client, i Info, rooms ...string) {
	t.Helper()
	beat(context.Background(), rdb, i, rooms)
	t.Cleanup(func() {
		rdb.Del(context.Background(), Key(i.ID), RoomsKey(i.ID))
		rdb.SRem(context.Background(), idsKey, i.ID)
	})
}

func newRoom(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	room := uuid.NewString() + "/support"
	t.Cleanup(func() { rdb.Del(context.Background(), RoomKey(room)) })
	return room
}

func members(t *testing.T, rdb *redis.Client, id string) []string {
	t.Helper()
	m, err := rdb.SMembers(context.Background(), RoomsKey(id)).Result()
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(m)
	return m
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

// Each beat replaces the room set whole, and Run removes it on shutdown along
// with the beat.
func TestRunWritesAndReplacesRoomSet(t *testing.T) {
	rdb := testRedis(t)
	i := Info{ID: NewID(), RTC: "10.0.0.1:8087"}
	beatFor(t, rdb, i, "a", "b")
	if got := members(t, rdb, i.ID); !eq(got, []string{"a", "b"}) {
		t.Fatalf("rooms = %v, want [a b]", got)
	}
	beat(context.Background(), rdb, i, []string{"b"})
	if got := members(t, rdb, i.ID); !eq(got, []string{"b"}) {
		t.Fatalf("rooms = %v, want [b]", got)
	}
	if ttl, _ := rdb.TTL(context.Background(), RoomsKey(i.ID)).Result(); ttl <= 0 || ttl > TTL {
		t.Fatalf("rooms TTL = %v, want within %v", ttl, TTL)
	}
	beat(context.Background(), rdb, i, nil)
	if n, _ := rdb.Exists(context.Background(), RoomsKey(i.ID)).Result(); n != 0 {
		t.Fatal("an empty room list must delete the set")
	}

	ctx, stop := context.WithCancel(context.Background())
	j := Info{ID: NewID(), RTC: "10.0.0.1:8087"}
	done := make(chan struct{})
	go func() { Run(ctx, rdb, func() Info { return j }, func() []string { return []string{"x"} }); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for len(members(t, rdb, j.ID)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := members(t, rdb, j.ID); !eq(got, []string{"x"}) {
		t.Fatalf("rooms = %v, want [x]", got)
	}
	stop()
	<-done
	if n, _ := rdb.Exists(context.Background(), RoomsKey(j.ID), Key(j.ID)).Result(); n != 0 {
		t.Fatalf("%d keys left after shutdown", n)
	}
}

func TestLocateFindsRoomInSet(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	gw(t, rdb, 0, false)
	g2 := gw(t, rdb, 9, false, room)
	got, err := Locate(context.Background(), rdb, room)
	if err != nil || got.ID != g2.ID {
		t.Fatalf("Locate = %+v, %v; want %s", got, err, g2.ID)
	}
}

func TestLocateFollowsRoomKey(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	gw(t, rdb, 0, false)
	g2 := gw(t, rdb, 5, true)
	if err := HoldRoom(context.Background(), rdb, g2.ID, room); err != nil {
		t.Fatal(err)
	}
	got, err := Locate(context.Background(), rdb, room)
	if err != nil || got.ID != g2.ID {
		t.Fatalf("Locate = %+v, %v; want draining %s", got, err, g2.ID)
	}
}

func TestLocateIgnoresRoomKeyOfDeadGateway(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	g1 := gw(t, rdb, 0, false)
	if err := HoldRoom(context.Background(), rdb, NewID(), room); err != nil {
		t.Fatal(err)
	}
	got, err := Locate(context.Background(), rdb, room)
	if err != nil || got.ID != g1.ID {
		t.Fatalf("Locate = %+v, %v; want %s", got, err, g1.ID)
	}
}

func TestLocatePicksFewestCallsNotDraining(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	gw(t, rdb, 0, true)
	g2 := gw(t, rdb, 3, false)
	g3 := gw(t, rdb, 1, false)
	got, err := Locate(context.Background(), rdb, room)
	if err != nil || got.ID != g3.ID {
		t.Fatalf("Locate = %+v, %v; want %s", got, err, g3.ID)
	}
	g2.Calls = 0
	beatFor(t, rdb, g2)
	got, err = Locate(context.Background(), rdb, room)
	if err != nil || got.ID != g3.ID {
		t.Fatalf("second Locate = %+v, %v; want the held %s", got, err, g3.ID)
	}
}

func TestLocateConcurrentSameRoom(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	gw(t, rdb, 2, false)
	gw(t, rdb, 2, false)
	var wg sync.WaitGroup
	ids := make([]string, 20)
	for n := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, err := Locate(context.Background(), rdb, room)
			if err != nil {
				t.Error(err)
			}
			ids[n] = g.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("Locate disagreed: %v", ids)
		}
	}
}

func TestLocateSkipsGatewayWithoutAddress(t *testing.T) {
	rdb := testRedis(t)
	room := newRoom(t, rdb)
	beatFor(t, rdb, Info{ID: NewID()})
	if _, err := Locate(context.Background(), rdb, room); !errors.Is(err, ErrNoGateway) {
		t.Fatalf("err = %v, want ErrNoGateway", err)
	}
}

func TestPresenceLowestIDNotDraining(t *testing.T) {
	rdb := testRedis(t)
	a, b, c := gw(t, rdb, 0, false), gw(t, rdb, 0, false), gw(t, rdb, 0, true)
	ids := []string{a.ID, b.ID, c.ID}
	// The lowest ID overall is draining: it must lose to the lowest of the rest.
	sort.Strings(ids)
	byID := map[string]Info{a.ID: a, b.ID: b, c.ID: c}
	want := ""
	for _, id := range ids {
		if !byID[id].Draining {
			want = id
			break
		}
	}
	got, err := Presence(context.Background(), rdb)
	if err != nil || got.ID != want {
		t.Fatalf("Presence = %+v, %v; want %s", got, err, want)
	}
}

func TestPresenceAllDraining(t *testing.T) {
	rdb := testRedis(t)
	a, b := gw(t, rdb, 0, true), gw(t, rdb, 0, true)
	want := min(a.ID, b.ID)
	got, err := Presence(context.Background(), rdb)
	if err != nil || got.ID != want {
		t.Fatalf("Presence = %+v, %v; want %s", got, err, want)
	}
	rdb.FlushDB(context.Background())
	if _, err := Presence(context.Background(), rdb); !errors.Is(err, ErrNoGateway) {
		t.Fatalf("empty: err = %v, want ErrNoGateway", err)
	}
}

// A gateway older than this field announces no address: it decodes with an
// empty RTC, and so is never relayed to.
func TestInfoRoundTripsWithoutRTC(t *testing.T) {
	var i Info
	if err := json.Unmarshal([]byte(`{"id":"g","calls":2,"max":10,"draining":false}`), &i); err != nil {
		t.Fatal(err)
	}
	if i.RTC != "" || i.ID != "g" || i.Calls != 2 {
		t.Fatalf("info = %+v", i)
	}
	raw, _ := json.Marshal(Info{ID: "g"})
	if string(raw) != `{"id":"g","calls":0,"max":0,"draining":false}` {
		t.Fatalf("marshal = %s", raw)
	}
}
