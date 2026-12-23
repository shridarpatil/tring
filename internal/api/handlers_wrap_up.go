package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/webhook"
	"github.com/shridarpatil/tring/internal/wrapup"
)

// Webhooks delivers registered webhooks; *webhook.Notifier implements it.
type Webhooks interface {
	Send(tenantID, webhookID uuid.UUID, eventType string, data interface{})
}

const (
	maxWrapUpNotes = 2000
	maxWrapUpTags  = 10
)

// wrapUpOptions is what the agent's wrap-up form offers: live labels only.
type wrapUpOptions struct {
	Dispositions []wrapUpOption `json:"dispositions"`
	Tags         []wrapUpOption `json:"tags"`
}

type wrapUpOption struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// handleWrapUpOptions is GET /v1/sdk/wrap-up-options?call_id=: the active
// dispositions and tags the agent's wrap-up of that call may use — shared ones
// plus those of the call's wrap-up team (the admin lists need a full-scope
// key). 404 unless this agent is the one wrapping the call up.
func (s *Server) handleWrapUpOptions(w http.ResponseWriter, r *http.Request) {
	claims := agentFromCtx(r.Context())
	if claims == nil {
		writeError(w, http.StatusUnauthorized, "no agent")
		return
	}
	agentID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "bad agent id")
		return
	}
	callID, err := uuid.Parse(r.URL.Query().Get("call_id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "call_id required")
		return
	}
	st, err := s.wrapUpState(r.Context(), s.db.Pool, claims.TenantID, callID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (st.owner == nil || *st.owner != agentID)) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	out := wrapUpOptions{Dispositions: []wrapUpOption{}, Tags: []wrapUpOption{}}
	for _, l := range []struct {
		query string
		into  *[]wrapUpOption
	}{{s.q.ListWrapUpDispositions, &out.Dispositions}, {s.q.ListWrapUpCallTags, &out.Tags}} {
		rows, err := s.db.Pool.Query(r.Context(), l.query, claims.TenantID, st.team)
		if err != nil {
			s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
			return
		}
		for rows.Next() {
			var o wrapUpOption
			if err := rows.Scan(&o.ID, &o.Name); err != nil {
				rows.Close()
				s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
				return
			}
			*l.into = append(*l.into, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// wrapUpInput is a validated disposition + notes + tag set.
type wrapUpInput struct {
	disposition *uuid.UUID
	notes       *string
	tags        []uuid.UUID // de-duplicated
}

// checkWrapUpInput enforces the size limits; the id checks need the database
// (checkWrapUpIDs). It returns the message to answer 400 with, or "".
func checkWrapUpInput(in *wrapUpInput) string {
	if in.notes != nil && utf8.RuneCountInString(*in.notes) > maxWrapUpNotes {
		return "notes too long (max 2000 characters)"
	}
	seen := make(map[uuid.UUID]bool, len(in.tags))
	uniq := in.tags[:0:0]
	for _, id := range in.tags {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	in.tags = uniq
	if len(in.tags) > maxWrapUpTags {
		return "too many tags (max 10)"
	}
	return ""
}

// wrapUpState is a call's wrap-up row as get-call-wrap-up-state reads it.
type wrapUpState struct {
	owner         *uuid.UUID // agent wrapping the call up
	require       bool       // disposition mandatory
	wrapped, open bool       // already closed; save window still open
	team          string     // wrap-up team, "" = none (shared labels only)
}

func (s *Server) wrapUpState(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenantID, callID uuid.UUID) (wrapUpState, error) {
	var st wrapUpState
	err := db.QueryRow(ctx, s.q.GetCallWrapUpState, tenantID, callID).Scan(&st.owner, &st.require, &st.wrapped, &st.open, &st.team)
	return st, err
}

// checkWrapUpIDs confirms the disposition and every tag are live rows of the
// tenant allowed for the call's wrap-up team (shared, or limited to team; ""
// = shared only). call_tag_links has no tenant-composite FK, so this is the
// only thing keeping another tenant's tag off a call: it MUST run before any
// insert.
func (s *Server) checkWrapUpIDs(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, team string, in wrapUpInput) (bool, error) {
	if in.disposition != nil {
		var n int
		if err := tx.QueryRow(ctx, s.q.CountActiveDispositionsIn, tenantID, []uuid.UUID{*in.disposition}, team).Scan(&n); err != nil {
			return false, err
		}
		if n != 1 {
			return false, nil
		}
	}
	if len(in.tags) > 0 {
		var n int
		if err := tx.QueryRow(ctx, s.q.CountActiveTagsIn, tenantID, in.tags, team).Scan(&n); err != nil {
			return false, err
		}
		if n != len(in.tags) {
			return false, nil
		}
	}
	return true, nil
}

// replaceTagLinks sets the call's tag set to tags.
func (s *Server) replaceTagLinks(ctx context.Context, tx pgx.Tx, tenantID, callID uuid.UUID, tags []uuid.UUID) error {
	if _, err := tx.Exec(ctx, s.q.DeleteCallTagLinks, tenantID, callID); err != nil {
		return err
	}
	for _, id := range tags {
		if _, err := tx.Exec(ctx, s.q.InsertCallTagLink, tenantID, callID, id); err != nil {
			return err
		}
	}
	return nil
}

// afterCommit is the context for a wrap-up's post-commit side effects: the
// request's values without its cancellation, bounded on its own.
func afterCommit(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
}

// emitWrapUp sends call.wrapped_up to the webhook the flow picked, when there
// is one. Called only after the wrap-up was committed: a save, a patch, or the
// sweep's timeout (StartWrapUpSweeper).
func (s *Server) emitWrapUp(ctx context.Context, tenantID, callID uuid.UUID, hookID *uuid.UUID) {
	if s.hooks == nil || hookID == nil || *hookID == uuid.Nil {
		return
	}
	c, err := callrow.Get(ctx, s.db, s.q, tenantID, callID)
	if err != nil {
		s.log.Warn("wrap-up webhook payload lookup failed", "call", callID, "err", err)
		return
	}
	s.hooks.Send(tenantID, *hookID, webhook.EventCallWrappedUp, callrow.Payload(c))
}

type saveWrapUpRequest struct {
	CallID      uuid.UUID   `json:"call_id"`
	Disposition *uuid.UUID  `json:"disposition_id"`
	Notes       *string     `json:"notes"`
	TagIDs      []uuid.UUID `json:"tag_ids"`
}

// handleSaveWrapUp is POST /v1/sdk/calls/wrap-up: the wrapping agent's one-shot
// save. The outcome is committed first; the save closed the row, so this api
// then ends the agent's wrap-up itself (wrapup.Ender: their fact, the
// dashboard, their form), best-effort: a failure there never fails the save,
// and the fact lapses by its TTL.
func (s *Server) handleSaveWrapUp(w http.ResponseWriter, r *http.Request) {
	claims := agentFromCtx(r.Context())
	if claims == nil {
		writeError(w, http.StatusUnauthorized, "no agent")
		return
	}
	agentID, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "bad agent id")
		return
	}
	var req saveWrapUpRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CallID == uuid.Nil {
		writeError(w, http.StatusBadRequest, "call_id required")
		return
	}
	in := wrapUpInput{disposition: req.Disposition, notes: req.Notes, tags: req.TagIDs}
	if msg := checkWrapUpInput(&in); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	ctx, tenantID := r.Context(), claims.TenantID

	st, err := s.wrapUpState(ctx, s.db.Pool, tenantID, req.CallID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (st.owner == nil || *st.owner != agentID)) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if st.wrapped || !st.open {
		writeError(w, http.StatusConflict, "wrap-up already closed")
		return
	}
	if st.require && in.disposition == nil {
		writeError(w, http.StatusBadRequest, "disposition required")
		return
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	ok, err := s.checkWrapUpIDs(ctx, tx, tenantID, st.team, in)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown or archived disposition or tag")
		return
	}
	var hookID *uuid.UUID
	err = tx.QueryRow(ctx, s.q.SaveCallWrapUp, tenantID, req.CallID, in.disposition, in.notes, agentID).Scan(&hookID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Closed (timer, another save) between the state read and the write.
		writeError(w, http.StatusConflict, "wrap-up already closed")
		return
	}
	if err == nil {
		err = s.replaceTagLinks(ctx, tx, tenantID, req.CallID, in.tags)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}

	// Committed: the side effects must run even if the client goes away now
	// (an agent page navigating after Done cancels the request) — a lost end
	// keeps the agent unringable until the wrap-up fact lapses.
	ctx, cancel := afterCommit(r)
	defer cancel()
	s.emitWrapUp(ctx, tenantID, req.CallID, hookID)
	// This save won the row: End frees the agent even if their fact is gone.
	s.wrapUps.End(ctx, tenantID, claims.SipUsername, req.CallID.String(), wrapup.Ending{Won: true})
	c, err := callrow.Get(ctx, s.db, s.q, tenantID, req.CallID)
	if err != nil {
		s.log.Warn("wrap-up saved; call row read for the response failed", "call", req.CallID, "err", err)
		writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// handlePatchWrapUp is PATCH /v1/calls/{id}/wrap-up: a CRM or admin edits a
// call's outcome at any time, including after the wrap-up window closed. Fields
// present replace, absent fields stay; tag_ids replaces the whole set. It never
// touches the wrap-up state, so a timed-out call stays "timeout".
func (s *Server) handlePatchWrapUp(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	callID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	// RawMessage tells an absent field from an explicit null (which clears).
	var req struct {
		Disposition json.RawMessage `json:"disposition_id"`
		Notes       json.RawMessage `json:"notes"`
		TagIDs      json.RawMessage `json:"tag_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctx := r.Context()
	// Only fields the request sets are written (the query's set flags); nothing
	// is read first, so a save that commits meanwhile is never overwritten.
	var in wrapUpInput
	setDisp, setNotes, setTags := req.Disposition != nil, req.Notes != nil, req.TagIDs != nil
	if setDisp {
		if err := json.Unmarshal(req.Disposition, &in.disposition); err != nil {
			writeError(w, http.StatusBadRequest, "invalid disposition_id")
			return
		}
	}
	if setNotes {
		if err := json.Unmarshal(req.Notes, &in.notes); err != nil {
			writeError(w, http.StatusBadRequest, "invalid notes")
			return
		}
	}
	if setTags {
		if err := json.Unmarshal(req.TagIDs, &in.tags); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tag_ids")
			return
		}
	}
	if msg := checkWrapUpInput(&in); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	// The labels must suit the call's wrap-up team, so read it first.
	st, err := s.wrapUpState(ctx, tx, t.ID, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	ok, err := s.checkWrapUpIDs(ctx, tx, t.ID, st.team, in)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown or archived disposition or tag")
		return
	}
	var hookID *uuid.UUID
	err = tx.QueryRow(ctx, s.q.PatchCallWrapUp, t.ID, callID, in.disposition, in.notes, setDisp, setNotes).Scan(&hookID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err == nil && setTags {
		err = s.replaceTagLinks(ctx, tx, t.ID, callID, in.tags)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	ctx, cancel := afterCommit(r)
	defer cancel()
	s.emitWrapUp(ctx, t.ID, callID, hookID)
	c, err := callrow.Get(ctx, s.db, s.q, t.ID, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "call not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// StartWrapUpSweeper is called once by the api role and returns when ctx
// ends: it closes wrap-ups whose deadline passed, as timed out, sending each
// one's call.wrapped_up and ending it for the agent (internal/wrapup). Every
// api instance may run it: each row is closed by one of them.
func (s *Server) StartWrapUpSweeper(ctx context.Context) {
	sw := &wrapup.Sweeper{
		Ender: s.wrapUps, DB: s.db.Pool, Query: s.q.TimeoutDueWrapUps,
		Emit: s.emitWrapUp, Logger: s.log,
	}
	sw.Run(ctx)
}
