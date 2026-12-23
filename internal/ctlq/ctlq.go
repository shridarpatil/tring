// Package ctlq carries the api's control requests to gateways over Redis, so
// the api needs no gateway address and any number of gateways can serve them.
//
// There are two kinds of queue. A request that starts a new call (connect,
// call, campaign) goes on one shared list, tring:ctl:calls; a gateway with
// room pulls it, the same way gateways pull inbound calls (internal/inq), so
// load spreads by capacity with no picker. A request about something a
// gateway may already hold (a transfer) goes to every live gateway's own list,
// tring:ctl:gw:<id>, which that gateway reads whether or not it has room. A
// gateway runs each job through its control HTTP handler in-process and
// pushes the reply to tring:ctl:reply:<job id>, where the api waits for it.
//
// A job is never requeued or retried, by either side. A new-call job is a
// customer about to be dialled: running it twice dials them twice, and
// running it after the api gave up dials them after the CRM was told the call
// failed. So a job the api stops waiting for is taken back off the list, a
// gateway drops a job whose deadline has passed without replying, and a job
// that fails (bad request, panicking handler) gets its error as the reply.
//
// Every job carries its deadline as a Redis-clock time (Unix ms), and the
// gateway checks it against the Redis clock too: the api and the gateways may
// run on different boxes whose clocks disagree, but they share one Redis. The
// api reads TIME once per request and a gateway once per job.
//
// The race this leaves. When the api gives up it removes its job with LREM,
// but a gateway may have popped the job a moment before: the job then runs,
// within its deadline, after the api has answered "no reply" (a 502). The
// gateway's check against the Redis-clock deadline closes most of that
// window: a job popped after the deadline is dropped, and a job popped before
// it runs with a request context that ends at the deadline, so a handler that
// honours its context gives up when the api does. What is left is a handler
// that has already committed the call (sent the dial) before the deadline and
// whose reply lands after it: at most the time a single dial takes to start,
// and only for a request that was already about to time out. Callers treat
// ErrNoReply as "outcome unknown", not "not dialled".
//
// Like internal/inq and internal/gwbeat this assumes a single Redis node, not
// Redis Cluster: the client reads gateway beats with a multi-key MGET, and
// Serve wakes its own blocked pops with CLIENT UNBLOCK, which has to reach the
// node the pop is blocked on.
package ctlq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/shridarpatil/tring/internal/gwbeat"
)

// CallsKey is the shared list of new-call jobs.
const CallsKey = "tring:ctl:calls"

const (
	gatewayPfx = "tring:ctl:gw:"
	replyPfx   = "tring:ctl:reply:"
)

const (
	// defaultDeadline bounds a request whose context has no deadline.
	defaultDeadline = 10 * time.Second
	// replyTTL cleans up a reply nobody read: the api stopped waiting.
	replyTTL = 30 * time.Second
	// gatewayTTL cleans up a gateway's own list once it stops reading it
	// (it died); every push resets it.
	gatewayTTL = 60 * time.Second
	// cleanupTimeout bounds the steps that run on a fresh context after the
	// caller's may have ended: removing an abandoned job, writing a reply.
	cleanupTimeout = 2 * time.Second
	// waitChunk is the longest single wait for a reply. go-redis gives a
	// command with fractional-second timeout only its default read timeout
	// (3 s), so longer waits are cut into chunks; a chunk boundary is also
	// where a cancelled context is noticed.
	waitChunk = time.Second
)

// GatewayKey is gateway id's own list of jobs.
func GatewayKey(id string) string { return gatewayPfx + id }

func replyKey(jobID string) string { return replyPfx + jobID }

// Job is one control request, as queued.
type Job struct {
	ID      string          `json:"id"`
	Path    string          `json:"path"`
	Token   string          `json:"token"`
	Body    json.RawMessage `json:"body"`
	Expires int64           `json:"expires"` // Redis-clock Unix ms
}

// Reply is a gateway's answer to a Job: its handler's status and body.
type Reply struct {
	Status int    `json:"status"`
	Body   []byte `json:"body,omitempty"`
}

// ErrNoGateway means no live gateway could take the request, so nothing was
// queued.
var ErrNoGateway = errors.New("ctlq: no gateway") // nothing alive to take it

// ErrNoReply means the deadline passed (or the context ended) without a
// reply. The job may still have run: see the package comment.
var ErrNoReply = errors.New("ctlq: no reply") // deadline passed

// Client is the api side: it queues jobs and waits for their replies.
type Client struct{ rdb *redis.Client }

// NewClient returns a client on rdb.
func NewClient(rdb *redis.Client) *Client { return &Client{rdb: rdb} }

// Any queues a new-call request for whichever gateway has room first and
// waits for its reply until ctx's deadline (10 s if it has none).
func (c *Client) Any(ctx context.Context, path, token string, body []byte) (Reply, error) {
	live, err := gwbeat.Live(ctx, c.rdb)
	if err != nil {
		return Reply{}, err
	}
	taking := false
	for _, g := range live {
		if !g.Draining {
			taking = true
			break
		}
	}
	if !taking {
		return Reply{}, ErrNoGateway
	}
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	expires, err := c.expires(ctx)
	if err != nil {
		return Reply{}, err
	}
	return c.ask(ctx, CallsKey, 0, newJob(path, token, body, expires))
}

// All asks every live gateway, draining ones included (they still hold
// calls), about something one of them may hold, and waits for every reply
// until ctx's deadline (10 s if it has none). The first reply that is not a
// 404 wins (the lowest status if there are several); if every gateway
// answered 404, that 404 is the reply. Otherwise, some gateway stayed silent
// and none claimed the request, so the outcome is unknown: ErrNoReply.
func (c *Client) All(ctx context.Context, path, token string, body []byte) (Reply, error) {
	live, err := gwbeat.Live(ctx, c.rdb)
	if err != nil {
		return Reply{}, err
	}
	if len(live) == 0 {
		return Reply{}, ErrNoGateway
	}
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	expires, err := c.expires(ctx)
	if err != nil {
		return Reply{}, err
	}
	type answer struct {
		rep Reply
		err error
	}
	answers := make([]answer, len(live))
	var wg sync.WaitGroup
	for i, g := range live {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := c.ask(ctx, GatewayKey(g.ID), gatewayTTL, newJob(path, token, body, expires))
			answers[i] = answer{rep, err}
		}()
	}
	wg.Wait()

	var best, notFound *Reply
	var silent error
	for i := range answers {
		a := &answers[i]
		switch {
		case a.err != nil:
			if silent == nil {
				silent = a.err
			}
		case a.rep.Status == http.StatusNotFound:
			if notFound == nil {
				notFound = &a.rep
			}
		case best == nil || a.rep.Status < best.Status:
			best = &a.rep
		}
	}
	switch {
	case best != nil:
		return *best, nil
	case silent == nil:
		return *notFound, nil
	case errors.Is(silent, ErrNoReply):
		return Reply{}, ErrNoReply
	default:
		// A job that could not even be queued is a gateway that never answered.
		return Reply{}, fmt.Errorf("%w: %w", ErrNoReply, silent)
	}
}

// withDeadline gives ctx the default deadline when it has none.
func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultDeadline)
}

// expires turns the time left on ctx into a Redis-clock deadline.
func (c *Client) expires(ctx context.Context) (int64, error) {
	now, err := c.rdb.Time(ctx).Result()
	if err != nil {
		return 0, fmt.Errorf("ctlq: read redis clock: %w", err)
	}
	dl, _ := ctx.Deadline() // withDeadline set one
	return now.UnixMilli() + time.Until(dl).Milliseconds(), nil
}

func newJob(path, token string, body []byte, expires int64) Job {
	return Job{ID: uuid.NewString(), Path: path, Token: token, Body: body, Expires: expires}
}

// ask pushes job onto key (setting the key's expiry to ttl when ttl > 0, in
// the same transaction) and waits for the reply until ctx ends. With no
// reply it takes the job back off key, so no gateway runs it later, and
// returns ErrNoReply.
func (c *Client) ask(ctx context.Context, key string, ttl time.Duration, job Job) (Reply, error) {
	raw, err := json.Marshal(job)
	if err != nil {
		return Reply{}, fmt.Errorf("ctlq: encode job: %w", err)
	}
	if _, err := c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.RPush(ctx, key, raw)
		if ttl > 0 {
			p.Expire(ctx, key, ttl)
		}
		return nil
	}); err != nil {
		return Reply{}, fmt.Errorf("ctlq: queue job: %w", err)
	}
	if rep, ok := c.wait(ctx, replyKey(job.ID)); ok {
		return rep, nil
	}
	// Fresh context: ctx is usually the one that just ended.
	rctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = c.rdb.LRem(rctx, key, 1, raw).Err() // best-effort: the gateway also drops it once expired
	return Reply{}, ErrNoReply
}

// wait pops the reply from key until ctx ends. A Redis error or an
// unreadable reply counts as no reply: either way the caller cannot know the
// outcome.
func (c *Client) wait(ctx context.Context, key string) (Reply, bool) {
	dl, _ := ctx.Deadline()
	for ctx.Err() == nil {
		left := time.Until(dl)
		if left < time.Millisecond { // BLPOP 0 would block for ever
			return Reply{}, false
		}
		chunk := min(left, waitChunk)
		// Not bound by ctx: a read cut mid-pop could lose a reply Redis
		// already handed over. The chunk itself ends by the deadline.
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chunk+cleanupTimeout)
		res, err := c.rdb.Do(pctx, "blpop", key, chunk.Seconds()).StringSlice()
		cancel()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil || len(res) != 2 {
			return Reply{}, false
		}
		var rep Reply
		if json.Unmarshal([]byte(res[1]), &rep) != nil {
			return Reply{}, false
		}
		return rep, true
	}
	return Reply{}, false
}
