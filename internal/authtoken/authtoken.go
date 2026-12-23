// Package authtoken defines Tring's HS256 JWTs: the audience of each kind of
// token, the claims it carries, and the one validation policy they all share.
// The api role mints most of them and the gateway role validates them, so the
// definitions live here to keep the two from drifting. What a token is allowed
// to do stays with the route that accepts it.
package authtoken

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Issuer is the iss of every Tring token.
const Issuer = "tring"

// Audiences. Each kind of token has its own, so one can never stand in for
// another.
const (
	// AudAgent: an agent's SDK token (presence, accepting calls, /v1/sdk/...).
	AudAgent = "tring.sdk"
	// AudGateway: a visitor's single-use web-call token, pinned to a flow.
	AudGateway = "tring.gateway"
	// AudSupervisor: a console operator's single-use token to join one live
	// call (monitor, whisper, barge), pinned to a room.
	AudSupervisor = "tring.supervisor"
	// AudControl: the api's per-request token on each control job it
	// queues for a gateway. Never handed to a client.
	AudControl = "tring.control"
	// AudConsole: a logged-in console user's session.
	AudConsole = "tring.console"
)

// Agent is carried in an AudAgent token. Subject is the agent's user id;
// tenant and sip_user ride along so neither side needs a lookup to know who
// is acting.
type Agent struct {
	TenantID    uuid.UUID `json:"tenant"`
	SipUsername string    `json:"sip_user"`
	jwt.RegisteredClaims
}

// GatewayCall is carried in an AudGateway token. The flow is pinned server-side
// so a browser can't widen its own routing; ClientRef is set only by the
// trusted API-key mint and lands on the call's CDR. ID (jti) is burned on first
// use.
type GatewayCall struct {
	TenantID  uuid.UUID `json:"tenant"`
	FlowID    string    `json:"flow_id"`
	ClientRef string    `json:"client_ref,omitempty"`
	jwt.RegisteredClaims
}

// Supervisor is carried in an AudSupervisor token. Room is the un-namespaced
// room name (the gateway prefixes the tenant); Name is shown to the supervised
// agent; Subject is the console user, for audit. ID (jti) is burned on first
// use.
type Supervisor struct {
	TenantID uuid.UUID `json:"tenant"`
	Room     string    `json:"room"`
	Name     string    `json:"name"`
	jwt.RegisteredClaims
}

// Control is carried in an AudControl token: just the tenant the request acts
// for.
type Control struct {
	TenantID uuid.UUID `json:"tenant"`
	jwt.RegisteredClaims
}

// Console is carried in an AudConsole token. Subject is the user id.
type Console struct {
	TenantID uuid.UUID `json:"tenant"`
	Email    string    `json:"email"`
	// Role is a UI hint only (which console to render); authorization always
	// reloads the role from the DB.
	Role string `json:"role,omitempty"`
	// Epoch is users.session_epoch at issue time; a credential change bumps
	// the row's epoch, which revokes this token.
	Epoch int `json:"ep"`
	jwt.RegisteredClaims
}

// Registered returns the registered claims for a token of audience aud that
// is valid for ttl from now. subject and id (jti) may be empty.
func Registered(aud, subject, id string, ttl time.Duration) jwt.RegisteredClaims {
	now := time.Now()
	return jwt.RegisteredClaims{
		ID:        id,
		Subject:   subject,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		Issuer:    Issuer,
		Audience:  []string{aud},
	}
}

// Sign signs claims with HS256.
func Sign(secret []byte, claims jwt.Claims) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

// ParseAgent validates an AudAgent token.
func ParseAgent(raw string, secret []byte) (*Agent, error) {
	return parse[Agent](raw, secret, AudAgent)
}

// ParseGatewayCall validates an AudGateway token. Burning its jti is the
// caller's job.
func ParseGatewayCall(raw string, secret []byte) (*GatewayCall, error) {
	return parse[GatewayCall](raw, secret, AudGateway)
}

// ParseSupervisor validates an AudSupervisor token. Burning its jti is the
// caller's job.
func ParseSupervisor(raw string, secret []byte) (*Supervisor, error) {
	return parse[Supervisor](raw, secret, AudSupervisor)
}

// ParseControl validates an AudControl token.
func ParseControl(raw string, secret []byte) (*Control, error) {
	return parse[Control](raw, secret, AudControl)
}

// ParseConsole validates an AudConsole token. Revocation (session_epoch) is
// checked by the caller against the DB.
func ParseConsole(raw string, secret []byte) (*Console, error) {
	return parse[Console](raw, secret, AudConsole)
}

// parse is the one validation policy: HS256 only (no alg confusion), our
// issuer, exactly the expected audience, and an exp that must be present and
// in the future. Every token Tring mints carries an exp, so one without is
// forged or foreign.
func parse[T any, PT interface {
	*T
	jwt.Claims
}](raw string, secret []byte, aud string) (*T, error) {
	c := PT(new(T))
	_, err := jwt.ParseWithClaims(raw, c, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return secret, nil
	},
		jwt.WithIssuer(Issuer),
		jwt.WithAudience(aud),
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, err
	}
	return (*T)(c), nil
}
