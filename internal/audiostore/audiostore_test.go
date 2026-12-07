package audiostore_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/audiostore"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/queries"
)

// write puts a file with content at rel under dir and returns its path.
func write(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	return p
}

func rows(t *testing.T, f *dbtest.Fixture) int {
	t.Helper()
	var n int
	if err := f.DB.Pool.QueryRow(context.Background(), `SELECT count(*) FROM audio_files`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func otherTenant(t *testing.T, f *dbtest.Fixture) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.DB.Pool.QueryRow(context.Background(),
		`INSERT INTO tenants (name, api_key_hash, api_key_prefix) VALUES ('other', 'h-other', 'p-other') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPutThenFetch(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir, cache := t.TempDir(), t.TempDir()
	key := f.TenantID.String() + "/a.ogg"
	src := write(t, dir, key, "the audio")

	if err := s.Put(ctx, dir, src); err != nil {
		t.Fatal(err)
	}
	// Stored once: a second Put (and different bytes at the same name) changes nothing.
	write(t, dir, key, "other bytes")
	if err := s.Put(ctx, dir, src); err != nil {
		t.Fatal(err)
	}
	got, err := s.Fetch(ctx, cache, f.TenantID, key)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(got); string(b) != "the audio" {
		t.Fatalf("fetched %q, want the bytes first stored", b)
	}
	if !strings.HasPrefix(got, cache) {
		t.Fatalf("fetched copy %s is outside the cache %s", got, cache)
	}
	// Cached: with the row gone the copy is still served, without the database.
	if err := s.Delete(ctx, dir, src); err != nil {
		t.Fatal(err)
	}
	if rows(t, f) != 0 {
		t.Fatal("Delete left the row")
	}
	if again, err := s.Fetch(ctx, cache, f.TenantID, key); err != nil || again != got {
		t.Fatalf("second Fetch = %q, %v; want the cached %q", again, err, got)
	}
}

func TestFetchOtherTenantRefused(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir, cache := t.TempDir(), t.TempDir()
	other := otherTenant(t, f)
	mine := f.TenantID.String() + "/a.ogg"
	shared := "tts/abc.ogg"
	for _, k := range []string{mine, shared} {
		if err := s.Put(ctx, dir, write(t, dir, k, "x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Fetch(ctx, cache, other, mine); !errors.Is(err, audiostore.ErrNotFound) {
		t.Fatalf("another tenant fetching my sound: %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(filepath.Join(cache, mine)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused fetch left a file in the cache")
	}
	for _, tenant := range []uuid.UUID{f.TenantID, other} {
		if _, err := s.Fetch(ctx, cache, tenant, shared); err != nil {
			t.Fatalf("tenant %s fetching a synthesized sound: %v", tenant, err)
		}
	}
	// Even with my file cached, the other tenant doesn't get it.
	if _, err := s.Fetch(ctx, cache, f.TenantID, mine); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fetch(ctx, cache, other, mine); !errors.Is(err, audiostore.ErrNotFound) {
		t.Fatalf("another tenant fetching my cached sound: %v, want ErrNotFound", err)
	}
	for _, bad := range []string{"", "a.ogg", "../" + mine, mine + "/..", "/etc/passwd", "tts", "nottenant/a.ogg"} {
		if _, err := s.Fetch(ctx, cache, f.TenantID, bad); !errors.Is(err, audiostore.ErrNotFound) {
			t.Errorf("Fetch(%q) = %v, want ErrNotFound", bad, err)
		}
	}
}

func TestFetchConcurrentWritesOnce(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir, cache := t.TempDir(), t.TempDir()
	key := f.TenantID.String() + "/big.ogg"
	want := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
	if err := s.Put(ctx, dir, write(t, dir, key, string(want))); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := s.Fetch(ctx, cache, f.TenantID, key)
			if err != nil {
				errs <- err
				return
			}
			if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, want) {
				errs <- errors.New("a caller read a partial or wrong file")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	left, _ := os.ReadDir(filepath.Join(cache, f.TenantID.String()))
	if len(left) != 1 || left[0].Name() != "big.ogg" {
		t.Fatalf("cache holds %v, want only big.ogg", left)
	}
}

func TestFetchMissing(t *testing.T) {
	f := dbtest.Setup(t)
	s := audiostore.New(f.DB, queries.MustLoad())
	cache := t.TempDir()
	if _, err := s.Fetch(context.Background(), cache, f.TenantID, f.TenantID.String()+"/none.ogg"); !errors.Is(err, audiostore.ErrNotFound) {
		t.Fatalf("Fetch of an unknown sound: %v, want ErrNotFound", err)
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Fatalf("a failed fetch left %v in the cache", left)
	}
}

func TestSyncBackfillsAndSkipsJunk(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir := t.TempDir()
	tenant := f.TenantID.String()
	write(t, dir, tenant+"/up.ogg", "upload")
	write(t, dir, tenant+"/campaigns/c.ogg", "campaign")
	write(t, dir, "tts/hash.ogg", "speech")
	// None of these is a finished sound of a known tenant.
	write(t, dir, "tts/synthesis-123.wav", "scratch")
	write(t, dir, tenant+"/x.tmp.ogg", "transcoding")
	write(t, dir, tenant+"/.hidden", "dot")
	write(t, dir, "music/moh.ogg", "not a tenant folder")
	write(t, dir, "stray.ogg", "top level")
	write(t, dir, uuid.NewString()+"/gone.ogg", "deleted tenant")

	if n, err := s.Sync(ctx, dir); err != nil || n != 3 {
		t.Fatalf("Sync = %d, %v; want 3 added", n, err)
	}
	if n, err := s.Sync(ctx, dir); err != nil || n != 0 {
		t.Fatalf("second Sync = %d, %v; want nothing new", n, err)
	}
	if rows(t, f) != 3 {
		t.Fatalf("%d rows, want 3", rows(t, f))
	}
	cache := t.TempDir()
	for key, want := range map[string]string{tenant + "/up.ogg": "upload", tenant + "/campaigns/c.ogg": "campaign", "tts/hash.ogg": "speech"} {
		p, err := s.Fetch(ctx, cache, f.TenantID, key)
		if err != nil {
			t.Fatalf("Fetch(%s): %v", key, err)
		}
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%s = %q, want %q", key, b, want)
		}
	}
	// A folder that isn't there yet (fresh install) is nothing to sync.
	if n, err := s.Sync(ctx, filepath.Join(dir, "missing")); err != nil || n != 0 {
		t.Fatalf("Sync of a missing folder = %d, %v", n, err)
	}
}

func TestPutRefusesWhatIsNotASound(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir := t.TempDir()

	big := write(t, dir, f.TenantID.String()+"/big.ogg", "")
	if err := os.Truncate(big, audiostore.MaxBytes+1); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, dir, big); !errors.Is(err, audiostore.ErrTooLarge) {
		t.Fatalf("Put of an oversized file: %v, want ErrTooLarge", err)
	}
	if err := s.Put(ctx, dir, write(t, dir, "stray.ogg", "x")); err == nil {
		t.Fatal("Put stored a file outside any tenant's folder")
	}
	if err := s.Put(ctx, dir, write(t, t.TempDir(), f.TenantID.String()+"/a.ogg", "x")); err == nil {
		t.Fatal("Put stored a file outside the audio directory")
	}
	if err := s.Put(ctx, dir, filepath.Join(dir, f.TenantID.String(), "missing.ogg")); err == nil {
		t.Fatal("Put of a missing file succeeded")
	}
	if rows(t, f) != 0 {
		t.Fatalf("%d rows stored, want none", rows(t, f))
	}
}

// Deleting a tenant removes its sounds and leaves the shared ones.
func TestTenantDeleteCascades(t *testing.T) {
	f := dbtest.Setup(t)
	ctx := context.Background()
	s := audiostore.New(f.DB, queries.MustLoad())
	dir := t.TempDir()
	other := otherTenant(t, f)
	for _, k := range []string{other.String() + "/a.ogg", "tts/h.ogg"} {
		if err := s.Put(ctx, dir, write(t, dir, k, "x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.DB.Pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	if rows(t, f) != 1 {
		t.Fatalf("%d rows after the tenant was deleted, want only the shared one", rows(t, f))
	}
}
