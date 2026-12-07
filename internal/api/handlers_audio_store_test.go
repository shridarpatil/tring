package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shridarpatil/tring/internal/dbtest"
)

// storedSound returns the bytes the database holds for the sound at filePath
// (a stored reference under the server's audio dir), or nil when it has none.
func storedSound(t *testing.T, s *Server, filePath string) []byte {
	t.Helper()
	key := strings.TrimPrefix(strings.TrimPrefix(filePath, s.audioDir), "/")
	var data []byte
	rows, err := s.db.Pool.Query(context.Background(), `SELECT data FROM audio_files WHERE path = $1`, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

// uploadSound posts a WAV to POST /v1/audio and returns the response.
func uploadSound(t *testing.T, s *Server, f *dbtest.Fixture, name string) *httptest.ResponseRecorder {
	t.Helper()
	// A minimal valid WAV: 0.1 s of 8 kHz mono silence.
	pcm := make([]byte, 1600)
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	wav.Write([]byte{byte(36 + len(pcm)), byte((36 + len(pcm)) >> 8), 0, 0})
	wav.WriteString("WAVEfmt ")
	wav.Write([]byte{16, 0, 0, 0, 1, 0, 1, 0, 0x40, 0x1f, 0, 0, 0x80, 0x3e, 0, 0, 2, 0, 16, 0})
	wav.WriteString("data")
	wav.Write([]byte{byte(len(pcm)), byte(len(pcm) >> 8), 0, 0})
	wav.Write(pcm)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("name", name)
	fw, _ := mw.CreateFormFile("file", "greeting.wav")
	_, _ = fw.Write(wav.Bytes())
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/audio", &body)
	req.Header.Set("Authorization", authedRequest(t, s, f, http.MethodGet, "/", "").Header.Get("Authorization"))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func soundCount(t *testing.T, s *Server, table string) int {
	t.Helper()
	var n int
	// table is a literal from this file, never input.
	if err := s.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An uploaded sound is in the database with the bytes that are on disk, and
// deleting it removes both.
func TestUploadStoresSoundAndDeleteRemovesIt(t *testing.T) {
	f := dbtest.Setup(t)
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", AudioDir: t.TempDir()})

	rec := uploadSound(t, s, f, "greeting")
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var a Audio
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(s.diskPathFor(a.FilePath))
	if err != nil {
		t.Fatal(err)
	}
	if got := storedSound(t, s, a.FilePath); len(got) == 0 || !bytes.Equal(got, onDisk) {
		t.Fatalf("database holds %d bytes for %s, want the %d on disk", len(got), a.FilePath, len(onDisk))
	}

	// A name already taken: the second upload is refused and leaves nothing behind.
	if rec := uploadSound(t, s, f, "greeting"); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate name: %d %s", rec.Code, rec.Body)
	}
	if n := soundCount(t, s, "audio_files"); n != 1 {
		t.Fatalf("%d stored sounds after a refused upload, want 1", n)
	}

	del := authedRequest(t, s, f, http.MethodDelete, "/v1/audio/"+a.ID.String(), "")
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, del)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if got := storedSound(t, s, a.FilePath); got != nil {
		t.Fatal("the deleted sound is still in the database")
	}
}

// When the sound can't be stored, the upload fails outright: no library entry
// and no file, rather than a sound that is listed but can't be played.
func TestUploadFailsWhenSoundCannotBeStored(t *testing.T) {
	f := dbtest.Setup(t)
	dir := t.TempDir()
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", AudioDir: dir})
	ctx := context.Background()
	if _, err := f.DB.Pool.Exec(ctx, `ALTER TABLE audio_files RENAME TO audio_files_away`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.DB.Pool.Exec(ctx, `ALTER TABLE audio_files_away RENAME TO audio_files`); err != nil {
			t.Error(err)
		}
	})

	if rec := uploadSound(t, s, f, "greeting"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("upload with the store failing: %d %s, want 500", rec.Code, rec.Body)
	}
	if n := soundCount(t, s, "audio_assets"); n != 0 {
		t.Fatalf("%d library entries after a failed upload, want none", n)
	}
	left, _ := filepath.Glob(filepath.Join(dir, f.TenantID.String(), "*"))
	if len(left) != 0 {
		t.Fatalf("a failed upload left files: %v", left)
	}
}

// A prompt synthesized from text is stored under tts/, where every tenant's
// gateway reads it.
func TestSynthesizedPromptIsStored(t *testing.T) {
	eng := stubPiperEngine(t)
	f := dbtest.Setup(t)
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test"})
	s.tts = eng
	ref, err := func() (string, error) {
		// The engine's cache is <dir>/tts, so <dir> is the audio dir.
		p, err := eng.Synthesize(context.Background(), "probe", "")
		if err != nil {
			return "", err
		}
		s.audioDir = filepath.Dir(filepath.Dir(p))
		return s.synthFlowText(context.Background(), "Welcome to the test")
	}()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ref, s.audioDir+"/tts/") {
		t.Fatalf("prompt reference %q is not under the tts folder", ref)
	}
	onDisk, err := os.ReadFile(ref)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedSound(t, s, ref); len(got) == 0 || !bytes.Equal(got, onDisk) {
		t.Fatalf("database holds %d bytes for the prompt, want the %d on disk", len(got), len(onDisk))
	}
	var tenant *string
	if err := f.DB.Pool.QueryRow(context.Background(), `SELECT tenant_id::text FROM audio_files WHERE path LIKE 'tts/%' LIMIT 1`).Scan(&tenant); err != nil || tenant != nil {
		t.Fatalf("a synthesized prompt is stored for tenant %v (%v), want shared", tenant, err)
	}
	// The same text again: same file, nothing new stored.
	before := soundCount(t, s, "audio_files")
	if again, err := s.synthFlowText(context.Background(), "Welcome to the test"); err != nil || again != ref {
		t.Fatalf("same text gave %q, %v; want %q", again, err, ref)
	}
	if after := soundCount(t, s, "audio_files"); after != before {
		t.Fatalf("the same text stored %d more rows", after-before)
	}
}

// Prepared campaign audio is stored under the tenant's campaigns folder.
func TestCampaignAudioIsStored(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	f := dbtest.Setup(t)
	s := newTestServer(f)
	s.audioDir = t.TempDir()
	dir := filepath.Join(s.audioDir, f.TenantID.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "uploaded.wav")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "0.2", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	dest, err := s.campaignAudio(context.Background(), f.TenantID, source, 30)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dest, filepath.Join(dir, "campaigns")+string(filepath.Separator)) {
		t.Fatalf("prepared audio %s is not in the tenant's campaigns folder", dest)
	}
	onDisk, _ := os.ReadFile(dest)
	if got := storedSound(t, s, dest); len(got) == 0 || !bytes.Equal(got, onDisk) {
		t.Fatalf("database holds %d bytes for the prepared audio, want the %d on disk", len(got), len(onDisk))
	}
}

// Sounds from before the upgrade are copied once; later starts do nothing,
// even when new files have appeared in the folder by other means.
func TestBackfillSoundsRunsOnce(t *testing.T) {
	f := dbtest.Setup(t)
	dir := t.TempDir()
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", AudioDir: dir})
	put := func(rel string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("old sound"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(f.TenantID.String() + "/old.ogg")
	put("tts/old.ogg")

	s.BackfillSounds(context.Background())
	if n := soundCount(t, s, "audio_files"); n != 2 {
		t.Fatalf("%d sounds copied, want 2", n)
	}
	put(f.TenantID.String() + "/later.ogg")
	s.BackfillSounds(context.Background())
	if n := soundCount(t, s, "audio_files"); n != 2 {
		t.Fatalf("a second start copied again: %d sounds, want 2", n)
	}
	// Clearing the marker is how an operator asks for it again.
	if _, err := f.DB.Pool.Exec(context.Background(), `DELETE FROM one_time_tasks`); err != nil {
		t.Fatal(err)
	}
	s.BackfillSounds(context.Background())
	if n := soundCount(t, s, "audio_files"); n != 3 {
		t.Fatalf("after clearing the marker: %d sounds, want 3", n)
	}
}

// A backfill that fails is not recorded, so the next start tries again.
func TestBackfillSoundsRetriesAfterFailure(t *testing.T) {
	f := dbtest.Setup(t)
	dir := t.TempDir()
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", AudioDir: dir})
	p := filepath.Join(dir, f.TenantID.String(), "old.ogg")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte("old sound"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the api stopping mid-copy
	s.BackfillSounds(ctx)
	if n := soundCount(t, s, "one_time_tasks"); n != 0 {
		t.Fatal("a backfill that didn't finish was recorded as done")
	}
	s.BackfillSounds(context.Background())
	if soundCount(t, s, "audio_files") != 1 || soundCount(t, s, "one_time_tasks") != 1 {
		t.Fatal("the retried backfill did not copy the sound and record itself")
	}
}

// With the audio folder emptied (or on a box that never held the files), the
// api still previews a sound and prepares campaign audio from it: the file
// comes back from the database.
func TestEmptiedAudioFolderIsRestoredFromDatabase(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	f := dbtest.Setup(t)
	s := NewServer(Config{DB: f.DB, JWTSecret: "test-secret", GatewayPublicURL: "http://gw.test", AudioDir: t.TempDir()})
	rec := uploadSound(t, s, f, "greeting")
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var a Audio
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(s.diskPathFor(a.FilePath))
	if err != nil {
		t.Fatal(err)
	}
	empty := func() {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(s.audioDir, f.TenantID.String())); err != nil {
			t.Fatal(err)
		}
	}

	empty()
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, http.MethodGet, "/v1/audio/"+a.ID.String()+"/file", ""))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatalf("library download after emptying: %d, %d bytes, want %d", rec.Code, rec.Body.Len(), len(want))
	}

	empty()
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, http.MethodGet, "/v1/audio/preview?path="+a.FilePath, ""))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatalf("preview after emptying: %d, %d bytes, want %d", rec.Code, rec.Body.Len(), len(want))
	}

	empty()
	if _, err := s.campaignAudio(context.Background(), f.TenantID, a.FilePath, 30); err != nil {
		t.Fatalf("campaign audio after emptying: %v", err)
	}

	// A sound that was deleted stays gone.
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, http.MethodDelete, "/v1/audio/"+a.ID.String(), ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Router().ServeHTTP(rec, authedRequest(t, s, f, http.MethodGet, "/v1/audio/preview?path="+a.FilePath, ""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("preview of a deleted sound: %d, want 404", rec.Code)
	}
}
