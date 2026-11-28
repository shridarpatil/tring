package routing

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/shridarpatil/tring/internal/events"
)

type depthSink struct {
	last map[string]any
	n    int
}

func (d *depthSink) Publish(_ context.Context, _, typ string, data any) {
	if typ == events.TypeQueueDepth {
		d.n++
		if m, ok := data.(map[string]any); ok {
			d.last = m
		}
	}
}

func TestPublishDepthEmitsEvent(t *testing.T) {
	sink := &depthSink{}
	r := NewRouter(NewMemQueue(), NewMemReservations(), NewMemRR(), nil, nil, sink, slog.Default())

	r.publishDepth(context.Background(), RouteConfig{TenantID: "tenant-1", Team: "sales", Source: "web"})

	if sink.n != 1 {
		t.Fatalf("got %d queue.depth events, want 1", sink.n)
	}
	if sink.last["team"] != "sales" || sink.last["source"] != "web" {
		t.Fatalf("bad event: %+v", sink.last)
	}
	if _, ok := sink.last["depth"].(int); !ok {
		t.Fatalf("depth not an int: %+v", sink.last)
	}
}

func TestPublishDepthSkipsWithoutTeam(t *testing.T) {
	sink := &depthSink{}
	r := NewRouter(NewMemQueue(), NewMemReservations(), NewMemRR(), nil, nil, sink, slog.Default())
	r.publishDepth(context.Background(), RouteConfig{TenantID: "t", Team: "", Source: "web"})
	if sink.n != 0 {
		t.Fatalf("expected no event without a team, got %d", sink.n)
	}
}

// The hold-tick refresh publishes once per team and source per interval, no
// matter how many callers wait; real changes still go through publishDepth.
func TestRefreshDepthThrottledPerTeam(t *testing.T) {
	sink := &depthSink{}
	r := NewRouter(NewMemQueue(), NewMemReservations(), NewMemRR(), nil, nil, sink, slog.Default())
	r.depthEvery = 50 * time.Millisecond
	ctx := context.Background()
	sales := RouteConfig{TenantID: "t", Team: "sales", Source: "phone"}

	for range 300 { // 300 waiting callers' hold ticks
		r.refreshDepth(ctx, sales)
	}
	if sink.n != 1 {
		t.Fatalf("300 refreshes published %d events, want 1", sink.n)
	}

	r.refreshDepth(ctx, RouteConfig{TenantID: "t", Team: "sales", Source: "web"})
	r.refreshDepth(ctx, RouteConfig{TenantID: "t", Team: "support", Source: "phone"})
	if sink.n != 3 {
		t.Fatalf("other source/team throttled together: %d events, want 3", sink.n)
	}

	r.publishDepth(ctx, sales) // a real change is never throttled
	if sink.n != 4 {
		t.Fatalf("publishDepth was throttled: %d events, want 4", sink.n)
	}

	time.Sleep(60 * time.Millisecond)
	r.refreshDepth(ctx, sales)
	if sink.n != 5 {
		t.Fatalf("refresh after the interval: %d events, want 5", sink.n)
	}
}

func TestRefreshDepthSkipsWithoutTeam(t *testing.T) {
	sink := &depthSink{}
	r := NewRouter(NewMemQueue(), NewMemReservations(), NewMemRR(), nil, nil, sink, slog.Default())
	r.refreshDepth(context.Background(), RouteConfig{TenantID: "t", Source: "web"})
	if sink.n != 0 {
		t.Fatalf("expected no event without a team, got %d", sink.n)
	}
}
