// Package metrics serves the figures an autoscaler needs to add or remove
// gateways: how many are live, how many of their phone slots are in use, and
// how many calls wait in the inbound queue. They come from Redis (the
// gateways' heartbeats, internal/gwbeat, and the queue, internal/inq), so any
// api can answer. The output is the Prometheus text format, written by hand:
// a handful of gauges does not need a client library.
package metrics

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
	"github.com/shridarpatil/tring/internal/inq"
)

// readTimeout bounds the Redis reads behind one scrape.
const readTimeout = 2 * time.Second

// Capacity is the gateways' capacity at one moment.
type Capacity struct {
	Taking   int // gateways taking new calls
	Draining int // gateways shutting down: they finish their calls and take none
	// Used and Max are the phone slots in use and in total on the gateways
	// taking calls. A draining gateway is left out of both: its slots are not
	// capacity any more, and counting its calls would make the rest look
	// fuller than they are.
	Used int
	Max  int
	// Waiting is the calls parked in the inbound queue that no gateway has
	// pulled yet: above zero for long means there are too few gateways.
	Waiting int64
}

// Read takes the capacity figures from Redis.
func Read(ctx context.Context, rdb *redis.Client) (Capacity, error) {
	live, err := gwbeat.Live(ctx, rdb)
	if err != nil {
		return Capacity{}, err
	}
	var c Capacity
	for _, g := range live {
		if g.Draining {
			c.Draining++
			continue
		}
		c.Taking++
		c.Used += g.Phone
		c.Max += g.Max
	}
	if c.Waiting, _, err = inq.New(rdb).Depth(ctx); err != nil {
		return Capacity{}, err
	}
	return c, nil
}

// Handler serves the capacity figures. A scrape that cannot read Redis
// answers 503, so the autoscaler sees a failed scrape rather than zeros it
// would scale in on.
func Handler(rdb *redis.Client, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
		defer cancel()
		c, err := Read(ctx, rdb)
		if err != nil {
			log.Warn("metrics: read capacity", "err", err)
			http.Error(w, "capacity unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(c.text()))
	})
}

// text renders c in the Prometheus text format.
func (c Capacity) text() string {
	var b strings.Builder
	gauge := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	gauge("tring_gateways", "Live gateways, by whether they take new calls.")
	fmt.Fprintf(&b, "tring_gateways{state=\"taking\"} %d\n", c.Taking)
	fmt.Fprintf(&b, "tring_gateways{state=\"draining\"} %d\n", c.Draining)
	gauge("tring_phone_slots_used", "Phone slots in use on the gateways taking calls (a connect call holds two).")
	fmt.Fprintf(&b, "tring_phone_slots_used %d\n", c.Used)
	gauge("tring_phone_slots_max", "Phone slots on the gateways taking calls.")
	fmt.Fprintf(&b, "tring_phone_slots_max %d\n", c.Max)
	gauge("tring_inbound_queue_waiting", "Inbound phone calls waiting for a gateway to pull them.")
	fmt.Fprintf(&b, "tring_inbound_queue_waiting %d\n", c.Waiting)
	return b.String()
}
