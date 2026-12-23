// Package rtcrelay lets the api serve the /rtc WebSocket: an agent's presence
// socket stays in the api, and every call socket is relayed to the gateway
// process that holds its call room.
//
// The relay reads exactly one message, the socket's first, to learn where the
// socket belongs: a supervisor goes to the gateway holding the room pinned in
// its token, a join to the gateway holding the joined room, and a register is
// handed to the api's own presence handler (Config.Presence). Anything else is
// answered here with an /rtc error and closed. A relayed socket's first
// message is replayed to the gateway, and from then on bytes are copied both
// ways without being parsed.
//
// For a relayed socket the gateway owns every check: it re-validates the
// token, looks the agent up, burns single-use tokens, checks invites and
// refuses while draining. The relay checks only the token's signature, to
// learn the tenant and to refuse junk before upgrading, and dials only
// addresses inside gateway_cidrs. A register's checks are the presence
// handler's.
package rtcrelay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gobwas/ws"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
	"github.com/shridarpatil/tring/internal/authtoken"
)

const (
	// firstWait bounds how long an upgraded socket may stay silent before its
	// first message, so a silent authenticated socket can't pin a goroutine.
	firstWait = 10 * time.Second
	// maxFirstBytes caps the first message; join and register are small.
	maxFirstBytes = 16 << 10
	// dialTimeout bounds finding the gateway, dialing it, its handshake and
	// replaying the first message, each.
	dialTimeout = 5 * time.Second
	// closeWait bounds writing the 1013 close frame to a browser.
	closeWait = time.Second
	// writeWait bounds each write to the browser once relaying. A browser that
	// keeps its socket open but stops reading would otherwise pin the pair
	// forever; on the direct path the gateway's own send deadline cut it, but
	// through the relay the gateway only sees the api's buffers.
	writeWait = 30 * time.Second
	// maxRoomBytes caps the room name the relay looks up: it becomes a Redis
	// key. A longer name is refused here.
	maxRoomBytes = 256
	// statusTryAgainLater is the WebSocket close code 1013, which gobwas does
	// not name: the SDK reconnects on it.
	statusTryAgainLater ws.StatusCode = 1013
)

// Locator answers which gateway a call socket goes to. Addresses are
// host:port.
type Locator interface {
	// Room returns the gateway holding room, named as the gateway names it:
	// "<tenant uuid>/<room>".
	Room(ctx context.Context, room string) (addr string, err error)
}

// PresenceHandler serves agents' presence sockets in this process.
type PresenceHandler interface {
	// ServePresence takes over an upgraded socket whose first frame was a
	// register. token is the bearer token the request carried.
	ServePresence(nc net.Conn, r *http.Request, token string, first []byte)
}

// Reasons the relay answers a socket with itself, as an /rtc error message
// before closing it.
const (
	// ReasonNoPresence: a register reached a relay with no presence handler
	// (an api without Redis and without a gateway in its process: no gateway
	// could ring the agent).
	ReasonNoPresence = "register is not served here"
	// ReasonUnknownFirst: the first message is neither a join nor a register.
	ReasonUnknownFirst = "expected join or register"
	// ReasonNoRoom: a join without a room.
	ReasonNoRoom = "room required"
	// ReasonRoomTooLong: a join whose room name is over maxRoomBytes.
	ReasonRoomTooLong = "room name too long"
)

// Config is what a Relay needs.
type Config struct {
	// JWTSecret verifies the socket's token, as the gateway does.
	JWTSecret []byte
	// Locator picks the gateway for each call socket.
	Locator Locator
	// Presence serves the sockets whose first message is a register. nil:
	// a register is answered with an error and closed.
	Presence PresenceHandler
	// Allow is gateway_cidrs: the only addresses dialed, checked on the IP
	// actually connected to so a poisoned locator entry or DNS name cannot
	// point the relay elsewhere.
	Allow []netip.Prefix
	// Logger receives one line per failed relay (Info when the gateway
	// refused the socket, Warn otherwise) and one Info per ended one. Nil
	// discards.
	Logger *slog.Logger
}

// Relay serves /rtc by relaying each socket to a gateway.
type Relay struct {
	cfg Config
	log *slog.Logger
	// firstWait and writeWait are the constants; fields so tests can shorten
	// them.
	firstWait time.Duration
	writeWait time.Duration

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{} // both ends of every socket being relayed
}

// New returns a Relay for cfg.
func New(cfg Config) *Relay {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Relay{
		cfg:       cfg,
		log:       log,
		firstWait: firstWait,
		writeWait: writeWait,
		conns:     make(map[net.Conn]struct{}),
	}
}

// Close closes every relayed socket; ServeHTTP refuses with 503 afterwards.
func (r *Relay) Close() {
	r.mu.Lock()
	r.closed = true
	conns := r.conns
	r.conns = make(map[net.Conn]struct{})
	r.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
}

// track registers c for Close. It reports false once the relay is closed; the
// caller must then close c itself.
func (r *Relay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *Relay) untrack(c net.Conn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *Relay) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// identity is what the relay learns from a token: just enough to route.
type identity struct {
	tenant  string
	supRoom string // set only for a supervisor: the token-pinned room
}

// parseToken tries the token kinds in the gateway's order (agent, supervisor,
// visitor) so both agree on what a token is.
func (r *Relay) parseToken(raw string) (identity, bool) {
	if c, err := authtoken.ParseAgent(raw, r.cfg.JWTSecret); err == nil {
		return identity{tenant: c.TenantID.String()}, true
	}
	if c, err := authtoken.ParseSupervisor(raw, r.cfg.JWTSecret); err == nil {
		return identity{tenant: c.TenantID.String(), supRoom: c.Room}, true
	}
	if c, err := authtoken.ParseGatewayCall(raw, r.cfg.JWTSecret); err == nil {
		return identity{tenant: c.TenantID.String()}, true
	}
	return identity{}, false
}

// ServeHTTP relays one /rtc socket to its gateway.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.isClosed() {
		http.Error(w, `{"error":"shutting down"}`, http.StatusServiceUnavailable)
		return
	}
	raw := ""
	if h := req.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		raw = strings.TrimPrefix(h, "Bearer ")
	}
	if raw == "" {
		raw = req.URL.Query().Get("token")
	}
	id, ok := r.parseToken(raw)
	if !ok {
		// The gateway's exact reply, so the SDK sees no difference.
		http.Error(w, `{"error":"invalid or missing token"}`, http.StatusUnauthorized)
		return
	}

	browser, rw, _, err := ws.UpgradeHTTP(req, w)
	if err != nil {
		// UpgradeHTTP has already answered. The error names the handshake
		// fault, never the URL.
		r.log.Debug("rtc relay: upgrade failed", "tenant", id.tenant, "err", err)
		return
	}
	if !r.track(browser) {
		_ = browser.Close()
		return
	}
	defer func() {
		r.untrack(browser)
		_ = browser.Close()
	}()
	// A client may not send frames before it has our 101, so anything already
	// buffered is a misbehaving client; reading from the conn alone (below)
	// would silently drop it.
	if rw.Reader.Buffered() > 0 {
		return
	}

	_ = browser.SetReadDeadline(time.Now().Add(r.firstWait))
	first, err := readFirst(browser)
	if err != nil {
		return
	}
	_ = browser.SetDeadline(time.Time{})

	kind, room := route(id, first)
	switch kind {
	case kindRegister:
		if r.cfg.Presence == nil {
			r.refuse(browser, ReasonNoPresence)
			return
		}
		// The presence handler runs the socket from here until it closes; it
		// stays tracked, so Close closes it too.
		r.cfg.Presence.ServePresence(browser, req, raw, first)
		return
	case kindUnknown:
		r.refuse(browser, ReasonUnknownFirst)
		return
	case kindNoRoom:
		r.refuse(browser, ReasonNoRoom)
		return
	case kindRoomTooLong:
		r.refuse(browser, ReasonRoomTooLong)
		return
	}
	gw, addr, err := r.connect(req, raw, room, first, browser)
	if err != nil {
		r.logFailure(id.tenant, kind, addr, err)
		_ = browser.SetWriteDeadline(time.Now().Add(closeWait))
		_ = ws.WriteFrame(browser, ws.NewCloseFrame(ws.NewCloseFrameBody(statusTryAgainLater, "")))
		return
	}
	defer func() {
		r.untrack(gw)
		_ = gw.Close()
	}()

	start := time.Now()
	r.pipe(browser, gw)
	r.log.Info("rtc relay: socket ended", "tenant", id.tenant, "kind", kind, "gateway", addr,
		"duration", time.Since(start).Round(time.Millisecond))
}

var (
	// errNoGateway: the locator found no gateway for the socket.
	errNoGateway = errors.New("no gateway")
	// errAddrRefused: the locator's address is not a plain host:port, or not
	// inside gateway_cidrs.
	errAddrRefused = errors.New("address refused")
)

// logFailure logs why a socket was not relayed. A gateway answering the
// handshake with an HTTP status (bad token, unknown agent, draining) is the
// gateway doing its job, so Info; everything else is a fault worth a Warn.
// Neither carries the token or the query: connect's errors never include them.
func (r *Relay) logFailure(tenant, kind, addr string, err error) {
	var se ws.StatusError
	switch {
	case errors.As(err, &se):
		r.log.Info("rtc relay: gateway refused", "tenant", tenant, "kind", kind, "gateway", addr, "status", int(se))
	case errors.Is(err, errNoGateway):
		r.log.Warn("rtc relay: no gateway", "tenant", tenant, "kind", kind, "err", err)
	case errors.Is(err, errAddrRefused):
		r.log.Warn("rtc relay: gateway address refused", "tenant", tenant, "kind", kind, "gateway", addr, "err", err)
	default:
		r.log.Warn("rtc relay: gateway unreachable", "tenant", tenant, "kind", kind, "gateway", addr, "err", err)
	}
}

// Socket kinds, as route names them (and the log lines say).
const (
	kindSupervise   = "supervise"
	kindJoin        = "join"
	kindRegister    = "register"
	kindUnknown     = "unknown"
	kindNoRoom      = "join without room"
	kindRoomTooLong = "join with long room"
)

// route names the socket's kind and, for a supervisor or a join, the room
// whose gateway it goes to. A supervisor goes to its token's room whatever it
// sends: the gateway handles supervisors apart from joins and registers.
func route(id identity, first []byte) (kind, room string) {
	if id.supRoom != "" {
		return kindSupervise, id.tenant + "/" + id.supRoom
	}
	var m wire.Msg
	if json.Unmarshal(first, &m) != nil {
		return kindUnknown, ""
	}
	switch m.Type {
	case wire.MsgRegister:
		return kindRegister, ""
	case wire.MsgJoin:
		switch {
		case m.Room == "":
			return kindNoRoom, ""
		case len(m.Room) > maxRoomBytes:
			return kindRoomTooLong, ""
		}
		return kindJoin, id.tenant + "/" + m.Room
	}
	return kindUnknown, ""
}

// refuse answers the browser with an /rtc error message; the caller closes
// the socket.
func (r *Relay) refuse(browser net.Conn, reason string) {
	b, _ := json.Marshal(wire.Msg{Type: wire.MsgError, Reason: reason}) // plain fields can't fail
	_ = browser.SetWriteDeadline(time.Now().Add(closeWait))
	_ = ws.WriteFrame(browser, ws.NewTextFrame(b))
}

// connect finds the gateway holding room, dials it, forwards anything its
// handshake left buffered to the browser and replays the first message. It
// returns the gateway connection, tracked for Close, and the address dialed
// (also on error, once known, for the log line).
func (r *Relay) connect(req *http.Request, token, room string, first []byte, browser net.Conn) (net.Conn, string, error) {
	ctx, cancel := context.WithTimeout(req.Context(), dialTimeout)
	defer cancel()
	addr, err := r.cfg.Locator.Room(ctx, room)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", errNoGateway, err)
	}
	if !validAddr(addr) {
		return nil, addr, fmt.Errorf("%w: not a plain host:port", errAddrRefused)
	}

	hdr := http.Header{"Authorization": {"Bearer " + token}}
	if ip := clientIP(req.RemoteAddr); ip != "" {
		hdr.Set("X-Forwarded-For", ip)
	}
	d := ws.Dialer{
		Timeout: dialTimeout,
		NetDial: (&net.Dialer{Control: r.allowDial}).DialContext,
		Header:  ws.HandshakeHeaderHTTP(hdr),
	}
	// Background: the dialer then bounds the handshake with a plain deadline
	// (cleared on return) instead of a watcher goroutine.
	gw, br, _, err := d.Dial(context.Background(), "ws://"+addr+"/rtc")
	if err != nil {
		return nil, addr, fmt.Errorf("dial: %w", err)
	}
	if !r.track(gw) {
		_ = gw.Close()
		ws.PutReader(br)
		return nil, addr, errors.New("relay closed")
	}
	fail := func(err error) (net.Conn, string, error) {
		r.untrack(gw)
		_ = gw.Close()
		return nil, addr, err
	}

	// A gateway may write right after its 101 (in the same segment); those
	// bytes sit in the dialer's reader, not the socket, so io.Copy would
	// miss them.
	if br != nil {
		n := br.Buffered()
		early, _ := br.Peek(n)
		_ = browser.SetWriteDeadline(time.Now().Add(dialTimeout))
		_, err := browser.Write(early)
		_ = browser.SetWriteDeadline(time.Time{})
		ws.PutReader(br)
		if err != nil {
			return fail(fmt.Errorf("forward early gateway bytes: %w", err))
		}
	}

	frame, err := ws.CompileFrame(ws.MaskFrame(ws.NewTextFrame(first)))
	if err != nil {
		return fail(err)
	}
	_ = gw.SetWriteDeadline(time.Now().Add(dialTimeout))
	if _, err := gw.Write(frame); err != nil {
		return fail(fmt.Errorf("replay first message: %w", err))
	}
	_ = gw.SetDeadline(time.Time{})
	return gw, addr, nil
}

// clientIP is the address in RemoteAddr: host:port from the listener, or a
// bare IP once the api's realIP has put the client behind a trusted proxy
// there. "" when it is neither.
func clientIP(remote string) string {
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		return ap.Addr().String()
	}
	if a, err := netip.ParseAddr(remote); err == nil {
		return a.String()
	}
	return ""
}

// validAddr reports whether addr is a plain host:port, so that "ws://" + addr
// + "/rtc" names that address and nothing else: no path, query, fragment or
// userinfo smuggled in through a Redis value.
func validAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.ContainsAny(host, "/?#@ \t\r\n") {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

// allowDial is the dialer's Control hook: it runs on the IP about to be
// connected to, after any name resolution, so only gateway_cidrs are reached.
func (r *Relay) allowDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	for _, p := range r.cfg.Allow {
		if p.Contains(ip) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s is outside gateway_cidrs", errAddrRefused, ip)
}

// pipe copies bytes both ways until either direction ends, then closes both
// so the other copy ends too, and waits for it. No read deadlines: a call
// socket lives for hours and is idle for long stretches, and the gateway
// enforces liveness. Writes to the browser do get one (writeWait), since a
// browser that stops reading stalls the gateway's writes behind the api's
// buffers, where the gateway cannot see it.
func (r *Relay) pipe(browser, gw net.Conn) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(gw, browser)
		_ = browser.Close()
		_ = gw.Close()
		close(done)
	}()
	r.copyToBrowser(browser, gw)
	_ = browser.Close()
	_ = gw.Close()
	<-done
}

// copyToBrowser copies the gateway's bytes to the browser until either end
// fails or a write to the browser takes longer than writeWait.
func (r *Relay) copyToBrowser(browser, gw net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := gw.Read(buf)
		if n > 0 {
			_ = browser.SetWriteDeadline(time.Now().Add(r.writeWait))
			if _, werr := browser.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// readFirst reads the socket's first message straight off the connection:
// one unfragmented, masked text frame of at most maxFirstBytes. Reading the
// frame exactly (no buffered reader) leaves the connection at a frame
// boundary, so everything after it can be copied as raw bytes.
func readFirst(c net.Conn) ([]byte, error) {
	h, err := ws.ReadHeader(c)
	if err != nil {
		return nil, err
	}
	if !h.Fin || h.OpCode != ws.OpText || !h.Masked || h.Rsv != 0 {
		return nil, errors.New("first message is not one masked text frame")
	}
	if h.Length < 0 || h.Length > maxFirstBytes {
		return nil, errors.New("first message too large")
	}
	p := make([]byte, h.Length)
	if _, err := io.ReadFull(c, p); err != nil {
		return nil, err
	}
	ws.Cipher(p, h.Mask, 0)
	return p, nil
}
