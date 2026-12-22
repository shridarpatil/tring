package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/dial"
	"github.com/shridarpatil/tring/internal/events"
	"github.com/shridarpatil/tring/internal/flowstore"
	"github.com/shridarpatil/tring/internal/presence"
)

// Ensure pgx errors are reachable in PATCH endpoints below.
var _ = errors.Is

// ---- Tenants ------------------------------------------------------------

func (s *Server) handleGetMyTenant(w http.ResponseWriter, r *http.Request) {
	// Copy the auth-resolved tenant and enrich with the settings not carried in
	// the auth context (hold music, record toggle) so the Settings page sees the
	// current selection.
	t := *tenantFromCtx(r.Context())
	_ = s.db.Pool.QueryRow(r.Context(), s.q.GetTenantSettings, t.ID).Scan(&t.HoldMusic, &t.RecordCalls, &t.MaxCallSeconds, &t.TransferFailedMessage, &t.RecordingSampleRate, &t.RecordingFormat,
		&t.MaskNumbersAgents, &t.MaskNumbersManagers, &t.MaskNumbersSupervisors, &t.TransferTimeoutSeconds,
		&t.WrapUpSeconds, &t.RequireDisposition)
	writeJSON(w, http.StatusOK, t)
}

// ---- Agents -------------------------------------------------------------

type Agent struct {
	ID          uuid.UUID `json:"id"`
	TenantID    uuid.UUID `json:"tenant_id"`
	SipUsername string    `json:"sip_username"`
	DisplayName string    `json:"display_name,omitempty"`
	// AvailableForCalls is the backend-managed availability (the integrator's
	// Away/Break button). Separate from connection presence: the orchestrator
	// rings an agent only when they're BOTH connected AND available_for_calls.
	AvailableForCalls bool      `json:"available_for_calls"`
	CreatedAt         time.Time `json:"created_at"`
	// Role is admin | supervisor | agent (the unified users table).
	Role string `json:"role"`
	// Status is the agent's live EFFECTIVE state, populated on list responses.
	// It combines Redis presence with available_for_calls: "on_call" (busy),
	// "away" (connected but marked unavailable), "online" (connected and
	// available), or "offline". Legacy SIP transport reports "online"/"offline"
	// from registration, or "unknown" if FreeSWITCH couldn't be reached.
	Status string `json:"status,omitempty"`
	// IdleSince is when an "online" agent last became free (call ended,
	// connected, or back from Away) — the dashboard's idle timer. Gateway
	// transport only; absent when unknown or the agent isn't idle.
	IdleSince *time.Time `json:"idle_since,omitempty"`
}

type createAgentRequest struct {
	SipUsername string `json:"sip_username"`
	DisplayName string `json:"display_name"`
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	var req createAgentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.SipUsername == "" {
		writeError(w, http.StatusBadRequest, "sip_username required")
		return
	}
	if !validSipUsername(req.SipUsername) {
		writeError(w, http.StatusBadRequest, "sip_username may only contain letters, digits and . _ @ + - (max 64)")
		return
	}

	var a Agent
	err := s.db.Pool.QueryRow(r.Context(), s.q.CreateAgent,
		t.ID, req.SipUsername, req.DisplayName).Scan(
		&a.ID, &a.TenantID, &a.SipUsername, &a.DisplayName, &a.AvailableForCalls, &a.CreatedAt, &a.Role,
	)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "sip_username already exists for this tenant")
			return
		}
		writeError(w, http.StatusInternalServerError, "create agent failed")
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

// agentsList returns a tenant's agents enriched with live presence status. The
// list endpoint and the SSE snapshot share it.
func (s *Server) agentsList(ctx context.Context, t *Tenant) ([]Agent, error) {
	agents, err := s.loadAgents(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	s.fillAgentStatus(ctx, t, agents)
	return agents, nil
}

// loadAgents reads a tenant's agents from the DB, without presence.
func (s *Server) loadAgents(ctx context.Context, tenantID uuid.UUID) ([]Agent, error) {
	rows, err := s.db.Pool.Query(ctx, s.q.ListAgents, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	agents := []Agent{}
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.TenantID, &a.SipUsername, &a.DisplayName, &a.AvailableForCalls, &a.CreatedAt, &a.Role); err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

// fillAgentStatus sets each agent's live Status (and IdleSince) from presence.
// Without Redis there is no presence, so status is "unknown" rather than a
// misleading "offline". Presence costs a lookup per agent, so callers pass
// only the agents they will show.
func (s *Server) fillAgentStatus(ctx context.Context, t *Tenant, agents []Agent) {
	if s.presence.Enabled() {
		for i := range agents {
			st := s.presence.Status(ctx, t.ID.String(), agents[i].SipUsername)
			if st == presence.StatusOnline && !agents[i].AvailableForCalls {
				st = "away"
			}
			agents[i].Status = st
			if st == presence.StatusOnline {
				if ts, ok := s.presence.FreedAt(ctx, t.ID.String(), agents[i].SipUsername); ok {
					agents[i].IdleSince = &ts
				}
			}
		}
	} else {
		for i := range agents {
			agents[i].Status = "unknown"
		}
	}
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	agents, err := s.agentsList(r.Context(), t)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, agents)
}

// resolveAgentRef resolves an agent path param that may be EITHER a UUID or a
// sip_username, so integrators can key agents by their own CRM user id (set as
// the sip_username) and skip a list→id lookup. Returns the agent's UUID id and
// sip_username; pgx.ErrNoRows when no agent matches (callers map it to 404).
func (s *Server) resolveAgentRef(ctx context.Context, tenantID uuid.UUID, ref string) (uuid.UUID, string, error) {
	if id, err := uuid.Parse(ref); err == nil {
		var sip string
		if err := s.db.Pool.QueryRow(ctx, s.q.GetAgentSipUsername, id, tenantID).Scan(&sip); err != nil {
			return uuid.Nil, "", err
		}
		return id, sip, nil
	}
	// Not a UUID → treat the param as a sip_username.
	var id uuid.UUID
	var label string
	if err := s.db.Pool.QueryRow(ctx, s.q.GetAgentBySIP, tenantID, ref).Scan(&id, &label); err != nil {
		return uuid.Nil, "", err
	}
	return id, ref, nil
}

func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, _, err := s.resolveAgentRef(r.Context(), t.ID, pathParam(r, "id"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	var a Agent
	err = s.db.Pool.QueryRow(r.Context(), s.q.GetAgent,
		id, t.ID).Scan(&a.ID, &a.TenantID, &a.SipUsername, &a.DisplayName, &a.AvailableForCalls, &a.CreatedAt, &a.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// setAgentAvailabilityRequest is the body of POST /v1/agents/{id}/availability.
type setAgentAvailabilityRequest struct {
	Available bool `json:"available"`
}

// handleSetAgentAvailability flips an agent's available_for_calls (the
// integrator's Away/Break toggle, driven from THEIR backend with the tenant
// API key). Unavailable agents stay connected but the orchestrator stops
// ringing them. Emits an agent.status webhook so the CRM can track the change.
func (s *Server) handleSetAgentAvailability(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	// {id} accepts the agent UUID or its sip_username (= the integrator's CRM
	// user id), so the Away/Break toggle can be driven by that id directly.
	id, _, err := s.resolveAgentRef(r.Context(), t.ID, pathParam(r, "id"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	var req setAgentAvailabilityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	a, err := s.applyAgentAvailability(r.Context(), t.ID, id, req.Available)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "update failed")
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// applyAgentAvailability persists the flag, refreshes the gateway's cached copy
// and publishes agent.status; shared by the backend and /v1/me endpoints.
//
// Back from Away, a free agent's idle clock restarts here, where both the old
// and the new flag are known. The order matters: the cached flag first (every
// ring reads it), then the stamp, then the push, so the gateway reads the new
// stamp when it republishes the agent as online.
func (s *Server) applyAgentAvailability(ctx context.Context, tenantID, agentID uuid.UUID, available bool) (Agent, error) {
	var a Agent
	var was bool
	err := s.db.Pool.QueryRow(ctx, s.q.SetAgentAvailability, available, agentID, tenantID).Scan(
		&a.ID, &a.TenantID, &a.SipUsername, &a.DisplayName, &a.AvailableForCalls, &a.CreatedAt, &a.Role, &was,
	)
	if err != nil {
		return Agent{}, err
	}
	tenant := tenantID.String()
	// Overwrite the gateway's cached flag so rings and a reconnecting agent
	// read the new one (a write, not a delete: see presence.FillAvailability).
	s.presence.SetAvailability(ctx, tenant, a.SipUsername, a.AvailableForCalls)
	// A busy agent's clock starts when their call (or wrap-up) ends, which the
	// gateway stamps then.
	if !was && a.AvailableForCalls && s.presence.Enabled() {
		free, ok := s.presence.Ringable(ctx, tenant, []string{a.SipUsername})
		switch {
		case !ok:
			// The idle clock keeps its old stamp; the dashboard's idle time for
			// this agent is off until their next call ends.
			s.log.Warn("agent back from away: presence unreadable, idle clock not restarted", "tenant", tenant, "agent_id", a.ID)
		case free[a.SipUsername]:
			s.presence.MarkFreed(ctx, tenant, a.SipUsername)
		}
	}
	s.events.Publish(ctx, tenant, events.TypeAgentStatus, map[string]any{
		"agent_id":            a.ID,
		"sip_username":        a.SipUsername,
		"available_for_calls": a.AvailableForCalls,
	})
	return a, nil
}

// ---- Numbers ------------------------------------------------------------

type Number struct {
	ID       uuid.UUID  `json:"id"`
	TenantID uuid.UUID  `json:"tenant_id"`
	E164     string     `json:"e164"`
	Type     string     `json:"type"`
	TrunkID  *uuid.UUID `json:"trunk_id"`
	// FlowID points at the IVR flow run for inbound calls to this DID
	// (orchestrator's outbound-ESL listener looks it up on each call).
	// nil = no IVR — calls fall through to the default dialplan.
	FlowID        *uuid.UUID `json:"flow_id"`
	ProviderDIDID string     `json:"provider_did_id,omitempty"`
	Priority      int        `json:"priority"`
	Active        bool       `json:"active"`
	CreatedAt     time.Time  `json:"created_at"`
}

type createNumberRequest struct {
	E164          string     `json:"e164"`
	Type          string     `json:"type"`
	TrunkID       *uuid.UUID `json:"trunk_id"`
	FlowID        *uuid.UUID `json:"flow_id"`
	ProviderDIDID string     `json:"provider_did_id"`
	Priority      *int       `json:"priority,omitempty"`
}

func (s *Server) handleCreateNumber(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	var req createNumberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.E164 == "" || req.Type == "" {
		writeError(w, http.StatusBadRequest, "e164 and type are required")
		return
	}
	if !validNumberFields(w, req.E164, req.Type) {
		return
	}
	// Outbound numbers MUST reference a trunk so the call has somewhere
	// to land. Inbound/masking numbers can exist without one (the trunk
	// is implicit — whoever sent the inbound INVITE).
	if req.Type == "outbound" && req.TrunkID == nil {
		writeError(w, http.StatusBadRequest, "trunk_id is required for outbound numbers")
		return
	}

	if !s.checkNumberRefs(w, r, t.ID, req.TrunkID, req.FlowID) {
		return
	}
	if req.Type == "inbound" && !s.inboundFree(w, r, t.ID, req.E164) {
		return
	}

	priority := 100
	if req.Priority != nil {
		priority = *req.Priority
	}

	var n Number
	err := s.db.Pool.QueryRow(r.Context(), s.q.CreateNumber,
		t.ID, req.E164, req.Type, req.TrunkID, req.FlowID, req.ProviderDIDID, priority).Scan(
		&n.ID, &n.TenantID, &n.E164, &n.Type, &n.TrunkID, &n.FlowID, &n.ProviderDIDID, &n.Priority, &n.Active, &n.CreatedAt,
	)
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, "number already registered for this tenant")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "create number failed", err)
		return
	}
	writeJSON(w, http.StatusCreated, n)
}

// checkNumberRefs confirms the trunk and flow a number points at (either may be
// nil) belong to the caller's tenant. The foreign keys only prove the rows
// exist, so without this a tenant could route its number through another
// tenant's trunk or flow by UUID. Writes a 400/500 and returns false on failure.
func (s *Server) checkNumberRefs(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, trunkID, flowID *uuid.UUID) bool {
	refs := []struct {
		id    *uuid.UUID
		query string
		msg   string
	}{
		{trunkID, s.q.TenantOwnsTrunk, "trunk not found in this tenant"},
		{flowID, s.q.TenantOwnsFlow, "flow not found in this tenant"},
	}
	for _, ref := range refs {
		if ref.id == nil {
			continue
		}
		var owned bool
		if err := s.db.Pool.QueryRow(r.Context(), ref.query, *ref.id, tenantID).Scan(&owned); err != nil {
			writeError(w, http.StatusInternalServerError, "lookup failed")
			return false
		}
		if !owned {
			writeError(w, http.StatusBadRequest, ref.msg)
			return false
		}
	}
	return true
}

// validNumberFields checks an e164/type pair for create or edit. Writes a 400
// and returns false on failure.
func validNumberFields(w http.ResponseWriter, e164, typ string) bool {
	if !dial.IsNumber(e164) {
		writeError(w, http.StatusBadRequest, "e164 must be digits with an optional leading + (3-15 digits)")
		return false
	}
	switch typ {
	case "inbound", "outbound", "masking":
		return true
	}
	writeError(w, http.StatusBadRequest, "type must be inbound|outbound|masking")
	return false
}

// inboundFree confirms no other tenant receives on e164. Inbound routing is by
// DID alone, so a DID another tenant already receives on can't be claimed here
// (it would take over their calls). Writes a 409/500 and returns false on failure.
func (s *Server) inboundFree(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, e164 string) bool {
	var held bool
	if err := s.db.Pool.QueryRow(r.Context(), s.q.InboundHeldElsewhere, e164, tenantID).Scan(&held); err != nil {
		writeError(w, http.StatusInternalServerError, "lookup failed")
		return false
	}
	if held {
		writeError(w, http.StatusConflict, "number is already in use")
		return false
	}
	return true
}

type patchNumberRequest struct {
	Priority *int  `json:"priority,omitempty"`
	Active   *bool `json:"active,omitempty"`
	// FlowID is a tri-state: absent = no change, present-non-nil = set,
	// present-and-null can't be expressed by *uuid.UUID alone, so we
	// also carry a `clear_flow` flag for the explicit-unassign case.
	FlowID    *uuid.UUID `json:"flow_id,omitempty"`
	ClearFlow bool       `json:"clear_flow,omitempty"`
	// E164, Type and TrunkID correct a number registered wrong. nil = no change.
	E164    *string    `json:"e164,omitempty"`
	Type    *string    `json:"type,omitempty"`
	TrunkID *uuid.UUID `json:"trunk_id,omitempty"`
}

// handlePatchNumber edits a number: priority / active flag / flow, and the
// e164, type and trunk it was registered with. Flipping `active` turns a
// trunk on or off without deleting the row (preserves the DID allocation
// record for audit). Operators driving `manual` strategy use this to switch
// primary; failover/round_robin tenants use it to quarantine a misbehaving
// trunk.
//
// Every edit is validated against the number's resulting state with the same
// rules as create (format, outbound needs a trunk, trunk/flow in this tenant,
// inbound DID not held by another tenant).
//
// Guardrail: deactivating the *last* active outbound trunk — or turning it
// into a non-outbound number — would leave the tenant with zero usable
// trunks and silently break every outbound call. We reject that with 409.
// Operators must register a replacement first, or accept that no calls will
// work and explicitly DELETE the number instead.
func (s *Server) handlePatchNumber(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var req patchNumberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Priority == nil && req.Active == nil && req.FlowID == nil && !req.ClearFlow &&
		req.E164 == nil && req.Type == nil && req.TrunkID == nil {
		writeError(w, http.StatusBadRequest, "at least one of priority, active, flow_id, clear_flow, e164, type, or trunk_id is required")
		return
	}

	var (
		cur       Number
		curActive bool
	)
	err = s.db.Pool.QueryRow(r.Context(), s.q.GetNumberForUpdate, id, t.ID).
		Scan(&cur.E164, &cur.Type, &curActive, &cur.TrunkID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "number not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "lookup failed", err)
		return
	}

	// The number as it will be after this edit.
	e164, typ, trunkID, active := cur.E164, cur.Type, cur.TrunkID, curActive
	if req.E164 != nil {
		e164 = *req.E164
	}
	if req.Type != nil {
		typ = *req.Type
	}
	if req.TrunkID != nil {
		trunkID = req.TrunkID
	}
	if req.Active != nil {
		active = *req.Active
	}

	if !validNumberFields(w, e164, typ) {
		return
	}
	// Only when the type is being set: an outbound row can already lack a
	// trunk (deleting a trunk nulls it), and that mustn't block other edits.
	if req.Type != nil && typ == "outbound" && trunkID == nil {
		writeError(w, http.StatusBadRequest, "trunk_id is required for outbound numbers")
		return
	}
	if !s.checkNumberRefs(w, r, t.ID, req.TrunkID, req.FlowID) {
		return
	}
	if typ == "inbound" && (req.E164 != nil || req.Type != nil) && !s.inboundFree(w, r, t.ID, e164) {
		return
	}

	// Skip the last-trunk check for inbound / masking numbers (they don't
	// carry outbound caller-ID and have different invariants).
	if cur.Type == "outbound" && curActive && (typ != "outbound" || !active) {
		var otherActive int
		err = s.db.Pool.QueryRow(r.Context(), s.q.CountOtherActiveOutbound,
			t.ID, id).Scan(&otherActive)
		if err != nil {
			s.writeServerError(w, r, http.StatusInternalServerError, "lookup failed", err)
			return
		}
		if otherActive == 0 {
			writeError(w, http.StatusConflict,
				"cannot remove the last active outbound trunk for this tenant; "+
					"register another outbound number first")
			return
		}
	}

	// flow_id update semantics:
	//   clear_flow=true   → SET flow_id = NULL  (unassign)
	//   flow_id present   → SET flow_id = req.FlowID
	//   neither           → keep existing
	var n Number
	err = s.db.Pool.QueryRow(r.Context(), s.q.UpdateNumber,
		req.Priority, req.Active, req.ClearFlow, req.FlowID, id, t.ID,
		req.E164, req.Type, req.TrunkID).Scan(
		&n.ID, &n.TenantID, &n.E164, &n.Type, &n.TrunkID, &n.FlowID, &n.ProviderDIDID, &n.Priority, &n.Active, &n.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "number not found")
		return
	}
	if isUniqueViolation(err) {
		writeError(w, http.StatusConflict, "number already registered for this tenant")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "update failed", err)
		return
	}
	s.invalidateDIDs(r.Context(), cur.E164, n.E164) // old + new, in case e164 changed
	writeJSON(w, http.StatusOK, n)
}

// invalidateDIDs drops the gateway's cached inbound routes (flowstore) for
// e164s so a number edit takes effect on the next call instead of after the
// TTL. Best-effort.
func (s *Server) invalidateDIDs(ctx context.Context, e164s ...string) {
	for _, e := range e164s {
		if err := s.cache.Delete(ctx, flowstore.DIDCacheKey(e)); err != nil {
			s.log.Warn("DID cache invalidate failed", "e164", e, "err", err)
		}
	}
}

// handleDeleteNumber removes a number outright. Unlike deactivating, this is
// allowed for the last active outbound number: it is the explicit "I accept
// outbound calls stop working" path the PATCH guardrail points operators to.
func (s *Server) handleDeleteNumber(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var e164 string
	err = s.db.Pool.QueryRow(r.Context(), s.q.DeleteNumber, id, t.ID).Scan(&e164)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "number not found")
		return
	}
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "delete failed", err)
		return
	}
	s.invalidateDIDs(r.Context(), e164)
	w.WriteHeader(http.StatusNoContent)
}

type patchTenantRequest struct {
	OutboundStrategy *string  `json:"outbound_strategy,omitempty"`
	FailoverCauses   []string `json:"failover_causes,omitempty"`
	// HoldMusic: an audio asset's file_path to use as system hold music, or "" to
	// clear (revert to the built-in default). nil = leave unchanged.
	HoldMusic *string `json:"hold_music,omitempty"`
	// RecordCalls toggles call recording. nil = leave unchanged.
	RecordCalls *bool `json:"record_calls,omitempty"`
	// MaxCallSeconds caps call duration (and sets the TURN credential lifetime).
	// nil = leave unchanged.
	MaxCallSeconds *int `json:"max_call_seconds,omitempty"`
	// TransferFailedMessage sets the blind-transfer no-answer copy. nil = unchanged.
	TransferFailedMessage *string `json:"transfer_failed_message,omitempty"`
	// TransferTimeoutSeconds sets how long a transfer rings before the call
	// goes back to the transferring agent. nil = unchanged.
	TransferTimeoutSeconds *int `json:"transfer_timeout_seconds,omitempty"`
	// RecordingSampleRate sets the recording's sample rate in Hz (one of
	// recordingSampleRates). nil = unchanged.
	RecordingSampleRate *int `json:"recording_sample_rate,omitempty"`
	// RecordingFormat sets the recording format (one of recordingFormats).
	// nil = unchanged.
	RecordingFormat *string `json:"recording_format,omitempty"`
	// MaskNumbers* toggle masking client numbers per role. nil = unchanged.
	MaskNumbersAgents      *bool `json:"mask_numbers_agents,omitempty"`
	MaskNumbersManagers    *bool `json:"mask_numbers_managers,omitempty"`
	MaskNumbersSupervisors *bool `json:"mask_numbers_supervisors,omitempty"`
	// WrapUpSeconds / RequireDisposition: tenant default for calls without a
	// team. nil = unchanged.
	WrapUpSeconds      *int  `json:"wrap_up_seconds,omitempty"`
	RequireDisposition *bool `json:"require_disposition,omitempty"`
}

// recordingSampleRates are the rates libopus can encode at (the recording is
// Ogg/Opus); the tenants table CHECK constraint holds the same list.
var recordingSampleRates = []int{8000, 12000, 16000, 24000, 48000}

// recordingFormats mirrors record.Formats (the gateway's encoder), kept here so
// the api binary doesn't pull in the media plane; the tenants table CHECK
// constraint holds the same list.
var recordingFormats = []string{"ogg", "mp3", "wav"}

// handlePatchMyTenant updates tenant-level settings. Today: outbound
// trunk strategy and the cause list that triggers fail-over.
func (s *Server) handlePatchMyTenant(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	var req patchTenantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.OutboundStrategy == nil && req.FailoverCauses == nil && req.HoldMusic == nil && req.RecordCalls == nil && req.MaxCallSeconds == nil && req.TransferFailedMessage == nil && req.RecordingSampleRate == nil && req.RecordingFormat == nil &&
		req.MaskNumbersAgents == nil && req.MaskNumbersManagers == nil && req.MaskNumbersSupervisors == nil && req.TransferTimeoutSeconds == nil &&
		req.WrapUpSeconds == nil && req.RequireDisposition == nil {
		writeError(w, http.StatusBadRequest, "at least one of outbound_strategy, failover_causes, hold_music, record_calls, max_call_seconds, transfer_failed_message, transfer_timeout_seconds, recording_sample_rate, recording_format, mask_numbers_*, wrap_up_seconds or require_disposition is required")
		return
	}
	if !validWrapUpSeconds(req.WrapUpSeconds) {
		writeError(w, http.StatusBadRequest, "wrap_up_seconds must be 0-600")
		return
	}
	if req.RecordingSampleRate != nil && !slices.Contains(recordingSampleRates, *req.RecordingSampleRate) {
		writeError(w, http.StatusBadRequest, "recording_sample_rate must be one of 8000, 12000, 16000, 24000, 48000")
		return
	}
	if req.RecordingFormat != nil && !slices.Contains(recordingFormats, *req.RecordingFormat) {
		writeError(w, http.StatusBadRequest, "recording_format must be one of ogg, mp3, wav")
		return
	}
	if req.TransferTimeoutSeconds != nil && (*req.TransferTimeoutSeconds < 5 || *req.TransferTimeoutSeconds > 600) {
		writeError(w, http.StatusBadRequest, "transfer_timeout_seconds must be between 5 and 600")
		return
	}
	if req.MaxCallSeconds != nil && (*req.MaxCallSeconds < 60 || *req.MaxCallSeconds > 86400) {
		writeError(w, http.StatusBadRequest, "max_call_seconds must be between 60 and 86400 (1 min–24 h)")
		return
	}
	if req.OutboundStrategy != nil {
		switch *req.OutboundStrategy {
		case "failover", "round_robin", "manual", "load_based":
		default:
			writeError(w, http.StatusBadRequest, "outbound_strategy must be failover|round_robin|manual|load_based")
			return
		}
	}
	if err := validFailoverCauses(req.FailoverCauses); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var causes interface{}
	if req.FailoverCauses != nil {
		causes = req.FailoverCauses
	}
	// hold_music goes to FreeSWITCH verbatim, so it must be the built-in
	// default or one of this tenant's own uploaded sounds.
	if req.HoldMusic != nil && *req.HoldMusic != "" && *req.HoldMusic != defaultMOH {
		var owned bool
		if err := s.db.Pool.QueryRow(r.Context(), s.q.TenantOwnsAudioPath, t.ID, *req.HoldMusic).Scan(&owned); err != nil {
			writeError(w, http.StatusInternalServerError, "hold_music lookup failed")
			return
		}
		if !owned {
			writeError(w, http.StatusBadRequest, "hold_music must be one of this tenant's uploaded sounds")
			return
		}
	}

	// Pre-render the no-answer message to Opus so the gateway plays it as a file
	// (same pipeline as flow prompts). Best-effort: on any failure store "" audio
	// → the gateway degrades to silent-then-hangup, exactly like a silent text node.
	// nil message = leave audio unchanged; any SET message re-derives the audio
	// (synth when possible, else "") so a stale synthesized prompt never plays.
	var xferAudio *string
	if req.TransferFailedMessage != nil {
		msg := strings.TrimSpace(*req.TransferFailedMessage)
		if msg == "" {
			empty := ""
			xferAudio = &empty
		} else if s.tts != nil && s.tts.Enabled() {
			if fp, err := s.synthFlowText(r.Context(), msg); err != nil {
				s.log.Warn("tts: transfer message synth failed; message will be silent", "err", err)
				empty := ""
				xferAudio = &empty
			} else {
				xferAudio = &fp
			}
		} else {
			// Message set but TTS unavailable: clear any prior synthesized audio so
			// an edited message never plays a stale prompt (degrades to silent).
			empty := ""
			xferAudio = &empty
		}
	}

	var out Tenant
	err := s.db.Pool.QueryRow(r.Context(), s.q.UpdateTenant,
		req.OutboundStrategy, causes, t.ID, req.HoldMusic, req.RecordCalls, req.MaxCallSeconds,
		req.TransferFailedMessage, xferAudio, req.RecordingSampleRate, req.RecordingFormat,
		req.MaskNumbersAgents, req.MaskNumbersManagers, req.MaskNumbersSupervisors, req.TransferTimeoutSeconds, req.WrapUpSeconds, req.RequireDisposition).
		Scan(&out.ID, &out.Name, &out.OutboundStrategy, &out.FailoverCauses, &out.HoldMusic, &out.RecordCalls, &out.MaxCallSeconds, &out.TransferFailedMessage, &out.RecordingSampleRate, &out.RecordingFormat,
			&out.MaskNumbersAgents, &out.MaskNumbersManagers, &out.MaskNumbersSupervisors, &out.TransferTimeoutSeconds,
			&out.WrapUpSeconds, &out.RequireDisposition)
	if err != nil {
		s.writeServerError(w, r, http.StatusInternalServerError, "update failed", err)
		return
	}
	// Drop the gateway's cached tenant settings (recording; hold music + transfer
	// prompt; number masking) so the change applies to the next call instead of
	// after the TTL. Best-effort.
	for _, key := range []string{callrow.RecordingCacheKey(t.ID), flowstore.TenantAudioCacheKey(t.ID), flowstore.MaskCacheKey(t.ID)} {
		if err := s.cache.Delete(r.Context(), key); err != nil {
			s.log.Warn("tenant settings cache invalidate failed", "key", key, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListNumbers(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	rows, err := s.db.Pool.Query(r.Context(), s.q.ListNumbers, t.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	defer rows.Close()

	numbers := []Number{}
	for rows.Next() {
		var n Number
		if err := rows.Scan(&n.ID, &n.TenantID, &n.E164, &n.Type, &n.TrunkID, &n.FlowID, &n.ProviderDIDID, &n.Priority, &n.Active, &n.CreatedAt); err != nil {
			writeError(w, http.StatusInternalServerError, "scan failed")
			return
		}
		numbers = append(numbers, n)
	}
	writeJSON(w, http.StatusOK, numbers)
}
