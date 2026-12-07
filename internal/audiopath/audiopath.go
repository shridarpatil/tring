// Package audiopath decides which files a tenant's stored audio references may
// point at. A flow node's audio_file, a team's moh_sound or a campaign's source
// audio is tenant-written text, and the files behind it all sit in one shared
// audio directory, so every place that turns such a reference into a file goes
// through Resolve: the console preview, campaign preparation, flow and team
// saves, and gateway playback.
package audiopath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// TTSDir is the subdirectory of the audio directory holding prompt audio
// synthesized from node text. Files there are named by the sha256 of their
// input, so one tenant sharing another's render reveals nothing it doesn't
// already know. Every tenant may play them.
const TTSDir = "tts"

// ErrForbidden means the reference points outside the tenant's own folder and
// the shared TTS cache, or isn't a file path at all.
var ErrForbidden = errors.New("audio must be one of this tenant's sounds")

// IsStream reports whether ref is a stream URL (local_stream://moh, http://…)
// rather than a file. Hold music may be one; Tring plays it as silence.
func IsStream(ref string) bool { return strings.Contains(ref, "://") }

// Resolve maps ref to its file under dir. ref may be absolute (the stored
// <dir>/<tenant>/<uuid>.ogg) or relative to dir. The result is always inside
// dir ("../" can't climb out) and inside either <dir>/<tenant>/ or <dir>/tts/,
// else ErrForbidden. When the file exists its symlinks are followed and the
// real path must pass the same check, so a link can't point at another
// tenant's file. A missing file is not an error here; opening it is.
func Resolve(dir string, tenant uuid.UUID, ref string) (string, error) {
	if dir == "" || tenant == uuid.Nil || ref == "" || IsStream(ref) {
		return "", ErrForbidden
	}
	rel := filepath.Clean("/" + strings.TrimPrefix(ref, dir))
	if !allowed(rel, tenant) {
		return "", ErrForbidden
	}
	path := filepath.Join(dir, rel)

	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	realRel, err := filepath.Rel(root, real)
	if err != nil || !filepath.IsLocal(realRel) || !allowed("/"+realRel, tenant) {
		return "", ErrForbidden
	}
	return path, nil
}

// Key maps ref to its path relative to dir ("<tenant>/<uuid>.ogg",
// "tts/<hash>.ogg"), the name a sound is stored under (internal/audiostore).
// It applies the same rule as Resolve, ErrForbidden outside the tenant's
// folder and the TTS cache, and touches no file.
func Key(dir string, tenant uuid.UUID, ref string) (string, error) {
	if dir == "" || tenant == uuid.Nil || ref == "" || IsStream(ref) {
		return "", ErrForbidden
	}
	rel := filepath.Clean("/" + strings.TrimPrefix(ref, dir))
	if !allowed(rel, tenant) {
		return "", ErrForbidden
	}
	return strings.TrimPrefix(filepath.ToSlash(rel), "/"), nil
}

// Owner returns the tenant whose folder key sits in, or uuid.Nil for a file in
// the shared TTS cache. Anything else, including a key that isn't a clean
// relative path to a file, is ErrForbidden.
func Owner(key string) (uuid.UUID, error) {
	if key == "" || !filepath.IsLocal(filepath.FromSlash(key)) || filepath.ToSlash(filepath.Clean(filepath.FromSlash(key))) != key {
		return uuid.Nil, ErrForbidden
	}
	top, rest, _ := strings.Cut(key, "/")
	if rest == "" {
		return uuid.Nil, ErrForbidden
	}
	if top == TTSDir {
		return uuid.Nil, nil
	}
	tenant, err := uuid.Parse(top)
	if err != nil || tenant == uuid.Nil || tenant.String() != top {
		return uuid.Nil, ErrForbidden
	}
	return tenant, nil
}

// allowed reports whether rel (a cleaned, "/"-rooted path inside the audio
// directory) sits in the tenant's folder or the TTS cache. A bare folder with
// nothing under it is not a file.
func allowed(rel string, tenant uuid.UUID) bool {
	top, rest, _ := strings.Cut(strings.TrimPrefix(filepath.ToSlash(rel), "/"), "/")
	return rest != "" && (top == tenant.String() || top == TTSDir)
}
