package signaling

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/audiopath"
	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

func writeTone(t *testing.T, path, seconds string) {
	t.Helper()
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration="+seconds,
		"-ac", "1", "-ar", "48000", "-c:a", "libopus", path).CombinedOutput(); err != nil {
		t.Fatalf("gen tone: %v: %s", err, b)
	}
}

// apiAudioDir is where stored sound references point: the api's audio folder.
// It does not exist here, as on a gateway box of its own, so a test that opens
// anything under it fails.
const apiAudioDir = "/nonexistent/api/sounds"

// dirSounds is a SoundStore over a folder laid out like the gateway's cache
// (root/<key>). It records what it was asked for.
type dirSounds struct {
	root string
	mu   sync.Mutex
	keys []string
	fail error // returned once, then cleared
}

func (d *dirSounds) Fetch(_ context.Context, _ uuid.UUID, key string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.keys = append(d.keys, key)
	if err := d.fail; err != nil {
		d.fail = nil
		return "", err
	}
	return filepath.Join(d.root, filepath.FromSlash(key)), nil
}

func (d *dirSounds) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.keys...)
}

// storedTone puts a tone in the store under key and returns the store.
func storedTone(t *testing.T, sounds *dirSounds, key, seconds string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(sounds.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTone(t, path, seconds)
}

// Phone rooms decode a prompt to G.711 once, not per call, and decode again
// only when the cached file changes.
func TestLoadAudioCachesG711(t *testing.T) {
	tenant := uuid.New()
	sounds := &dirSounds{root: t.TempDir()}
	key := tenant.String() + "/hold.ogg"
	storedTone(t, sounds, key, "1")
	ref := apiAudioDir + "/" + key // how the api stores it
	var cache g711Cache

	first, err := loadAudio(&cache, sounds, apiAudioDir, tenant, ref, room.PCMA)
	if err != nil {
		t.Fatal(err)
	}
	again, err := loadAudio(&cache, sounds, apiAudioDir, tenant, key, room.PCMA) // relative form, same file
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.m) != 1 || &first[0][0] != &again[0][0] {
		t.Fatalf("second load decoded again (cache entries %d)", len(cache.m))
	}
	if opus, err := loadAudio(&cache, sounds, apiAudioDir, tenant, ref, room.Opus); err != nil || len(opus) == 0 || len(cache.m) != 1 {
		t.Fatalf("Opus load = %d frames, %v; cache entries %d (Opus must not be cached)", len(opus), err, len(cache.m))
	}
	for _, k := range sounds.asked() {
		if k != key {
			t.Fatalf("store asked for %q, want %q", k, key)
		}
	}

	path := filepath.Join(sounds.root, filepath.FromSlash(key))
	writeTone(t, path, "2") // the cached copy rewritten
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	replaced, err := loadAudio(&cache, sounds, apiAudioDir, tenant, ref, room.PCMA)
	if err != nil {
		t.Fatal(err)
	}
	if len(replaced) <= len(first) {
		t.Fatalf("replaced file served stale frames: %d, first was %d", len(replaced), len(first))
	}
}

// A reference that climbs out of the audio dir never reaches the store.
func TestLoadAudioConfinedToDir(t *testing.T) {
	sounds := &dirSounds{root: t.TempDir()}
	for _, ref := range []string{"../../../etc/passwd", "/etc/passwd", apiAudioDir + "/../../etc/passwd"} {
		if _, err := loadAudio(&g711Cache{}, sounds, apiAudioDir, uuid.New(), ref, room.PCMA); err == nil {
			t.Errorf("loaded %q from outside the audio dir", ref)
		}
	}
	if got := sounds.asked(); len(got) != 0 {
		t.Fatalf("store was asked for %v", got)
	}
}

// A flow can't play another tenant's sound by naming its path: the store is
// not even asked.
func TestLoadAudioOtherTenantRefused(t *testing.T) {
	owner := uuid.New()
	sounds := &dirSounds{root: t.TempDir()}
	key := owner.String() + "/secret.ogg"
	path := filepath.Join(sounds.root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("OggS"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{apiAudioDir + "/" + key, key} {
		if _, err := loadAudio(&g711Cache{}, sounds, apiAudioDir, uuid.New(), ref, room.Opus); !errors.Is(err, audiopath.ErrForbidden) {
			t.Errorf("loadAudio(%q) as another tenant: err = %v, want ErrForbidden", ref, err)
		}
	}
	if got := sounds.asked(); len(got) != 0 {
		t.Fatalf("store was asked for %v", got)
	}
}

// Without a store (no database) a sound fails to load rather than falling back
// to a folder.
func TestLoadAudioNeedsStore(t *testing.T) {
	tenant := uuid.New()
	if _, err := loadAudio(&g711Cache{}, nil, apiAudioDir, tenant, tenant.String()+"/a.ogg", room.Opus); !errors.Is(err, errNoSounds) {
		t.Fatalf("err = %v, want errNoSounds", err)
	}
}

// A prompt whose first fetch fails (database blip) plays on the next try: the
// failure is not remembered.
func TestLoadAudioStoreErrorNotCached(t *testing.T) {
	tenant := uuid.New()
	sounds := &dirSounds{root: t.TempDir(), fail: errors.New("database down")}
	key := "tts/greeting.ogg"
	storedTone(t, sounds, key, "0.2")
	p := &filePrompts{sounds: sounds, dir: apiAudioDir, tenant: tenant, codec: room.PCMA, g711: &g711Cache{}}

	if _, err := p.load(apiAudioDir + "/" + key); err == nil {
		t.Fatal("first load succeeded with the store failing")
	}
	frames, err := p.load(apiAudioDir + "/" + key)
	if err != nil || len(frames) == 0 {
		t.Fatalf("second load = %d frames, %v", len(frames), err)
	}
	if _, err := p.load(apiAudioDir + "/" + key); err != nil || len(sounds.asked()) != 2 {
		t.Fatalf("third load: err %v, store asked %d times, want 2 (frames are kept per call)", err, len(sounds.asked()))
	}
}

// Hold music and the transfer no-answer message come from the store too, with
// the api's audio folder absent. (IVR prompts: the test above; campaign audio:
// campaign_test.go.)
func TestHoldAndTransferMessageUseStore(t *testing.T) {
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("sfu.New: %v", err)
	}
	tenant := uuid.New()
	sounds := &dirSounds{root: t.TempDir()}
	holdKey, msgKey := tenant.String()+"/hold.ogg", "tts/no-answer.ogg"
	storedTone(t, sounds, holdKey, "0.2")
	storedTone(t, sounds, msgKey, "0.2")
	s := New(Config{SFU: sf, AudioDir: apiAudioDir, Sounds: sounds, TransferMessage: fixedXferMsg(apiAudioDir + "/" + msgKey)})
	rid := room.RoomID(tenant.String() + "/call")
	if _, err := s.rooms.Join(rid, "caller"); err != nil {
		t.Fatalf("join: %v", err)
	}

	stop := s.playHold(rid, apiAudioDir+"/"+holdKey)
	stop()
	s.playTransferFailMessage(rid, tenant)

	if got := sounds.asked(); len(got) != 2 || got[0] != holdKey || got[1] != msgKey {
		t.Fatalf("store asked for %v, want [%s %s]", got, holdKey, msgKey)
	}
}

// fixedXferMsg resolves every tenant's no-answer prompt to one file.
type fixedXferMsg string

func (f fixedXferMsg) TenantTransferFailedAudio(context.Context, uuid.UUID) (string, error) {
	return string(f), nil
}
