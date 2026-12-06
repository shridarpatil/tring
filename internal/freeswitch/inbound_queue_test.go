package freeswitch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/percipia/eslgo"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/inq"
)

var (
	quiet   = slog.New(slog.NewTextHandler(io.Discard, nil))
	private = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/24")}
)

func eventQueue(t *testing.T) *inq.Queue {
	t.Helper()
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		t.Skip("TRING_TEST_REDIS not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, Password: os.Getenv("TRING_TEST_REDIS_PASSWORD"), DB: 14})
	ctx := context.Background()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	rdb.FlushDB(ctx)
	t.Cleanup(func() { rdb.FlushDB(ctx); rdb.Close() })
	return inq.New(rdb)
}

// recorder stands in for FreeSWITCH's API: it answers from replies and keeps
// every command it was sent.
type recorder struct {
	sent    []string
	replies map[string]string // "cmd args" → reply
}

func (r *recorder) api(_ context.Context, cmd, args string) (string, error) {
	r.sent = append(r.sent, cmd+" "+args)
	return r.replies[cmd+" "+args], nil
}

// A bridge request reaches ESL only with a real call UUID and an ip:port
// target on the private network the gateways run in: anything else is refused
// before a command is sent.
func TestBridgeRequestValidated(t *testing.T) {
	q := eventQueue(t)
	call := uuid.NewString()
	for _, b := range []inq.Bridge{
		{Call: "not-a-uuid", Target: "10.0.0.5:5090"},
		{Call: call + "\nbgapi originate", Target: "10.0.0.5:5090"},
		{Call: call, Target: "10.0.0.5:5090;tring_target=evil"},
		{Call: call, Target: "gw1.internal:5090"},
		{Call: call, Target: "10.0.0.5"},
		{Call: call, Target: "203.0.113.9:5090"}, // a real address, but not a gateway's
		{Call: call, Target: "10.0.1.5:5090"},    // outside the allowed range
	} {
		r := &recorder{}
		if err := bridgeToGateway(context.Background(), r.api, q, private, b); !errors.Is(err, errBadBridge) {
			t.Errorf("%+v: err = %v, want errBadBridge", b, err)
		}
		if len(r.sent) != 0 {
			t.Errorf("%+v: sent %v to FreeSWITCH", b, r.sent)
		}
	}
}

// A pulled call is moved to its gateway. A request read after the gateway gave
// the call back, or after another gateway took it, moves nothing: it would
// pull a call away from where it now is.
func TestBridgeOnlyWhileGatewayHoldsCall(t *testing.T) {
	q := eventQueue(t)
	ctx := context.Background()
	call := uuid.NewString()
	q.Enqueue(ctx, inq.Call{ID: call, DID: "+918000000001", ParkedAt: time.Now()})
	q.Pull(ctx, "gw1", time.Second)
	b := inq.Bridge{Call: call, Gateway: "gw1", Target: "10.0.0.5:5090"}

	r := &recorder{}
	if err := bridgeToGateway(ctx, r.api, q, private, b); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"uuid_setvar_multi " + call + " tring_target=10.0.0.5:5090;tring_call=" + call,
		"uuid_transfer " + call + " tring_pull XML tring_pull",
	}
	if strings.Join(r.sent, "|") != strings.Join(want, "|") {
		t.Fatalf("sent %v, want %v", r.sent, want)
	}

	q.Requeue(ctx, "gw1", call)
	r = &recorder{}
	if err := bridgeToGateway(ctx, r.api, q, private, b); !errors.Is(err, errNotHeld) || len(r.sent) != 0 {
		t.Fatalf("after the gateway gave it back: err %v sent %v, want errNotHeld and nothing sent", err, r.sent)
	}
	q.Pull(ctx, "gw2", time.Second)
	q.Done(ctx, "gw2", call)
	r = &recorder{}
	if err := bridgeToGateway(ctx, r.api, q, private, b); !errors.Is(err, errNotHeld) || len(r.sent) != 0 {
		t.Fatalf("after another gateway took it: err %v sent %v, want errNotHeld and nothing sent", err, r.sent)
	}
}

func event(name, call, queued string, extra map[string]string) *eslgo.Event {
	h := textproto.MIMEHeader{}
	h.Set("Event-Name", name)
	h.Set("Unique-ID", call)
	if queued != "" {
		h.Set(queueVar, queued)
	}
	for k, v := range extra {
		h.Set(k, url.PathEscape(v))
	}
	return &eslgo.Event{Headers: h}
}

// A park of a queued call queues it with its number, caller, source and park
// time. Channels the queue doesn't own (no tring_queue) are ignored.
func TestParkEventQueuesCall(t *testing.T) {
	q := eventQueue(t)
	ctx := context.Background()
	queued, other := uuid.NewString(), uuid.NewString()
	at := time.UnixMilli(1_700_000_000_123)
	onQueueEvent(ctx, q, event("CHANNEL_PARK", other, "", map[string]string{didVar: "+918000000002"}), quiet)
	onQueueEvent(ctx, q, event("CHANNEL_PARK", queued, "1", map[string]string{
		didVar: "+918000000001", sourceVar: "whatsapp", "Caller-Caller-ID-Number": "+919000000001",
		"Event-Date-Timestamp": strconv.FormatInt(at.UnixMicro(), 10),
	}), quiet)
	if w, _, _ := q.Depth(ctx); w != 1 {
		t.Fatalf("waiting = %d, want only the queued call", w)
	}
	c, ok, err := q.Pull(ctx, "gw1", time.Second)
	want := inq.Call{ID: queued, DID: "+918000000001", From: "+919000000001", Source: "whatsapp", ParkedAt: at}
	if err != nil || !ok || c != want {
		t.Fatalf("pull = %+v %v %v, want %+v", c, ok, err, want)
	}
}

// The hangup of a call still in the queue makes it a missed call with the
// time it ended; the hangup of a call a gateway took (every answered call ends
// with one) makes nothing.
func TestHangupEventMarksMissed(t *testing.T) {
	q := eventQueue(t)
	ctx := context.Background()
	waiting, taken := uuid.NewString(), uuid.NewString()
	parked := time.UnixMilli(1_700_000_000_000)
	ended := parked.Add(8 * time.Second)
	park := map[string]string{didVar: "+918000000001", "Caller-Caller-ID-Number": "+919000000001",
		"Event-Date-Timestamp": strconv.FormatInt(parked.UnixMicro(), 10)}
	hangup := map[string]string{"Event-Date-Timestamp": strconv.FormatInt(ended.UnixMicro(), 10)}
	onQueueEvent(ctx, q, event("CHANNEL_PARK", taken, "1", park), quiet)
	q.Pull(ctx, "gw1", time.Second)
	q.Done(ctx, "gw1", taken)
	onQueueEvent(ctx, q, event("CHANNEL_PARK", waiting, "1", park), quiet)

	onQueueEvent(ctx, q, event("CHANNEL_HANGUP_COMPLETE", taken, "1", hangup), quiet)
	onQueueEvent(ctx, q, event("CHANNEL_HANGUP_COMPLETE", waiting, "1", hangup), quiet)

	if w, m, _ := q.Depth(ctx); w != 0 || m != 1 {
		t.Fatalf("depth = %d waiting %d missed, want 0 and 1", w, m)
	}
	m, ok, err := q.PullMissed(ctx, "gw1", time.Second)
	if err != nil || !ok || m.ID != waiting || !m.ParkedAt.Equal(parked) || !m.EndedAt.Equal(ended) || m.Source != "phone" {
		t.Fatalf("missed = %+v %v %v, want %s parked %v ended %v source phone", m, ok, err, waiting, parked, ended)
	}
}

// A parked, queued call the queue lost (its park event missed) is queued again
// by the resync with what FreeSWITCH knows of it; calls already queued and
// channels not parked for the queue are left alone, without asking about them.
func TestResyncQueuesMissedParks(t *testing.T) {
	q := eventQueue(t)
	ctx := context.Background()
	lost, queued, other, bridged := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	q.Enqueue(ctx, inq.Call{ID: queued, DID: "+918000000002", ParkedAt: time.Now()})
	r := &recorder{replies: map[string]string{
		"show channels as json": `{"row_count":4,"rows":[` +
			`{"uuid":"` + lost + `","application":"park","cid_num":"+919000000001","created_epoch":"1700000000"},` +
			`{"uuid":"` + queued + `","application":"park"},` +
			`{"uuid":"` + other + `","application":"park"},` +
			`{"uuid":"` + bridged + `","application":"bridge"}]}`,
		"uuid_getvar " + lost + " tring_queue":   "1",
		"uuid_getvar " + lost + " tring_did":     "+918000000001",
		"uuid_getvar " + lost + " tring_source":  "_undef_",
		"uuid_getvar " + other + " tring_queue":  "_undef_",
		"uuid_getvar " + other + " tring_did":    "_undef_",
		"uuid_getvar " + other + " tring_source": "_undef_",
	}}
	resyncParked(ctx, r.api, q, quiet)

	if w, _, _ := q.Depth(ctx); w != 2 {
		t.Fatalf("waiting = %d, want the queued call plus the lost one", w)
	}
	first, _, _ := q.Pull(ctx, "gw1", time.Second)
	second, ok, _ := q.Pull(ctx, "gw1", time.Second)
	want := inq.Call{ID: lost, DID: "+918000000001", From: "+919000000001", Source: "phone", ParkedAt: time.Unix(1_700_000_000, 0)}
	if !ok || first.ID != queued || second != want {
		t.Fatalf("queue = %+v then %+v; want %s then %+v", first, second, queued, want)
	}
	for _, cmd := range r.sent {
		if strings.Contains(cmd, queued) || strings.Contains(cmd, bridged) {
			t.Errorf("asked FreeSWITCH %q, which needed no lookup", cmd)
		}
	}
}

func TestParsePrefixes(t *testing.T) {
	got, err := ParsePrefixes("127.0.0.0/8, 10.0.1.0/24")
	if err != nil || len(got) != 2 || got[1] != netip.MustParsePrefix("10.0.1.0/24") {
		t.Fatalf("ParsePrefixes = %v %v", got, err)
	}
	for _, bad := range []string{"", " ", "10.0.1.7", "nonsense", "10.0.1.0/24,"} {
		if _, err := ParsePrefixes(bad); err == nil {
			t.Errorf("ParsePrefixes(%q) accepted", bad)
		}
	}
}
