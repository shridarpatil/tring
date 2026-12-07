package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/audiopath"
	"github.com/shridarpatil/tring/internal/audiostore"
)

// ---- Audio library ------------------------------------------------------
//
// A tenant uploads WAV/MP3 once and reuses a file anywhere a sound plays —
// IVR greeting/menu/gather/hangup prompts and queue hold music. The API writes
// the bytes into a shared dir FreeSWITCH bind-mounts (s.audioDir); file_path is
// the playback path stored on the asset and used as the value in a flow
// node's audio_file / tenants.hold_music. Mirrors the dynamic-gateway pattern
// (internal/freeswitch/dynamic_gateway.go).

// maxAudioBytes caps an upload so a huge file can't exhaust disk/memory.
const maxAudioBytes = 10 << 20 // 10 MiB

// audioInputExts are the upload formats we accept. We transcode to Opus-Ogg on
// upload (transcodeToOpusOgg) because the pion media plane plays Opus-in-Ogg
// only — so an uploaded prompt works on BOTH the web plane and FreeSWITCH.
var audioInputExts = map[string]bool{".wav": true, ".mp3": true, ".ogg": true, ".m4a": true}

// holdFadeSeconds is the fade-in/out applied on transcode. An uploaded asset can
// be a tenant's hold music, which the pion plane LOOPS — and a raw clip's ends
// don't meet, so every loop seam (plus Opus encoder pre-roll/flush padding)
// clicks. Fading both ends to silence makes any clip loop seamlessly. At 30ms
// it's imperceptible on one-shot prompts (which already have edge silence).
const holdFadeSeconds = "0.03"

// transcodeToOpusOgg converts any accepted upload to 48 kHz mono Opus-in-Ogg via
// ffmpeg — the format the pion prompt player decodes. Returns ErrNoFFmpeg if
// ffmpeg isn't installed, so the caller can fall back to storing the original.
func transcodeToOpusOgg(ctx context.Context, src, dst string) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return errNoFFmpeg
	}
	// Fade both ends via the duration-independent double-reverse idiom (afade
	// needs a start time for fade-out; areverse avoids probing the length). The
	// clips are short and size-capped, so buffering for areverse is fine.
	fade := "afade=t=in:st=0:d=" + holdFadeSeconds +
		",areverse,afade=t=in:st=0:d=" + holdFadeSeconds + ",areverse"
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-i", src,
		"-af", fade, "-ac", "1", "-ar", "48000", "-c:a", "libopus", dst)
	cmd.Env = []string{} // decodes an uploaded file: keep the api's secrets out of a decoder exploit
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg transcode: %w: %s", err, b)
	}
	return nil
}

var errNoFFmpeg = errors.New("ffmpeg not found")

// isOggOpus reports whether the file's first Ogg page holds an OpusHead packet,
// i.e. the stream is Opus rather than another codec in the same container
// (Vorbis starts "\x01vorbis"). Page layout: 27-byte header whose last byte is
// the segment count, then the segment table, then the first packet.
func isOggOpus(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 27+255+8)
	n, _ := io.ReadFull(f, b)
	b = b[:n]
	if len(b) < 27 || string(b[:4]) != "OggS" {
		return false
	}
	off := 27 + int(b[26])
	return len(b) >= off+8 && string(b[off:off+8]) == "OpusHead"
}

type Audio struct {
	ID        uuid.UUID `json:"id"`
	TenantID  uuid.UUID `json:"tenant_id"`
	Name      string    `json:"name"`
	FilePath  string    `json:"file_path"`
	Format    string    `json:"format"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// diskPathFor maps an asset's playback file_path to where the API reads it on
// disk. The playback path and the disk path are the same dir (audio_dir) — the
// gateway plays prompts from the same shared mount the API writes them to — so
// this is identity; kept as a seam in case the two ever diverge again.
func (s *Server) diskPathFor(filePath string) string {
	rel := strings.TrimPrefix(filePath, s.audioDir)
	return filepath.Join(s.audioDir, rel)
}

// storeSound saves a sound the api has just written under audioDir to the
// database, which is where gateways read sounds from. A sound that isn't
// stored can't be played, so callers treat an error as a failed save.
func (s *Server) storeSound(ctx context.Context, absPath string) error {
	if s.sounds == nil {
		return nil
	}
	return s.sounds.Put(ctx, s.audioDir, absPath)
}

// restoreSound puts a sound back under audioDir from the database when its
// file is not there, so the folder is only a local copy: the api can preview
// and re-encode a sound on a box that never held the file, or after the folder
// was emptied. Best-effort; the caller's own open reports a sound that is
// really gone.
func (s *Server) restoreSound(ctx context.Context, tenant uuid.UUID, absPath string) {
	if s.sounds == nil {
		return
	}
	if _, err := os.Stat(absPath); err == nil {
		return
	}
	key, err := audiopath.Key(s.audioDir, tenant, absPath)
	if err != nil {
		return
	}
	if _, err := s.sounds.Fetch(ctx, s.audioDir, tenant, key); err != nil && !errors.Is(err, audiostore.ErrNotFound) {
		s.log.Warn("audio: sound not restored from the database", "file", key, "err", err)
	}
}

// dropSound removes a sound's stored copy. Best-effort: a row left behind is
// never referenced again.
func (s *Server) dropSound(ctx context.Context, absPath string) {
	if s.sounds == nil {
		return
	}
	if err := s.sounds.Delete(ctx, s.audioDir, absPath); err != nil {
		s.log.Warn("audio: stored copy not removed", "file", absPath, "err", err)
	}
}

// BackfillSounds copies the sounds that were in audioDir before the database
// held them, once per install (audiostore.Backfill). The api calls it at
// start, in the background.
func (s *Server) BackfillSounds(ctx context.Context) {
	if s.sounds == nil || s.audioDir == "" {
		return
	}
	added, ran, err := s.sounds.Backfill(ctx, s.audioDir)
	switch {
	case err != nil && ctx.Err() == nil:
		s.log.Error("audio: copying existing sounds to the database failed; gateways can't play the ones not copied. It is retried on the next start", "copied", added, "err", err)
	case ran && err == nil:
		s.log.Info("audio: existing sounds copied to the database", "copied", added)
	}
}

func (s *Server) handleUploadAudio(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	if s.audioDir == "" {
		writeError(w, http.StatusServiceUnavailable, "audio uploads are not configured")
		return
	}
	// Cap the whole request so a giant upload can't exhaust memory/disk; the
	// envelope allowance covers the multipart framing around the file itself.
	r.Body = http.MaxBytesReader(w, r.Body, maxAudioBytes+1<<20)
	if err := r.ParseMultipartForm(maxAudioBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid upload or file too large (max 10MB)")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "file is required")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	if !audioInputExts[ext] {
		writeError(w, http.StatusBadRequest, "only .wav, .mp3, .ogg, .m4a files are supported")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = strings.TrimSuffix(hdr.Filename, ext)
	}
	if name == "" {
		name = "audio"
	}

	// uuid filename → no path traversal, no collisions. file_path uses the
	// FS-visible prefix; the bytes go to the matching spot under audioDir.
	fileID := uuid.New()
	tenantDir := filepath.Join(s.audioDir, t.ID.String())
	if err := os.MkdirAll(tenantDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	diskPath := filepath.Join(tenantDir, fileID.String()+ext)
	dst, err := os.Create(diskPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "write failed")
		return
	}
	written, copyErr := io.Copy(dst, io.LimitReader(file, maxAudioBytes+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil || written > maxAudioBytes {
		_ = os.Remove(diskPath)
		writeError(w, http.StatusBadRequest, "upload failed or exceeds 10MB")
		return
	}

	// Transcode to Opus-Ogg so the prompt plays on the pion web plane (it decodes
	// Opus only). Replaces the original on success; if ffmpeg is absent we keep
	// the original (works for FreeSWITCH, just not the web plane).
	// An .ogg is only already playable when it carries Opus: Ogg is just the
	// container, and Ogg/Vorbis stored as-is reached callers through the Opus
	// player as noise. So it's sniffed and transcoded like any other format.
	storedExt, format := ext, strings.TrimPrefix(ext, ".")
	if ext != ".ogg" || !isOggOpus(diskPath) {
		oggPath := filepath.Join(tenantDir, fileID.String()+".ogg")
		// A temp name: for an .ogg upload the source already sits at oggPath.
		tmpPath := filepath.Join(tenantDir, fileID.String()+".tmp.ogg")
		terr := transcodeToOpusOgg(r.Context(), diskPath, tmpPath)
		if terr == nil {
			terr = os.Rename(tmpPath, oggPath)
		}
		switch {
		case terr == nil:
			if diskPath != oggPath {
				_ = os.Remove(diskPath)
			}
			diskPath, storedExt, format = oggPath, ".ogg", "ogg"
			if fi, statErr := os.Stat(oggPath); statErr == nil {
				written = fi.Size()
			}
		case ext == ".ogg":
			// Unlike WAV/MP3, a non-Opus Ogg kept as-is would be fed to the
			// Opus player (the .ogg name says it's ready), so refuse it.
			_ = os.Remove(tmpPath)
			_ = os.Remove(diskPath)
			s.log.Warn("audio: non-Opus Ogg could not be transcoded", "file", hdr.Filename, "err", terr)
			writeError(w, http.StatusUnprocessableEntity, "this .ogg is not Opus (e.g. Vorbis) and could not be converted; upload Ogg/Opus, WAV or MP3")
			return
		case errors.Is(terr, errNoFFmpeg):
			s.log.Warn("audio: ffmpeg not found — stored as-is; won't play on the web plane", "file", hdr.Filename)
		default:
			_ = os.Remove(tmpPath)
			s.log.Warn("audio: transcode failed — stored original", "err", terr)
		}
	} else {
		format = "ogg"
	}
	filePath := s.audioDir + "/" + t.ID.String() + "/" + fileID.String() + storedExt

	// Stored before the library row exists: a sound listed in the console is
	// one gateways can play.
	if err := s.storeSound(r.Context(), diskPath); err != nil {
		_ = os.Remove(diskPath)
		s.writeServerError(w, r, http.StatusInternalServerError, "save failed", err)
		return
	}

	var a Audio
	err = s.db.Pool.QueryRow(r.Context(), s.q.CreateAudio,
		t.ID, name, filePath, format, written).Scan(
		&a.ID, &a.TenantID, &a.Name, &a.FilePath, &a.Format, &a.SizeBytes, &a.CreatedAt)
	if isUniqueViolation(err) {
		s.dropSound(r.Context(), diskPath)
		_ = os.Remove(diskPath)
		writeError(w, http.StatusConflict, "a sound with this name already exists")
		return
	}
	if err != nil {
		s.dropSound(r.Context(), diskPath)
		_ = os.Remove(diskPath)
		writeError(w, http.StatusInternalServerError, "save failed")
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (s *Server) handleListAudio(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	rows, err := s.db.Pool.Query(r.Context(), s.q.ListAudio, t.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	defer rows.Close()
	out := []Audio{}
	for rows.Next() {
		var a Audio
		if err := rows.Scan(&a.ID, &a.TenantID, &a.Name, &a.FilePath, &a.Format, &a.SizeBytes, &a.CreatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "scan failed")
			return
		}
		out = append(out, a)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetAudioFile streams the raw bytes back so the console can preview/play
// the sound. http.ServeFile sets the content type and supports range requests.
func (s *Server) handleGetAudioFile(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadAudio(w, r)
	if !ok {
		return
	}
	disk := s.diskPathFor(a.FilePath)
	s.restoreSound(r.Context(), a.TenantID, disk)
	http.ServeFile(w, r, disk)
}

// handlePreviewAudio streams a sound by its stored file_path (the value held in a
// flow node's audio_file / a tenant's hold_music) so the console can play it —
// including TTS-rendered prompts that aren't sound-library assets. Only the
// tenant's own sounds and the shared TTS cache resolve (audiopath.Resolve);
// stream URLs and anything else are rejected.
func (s *Server) handlePreviewAudio(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	disk, err := audiopath.Resolve(s.audioDir, t.ID, r.URL.Query().Get("path"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "not a previewable sound path")
		return
	}
	s.restoreSound(r.Context(), t.ID, disk)
	if fi, err := os.Stat(disk); err != nil || fi.IsDir() {
		writeError(w, http.StatusNotFound, "sound not found")
		return
	}
	http.ServeFile(w, r, disk)
}

func (s *Server) handleDeleteAudio(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadAudio(w, r)
	if !ok {
		return
	}
	if _, err := s.db.Pool.Exec(r.Context(), s.q.DeleteAudio, a.ID, a.TenantID); err != nil {
		writeError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	s.dropSound(r.Context(), s.diskPathFor(a.FilePath))
	_ = os.Remove(s.diskPathFor(a.FilePath)) // best-effort; the row is the source of truth
	w.WriteHeader(http.StatusNoContent)
}

// loadAudio fetches the tenant's asset named in the {id} path param, writing a
// 400/404 and returning ok=false on a bad id / miss.
func (s *Server) loadAudio(w http.ResponseWriter, r *http.Request) (Audio, bool) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return Audio{}, false
	}
	var a Audio
	err = s.db.Pool.QueryRow(r.Context(), s.q.GetAudio, id, t.ID).Scan(
		&a.ID, &a.TenantID, &a.Name, &a.FilePath, &a.Format, &a.SizeBytes, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "sound not found")
		return Audio{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return Audio{}, false
	}
	return a, true
}
