package api

import (
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
)

// The token kinds, their claims and the validation policy live in
// internal/authtoken (shared with the gateway); these methods bind them to the
// server's secret.

// IssueGatewayCallToken mints a short-lived token a visitor's browser presents
// to the media gateway. flowID is required (the call is hard-pinned to it);
// clientRef is empty for anonymous callers and a verified id for the trusted
// mint. The unique jti lets the gateway enforce single use, so a captured
// token can't be replayed within its TTL.
func (s *Server) IssueGatewayCallToken(tenantID uuid.UUID, flowID, clientRef string, ttl time.Duration) (string, time.Time, error) {
	c := authtoken.GatewayCall{TenantID: tenantID, FlowID: flowID, ClientRef: clientRef,
		RegisteredClaims: authtoken.Registered(authtoken.AudGateway, tenantID.String(), uuid.NewString(), ttl)}
	return s.sign(c, c.ExpiresAt.Time)
}

// IssueSupervisorToken mints a short-lived, single-use token a console
// supervisor's browser presents to the media gateway to join a specific live
// room. userID becomes the JWT subject (audit); ttl should be short (~2m).
func (s *Server) IssueSupervisorToken(tenantID uuid.UUID, roomName, userID, name string, ttl time.Duration) (string, time.Time, error) {
	c := authtoken.Supervisor{TenantID: tenantID, Room: roomName, Name: name,
		RegisteredClaims: authtoken.Registered(authtoken.AudSupervisor, userID, uuid.NewString(), ttl)}
	return s.sign(c, c.ExpiresAt.Time)
}

// issueControlToken mints the token for one control call to the gateway.
func (s *Server) issueControlToken(tenantID uuid.UUID) (string, error) {
	return authtoken.Sign(s.jwtSecret, authtoken.Control{TenantID: tenantID,
		RegisteredClaims: authtoken.Registered(authtoken.AudControl, "", "", 30*time.Second)})
}

// IssueAgentToken mints an agent's SDK token; the subject is the agent id.
func (s *Server) IssueAgentToken(agentID, tenantID uuid.UUID, sipUser string, ttl time.Duration) (string, time.Time, error) {
	c := authtoken.Agent{TenantID: tenantID, SipUsername: sipUser,
		RegisteredClaims: authtoken.Registered(authtoken.AudAgent, agentID.String(), "", ttl)}
	return s.sign(c, c.ExpiresAt.Time)
}

// ParseAgentToken validates an agent's SDK token.
func (s *Server) ParseAgentToken(raw string) (*authtoken.Agent, error) {
	return authtoken.ParseAgent(raw, s.jwtSecret)
}

// IssueConsoleToken signs a console session token. Exported so tests can mint
// authenticated requests without going through /v1/console/login.
func (s *Server) IssueConsoleToken(userID, tenantID uuid.UUID, email, role string, epoch int, ttl time.Duration) (string, time.Time, error) {
	c := authtoken.Console{TenantID: tenantID, Email: email, Role: role, Epoch: epoch,
		RegisteredClaims: authtoken.Registered(authtoken.AudConsole, userID.String(), "", ttl)}
	return s.sign(c, c.ExpiresAt.Time)
}

// parseConsoleToken validates a console session token. The caller checks its
// epoch against the DB (loadPrincipal).
func (s *Server) parseConsoleToken(raw string) (*authtoken.Console, error) {
	return authtoken.ParseConsole(raw, s.jwtSecret)
}

func (s *Server) sign(c jwt.Claims, exp time.Time) (string, time.Time, error) {
	signed, err := authtoken.Sign(s.jwtSecret, c)
	if err != nil {
		return "", time.Time{}, err
	}
	return signed, exp, nil
}
