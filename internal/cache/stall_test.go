package cache_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/presence"
)

// stalledRedis listens on a free local port, accepts every connection and
// never replies, as a frozen or partitioned Redis does once the TCP handshake
// is done. It returns the address.
func stalledRedis(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c) // held open, never read or answered
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// The presence writes and ring reads bound themselves with a 500 ms context.
// The real client must honour that deadline on a connection that stopped
// answering, not wait out its own 3 s read timeout: a fact write and a
// Ringable read against a silent server both give up in about 500 ms, with an
// error and ok=false.
func TestStalledRedisHonoursContextDeadline(t *testing.T) {
	t.Parallel()
	c := cache.NewUnchecked(stalledRedis(t))
	t.Cleanup(func() { _ = c.Close() })
	store := presence.New(c)
	const bound = 500 * time.Millisecond
	const limit = 1500 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), bound)
	t0 := time.Now()
	err := store.ClearOnCall(ctx, "t1", "1001", "gw-a")
	took := time.Since(t0)
	cancel()
	if err == nil {
		t.Error("ClearOnCall against a silent server returned no error")
	}
	if took > limit {
		t.Errorf("ClearOnCall with a %v context took %v", bound, took)
	}

	ctx, cancel = context.WithTimeout(context.Background(), bound)
	t0 = time.Now()
	m, ok := store.Ringable(ctx, "t1", []string{"1001"})
	took = time.Since(t0)
	cancel()
	if ok || m["1001"] {
		t.Errorf("Ringable against a silent server = %v, %v; want ok=false", m, ok)
	}
	if took > limit {
		t.Errorf("Ringable with a %v context took %v", bound, took)
	}
}
