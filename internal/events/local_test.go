package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"
)

var bg = context.Background()

func TestLocalDeliversInOrder(t *testing.T) {
	l := NewLocal()
	defer l.Close()
	got := make(chan string, 200)
	l.On("x", func(tenant string, data json.RawMessage) { got <- tenant + string(data) })
	for i := 0; i < 200; i++ {
		l.Publish(bg, "t1", "x", i)
	}
	for i := 0; i < 200; i++ {
		select {
		case v := <-got:
			if want := fmt.Sprintf("t1%d", i); v != want {
				t.Fatalf("message %d = %q, want %q", i, v, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out at %d", i)
		}
	}
}

func TestLocalPublishDoesNotRunHandlerInline(t *testing.T) {
	l := NewLocal()
	defer l.Close()
	var mu sync.Mutex
	done := make(chan struct{})
	l.On("x", func(string, json.RawMessage) {
		mu.Lock()
		mu.Unlock()
		close(done)
	})
	mu.Lock()
	l.Publish(bg, "t1", "x", 1) // would deadlock if the handler ran here
	mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never ran")
	}
}

func TestLocalPublishEncodesAtOnce(t *testing.T) {
	l := NewLocal()
	defer l.Close()
	got := make(chan string, 1)
	l.On("x", func(_ string, d json.RawMessage) { got <- string(d) })
	m := map[string]int{"a": 1}
	block := make(chan struct{})
	l.On("y", func(string, json.RawMessage) { <-block })
	l.Publish(bg, "t", "y", 0)
	l.Publish(bg, "t", "x", m)
	m["a"] = 2 // the queued message must not see this
	close(block)
	if v := <-got; v != `{"a":1}` {
		t.Fatalf("data = %s", v)
	}
}

func TestLocalDropsWhenFull(t *testing.T) {
	l := NewLocal()
	defer l.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	var n int
	var mu sync.Mutex
	full := make(chan struct{})
	l.On("block", func(string, json.RawMessage) { close(started); <-release })
	l.On("x", func(string, json.RawMessage) {
		mu.Lock()
		n++
		if n == localQueue {
			close(full)
		}
		mu.Unlock()
	})
	l.Publish(bg, "t", "block", 0)
	<-started // the drain goroutine is now stuck, the queue is empty
	for i := 0; i < localQueue+500; i++ {
		l.Publish(bg, "t", "x", i) // must never block
	}
	close(release)
	select {
	case <-full:
	case <-time.After(5 * time.Second):
		t.Fatal("queued messages never drained")
	}
	// Flush: a later message arriving means everything queued before it ran,
	// so any overflow message that was wrongly kept would be counted by now.
	flushed := make(chan struct{})
	l.On("flush", func(string, json.RawMessage) { close(flushed) })
	l.Publish(bg, "t", "flush", 0)
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("flush never ran")
	}
	mu.Lock()
	defer mu.Unlock()
	if n != localQueue {
		t.Fatalf("delivered %d, want %d (queue size)", n, localQueue)
	}
}

func TestLocalCloseStops(t *testing.T) {
	l := NewLocal()
	var mu sync.Mutex
	n := 0
	l.On("x", func(string, json.RawMessage) { mu.Lock(); n++; mu.Unlock() })
	l.Close()
	l.Close() // idempotent
	for i := 0; i < 10; i++ {
		l.Publish(bg, "t", "x", i) // after Close: dropped, never blocks
	}
	mu.Lock()
	defer mu.Unlock()
	if n != 0 {
		t.Fatalf("handler ran %d times after Close", n)
	}
}

func TestLocalHandlerPanicKeepsBusAlive(t *testing.T) {
	l := NewLocal()
	defer l.Close()
	l.log = slog.New(slog.DiscardHandler)
	got := make(chan struct{})
	l.On("boom", func(string, json.RawMessage) { panic("x") })
	l.On("ok", func(string, json.RawMessage) { close(got) })
	l.Publish(bg, "t", "boom", 1)
	l.Publish(bg, "t", "ok", 1)
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("bus died after a handler panic")
	}
}

func TestLocalNilIsNoop(t *testing.T) {
	var l *Local
	l.On("x", func(string, json.RawMessage) {})
	l.Publish(bg, "t", "x", 1)
	l.Close()
}

var _ Sink = (*Local)(nil)
