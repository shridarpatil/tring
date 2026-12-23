package ctlq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// popWait is how long one blocking pop waits for a job.
	popWait = 2 * time.Second
	// fullPause is how long a gateway with no room waits before asking again.
	fullPause = 250 * time.Millisecond
	// errPause keeps a Redis outage from turning the loops into a busy spin.
	errPause = time.Second
	// unblockEvery is how often a stopping loop's pop is woken until the
	// loop is gone: the first wake can land before the pop is sent.
	unblockEvery = 50 * time.Millisecond
)

// Serve runs the gateway side: it pulls jobs from the shared new-call list
// while canTake reports room, and from gateway id's own list always, running
// each through h. It blocks until ctx ends, then waits for running jobs.
func Serve(ctx context.Context, rdb *redis.Client, id string, h http.Handler, canTake func() bool, log *slog.Logger) {
	s := &server{rdb: rdb, h: h, log: log}
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); s.loop(ctx, CallsKey, canTake) }()
	go func() { defer loops.Done(); s.loop(ctx, GatewayKey(id), nil) }()
	loops.Wait()
	s.jobs.Wait() // no loop is left to Add
}

type server struct {
	rdb  *redis.Client
	h    http.Handler
	log  *slog.Logger
	jobs sync.WaitGroup
}

// loop pops jobs from key until ctx ends. A nil canTake means always.
func (s *server) loop(ctx context.Context, key string, canTake func() bool) {
	p := &popper{rdb: s.rdb}
	defer p.close()
	stopped := make(chan struct{})
	defer close(stopped)
	go p.unblockOnStop(ctx, stopped)

	for ctx.Err() == nil {
		if canTake != nil && !canTake() {
			pause(ctx, fullPause)
			continue
		}
		raw, ok, err := p.pop(ctx, key)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Error("ctlq: pop failed", "key", key, "error", err)
			pause(ctx, errPause)
			continue
		}
		if !ok {
			continue
		}
		var job Job
		if err := json.Unmarshal([]byte(raw), &job); err != nil || job.ID == "" {
			s.log.Error("ctlq: dropping unreadable job", "key", key, "error", err)
			continue
		}
		// A job popped as ctx ends still runs: it has left the list, and
		// dropping it would leave the api waiting for nothing.
		s.jobs.Add(1)
		go func() { defer s.jobs.Done(); s.run(job) }()
	}
}

func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// run runs job if its deadline has not passed and pushes the reply.
func (s *server) run(job Job) {
	tctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	now, err := s.rdb.Time(tctx).Result()
	cancel()
	if err != nil {
		// Without the clock the deadline can't be checked; running late
		// could dial after the api gave up, so the job is dropped.
		s.log.Error("ctlq: dropping job, cannot read redis clock", "job", job.ID, "error", err)
		return
	}
	left := time.Duration(job.Expires-now.UnixMilli()) * time.Millisecond
	if left <= 0 {
		s.log.Warn("ctlq: dropping expired job", "job", job.ID, "path", job.Path)
		return
	}
	// Not Serve's context: a gateway shutting down must not cut a call
	// mid-placement. The job's own deadline bounds it instead.
	rctx, cancel := context.WithTimeout(context.Background(), left)
	defer cancel()
	s.reply(job.ID, s.handle(rctx, job))
}

// handle runs job through the handler and captures its answer.
func (s *server) handle(ctx context.Context, job Job) (rep Reply) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.Path, bytes.NewReader(job.Body))
	if err != nil {
		s.log.Error("ctlq: bad job request", "job", job.ID, "path", job.Path, "error", err)
		return Reply{Status: http.StatusBadRequest, Body: []byte(`{"error":"bad control request"}`)}
	}
	req.Header.Set("Authorization", "Bearer "+job.Token)
	req.Header.Set("Content-Type", "application/json")
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("ctlq: control handler panicked", "job", job.ID, "path", job.Path, "panic", v, "stack", string(debug.Stack()))
			rep = Reply{Status: http.StatusInternalServerError, Body: []byte(`{"error":"internal error"}`)}
		}
	}()
	w := &recorder{header: http.Header{}}
	s.h.ServeHTTP(w, req)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return Reply{Status: w.status, Body: w.body.Bytes()}
}

// reply pushes rep for the api. It is written even when the api has stopped
// waiting; the key's expiry removes it then.
func (s *server) reply(jobID string, rep Reply) {
	raw, _ := json.Marshal(rep) // plain fields can't fail to marshal
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	k := replyKey(jobID)
	if _, err := s.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.RPush(ctx, k, raw)
		p.Expire(ctx, k, replyTTL)
		return nil
	}); err != nil {
		s.log.Error("ctlq: write reply", "job", jobID, "error", err)
	}
}

// recorder captures a handler's status and body.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}

// popper does a loop's blocking pops on one dedicated connection, so that
// when Serve stops it can wake the pop with CLIENT UNBLOCK instead of
// waiting out popWait (go-redis does not abandon a read when its context is
// cancelled). Unblocking makes the pop return as if it timed out, so it can't
// lose a job the way closing the connection mid-read could.
type popper struct {
	rdb  *redis.Client
	conn *redis.Conn
	id   atomic.Int64 // Redis client ID of conn; 0 while there is none
}

func (p *popper) pop(ctx context.Context, key string) (string, bool, error) {
	if p.conn == nil {
		p.conn = p.rdb.Conn()
		id, err := p.conn.ClientID(ctx).Result()
		if err != nil {
			p.close()
			return "", false, err
		}
		p.id.Store(id)
	}
	if ctx.Err() != nil {
		return "", false, nil
	}
	res, err := p.conn.BLPop(ctx, popWait, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		p.close() // the connection may be broken: start over with a new one
		return "", false, err
	}
	return res[1], true, nil
}

func (p *popper) close() {
	p.id.Store(0)
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
}

// unblockOnStop wakes the loop's pop once ctx ends, until the loop has
// stopped. Client IDs are never reused, so a stale ID wakes nothing else.
func (p *popper) unblockOnStop(ctx context.Context, stopped <-chan struct{}) {
	select {
	case <-stopped:
		return
	case <-ctx.Done():
	}
	t := time.NewTicker(unblockEvery)
	defer t.Stop()
	for {
		if id := p.id.Load(); id != 0 {
			uctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_ = p.rdb.ClientUnblock(uctx, id).Err() // best-effort: the pop ends within popWait anyway
			cancel()
		}
		select {
		case <-stopped:
			return
		case <-t.C:
		}
	}
}
