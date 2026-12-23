package agentsock

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/authtoken"
)

// The refusals a `register` gets once its socket is upgraded, as an /rtc
// `error` message before the close. They stand for the statuses the gateway
// refused the handshake with before the api served register (401, 503): the
// SDK's presence socket treats every close alike and reconnects with backoff,
// minting a fresh token each time (sdk/js/src/rtc.ts RtcAgent).
const (
	// ReasonNotAgent: the token is a visitor's (a supervisor's never reaches
	// here: the relay sends it to its room's gateway).
	ReasonNotAgent = "visitor token cannot register as agent"
	// ReasonNotRegister: the first message is not a register.
	ReasonNotRegister = "expected join or register"
	// ReasonAgentGone: the token's user no longer exists, or the SIP username
	// now names someone else (was HTTP 401).
	ReasonAgentGone = "agent not available"
	// ReasonLookupFailed: the directory could not be read; the agent is
	// refused, not let in unchecked, and comes back on the SDK's retry (was
	// HTTP 503).
	ReasonLookupFailed = "agent lookup failed, retry"
)

// RegistrarConfig wires a Registrar.
type RegistrarConfig struct {
	// Holder serves the sockets; its Directory is what a register is checked
	// against (nil: not checked, for tests).
	Holder *Holder
	// JWTSecret verifies the agent's token.
	JWTSecret []byte
	// DevTokens accepts the dev-token mint's agent tokens (rtc_dev_tokens),
	// which name no user, without the directory check, as the gateway does.
	DevTokens bool
	Logger    *slog.Logger
}

// Registrar turns a `register` read from an /rtc socket into a presence
// socket on its Holder: the api's rtcrelay.PresenceHandler.
type Registrar struct {
	cfg RegistrarConfig
	log *slog.Logger
}

// NewRegistrar builds a Registrar.
func NewRegistrar(cfg RegistrarConfig) *Registrar {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Registrar{cfg: cfg, log: cfg.Logger.With("component", "agentsock")}
}

// ServePresence takes over an upgraded /rtc socket whose first message,
// first, was read by the caller: it checks the token is an agent's and that
// the agent is still in the directory, then serves the socket until it
// closes. A refusal is an /rtc error message and a close. token is never
// logged.
func (r *Registrar) ServePresence(nc net.Conn, _ *http.Request, token string, first []byte) {
	refuse := func(reason string) {
		_ = NewConn(nc).Send(wire.Msg{Type: wire.MsgError, Reason: reason})
		_ = nc.Close()
	}
	claims, err := authtoken.ParseAgent(token, r.cfg.JWTSecret)
	if err != nil {
		refuse(ReasonNotAgent)
		return
	}
	var m wire.Msg
	if json.Unmarshal(first, &m) != nil || m.Type != wire.MsgRegister {
		refuse(ReasonNotRegister)
		return
	}
	userID := claims.Subject
	if dir := r.cfg.Holder.cfg.Directory; dir != nil && !r.cfg.DevTokens {
		ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
		id, err := dir.AgentID(ctx, claims.TenantID, claims.SipUsername)
		cancel()
		if err != nil {
			r.log.Warn("register: agent lookup failed", "tenant", claims.TenantID, "sip", claims.SipUsername, "err", err)
			refuse(ReasonLookupFailed)
			return
		}
		if id == uuid.Nil || id.String() != userID {
			r.log.Info("register: agent not in the directory", "tenant", claims.TenantID, "sip", claims.SipUsername)
			refuse(ReasonAgentGone)
			return
		}
	}
	if r.cfg.DevTokens {
		userID = "" // dev tokens are not rechecked either
	}
	r.cfg.Holder.Serve(nc, claims.TenantID, claims.SipUsername, userID, m.Standby)
}
