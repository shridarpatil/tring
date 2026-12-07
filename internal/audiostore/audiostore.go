// Package audiostore keeps the bytes of every sound in Postgres, so a gateway
// can play them without access to the folder the api writes them to.
//
// The api writes sounds under its audio directory (uploads, prepared campaign
// audio, synthesized prompts) and calls Put for each; Sync covers files that
// were there before the table was. A gateway calls Fetch, which returns a
// local copy from its own cache directory, reading the row on first use.
// Files are never rewritten in place, so a row and a cached copy never go
// stale; a new version of a sound is a new file with a new name.
//
// A sound is named by its path relative to the audio directory
// (internal/audiopath Key), which is also what decides who may play it.
package audiostore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/audiopath"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/queries"
)

// MaxBytes is the largest file stored: the cap on prepared campaign audio,
// the biggest sound the api produces.
const MaxBytes = 64 << 20

var (
	// ErrNotFound means no such sound is stored for the tenant.
	ErrNotFound = errors.New("audiostore: no such sound")
	// ErrTooLarge means the file is over MaxBytes.
	ErrTooLarge = errors.New("audiostore: file is larger than 64 MB")
)

// Store reads and writes sound files in Postgres.
type Store struct {
	db *db.DB
	q  *queries.Queries
}

// New builds a Store.
func New(d *db.DB, q *queries.Queries) *Store { return &Store{db: d, q: q} }

// keyOf names the file at absPath under dir, and says whose it is (nil: the
// shared TTS cache).
func keyOf(dir, absPath string) (string, *uuid.UUID, error) {
	rel, err := filepath.Rel(dir, absPath)
	if err != nil || !filepath.IsLocal(rel) {
		return "", nil, fmt.Errorf("audiostore: %s is not under %s", absPath, dir)
	}
	key := filepath.ToSlash(rel)
	owner, err := audiopath.Owner(key)
	if err != nil {
		return "", nil, fmt.Errorf("audiostore: %s is not a tenant's or a synthesized sound", key)
	}
	if owner == uuid.Nil {
		return key, nil, nil
	}
	return key, &owner, nil
}

// Put stores the file at absPath, which sits under the audio directory dir.
// A file already stored is left as it is.
func (s *Store) Put(ctx context.Context, dir, absPath string) error {
	_, err := s.put(ctx, dir, absPath)
	return err
}

func (s *Store) put(ctx context.Context, dir, absPath string) (bool, error) {
	key, tenant, err := keyOf(dir, absPath)
	if err != nil {
		return false, err
	}
	st, err := os.Stat(absPath)
	if err != nil {
		return false, fmt.Errorf("audiostore: %w", err)
	}
	if st.Size() > MaxBytes {
		return false, ErrTooLarge
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return false, fmt.Errorf("audiostore: %w", err)
	}
	tag, err := s.db.Pool.Exec(ctx, s.q.PutAudioFile, key, tenant, data, int64(len(data)))
	if err != nil {
		return false, fmt.Errorf("audiostore: store %s: %w", key, err)
	}
	return tag.RowsAffected() > 0, nil
}

// Delete removes the stored copy of the file at absPath under dir. Removing
// one that isn't stored is not an error.
func (s *Store) Delete(ctx context.Context, dir, absPath string) error {
	key, tenant, err := keyOf(dir, absPath)
	if err != nil {
		return err
	}
	if _, err := s.db.Pool.Exec(ctx, s.q.DeleteAudioFile, key, tenant); err != nil {
		return fmt.Errorf("audiostore: delete %s: %w", key, err)
	}
	return nil
}

// Sync stores every sound under dir that isn't stored yet and returns how many
// it added: the files of an install that predates the table, and any whose Put
// failed. It looks only where sounds live (tenant folders and the TTS cache)
// and passes over half-written and oversized files, and it is safe to run
// again after one that was cut short (Backfill).
func (s *Store) Sync(ctx context.Context, dir string) (int, error) {
	tops, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("audiostore: %w", err)
	}
	added := 0
	for _, top := range tops {
		if !top.IsDir() {
			continue
		}
		if _, err := audiopath.Owner(top.Name() + "/x"); err != nil {
			continue // not a tenant's folder or the TTS cache
		}
		err := filepath.WalkDir(filepath.Join(dir, top.Name()), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !d.Type().IsRegular() || unfinished(d.Name()) {
				return nil
			}
			if info, ierr := d.Info(); ierr != nil || info.Size() > MaxBytes {
				return nil
			}
			key, tenant, kerr := keyOf(dir, path)
			if kerr != nil {
				return nil
			}
			var stored bool
			if err := s.db.Pool.QueryRow(ctx, s.q.AudioFileExists, key, tenant).Scan(&stored); err != nil {
				return fmt.Errorf("audiostore: check %s: %w", key, err)
			}
			if stored {
				return nil
			}
			ok, perr := s.put(ctx, dir, path)
			if errors.Is(perr, fs.ErrNotExist) || errors.Is(perr, ErrTooLarge) {
				return nil // removed or still growing since it was listed
			}
			if perr != nil {
				return perr
			}
			if ok {
				added++
			}
			return nil
		})
		if err != nil {
			return added, err
		}
	}
	return added, nil
}

// backfillTask names the one-time copy of the sounds that were in the audio
// directory before the table existed (one_time_tasks).
const backfillTask = "audio-files-backfill"

// Backfill runs Sync once per install: the first time it completes it is
// recorded, and later calls do nothing (ran false). A run that fails or is
// cut short isn't recorded, so the next start tries again; what it already
// stored is skipped. Every sound written after the upgrade is stored as it is
// written (Put), which is why once is enough.
func (s *Store) Backfill(ctx context.Context, dir string) (added int, ran bool, err error) {
	var done bool
	if err := s.db.Pool.QueryRow(ctx, s.q.OneTimeTaskDone, backfillTask).Scan(&done); err != nil {
		return 0, false, fmt.Errorf("audiostore: %w", err)
	}
	if done {
		return 0, false, nil
	}
	if added, err = s.Sync(ctx, dir); err != nil {
		return added, true, err
	}
	if _, err := s.db.Pool.Exec(ctx, s.q.MarkOneTimeTaskDone, backfillTask); err != nil {
		return added, true, fmt.Errorf("audiostore: %w", err)
	}
	return added, true, nil
}

// unfinished reports a file the api is still producing or uses as scratch:
// the synthesizer's temp files, an upload's transcode in progress, dotfiles.
func unfinished(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "synthesis-") || strings.HasSuffix(name, ".tmp.ogg")
}

// Fetch returns a local copy of tenant's sound key under cacheDir, reading it
// from the database the first time. A tenant gets its own sounds and the
// shared synthesized ones; anything else is ErrNotFound, as is a sound that
// isn't stored. The copy appears in one step, so a concurrent reader never
// sees part of a file, and nothing is cached for a sound that wasn't found.
func (s *Store) Fetch(ctx context.Context, cacheDir string, tenant uuid.UUID, key string) (string, error) {
	owner, err := audiopath.Owner(key)
	if err != nil || tenant == uuid.Nil || (owner != uuid.Nil && owner != tenant) {
		return "", ErrNotFound
	}
	dst := filepath.Join(cacheDir, filepath.FromSlash(key))
	if st, err := os.Stat(dst); err == nil && st.Mode().IsRegular() {
		return dst, nil
	}
	var data []byte
	err = s.db.Pool.QueryRow(ctx, s.q.GetAudioFile, key, tenant).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("audiostore: read %s: %w", key, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", fmt.Errorf("audiostore: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".fetch-*")
	if err != nil {
		return "", fmt.Errorf("audiostore: %w", err)
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		werr = os.Rename(tmp.Name(), dst)
	}
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("audiostore: cache %s: %w", key, errors.Join(werr, cerr))
	}
	return dst, nil
}

// Cache is Fetch against one folder: a gateway's audio directory. It is what
// the call plane reads sounds through.
type Cache struct {
	store *Store
	dir   string
}

// NewCache builds a Cache over s that keeps its files in dir.
func NewCache(s *Store, dir string) *Cache { return &Cache{store: s, dir: dir} }

// Fetch returns a local path holding tenant's sound key (see Store.Fetch).
func (c *Cache) Fetch(ctx context.Context, tenant uuid.UUID, key string) (string, error) {
	return c.store.Fetch(ctx, c.dir, tenant, key)
}
