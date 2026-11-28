package signaling

import (
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
)

// The same HS256 tokens the api mints (internal/authtoken) authenticate the
// /rtc socket, so no DB lookup is needed: tenant and identity ride in the
// claims. /rtc accepts three of them:
//   - tring.sdk        — an agent (presence + accepting calls); carries sip_user.
//   - tring.supervisor — a console operator joining a live call read/whisper/
//     barge; carries a server-pinned room and a jti burned single-use.
//   - tring.gateway    — a visitor (web caller); carries a server-pinned flow_id,
//     an optional client_ref, and a jti the edge burns single-use (anti-replay).

// principal is the authenticated identity on /rtc — an agent, a visitor, or a
// supervisor.
type principal struct {
	tenant       uuid.UUID
	sip          string // agent: their SIP identity
	isVisitor    bool
	flowID       string    // visitor: the server-pinned IVR flow
	clientRef    string    // visitor: trusted caller ref → CDR
	jti          string    // visitor: single-use id (burned by the edge)
	exp          time.Time // visitor: jti TTL
	isSupervisor bool      // supervisor: joins a live call read/whisper/barge
	room         string    // supervisor: the token-pinned room name (un-namespaced)
	name         string    // supervisor: display name for the agent indicator
	userID       string    // supervisor: the audited console user id (JWT subject)
}

// validatePrincipal accepts an agent, supervisor or visitor token and returns
// a unified principal.
func validatePrincipal(raw string, secret []byte) (*principal, error) {
	if c, err := authtoken.ParseAgent(raw, secret); err == nil {
		return &principal{tenant: c.TenantID, sip: c.SipUsername}, nil
	}
	if c, err := authtoken.ParseSupervisor(raw, secret); err == nil {
		return &principal{tenant: c.TenantID, isSupervisor: true, room: c.Room, name: c.Name, jti: c.ID, userID: c.Subject, exp: c.ExpiresAt.Time}, nil
	}
	c, err := authtoken.ParseGatewayCall(raw, secret)
	if err != nil {
		return nil, err
	}
	return &principal{tenant: c.TenantID, isVisitor: true, flowID: c.FlowID, clientRef: c.ClientRef, jti: c.ID, exp: c.ExpiresAt.Time}, nil
}
