package signaling

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/audiopath"
	"github.com/shridarpatil/tring/internal/media/prompt"
	"github.com/shridarpatil/tring/internal/media/room"
)

// phoneCodec is the codec of a phone room Tring dials out from (click-to-call,
// connect, campaigns): there is no carrier offer yet to take the law from.
// A-law is what Indian (and most non-US) carriers use; FreeSWITCH's carrier
// bridge falls back to µ-law, at the cost of a cheap A↔µ transcode there.
// Inbound phone rooms take the carrier's own law instead (pstn.go).
const phoneCodec = room.PCMA

// g711CacheMax bounds the decoded files kept. Prompts and hold music are a
// tenant's sound library, a few dozen files; past this the cache starts over.
const g711CacheMax = 256

// g711Cache keeps audio files decoded to G.711 frames. Prompts and hold music
// are stored as Ogg/Opus, and decoding them runs ffmpeg — fine once per file,
// not once per call when a hundred queued callers hear the same hold music.
// The zero value is ready to use.
type g711Cache struct {
	mu sync.Mutex
	m  map[g711Key][][]byte
}

// g711Key changes when the cached file does, so a rewritten one is decoded again.
type g711Key struct {
	path  string
	codec room.Codec
	mod   time.Time
	size  int64
}

// SoundStore hands the gateway a local copy of a sound. Every sound is read
// through it: it returns the file from the gateway's audio folder, fetching it
// from the database first when it is not there (internal/audiostore), so the
// gateway plays the same whether or not it shares that folder with the api.
type SoundStore interface {
	// Fetch returns a local path holding the sound stored under key (its path
	// relative to the audio dir) that tenant may play.
	Fetch(ctx context.Context, tenant uuid.UUID, key string) (string, error)
}

// soundFetchTimeout bounds one first-play read of a sound from the store. A
// caller is waiting in silence for it.
const soundFetchTimeout = 10 * time.Second

// errNoSounds is returned for every sound when the gateway has no store (no
// database): there is nowhere to read one from.
var errNoSounds = errors.New("signaling: no sound store configured")

// loadAudio loads one of tenant's sounds as frames in codec c: Opus packets
// straight from the Ogg file, or G.711 frames decoded once through the cache.
// file is a stored reference (flow audio_file, hold music, …): an absolute path
// under the audio dir, or one relative to it; dir is the prefix stripped from
// it to get the sound's key. Tenants write these references, so
// one must name the tenant's own sounds or the shared TTS cache
// (audiopath.Key) before the store is asked. Shared by IVR prompts, hold
// music, campaigns and the transfer messages.
func loadAudio(cache *g711Cache, sounds SoundStore, dir string, tenant uuid.UUID, file string, c room.Codec) ([][]byte, error) {
	key, err := audiopath.Key(dir, tenant, file)
	if err != nil {
		return nil, err
	}
	if sounds == nil {
		return nil, errNoSounds
	}
	fctx, fcancel := context.WithTimeout(context.Background(), soundFetchTimeout)
	path, err := sounds.Fetch(fctx, tenant, key)
	fcancel()
	if err != nil {
		return nil, err
	}
	if !c.G711() {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return prompt.LoadOggOpus(f)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	ck := g711Key{path: path, codec: c, mod: st.ModTime(), size: st.Size()}
	cache.mu.Lock()
	frames, ok := cache.m[ck]
	cache.mu.Unlock()
	if ok {
		return frames, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if frames, err = prompt.LoadG711(ctx, path, c); err != nil {
		return nil, err
	}
	cache.mu.Lock()
	if cache.m == nil || len(cache.m) >= g711CacheMax {
		cache.m = make(map[g711Key][][]byte)
	}
	cache.m[ck] = frames
	cache.mu.Unlock()
	return frames, nil
}
