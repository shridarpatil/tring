// Package ctlq carries the api's control requests to gateways over Redis, so
// the api needs no gateway address and any number of gateways can serve them.
//
// There are two kinds of queue. A request that starts a new call (connect,
// call, campaign) goes on one shared list, tring:ctl:calls; a gateway pulls it
// while it has a free phone slot, the same way gateways pull inbound calls
// (internal/inq), so load spreads by capacity with no picker. It reserves the
// slot as soon as the pop hands it a job, before it pops again, so a burst
// can't land past its capacity; a pop that is only waiting holds nothing, so
// an idle gateway doesn't keep its last slot from inbound calls. A request
// about something a gateway may already hold (a transfer) goes to every live
// gateway's own list, tring:ctl:gw:<id>, which that gateway reads whether or
// not it has room. A gateway runs each job through its control HTTP handler
// in-process and pushes the reply to tring:ctl:reply:<job id>, where the api
// waits for it.
//
// A job is never requeued or retried, by either side. A new-call job is a
// customer about to be dialled: running it twice dials them twice, and
// running it after the api gave up dials them after the CRM was told the call
// failed. So a job the api stops waiting for is taken back off the list, a
// gateway drops a job that is past or close to its deadline without replying,
// and a job that fails (bad request, panicking handler) gets its error as the
// reply. The one job that goes back on a list is one that never ran: a
// gateway that finds, once its pop hands it a job, that it can't reserve the
// slots for it puts the job back, unrun and unchanged (so the api's LREM still
// finds it), for a gateway with room. If the gateway is full or draining (an
// inbound call took the last slot, or its drain began, while the pop was
// blocked) the job goes back at the head, keeping the queue's order. If it
// only lacks room for this job (a connect call needs two slots and one is
// free) the job goes to the tail, so the jobs behind it that fit aren't held
// up while it waits. Nothing about it has happened yet, so it cannot be
// dialled twice.
//
// Every job carries its deadline as a Redis-clock time (Unix ms), and the
// gateway checks it against the Redis clock too: the api and the gateways may
// run on different boxes whose clocks disagree, but they share one Redis. The
// api reads TIME once per request and a gateway once per job.
//
// The race this leaves. When the api gives up it removes its job with LREM,
// but a gateway may have popped the job a moment before: the job then runs
// after the api has answered "no reply" (a 502). Two things close most of
// that window. A gateway starts a job only with at least a second left on the
// Redis clock (minLeft), so a job popped in the api's last second is dropped
// unrun. And a job it starts runs with a request context that ends at the
// deadline, so the handler's own steps (the call record, the claim) fail once
// the api has given up, and the call is never placed. What is left is a
// handler that places its call in the last moment before the deadline, within
// about one Redis round trip of it (the api's deadline and the Redis-clock one
// are matched at the TIME read), whose reply then lands after the api stopped
// waiting. Those bounds hold for a request that runs to its deadline. One
// that ends early (the CRM's client disconnects) gives up long before the
// deadline: if a gateway holds the job at that moment, between its pop and a
// put-back, the api's LREM misses it, the job goes back on the list live, and
// another gateway can run it at any time up to the deadline. Callers treat
// ErrNoReply as "outcome unknown", not "not dialled".
//
// It needs Redis 6 or newer: the api's wait uses BLPOP with a fractional
// timeout. And a client whose read timeout is at least a second (waitChunk):
// the app's clients come from cache.Options, which keeps go-redis's 3 s.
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
var ErrNoGateway = errors.New("ctlq: no gateway")

// ErrFull means gateways are running but every one that takes new calls is at
// its phone limit, going by their last heartbeats, so nothing was queued. A
// heartbeat is up to gwbeat.Every old: a slot freed since then is not seen,
// and the caller is told to try again rather than made to wait.
var ErrFull = errors.New("ctlq: every gateway is full")

// ErrNoReply means the deadline passed (or the context ended) without a
// reply. The job may still have run: see the package comment.
var ErrNoReply = errors.New("ctlq: no reply")

// Client is the api side: it queues jobs and waits for their replies.
type Client struct{ rdb *redis.Client }

// NewClient returns a client on rdb.
func NewClient(rdb *redis.Client) *Client { return &Client{rdb: rdb} }

// Any queues a new-call request for whichever gateway has room first and
// waits for its reply until ctx's deadline (10 s if it has none). With no
// gateway taking calls it is ErrNoGateway, and with every one of them at its
// phone limit ErrFull, both at once and with nothing queued.
func (c *Client) Any(ctx context.Context, path, token string, body []byte) (Reply, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return Reply{}, ErrNoReply
	}
	live, err := gwbeat.Live(ctx, c.rdb)
	if err != nil {
		return Reply{}, err
	}
	taking, room := false, false
	for _, g := range live {
		if g.Draining {
			continue
		}
		taking = true
		if !g.Full() {
			room = true
			break
		}
	}
	if !taking {
		return Reply{}, ErrNoGateway
	}
	if !room {
		return Reply{}, ErrFull
	}
	expires, err := c.expires(ctx)
	if err != nil {
		return Reply{}, err
	}
	return c.ask(ctx, CallsKey, 0, newJob(path, token, body, expires))
}

// All asks every live gateway, draining ones included (they still hold
// calls), about something one of them may hold, until ctx's deadline (10 s
// if it has none). Only one gateway holds a given call, so the first reply
// that is neither a 404 nor below 100 (not a real status) is the answer: All
// returns it at once and takes the other gateways' unread jobs back off their
// lists, leaving any late replies to expire. This matters after a gateway
// restarts: its old heartbeat stays listed for up to gwbeat.TTL, and waiting
// for that silent gateway would hold the answer until the deadline. If every
// gateway answered 404, that 404 is the reply. Otherwise some gateway stayed
// silent (no reply, a job that could not be queued, or no real status) and
// none claimed the request, so the outcome is unknown: ErrNoReply.
func (c *Client) All(ctx context.Context, path, token string, body []byte) (Reply, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return Reply{}, ErrNoReply
	}
	live, err := gwbeat.Live(ctx, c.rdb)
	if err != nil {
		return Reply{}, err
	}
	if len(live) == 0 {
		return Reply{}, ErrNoGateway
	}
	expires, err := c.expires(ctx)
	if err != nil {
		return Reply{}, err
	}
	type answer struct {
		i   int
		rep Reply
		err error
	}
	keys := make([]string, len(live))
	raws := make([][]byte, len(live))
	// Buffered for every gateway: a wait that ends after All returned still
	// has somewhere to put its answer, so it can't block.
	answers := make(chan answer, len(live))
	for i, g := range live {
		keys[i] = GatewayKey(g.ID)
		job := newJob(path, token, body, expires)
		if raws[i], err = json.Marshal(job); err != nil {
			return Reply{}, fmt.Errorf("ctlq: encode job: %w", err)
		}
		go func() {
			rep, err := c.askRaw(ctx, keys[i], gatewayTTL, job.ID, raws[i])
			answers <- answer{i, rep, err}
		}()
	}

	done := make([]bool, len(live))
	var notFound *Reply
	var silent error
	for range live {
		a := <-answers
		done[a.i] = true
		if a.err == nil && a.rep.Status < 100 {
			a.err = ErrNoReply // not an HTTP status: no answer to go by
		}
		switch {
		case a.err != nil:
			if silent == nil {
				silent = a.err
			}
		case a.rep.Status == http.StatusNotFound:
			if notFound == nil {
				notFound = &a.rep
			}
		default:
			// The answer. The other waits end with ctx (cancel, deferred)
			// within one waitChunk; their jobs come off the lists now, so
			// no gateway runs a request that has been answered.
			for i := range live {
				if !done[i] {
					c.unqueue(keys[i], raws[i])
				}
			}
			return a.rep, nil
		}
	}
	switch {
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

// expires turns the time left on ctx into a Redis-clock deadline. A deadline
// already passed is ErrNoReply: nothing is queued that no one would wait for.
func (c *Client) expires(ctx context.Context) (int64, error) {
	now, err := c.rdb.Time(ctx).Result()
	if err != nil {
		return 0, fmt.Errorf("ctlq: read redis clock: %w", err)
	}
	dl, _ := ctx.Deadline() // withDeadline set one
	left := time.Until(dl)
	if left <= 0 {
		return 0, ErrNoReply
	}
	return now.UnixMilli() + left.Milliseconds(), nil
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
	return c.askRaw(ctx, key, ttl, job.ID, raw)
}

// askRaw is ask for a job already encoded as raw, whose ID is id.
func (c *Client) askRaw(ctx context.Context, key string, ttl time.Duration, id string, raw []byte) (Reply, error) {
	if _, err := c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.RPush(ctx, key, raw)
		if ttl > 0 {
			p.Expire(ctx, key, ttl)
		}
		return nil
	}); err != nil {
		// The EXEC may have landed with only its answer lost: take the job
		// back off as for a timeout, or a gateway would run a request the
		// caller was told failed.
		c.unqueue(key, raw)
		return Reply{}, fmt.Errorf("ctlq: queue job: %w", err)
	}
	if rep, ok := c.wait(ctx, replyKey(id)); ok {
		return rep, nil
	}
	c.unqueue(key, raw)
	return Reply{}, ErrNoReply
}

// unqueue removes raw from key on a fresh context (the caller's is usually
// the one that just ended). Best-effort: a gateway also drops the job once
// it is past its deadline.
func (c *Client) unqueue(key string, raw []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = c.rdb.LRem(ctx, key, 1, raw).Err()
}

// waitRetry is the pause before waiting again after a Redis error: long
// enough not to spin on a Redis that is down, short against the deadline.
const waitRetry = 100 * time.Millisecond

// wait pops the reply from key until ctx ends. A Redis error is taken as
// passing (a dropped connection, a failover) and the wait goes on after a
// short pause; an unreadable reply counts as no reply, since the outcome
// can't be known from it.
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
		if err != nil {
			pause(ctx, min(waitRetry, left))
			continue
		}
		if len(res) != 2 {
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
