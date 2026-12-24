package callcdr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/tring/internal/blobstore"
	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/media/record"
	"github.com/shridarpatil/tring/internal/webhook"
)

func queueTestJob() *recordingJob {
	return &recordingJob{Version: 1, CallID: uuid.New(), LegID: uuid.NewString(),
		Tenant: uuid.New(), QueuedAt: time.Now(), Rate: 8000, Format: "ogg"}
}

func queueTestLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func waitQueue(t *testing.T, q *recordingQueue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := q.close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingQueueBoundsConcurrentHangups(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			var running, peak, done atomic.Int32
			gate := make(chan struct{})
			started := make(chan struct{}, 20)
			q := newRecordingQueue(t.TempDir(), limit, func(ctx context.Context, j *recordingJob) error {
				n := running.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				started <- struct{}{}
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
				running.Add(-1)
				done.Add(1)
				return nil
			}, queueTestLogger())
			defer q.cancel()
			for range 20 {
				if err := q.enqueue(queueTestJob()); err != nil {
					t.Fatal(err)
				}
			}
			for range limit {
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("workers never started")
				}
			}
			select {
			case <-started:
				t.Fatal("concurrency limit exceeded")
			case <-time.After(30 * time.Millisecond):
			}
			close(gate)
			waitQueue(t, q)
			if done.Load() != 20 || peak.Load() != int32(limit) {
				t.Fatalf("done=%d peak=%d", done.Load(), peak.Load())
			}
			entries, err := os.ReadDir(q.dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("completed manifests remain: %v %v", entries, err)
			}
		})
	}
}

func TestRecordingQueueShutdownAndRestart(t *testing.T) {
	dir := t.TempDir()
	started := make(chan struct{})
	q := newRecordingQueue(dir, 1, func(ctx context.Context, j *recordingJob) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}, queueTestLogger())
	for range 3 {
		if err := q.enqueue(queueTestJob()); err != nil {
			t.Fatal(err)
		}
	}
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := q.close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("close: %v", err)
	}
	var recovered atomic.Int32
	next := newRecordingQueue(dir, 1, func(_ context.Context, j *recordingJob) error {
		recovered.Add(1)
		return nil
	}, queueTestLogger())
	next.resume()
	waitQueue(t, next)
	if recovered.Load() != 3 {
		t.Fatalf("recovered %d/3 jobs", recovered.Load())
	}
}

func TestRecordingQueueFailureRetainsCheckpointAndSources(t *testing.T) {
	dir := t.TempDir()
	j := queueTestJob()
	source := filepath.Join(dir, j.LegID+"-customer.ogg")
	if err := os.WriteFile(source, []byte("capture"), 0o600); err != nil {
		t.Fatal(err)
	}
	j.Audio = []record.Track{{Role: "customer", Path: source}}
	var q *recordingQueue
	q = newRecordingQueue(dir, 1, func(_ context.Context, j *recordingJob) error {
		j.Rendered = true
		if err := q.save(j); err != nil {
			return err
		}
		return errors.New("upload unavailable")
	}, queueTestLogger())
	q.retries = nil // this test is about what a job that gave up leaves behind
	if err := q.enqueue(j); err != nil {
		t.Fatal(err)
	}
	waitQueue(t, q)
	if _, err := os.Stat(source); err != nil {
		t.Fatal("source lost", err)
	}
	info, err := os.Stat(q.path(j))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("manifest permissions: %v", info.Mode())
	}
	var recovered atomic.Bool
	next := newRecordingQueue(dir, 1, func(_ context.Context, j *recordingJob) error {
		recovered.Store(j.Rendered && !j.Published && len(j.Audio) == 1 && j.Audio[0].Path == source)
		return nil
	}, queueTestLogger())
	next.resume()
	waitQueue(t, next)
	if !recovered.Load() {
		t.Fatal("lost recording stage/capture metadata on restart")
	}
}

func TestRecordingQueueRejectsForeignCaptureOnRecovery(t *testing.T) {
	q := newRecordingQueue(t.TempDir(), 1, func(context.Context, *recordingJob) error {
		t.Error("invalid job was run")
		return nil
	}, queueTestLogger())
	j := queueTestJob()
	j.Audio = []record.Track{{Path: filepath.Join(t.TempDir(), j.LegID+"-customer.ogg")}}
	if err := q.save(j); err != nil {
		t.Fatal(err)
	}
	q.resume()
	waitQueue(t, q)
	if _, err := os.Stat(q.path(j)); err != nil {
		t.Fatal("invalid job not retained", err)
	}
}

func TestFailedRecordingPreservesBothLegs(t *testing.T) {
	dir := t.TempDir()
	l := New(nil, nil, dir, queueTestLogger(), nil)
	l.recordings.retries = nil // the first failure is the one under test
	j := queueTestJob()
	for _, role := range []string{"agent", "customer"} {
		p := filepath.Join(dir, j.LegID+"-"+role+".ogg")
		if err := os.WriteFile(p, []byte("broken media"), 0o600); err != nil {
			t.Fatal(err)
		}
		j.Audio = append(j.Audio, record.Track{Role: role, Path: p})
	}
	if err := l.recordings.enqueue(j); err != nil {
		t.Fatal(err)
	}
	waitQueue(t, l.recordings)
	for _, track := range j.Audio {
		if _, err := os.Stat(track.Path); err != nil {
			t.Fatal("capture lost", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, j.LegID+".ogg")); !os.IsNotExist(err) {
		t.Fatal("failed merge published a fallback")
	}
	if _, err := os.Stat(l.recordings.path(j)); err != nil {
		t.Fatal("failed merge lost job", err)
	}
}

func TestPublishedRecordingRecoveryOnlyCleansCaptures(t *testing.T) {
	dir := t.TempDir()
	l := New(nil, nil, dir, queueTestLogger(), nil)
	j := queueTestJob()
	j.Rendered, j.Published = true, true
	path := filepath.Join(dir, j.LegID+"-customer.ogg")
	j.Audio = []record.Track{{Role: "customer", Path: path}}
	if err := os.WriteFile(path, []byte("capture"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, j.LegID+".ogg")
	if err := os.WriteFile(out, []byte("finished"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.recordings.save(j); err != nil {
		t.Fatal(err)
	}
	l.ResumeRecordings() // nil DB: reaching publication again would panic
	waitQueue(t, l.recordings)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("capture not cleaned")
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal("local output lost", err)
	}
	if _, err := os.Stat(l.recordings.path(j)); !os.IsNotExist(err) {
		t.Fatal("completed job remains")
	}
}

func TestRenderedRecordingRecoveryPublishesWithoutEncoding(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	l := New(fx.DB, nil, dir, queueTestLogger(), nil)
	j := queueTestJob()
	j.Tenant = fx.TenantID
	j.StartedAt = time.Now()
	j.Rendered = true
	err := fx.DB.Pool.QueryRow(context.Background(), l.q.CreateCallInbound,
		j.Tenant, "caller", "agent", j.LegID, "", "web", uuid.NewString()).Scan(&j.CallID)
	if err != nil {
		t.Fatal(err)
	}
	// Invalid source media ensures that accidentally re-running FFmpeg fails.
	// An existing rendered checkpoint only needs DB/S3 publication and cleanup.
	source := filepath.Join(dir, j.LegID+"-customer.ogg")
	j.Audio = []record.Track{{Role: "customer", Path: source}}
	if err := os.WriteFile(source, []byte("unusable capture"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, j.LegID+".ogg")
	if err := os.WriteFile(out, []byte("already encoded output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.recordings.save(j); err != nil {
		t.Fatal(err)
	}
	l.ResumeRecordings()
	waitQueue(t, l.recordings)
	var url string
	if err := fx.DB.Pool.QueryRow(context.Background(), "SELECT COALESCE(recording_url, '') FROM calls WHERE id=$1", j.CallID).Scan(&url); err != nil {
		t.Fatal(err)
	}
	if url == "" {
		t.Fatal("recovered recording was not published")
	}
	data, err := os.ReadFile(out)
	if err != nil || string(data) != "already encoded output" {
		t.Fatalf("output was re-encoded: %s %v", data, err)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("capture not cleaned")
	}
	if _, err := os.Stat(l.recordings.path(j)); !os.IsNotExist(err) {
		t.Fatal("completed job remains")
	}
}

// readySpy records the webhooks the recording queue sends.
type readySpy struct {
	mu     sync.Mutex
	events []string
	hooks  []uuid.UUID
	calls  []callrow.Call
}

func (s *readySpy) Send(_, webhookID uuid.UUID, event string, data interface{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	s.hooks = append(s.hooks, webhookID)
	if m, ok := data.(map[string]interface{}); ok {
		if c, ok := m["call"].(callrow.Call); ok {
			s.calls = append(s.calls, c)
		}
	}
}

// renderedJob is a recovered job whose output is already encoded, for a call
// row that exists: recovery only publishes it (no FFmpeg).
func renderedJob(t *testing.T, fx *dbtest.Fixture, l *Log, dir string) *recordingJob {
	t.Helper()
	j := queueTestJob()
	j.Tenant = fx.TenantID
	j.StartedAt = time.Now()
	j.Rendered = true
	if err := fx.DB.Pool.QueryRow(context.Background(), l.q.CreateCallInbound,
		j.Tenant, "caller", "agent", j.LegID, "", "web", uuid.NewString()).Scan(&j.CallID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, j.LegID+".ogg"), []byte("encoded"), 0o600); err != nil {
		t.Fatal(err)
	}
	return j
}

func runRecovered(t *testing.T, l *Log, j *recordingJob) {
	t.Helper()
	if err := l.recordings.save(j); err != nil {
		t.Fatal(err)
	}
	l.ResumeRecordings()
	waitQueue(t, l.recordings)
}

// Once the recording is published, the flow's on-call-end webhook gets
// call.recording_ready with the call record, recording_url filled in.
func TestRecordingReadySentAfterPublish(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	l := New(fx.DB, nil, dir, queueTestLogger(), nil).WithWebhooks(spy)
	j := renderedJob(t, fx, l, dir)
	hook := uuid.New()
	j.EndHook = hook
	runRecovered(t, l, j)

	if len(spy.events) != 1 || spy.events[0] != webhook.EventCallRecordingReady || spy.hooks[0] != hook {
		t.Fatalf("sent %v to %v, want one call.recording_ready to %s", spy.events, spy.hooks, hook)
	}
	want := "/v1/calls/" + j.CallID.String() + "/recording"
	if len(spy.calls) != 1 || spy.calls[0].RecordingURL == nil || *spy.calls[0].RecordingURL != want {
		t.Fatalf("recording_url = %v, want %s", spy.calls, want)
	}
	if _, err := os.Stat(l.recordings.path(j)); !os.IsNotExist(err) {
		t.Fatal("completed job remains")
	}
}

// A job published but not yet checkpointed as notified (the gateway died in
// between) sends on recovery: at least once, never zero.
func TestRecordingReadyResentWhenNotCheckpointed(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	l := New(fx.DB, nil, dir, queueTestLogger(), nil).WithWebhooks(spy)
	j := renderedJob(t, fx, l, dir)
	j.EndHook = uuid.New()
	j.Published = true
	runRecovered(t, l, j)
	if len(spy.events) != 1 || spy.events[0] != webhook.EventCallRecordingReady {
		t.Fatalf("sent %v, want one call.recording_ready", spy.events)
	}
}

// A job already notified never sends again.
func TestRecordingReadyNotResentWhenNotified(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	l := New(fx.DB, nil, dir, queueTestLogger(), nil).WithWebhooks(spy)
	j := renderedJob(t, fx, l, dir)
	j.EndHook = uuid.New()
	j.Published, j.Notified = true, true
	runRecovered(t, l, j)
	if len(spy.events) != 0 {
		t.Fatalf("sent %v, want nothing", spy.events)
	}
}

// A job spooled by an older binary has no webhook: it still publishes, and
// sends nothing.
func TestRecordingReadyOldJobSendsNothing(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	l := New(fx.DB, nil, dir, queueTestLogger(), nil).WithWebhooks(spy)
	j := renderedJob(t, fx, l, dir)
	runRecovered(t, l, j)
	if len(spy.events) != 0 {
		t.Fatalf("sent %v, want nothing", spy.events)
	}
	var url string
	if err := fx.DB.Pool.QueryRow(context.Background(), "SELECT COALESCE(recording_url, '') FROM calls WHERE id=$1", j.CallID).Scan(&url); err != nil || url == "" {
		t.Fatalf("old job not published: %q %v", url, err)
	}
}

// A recording uploaded to the tenant's S3 is announced with a pre-signed S3
// link as recording_url, valid for the tenant's link expiry.
func TestRecordingReadySignsS3Recording(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	cfg := blobstore.Config{Bucket: "rec", Region: "ap-south-1", Endpoint: "s3.example.com",
		AccessKey: "AKIAEXAMPLE", SecretKey: "secret", UseSSL: true, Prefix: "recordings", LinkTTL: time.Hour}
	blob := blobstore.NewResolver(func(context.Context, string) (blobstore.Config, error) { return cfg, nil }, nil)
	l := New(fx.DB, blob, dir, queueTestLogger(), nil).WithWebhooks(spy)
	j := renderedJob(t, fx, l, dir)
	j.EndHook = uuid.New()
	j.Published = true // uploaded earlier; recovery only notifies and cleans up
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, l.q.SetCallRecording, j.LegID); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.DB.Pool.Exec(ctx, l.q.SetCallRecordingS3, j.LegID, "recordings/t/2026/12/02/"+j.LegID+".ogg"); err != nil {
		t.Fatal(err)
	}
	runRecovered(t, l, j)

	if len(spy.calls) != 1 || spy.calls[0].RecordingURL == nil {
		t.Fatalf("sent %v", spy.events)
	}
	u := *spy.calls[0].RecordingURL
	if !strings.HasPrefix(u, "https://s3.example.com/rec/recordings/t/2026/12/02/"+j.LegID+".ogg?") || !strings.Contains(u, "X-Amz-Expires=3600") {
		t.Fatalf("recording_url = %q, want a 1h signed S3 link", u)
	}
}

// If the call record can't be loaded, the event isn't marked sent: the job is
// kept, so it is sent on the next start instead of being lost.
func TestRecordingReadyKeptWhenCallLookupFails(t *testing.T) {
	fx := dbtest.Setup(t)
	dir := t.TempDir()
	spy := &readySpy{}
	l := New(fx.DB, nil, dir, queueTestLogger(), nil).WithWebhooks(spy)
	l.recordings.retries = nil // the first failure is the one under test
	j := renderedJob(t, fx, l, dir)
	j.EndHook = uuid.New()
	j.Published = true
	j.CallID = uuid.New() // no such call: the record lookup fails
	runRecovered(t, l, j)

	if len(spy.events) != 0 {
		t.Fatalf("sent %v, want nothing", spy.events)
	}
	kept, err := os.ReadFile(l.recordings.path(j))
	if err != nil {
		t.Fatalf("job not kept for retry: %v", err)
	}
	if strings.Contains(string(kept), `"notified":true`) {
		t.Fatalf("job marked notified though nothing was sent: %s", kept)
	}
}

// A job that fails is tried again by this process, and the manifest goes once
// it succeeds: a gateway that stops for good has no next start to retry in.
func TestRecordingQueueRetriesFailedJob(t *testing.T) {
	var calls atomic.Int32
	q := newRecordingQueue(t.TempDir(), 1, func(context.Context, *recordingJob) error {
		if calls.Add(1) < 3 {
			return errors.New("store down")
		}
		return nil
	}, queueTestLogger())
	q.retries = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	defer q.cancel()
	if err := q.enqueue(queueTestJob()); err != nil {
		t.Fatal(err)
	}
	if err := q.close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("job ran %d times, want 3", got)
	}
	if entries, err := os.ReadDir(q.dir); err != nil || len(entries) != 0 {
		t.Fatalf("manifest remains after a successful retry: %v %v", entries, err)
	}
}

// A job that fails every try is left spooled, and the queue goes idle rather
// than spinning on it.
func TestRecordingQueueGivesUpAfterRetries(t *testing.T) {
	var calls atomic.Int32
	q := newRecordingQueue(t.TempDir(), 1, func(context.Context, *recordingJob) error {
		calls.Add(1)
		return errors.New("bad media")
	}, queueTestLogger())
	q.retries = []time.Duration{time.Millisecond, time.Millisecond}
	defer q.cancel()
	j := queueTestJob()
	if err := q.enqueue(j); err != nil {
		t.Fatal(err)
	}
	if err := q.close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("job ran %d times, want 1 + 2 retries", got)
	}
	if _, err := os.Stat(q.path(j)); err != nil {
		t.Fatalf("manifest of a job that never succeeded must stay: %v", err)
	}
}

// A job waiting for its retry does not block the jobs behind it, and a close
// whose time runs out stops waiting for the retry and keeps its manifest.
func TestRecordingQueueRetryWaitYieldsAndCloseCancels(t *testing.T) {
	bad := queueTestJob()
	var okRan atomic.Int32
	q := newRecordingQueue(t.TempDir(), 1, func(_ context.Context, j *recordingJob) error {
		if j.LegID == bad.LegID {
			return errors.New("store down")
		}
		okRan.Add(1)
		return nil
	}, queueTestLogger())
	q.retries = []time.Duration{time.Hour}
	defer q.cancel()
	if err := q.enqueue(bad); err != nil {
		t.Fatal(err)
	}
	if err := q.enqueue(queueTestJob()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for okRan.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the job behind a retry-waiting one never ran")
		}
		time.Sleep(2 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := q.close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close = %v, want deadline exceeded while a retry is pending", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("close took %v: it waited for the retry", time.Since(start))
	}
	if _, err := os.Stat(q.path(bad)); err != nil {
		t.Fatalf("pending job's manifest must stay: %v", err)
	}
}
