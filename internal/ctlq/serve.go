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
	// minLeft is the least time a job must have left for a gateway to start
	// it. A job started with milliseconds to go would place its call just as
	// the api times out and tells the CRM it failed; dropping it unrun keeps
	// "no reply" meaning "almost certainly not dialled".
	minLeft = time.Second
)

// Serve runs the gateway side until ctx ends, then waits for running jobs.
//
// take reserves the phone slots one new-call job needs, given the job's path
// (a connect call needs two): ok is false when the gateway lacks them or is
// draining, and release (safe to call more than once) frees them. The shared
// new-call list is pulled only while take("") would succeed (a trial for the
// smallest job, released at once, so a waiting pop holds no slot). Once the
// pop hands over a job, take(job.Path) is called for real before the next
// pop, and the slots are held until the job's handler returns. If that fails
// (too few slots for this job, an inbound call took the slot, or a drain
// began, while the pop was blocked), the job goes back unrun for another
// gateway. One hook covers room and still open, because a failed reservation
// means the same thing for either.
//
// It reads gateway id's own list always, with no reservation: those jobs
// concern calls the gateway already holds.
func Serve(ctx context.Context, rdb *redis.Client, id string, h http.Handler, take func(path string) (release func(), ok bool), log *slog.Logger) {
	s := &server{rdb: rdb, h: h, log: log}
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); s.loop(ctx, CallsKey, take) }()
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

func noRelease() {}

// hasRoom asks take whether a reservation for the smallest job would
// succeed now, without keeping one.
func hasRoom(take func(string) (func(), bool)) bool {
	release, ok := take("")
	if ok {
		release()
	}
	return ok
}

// loop pops jobs from key until ctx ends. A nil take means no slot is needed.
func (s *server) loop(ctx context.Context, key string, take func(string) (func(), bool)) {
	p := &popper{rdb: s.rdb}
	defer p.close()
	stopped := make(chan struct{})
	defer close(stopped)
	go p.unblockOnStop(ctx, stopped)

	for ctx.Err() == nil {
		if take != nil && !hasRoom(take) {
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
		release := noRelease
		if take != nil {
			r, ok := take(job.Path)
			if !ok {
				// Room for a smaller job (a trial would succeed): this job
				// is too big for this gateway, not the gateway full, so it
				// goes to the back and doesn't hold up jobs that fit.
				s.putBack(key, raw, job, hasRoom(take))
				// Not straight back to the pop: two full gateways would pass
				// the job between them in a tight loop.
				pause(ctx, fullPause)
				continue
			}
			release = sync.OnceFunc(r)
		}
		// A job popped as ctx ends still runs: it has left the list, and
		// dropping it would leave the api waiting for nothing.
		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			defer release()
			s.run(job)
		}()
	}
}

// putBack returns a job this gateway was handed but has no slot for to key,
// byte for byte, so the api's LREM still matches it. It never ran, so this is
// not a retry. A gateway that is full or draining puts it back at the head,
// keeping the queue's order for the next gateway. One that only lacks room
// for this job (toBack: a connect needing two slots with one free) puts it at
// the tail, so the jobs behind it that do fit aren't held up while it waits.
// A job too close to its deadline, or one that can't be put back, is
// dropped: the api then times out.
func (s *server) putBack(key, raw string, job Job, toBack bool) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	left, err := s.timeLeft(ctx, job)
	if err != nil || left < minLeft {
		s.log.Warn("ctlq: no slot; dropping a job too close to its deadline to hand on", "job", job.ID, "error", err)
		return
	}
	push := s.rdb.LPush
	if toBack {
		push = s.rdb.RPush
	}
	if err := push(ctx, key, raw).Err(); err != nil {
		s.log.Error("ctlq: no slot; could not hand a job back, dropping it", "job", job.ID, "error", err)
		return
	}
	// Debug: a job too big for every gateway comes back here every fullPause.
	s.log.Debug("ctlq: no slot; handed a job back", "job", job.ID, "path", job.Path, "to_back", toBack)
}

// timeLeft is how long job has before its deadline, on the Redis clock.
func (s *server) timeLeft(ctx context.Context, job Job) (time.Duration, error) {
	now, err := s.rdb.Time(ctx).Result()
	if err != nil {
		return 0, err
	}
	return time.Duration(job.Expires-now.UnixMilli()) * time.Millisecond, nil
}

func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// run runs job if it has at least minLeft before its deadline and pushes the
// reply.
func (s *server) run(job Job) {
	tctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	left, err := s.timeLeft(tctx, job)
	cancel()
	if err != nil {
		// Without the clock the deadline can't be checked; running late
		// could dial after the api gave up, so the job is dropped.
		s.log.Error("ctlq: dropping job, cannot read redis clock", "job", job.ID, "error", err)
		return
	}
	if left < minLeft {
		s.log.Warn("ctlq: dropping job at or near its deadline", "job", job.ID, "path", job.Path, "left", left)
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

// WriteHeader records the final status. An informational (1xx) one is not
// final, and anything lower is not a status: both are ignored, so a reply
// never carries 0.
func (r *recorder) WriteHeader(code int) {
	if code < 200 {
		return
	}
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
