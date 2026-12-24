package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/blobstore"
	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/ctlq"
)

// Call is a call-log row; the shared definition lives in callrow so the
// gateway's call.answered / call.ended webhooks carry the identical object.
type Call = callrow.Call

type createCallRequest struct {
	// AgentID is the agent's UUID or sip_username (as GET /v1/agents/{id}/token
	// accepts), so a CRM can pass its own user id.
	AgentID string `json:"agent_id"`
	To      string `json:"to"`
	// AgentLabel is the non-PII string shown to the agent for this call (e.g. a
	// ticket/account ref). The agent NEVER receives the dialed number — the
	// backend holds it. Optional; empty ⇒ the agent sees a generic "Incoming call".
	AgentLabel string `json:"agent_label"`
	// CallerID is the number the callee sees, overriding the trunk's own DID —
	// e.g. the support number for a masked callback. Must be one of the tenant's
	// active numbers. Optional; empty ⇒ the trunk's DID.
	CallerID string `json:"caller_id"`
}

// handleCreateCall is the originate surface. The CRM's backend calls this with
// its tenant API key, choosing the agent + destination — the agent's browser
// never sees the dialed number (the SDK cannot originate; see ADR-001). The
// media gateway places the call (signaling/clicktocall.go): it rings the
// agent's widget, which auto-answers (the agent already clicked to call), then
// dials `to` into the same room, so the call is recorded and supervisable like
// any other. The response is the call row, still ringing.
func (s *Server) handleCreateCall(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	var req createCallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.AgentID == "" || req.To == "" {
		writeError(w, http.StatusBadRequest, "agent_id and to are required")
		return
	}
	_, sip, err := s.resolveAgentRef(r.Context(), t.ID, req.AgentID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	callID, code, msg := s.gatewayPlace(r.Context(), t.ID, "/control/call", map[string]string{
		"agent_sip": sip, "to": req.To, "agent_label": req.AgentLabel, "caller_id": req.CallerID,
	})
	if code != 0 {
		writeError(w, code, msg)
		return
	}
	s.writePlacedCall(w, r, t.ID, callID)
}

type connectCallRequest struct {
	AgentNumber  string `json:"agent_number"`
	ClientNumber string `json:"client_number"`
}

// handleConnectCall connects two PSTN numbers over the tenant's trunk: it
// rings agent_number first and, on answer, client_number, both presenting the
// trunk's DID as caller ID (regulatory: you can only present a number you
// own). This is the click-to-call / callback pattern — neither party needs a
// softphone, just a phone that rings. The media gateway places the call
// (signaling/connect.go), so it's recorded and tracked like every other call;
// the response is the call row, still ringing.
//
//	curl -X POST .../v1/calls/connect -H "Authorization: Bearer $KEY" \
//	  -d '{"agent_number":"+919876543210","client_number":"+919812345678"}'
func (s *Server) handleConnectCall(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	var req connectCallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.AgentNumber == "" || req.ClientNumber == "" {
		writeError(w, http.StatusBadRequest, "agent_number and client_number are required")
		return
	}
	callID, code, msg := s.gatewayPlace(r.Context(), t.ID, "/control/connect", req)
	if code != 0 {
		writeError(w, code, msg)
		return
	}
	s.writePlacedCall(w, r, t.ID, callID)
}

// writePlacedCall answers 201 with the call row the gateway just opened.
func (s *Server) writePlacedCall(w http.ResponseWriter, r *http.Request, tenantID, callID uuid.UUID) {
	c, err := callrow.Get(r.Context(), s.db, s.q, tenantID, callID)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "internal error", err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// gatewayPlace asks a gateway to place a call (path on its control handler)
// and returns its call id, or the status + message to answer with. The
// gateway's own 4xx (bad number, no trunk, agent offline) pass through;
// anything else is a 502.
func (s *Server) gatewayPlace(ctx context.Context, tenantID uuid.UUID, path string, req any) (uuid.UUID, int, string) {
	rep, err := s.gatewayPost(ctx, tenantID, path, req)
	if errors.Is(err, errControlRequest) {
		s.log.Error("place call: build gateway request", "err", err)
		return uuid.Nil, http.StatusInternalServerError, "internal error"
	}
	if errors.Is(err, ctlq.ErrFull) {
		// Nothing was queued or dialled, so the caller may simply try again.
		s.log.Warn("place call: every gateway is at its phone limit", "path", path)
		return uuid.Nil, http.StatusServiceUnavailable, "all phone lines are busy, try again"
	}
	if errors.Is(err, ctlq.ErrNoGateway) {
		// Expected while the only gateway restarts or drains: a warning, not
		// an error someone is paged for.
		s.log.Warn("place call: no gateway is taking calls", "path", path)
		return uuid.Nil, http.StatusBadGateway, "media gateway unavailable"
	}
	if err != nil {
		// ctlq.ErrNoReply leaves the outcome unknown (a gateway may have
		// placed it at the last moment), as an HTTP timeout did: still a
		// 502, never a retry.
		s.log.Error("place call: gateway unreachable", "path", path, "err", err)
		return uuid.Nil, http.StatusBadGateway, "media gateway unavailable"
	}
	var out struct {
		CallID uuid.UUID `json:"call_id"`
		Error  string    `json:"error"`
	}
	_ = json.Unmarshal(rep.Body, &out)
	switch {
	case rep.Status == http.StatusCreated && out.CallID != uuid.Nil:
		return out.CallID, 0, ""
	case rep.Status >= 400 && rep.Status < 500 && rep.Status != http.StatusUnauthorized:
		return uuid.Nil, rep.Status, out.Error
	default:
		s.log.Error("place call: gateway refused", "path", path, "status", rep.Status, "error", out.Error)
		return uuid.Nil, http.StatusBadGateway, "call not placed"
	}
}

// errControlRequest wraps a failure to build a control request (our fault, not
// the gateway's).
var errControlRequest = errors.New("build control request")

// controlTimeout bounds every control request (a shorter deadline the caller
// set is kept): the old HTTP client's timeout, so callers wait no longer than
// they did.
const controlTimeout = 10 * time.Second

// gatewayPost sends one control request to the gateways over the control
// queues, authenticated by a fresh control token for the tenant. A request
// that starts a new call goes to whichever gateway has room (Any); a transfer
// is about a call some gateway already holds, so every live gateway is asked
// (All). With no queues (no Redis) it is ctlq.ErrNoGateway.
func (s *Server) gatewayPost(ctx context.Context, tenantID uuid.UUID, path string, req any) (ctlq.Reply, error) {
	all := false
	switch path {
	case "/control/connect", "/control/call", "/control/campaign":
	case "/control/transfer":
		all = true
	default:
		return ctlq.Reply{}, fmt.Errorf("%w: unknown control path %q", errControlRequest, path)
	}
	if s.control == nil {
		return ctlq.Reply{}, ctlq.ErrNoGateway
	}
	tok, err := s.issueControlToken(tenantID)
	if err != nil {
		return ctlq.Reply{}, fmt.Errorf("%w: sign token: %w", errControlRequest, err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return ctlq.Reply{}, fmt.Errorf("%w: %w", errControlRequest, err)
	}
	// Always: the REST routes already carry the 30 s request timeout, which
	// would otherwise let a job wait 29 s and then dial. An earlier deadline
	// (the campaign worker's 3 s) is kept.
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	if all {
		return s.control.All(ctx, path, tok, body)
	}
	return s.control.Any(ctx, path, tok, body)
}

// gatewayControl sends a control request that answers with no body; any
// non-2xx status is an error.
func (s *Server) gatewayControl(ctx context.Context, tenantID uuid.UUID, path string, req any) error {
	rep, err := s.gatewayPost(ctx, tenantID, path, req)
	if err != nil {
		return err
	}
	if rep.Status < 200 || rep.Status >= 300 {
		return fmt.Errorf("gateway %s: status %d", path, rep.Status)
	}
	return nil
}

const (
	callsDefaultLimit = 50
	callsMaxLimit     = 200

	// defaultPageSize / maxPageSize bound the numbered-pagination window shared
	// by every paginated list endpoint (see pageParams).
	defaultPageSize = 25
	maxPageSize     = callsMaxLimit
)

func scanCall(scanner interface{ Scan(...interface{}) error }) (Call, error) {
	return callrow.Scan(scanner)
}

func (s *Server) handleGetCall(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	c, err := callrow.Get(r.Context(), s.db, s.q, t.ID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// callEvent is one row of a call's durable timeline (call_events). Detail is
// type-specific JSON passed through verbatim.
type callEvent struct {
	Type   string          `json:"type"`
	At     time.Time       `json:"at"`
	Detail json.RawMessage `json:"detail"`
}

// handleGetCallEvents returns a call's complete, ordered event timeline — the
// console's per-call history (started → rings/no-answers → answered → transfers →
// ended). Tenant-scoped so one tenant can't read another's history. Returns an
// empty array (not 404) for a call with no recorded events, so the UI renders
// consistently for old calls that predate the timeline.
func (s *Server) handleGetCallEvents(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	rows, err := s.db.Pool.Query(r.Context(), s.q.ListCallEvents, id, t.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	defer rows.Close()
	out := []callEvent{}
	for rows.Next() {
		var e callEvent
		var detail []byte
		if err := rows.Scan(&e.Type, &e.At, &detail); err != nil {
			writeError(w, http.StatusInternalServerError, "scan failed")
			return
		}
		e.Detail = detail
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, out)
}

// recordingMIME maps a recording file extension to its Content-Type. Explicit
// (not mime.TypeByExtension) because the stdlib table lacks ".wav" on some
// platforms. Mirrors the orchestrator's mapping in runner.go.
func recordingMIME(ext string) string {
	switch strings.ToLower(ext) {
	case ".mp4":
		return "video/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".opus", ".ogg":
		return "audio/ogg"
	default:
		return "audio/wav"
	}
}

// handleGetCallRecording streams a call's recording. Tenant-scoped: the
// leg_id lookup is filtered by tenant so one tenant can't fetch another's
// recording. The file is written by FreeSWITCH to the shared recordings mount,
// named by leg_id. 404 if the call isn't ours or the file isn't there yet
// (recording still in progress / never recorded).
func (s *Server) handleGetCallRecording(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	s.serveCallRecording(w, r, t.ID, id)
}

// recordingLink is a pre-signed S3 link to a call's recording.
type recordingLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// handleGetCallRecordingLink returns a fresh pre-signed S3 link to a call's
// recording, valid for the tenant's link expiry, so a CRM can hand a browser a
// playable URL long after the call.recording_ready link expired. A recording
// that isn't in S3 (local disk, not recorded, bucket since cleared) is a 404:
// the client downloads GET /v1/calls/{id}/recording instead.
func (s *Server) handleGetCallRecordingLink(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var leg string
	var s3Key *string
	err = s.db.Pool.QueryRow(r.Context(), s.q.GetCallRecording, id, t.ID).Scan(&leg, &s3Key)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "query failed", err)
		return
	}
	const notInS3 = "recording not in S3 storage; download it from /v1/calls/{id}/recording"
	if s3Key == nil || *s3Key == "" {
		writeError(w, http.StatusNotFound, notInS3)
		return
	}
	store, err := s.blob.For(r.Context(), t.ID.String())
	if err != nil {
		s.log.Error("recording store config unusable", "tenant_id", t.ID, "err", err)
		writeError(w, http.StatusBadGateway, "recording store unavailable")
		return
	}
	if !store.Enabled() {
		writeError(w, http.StatusNotFound, notInS3)
		return
	}
	u, expires, err := store.SignedURL(r.Context(), *s3Key)
	if err != nil {
		s.log.Error("recording link signing failed", "tenant_id", t.ID, "call", id, "err", err)
		writeError(w, http.StatusBadGateway, "recording store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, recordingLink{URL: u, ExpiresAt: expires.UTC()})
}

// serveCallRecording streams the recording of a call already authorized by
// the caller; the lookup is still tenant-filtered.
func (s *Server) serveCallRecording(w http.ResponseWriter, r *http.Request, tenantID, id uuid.UUID) {
	var (
		fsUUID string
		s3Key  *string
	)
	err := s.db.Pool.QueryRow(r.Context(), s.q.GetCallRecording, id, tenantID).Scan(&fsUUID, &s3Key)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}

	// Stored in S3: stream it through (same-origin, header auth — no presign, no
	// CORS, no token in the URL). The tenant's current bucket holds it; a
	// tenant that has since cleared its bucket falls through to the spool (404).
	if s3Key != nil && *s3Key != "" {
		store, err := s.blob.For(r.Context(), tenantID.String())
		if err != nil {
			s.log.Error("recording store config unusable", "tenant_id", tenantID, "err", err)
			writeError(w, http.StatusBadGateway, "recording store unavailable")
			return
		}
		if store.Enabled() {
			s.streamS3Recording(w, r, store, *s3Key)
			return
		}
		s.log.Warn("recording is in S3 but the tenant has no bucket set", "tenant_id", tenantID, "key", *s3Key)
	}

	// Local spool fallback (S3 disabled, or not yet uploaded). The gateway writes
	// <leg_id>.<format> in the tenant's format at the time of the call
	// (internal/callcdr), so look for each; http.ServeFile sets Content-Type.
	for _, format := range append([]string{"mp4"}, recordingFormats...) {
		path := filepath.Join(s.recordingsDir, fsUUID+"."+format)
		if _, err := os.Stat(path); err == nil {
			w.Header().Set("Content-Type", recordingMIME("."+format))
			http.ServeFile(w, r, path)
			return
		}
	}
	writeError(w, http.StatusNotFound, "recording not available")
}

// streamS3Recording copies a recording object from S3 to the client.
//
// The recording routes run under middleware.Timeout(30s), which is meant to
// bound opening the object, not streaming it: a deadline firing mid-copy cut
// the body after the 200 had gone out, and the client saved a truncated file
// as a success. So the object is read on a context that the request deadline
// cancels only until streaming starts; after that only a client disconnect
// cancels it. minio's transport still bounds the dial and response headers.
func (s *Server) streamS3Recording(w http.ResponseWriter, r *http.Request, store *blobstore.Store, key string) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	var streaming atomic.Bool
	stop := context.AfterFunc(r.Context(), func() {
		if !streaming.Load() || !errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			cancel()
		}
	})
	defer stop()

	obj, err := store.Get(ctx, key)
	if err != nil {
		switch {
		case blobstore.IsNotFound(err):
			writeError(w, http.StatusNotFound, "recording not available")
		case errors.Is(r.Context().Err(), context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "recording store timed out")
		default:
			s.log.Error("open recording from s3 failed", "key", key, "err", err)
			writeError(w, http.StatusBadGateway, "recording store unavailable")
		}
		return
	}
	defer obj.Close()
	streaming.Store(true)

	// Content-Type from the stored key's extension (mp3/wav/opus), not a
	// hardcoded WAV — the format is configurable and may differ per object.
	w.Header().Set("Content-Type", recordingMIME(filepath.Ext(key)))
	if _, err := io.Copy(w, obj); err != nil {
		// The 200 and part of the body are already out. Aborting drops the
		// connection without the final chunk, so the client sees a failed
		// download instead of a clean, truncated file.
		panic(http.ErrAbortHandler)
	}
}

// activeCallsList returns in-progress calls (ringing/answered) for a tenant,
// oldest first — the cockpit "Live calls" panel and the SSE snapshot share it.
func (s *Server) activeCallsList(ctx context.Context, tenantID uuid.UUID) ([]Call, error) {
	rows, err := s.db.Pool.Query(ctx, s.q.ListActiveCalls, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Call{}
	for rows.Next() {
		c, err := callrow.ScanActive(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func (s *Server) handleListCalls(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	status := r.URL.Query().Get("status")

	// active=true: the cockpit "Live calls" panel wants only in-progress calls
	// (ended_at IS NULL, ringing/answered), oldest first, unpaginated. Bypasses
	// the page/status machinery below — it's its own bounded query.
	if r.URL.Query().Get("active") == "true" {
		out, err := s.activeCallsList(r.Context(), t.ID)
		if err != nil {
			s.log.Error("list active calls failed", "err", err)
			writeError(w, http.StatusInternalServerError, "query failed")
			return
		}
		writeJSON(w, http.StatusOK, pageEnvelope{Items: out, Total: len(out), Limit: len(out), Offset: 0})
		return
	}

	limit, offset, paged := pageParams(r)
	if !paged {
		// No page param: keep the legacy default volume (first callsDefaultLimit,
		// no offset), still honouring an explicit ?limit (e.g. the dashboard's 8).
		limit = callsDefaultLimit
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > callsMaxLimit {
			limit = callsMaxLimit
		}
		offset = 0
	}

	// One parameterised query pair for every filter combination ('' = off).
	idPrefix, digits := callSearch(r.URL.Query().Get("q"))
	// The same text also searches from_number as typed, ignoring case: a web
	// call has no number there but its client_ref (a CRM id can look like
	// anything) or the visitor's name.
	ref := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	// disposition_id / tag_id narrow to wrapped-up calls; a malformed id matches
	// nothing rather than failing. The queries compare uuids (so the indexes
	// apply), so a malformed id never reaches them.
	dispID, dispOK := uuidFilter(r.URL.Query().Get("disposition_id"))
	tagID, tagOK := uuidFilter(r.URL.Query().Get("tag_id"))
	if !dispOK || !tagOK {
		writeJSON(w, http.StatusOK, pageEnvelope{Items: []Call{}, Total: 0, Limit: limit, Offset: offset})
		return
	}
	countQuery, countArgs := s.q.CountCalls, []interface{}{t.ID, status, idPrefix, digits, dispID, tagID, ref}
	listQuery, listArgs := s.q.ListCalls, []interface{}{t.ID, limit, offset, status, idPrefix, digits, dispID, tagID, ref}

	var total int
	if err := s.db.Pool.QueryRow(r.Context(), countQuery, countArgs...).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, "count failed")
		return
	}

	rows, err := s.db.Pool.Query(r.Context(), listQuery, listArgs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	defer rows.Close()

	out := []Call{}
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "scan failed")
			return
		}
		out = append(out, c)
	}
	rows.Close()
	if err := callrow.FillTags(r.Context(), s.db, s.q, t.ID, out); err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, pageEnvelope{Items: out, Total: total, Limit: limit, Offset: offset})
}

// uuidFilter normalises an optional id filter: "" stays off, a valid uuid is
// returned in canonical form, and false means it is malformed.
func uuidFilter(v string) (string, bool) {
	if v == "" {
		return "", true
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// callSearch splits the call-log search box into phone digits or a call-id
// prefix. Input made only of phone characters (digits, space, + - ( ) .) is a
// number: formatting is stripped and a national leading 0 dropped, so
// "09741…", "+91 97410-…" and "9741…" all match a stored "+91…"/"91…".
// Other input made only of id characters (hex digits, hyphens) is a call id
// (calls.id or the leg id), matched as a prefix so a shortened id works.
// Anything else is neither (a name or client ref, which the handler matches
// as text): picking the hex letters out of "asha" would find every call whose
// id starts with "aa". Digits and hyphens alone, at least as long as a
// UUID's first block, could be either (an id like "15693408-…"), so both are
// returned and a call matching either is found.
func callSearch(q string) (idPrefix, digits string) {
	q = strings.TrimSpace(q)
	if q == "" {
		return "", ""
	}
	if strings.Trim(q, "0123456789 +-().") != "" {
		// Only id characters, so no LIKE wildcards (% _) from the user.
		id := strings.ToLower(q)
		if strings.Trim(id, "0123456789abcdef-") != "" {
			return "", ""
		}
		return id, ""
	}
	var b strings.Builder
	for _, r := range q {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if len(q) >= 8 && strings.Trim(q, "0123456789-") == "" {
		idPrefix = q
	}
	return idPrefix, strings.TrimLeft(b.String(), "0")
}
