package rtcrelay

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
)

var testSecret = []byte("rtcrelay-test-secret-0123456789")

const testTenant = "6f1d2c3b-4a5e-4f60-8a7b-9c0d1e2f3a4b"

func mintAgent(t *testing.T, secret []byte) string {
	t.Helper()
	tok, err := authtoken.Sign(secret, authtoken.Agent{
		TenantID:         uuid.MustParse(testTenant),
		SipUsername:      "alice",
		RegisteredClaims: authtoken.Registered(authtoken.AudAgent, uuid.NewString(), "", time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func mintVisitor(t *testing.T) string {
	t.Helper()
	tok, err := authtoken.Sign(testSecret, authtoken.GatewayCall{
		TenantID:         uuid.MustParse(testTenant),
		FlowID:           uuid.NewString(),
		RegisteredClaims: authtoken.Registered(authtoken.AudGateway, "", uuid.NewString(), time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func mintSupervisor(t *testing.T, room string) string {
	t.Helper()
	tok, err := authtoken.Sign(testSecret, authtoken.Supervisor{
		TenantID:         uuid.MustParse(testTenant),
		Room:             room,
		Name:             "Sam",
		RegisteredClaims: authtoken.Registered(authtoken.AudSupervisor, uuid.NewString(), uuid.NewString(), time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// gwRequest is what the fake gateway saw of one relayed connection.
type gwRequest struct {
	header http.Header
	url    *url.URL
	first  []byte
}

type gateway struct {
	addr  string
	conns atomic.Int32 // TCP connections accepted
	reqs  chan gwRequest
}

// fakeGateway upgrades /rtc, records the request, reads one message and hands
// the connection to fn. The connection is closed when fn returns.
func fakeGateway(t *testing.T, fn func(first []byte, c net.Conn)) *gateway {
	return newGateway(t, nil, fn)
}

// newGateway is fakeGateway; with early set, the gateway writes early as a
// server text frame in the same write as its 101 response, so the bytes land
// in the dialer's buffered reader.
func newGateway(t *testing.T, early []byte, fn func(first []byte, c net.Conn)) *gateway {
	t.Helper()
	g := &gateway{reqs: make(chan gwRequest, 64)}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rtc" {
			http.NotFound(w, r)
			return
		}
		var c net.Conn
		if early == nil {
			conn, _, _, err := ws.UpgradeHTTP(r, w)
			if err != nil {
				return
			}
			c = conn
		} else {
			key := r.Header.Get("Sec-WebSocket-Key")
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
				"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"
			out := append([]byte(resp), ws.MustCompileFrame(ws.NewTextFrame(early))...)
			if _, err := conn.Write(out); err != nil {
				conn.Close()
				return
			}
			c = conn
		}
		defer c.Close()
		first, err := wsutil.ReadClientText(c)
		if err != nil {
			return
		}
		g.reqs <- gwRequest{header: r.Header.Clone(), url: r.URL, first: first}
		if fn != nil {
			fn(first, c)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			g.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	g.addr = srv.Listener.Addr().String()
	return g
}

func (g *gateway) request(t *testing.T) gwRequest {
	t.Helper()
	select {
	case r := <-g.reqs:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("gateway saw no relayed connection")
		return gwRequest{}
	}
}

// echoUntilEOF answers every message with itself until the relay hangs up,
// then signals eof.
func echoUntilEOF(eof chan<- struct{}) func([]byte, net.Conn) {
	return func(_ []byte, c net.Conn) {
		for {
			m, err := wsutil.ReadClientText(c)
			if err != nil {
				close(eof)
				return
			}
			if err := wsutil.WriteServerText(c, m); err != nil {
				close(eof)
				return
			}
		}
	}
}

type fakeLocator struct {
	mu       sync.Mutex
	roomAddr string
	roomErr  error
	// byRoom overrides roomAddr for one room; "" fails that room's lookup.
	byRoom map[string]string
	rooms  []string
}

func (l *fakeLocator) Room(_ context.Context, room string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rooms = append(l.rooms, room)
	if addr, ok := l.byRoom[room]; ok {
		if addr == "" {
			return "", errors.New("room not held")
		}
		return addr, nil
	}
	return l.roomAddr, l.roomErr
}

func (l *fakeLocator) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.rooms...)
}

// startRelay serves a relay over HTTP; zero cfg fields get the test defaults.
func startRelay(t *testing.T, cfg Config) (*Relay, string) {
	t.Helper()
	if cfg.JWTSecret == nil {
		cfg.JWTSecret = testSecret
	}
	if cfg.Allow == nil {
		cfg.Allow = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	}
	r := New(cfg)
	srv := httptest.NewServer(r)
	t.Cleanup(func() {
		r.Close()
		srv.Close()
	})
	return r, "ws://" + srv.Listener.Addr().String() + "/rtc"
}

// bufConn reads whatever the dialer buffered before the socket itself.
type bufConn struct {
	net.Conn
	r io.Reader
}

func (b bufConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// dialBrowser opens a browser-side socket to the relay with the token in the
// Authorization header, or in ?token= when inQuery is set.
func dialBrowser(t *testing.T, relayURL, token string, inQuery bool) net.Conn {
	t.Helper()
	c, err := tryDialBrowser(relayURL, token, inQuery)
	if err != nil {
		t.Fatalf("browser dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func tryDialBrowser(relayURL, token string, inQuery bool) (net.Conn, error) {
	d := ws.Dialer{Timeout: 3 * time.Second}
	if inQuery {
		relayURL += "?token=" + url.QueryEscape(token)
	} else if token != "" {
		d.Header = ws.HandshakeHeaderHTTP(http.Header{"Authorization": {"Bearer " + token}})
	}
	c, br, _, err := d.Dial(context.Background(), relayURL)
	if err != nil {
		return nil, err
	}
	if br != nil {
		return bufConn{Conn: c, r: io.MultiReader(br, c)}, nil
	}
	return c, nil
}

func send(t *testing.T, c net.Conn, s string) {
	t.Helper()
	if err := wsutil.WriteClientText(c, []byte(s)); err != nil {
		t.Fatalf("browser write: %v", err)
	}
}

func recv(t *testing.T, c net.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	m, err := wsutil.ReadServerText(c)
	if err != nil {
		t.Fatalf("browser read: %v", err)
	}
	return string(m)
}

// readClose reads until the relay closes the browser socket within wait and
// returns the close code it sent (0 when it hung up without a close frame).
// It fails the test if the socket is still open after wait.
func readClose(t *testing.T, c net.Conn, wait time.Duration) ws.StatusCode {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(wait))
	for {
		f, err := ws.ReadFrame(c)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("browser socket still open after %v", wait)
			}
			return 0
		}
		if f.Header.OpCode == ws.OpClose {
			code, _ := ws.ParseCloseFrameData(f.Payload)
			return code
		}
	}
}

func TestRefusesBadToken(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	httpURL := "http" + strings.TrimPrefix(u, "ws")

	for name, tok := range map[string]string{
		"none":         "",
		"other secret": mintAgent(t, []byte("some-other-secret-0123456789abc")),
	} {
		req, _ := http.NewRequest(http.MethodGet, httpURL, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
		if got := strings.TrimSpace(string(body)); got != `{"error":"invalid or missing token"}` {
			t.Errorf("%s: body %q", name, got)
		}

		_, err = tryDialBrowser(u, tok, false)
		var se ws.StatusError
		if !errors.As(err, &se) || int(se) != http.StatusUnauthorized {
			t.Errorf("%s: websocket dial err %v, want 401", name, err)
		}
	}
	if n := gw.conns.Load(); n != 0 {
		t.Errorf("gateway saw %d connections, want 0", n)
	}
	if rooms := loc.calls(); len(rooms) != 0 {
		t.Errorf("locator called: rooms=%v", rooms)
	}
}

func TestJoinIsRelayedToTheRoomsGateway(t *testing.T) {
	eof := make(chan struct{})
	gw := fakeGateway(t, echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	tok := mintAgent(t, testSecret)

	c := dialBrowser(t, u, tok, false)
	first := `{"type":"join","room":"r1","token":"sess"}`
	send(t, c, first)
	req := gw.request(t)

	if rooms := loc.calls(); len(rooms) != 1 || rooms[0] != testTenant+"/r1" {
		t.Fatalf("locator calls: rooms=%v", rooms)
	}
	if string(req.first) != first {
		t.Errorf("gateway first message %q, want %q", req.first, first)
	}
	if got := req.header.Get("Authorization"); got != "Bearer "+tok {
		t.Errorf("gateway Authorization %q", got)
	}
	if got := req.header.Get("X-Forwarded-For"); got != "127.0.0.1" {
		t.Errorf("gateway X-Forwarded-For %q, want 127.0.0.1", got)
	}
	if req.url.RawQuery != "" {
		t.Errorf("gateway URL has a query: %q", req.url.RawQuery)
	}

	for i := range 3 {
		m := `{"type":"msg","n":` + strconv.Itoa(i) + `}`
		send(t, c, m)
		if got := recv(t, c); got != m {
			t.Fatalf("echo %d: got %q want %q", i, got, m)
		}
	}
	// Pipelined, to check order both ways.
	for i := range 3 {
		send(t, c, "p"+strconv.Itoa(i))
	}
	for i := range 3 {
		if got := recv(t, c); got != "p"+strconv.Itoa(i) {
			t.Fatalf("pipelined %d: got %q", i, got)
		}
	}
}

func TestSupervisorUsesTheTokensRoom(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintSupervisor(t, "pinned"), false)
	send(t, c, `{"type":"join","room":"elsewhere"}`)
	gw.request(t)
	if rooms := loc.calls(); len(rooms) != 1 || rooms[0] != testTenant+"/pinned" {
		t.Errorf("locator calls: rooms=%v", rooms)
	}
}

func TestTokenInQueryIsNotForwardedInURL(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	tok := mintVisitor(t)
	c := dialBrowser(t, u, tok, true)
	send(t, c, `{"type":"join","room":"r9"}`)
	req := gw.request(t)
	if req.url.RawQuery != "" || strings.Contains(req.url.String(), tok) {
		t.Errorf("gateway URL carries the query: %q", req.url.String())
	}
	if got := req.header.Get("Authorization"); got != "Bearer "+tok {
		t.Errorf("gateway Authorization %q", got)
	}
}

func TestGatewayWritesBeforeFirstReply(t *testing.T) {
	hello := `{"type":"hello-from-gateway"}`
	eof := make(chan struct{})
	gw := newGateway(t, []byte(hello), echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	if got := recv(t, c); got != hello {
		t.Fatalf("browser got %q, want the gateway's early message", got)
	}
	send(t, c, "after")
	if got := recv(t, c); got != "after" {
		t.Fatalf("browser got %q after the early message", got)
	}
}

func TestLargeMessagesPassThrough(t *testing.T) {
	big := strings.Repeat("v=0 o=- sdp line\r\n", 200*1024/18+1)
	gwGot := make(chan string, 1)
	gw := fakeGateway(t, func(_ []byte, c net.Conn) {
		m, err := wsutil.ReadClientText(c)
		if err != nil {
			close(gwGot)
			return
		}
		gwGot <- string(m)
		_ = wsutil.WriteServerText(c, []byte(big+"reply"))
		_, _ = wsutil.ReadClientText(c)
	})
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"big"}`)
	send(t, c, big)
	select {
	case m := <-gwGot:
		if m != big {
			t.Fatalf("gateway got %d bytes, want %d", len(m), len(big))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gateway got no large message")
	}
	if got := recv(t, c); got != big+"reply" {
		t.Fatalf("browser got %d bytes, want %d", len(got), len(big)+5)
	}
}

func TestGatewayClosingClosesBrowser(t *testing.T) {
	gw := fakeGateway(t, func([]byte, net.Conn) {}) // returns at once: the gateway hangs up
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	gw.request(t)
	readClose(t, c, time.Second)
}

func TestBrowserClosingClosesGateway(t *testing.T) {
	eof := make(chan struct{})
	gw := fakeGateway(t, echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	gw.request(t)
	c.Close()
	select {
	case <-eof:
	case <-time.After(time.Second):
		t.Fatal("gateway connection still open 1s after the browser left")
	}
}

func TestNoGateway(t *testing.T) {
	loc := &fakeLocator{roomErr: errors.New("no gateway announced")}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	if code := readClose(t, c, 2*time.Second); code != 1013 {
		t.Errorf("close code %d, want 1013", code)
	}
}

// A gateway refusing the handshake (bad token, agent unknown, draining) is
// the gateway doing its job: logged at Info with the status, not as a fault.
func TestGatewayRefusesHandshake(t *testing.T) {
	refuser := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"agent not available"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(refuser.Close)
	var buf syncBuffer
	loc := &fakeLocator{roomAddr: refuser.Listener.Addr().String()}
	_, u := startRelay(t, Config{Locator: loc, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	if code := readClose(t, c, 2*time.Second); code != 1013 {
		t.Errorf("close code %d, want 1013", code)
	}
	out := awaitLog(t, &buf, "gateway refused")
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "status=401") || strings.Contains(out, "level=WARN") {
		t.Errorf("want one Info \"gateway refused\" line with status=401, got:\n%s", out)
	}
}

// awaitLog waits for a log line containing want and returns the whole log.
func awaitLog(t *testing.T, buf *syncBuffer, want string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	out := buf.String()
	if !strings.Contains(out, want) {
		t.Fatalf("no %q log line, got:\n%s", want, out)
	}
	return out
}

// Each relay failure that is not the gateway's own answer is a Warn that
// says which it was.
func TestFailureLogsSayWhich(t *testing.T) {
	closedPort := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		a := l.Addr().String()
		l.Close()
		return a
	}()
	gw := fakeGateway(t, nil)
	for name, tc := range map[string]struct {
		loc   *fakeLocator
		allow []netip.Prefix
		want  string
	}{
		"no gateway":        {loc: &fakeLocator{roomErr: errors.New("none announced")}, want: "rtc relay: no gateway"},
		"unreachable":       {loc: &fakeLocator{roomAddr: closedPort}, want: "rtc relay: gateway unreachable"},
		"outside cidrs":     {loc: &fakeLocator{roomAddr: gw.addr}, allow: []netip.Prefix{netip.MustParsePrefix("10.255.0.0/16")}, want: "rtc relay: gateway address refused"},
		"malformed address": {loc: &fakeLocator{roomAddr: gw.addr + "/x"}, want: "rtc relay: gateway address refused"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf syncBuffer
			_, u := startRelay(t, Config{Locator: tc.loc, Allow: tc.allow, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
			c := dialBrowser(t, u, mintAgent(t, testSecret), false)
			send(t, c, `{"type":"join","room":"r1"}`)
			readClose(t, c, 2*time.Second)
			out := awaitLog(t, &buf, tc.want)
			if !strings.Contains(out, "level=WARN") {
				t.Errorf("want a Warn line, got:\n%s", out)
			}
		})
	}
	if n := gw.conns.Load(); n != 0 {
		t.Errorf("gateway saw %d connections, want 0", n)
	}
}

// An address from Redis is a plain host:port; anything else (a path, a
// query, userinfo) is refused before dialing.
func TestMalformedAddressIsNotDialed(t *testing.T) {
	gw := fakeGateway(t, nil)
	for _, addr := range []string{
		gw.addr + "/v1/x?",
		gw.addr + "?a=b",
		gw.addr + "#f",
		"u@" + gw.addr,
		"127.0.0.1 :" + gw.addr[strings.LastIndex(gw.addr, ":")+1:],
		"127.0.0.1:http",
		gw.addr[:strings.LastIndex(gw.addr, ":")],
	} {
		loc := &fakeLocator{roomAddr: addr}
		_, u := startRelay(t, Config{Locator: loc})
		c := dialBrowser(t, u, mintAgent(t, testSecret), false)
		send(t, c, `{"type":"join","room":"r1"}`)
		if code := readClose(t, c, 2*time.Second); code != 1013 {
			t.Errorf("%q: close code %d, want 1013", addr, code)
		}
	}
	if n := gw.conns.Load(); n != 0 {
		t.Errorf("gateway saw %d connections, want 0", n)
	}
}

func TestValidAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8087":       true,
		"gw-1.internal:8087":   true,
		"[2001:db8::1]:8087":   true,
		"127.0.0.1:8085/v1/x?": false,
		"127.0.0.1:8087?x":     false,
		"127.0.0.1:8087#x":     false,
		"user@127.0.0.1:8087":  false,
		"127.0.0.1:http":       false,
		"127.0.0.1":            false,
		"":                     false,
		"bad host:8087":        false,
		"127.0.0.1:99999":      false,
		"127.0.0.1:":           false,
		"a/b:8087":             false,
		"127.0.0.1:80\t":       false,
	} {
		if got := validAddr(addr); got != want {
			t.Errorf("validAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

// A browser that keeps its socket open but stops reading is cut after the
// write deadline, so it cannot pin the pair (and the gateway's writes) forever.
func TestStalledBrowserIsCut(t *testing.T) {
	gwDone := make(chan error, 1)
	gw := fakeGateway(t, func(_ []byte, c net.Conn) {
		// Write until the relay hangs up; the deadline only keeps a broken
		// relay from hanging the test.
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for {
			if err := wsutil.WriteServerText(c, chunk); err != nil {
				gwDone <- err
				return
			}
		}
	})
	loc := &fakeLocator{roomAddr: gw.addr}
	r := New(Config{JWTSecret: testSecret, Locator: loc, Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	r.writeWait = 200 * time.Millisecond
	srv := httptest.NewServer(r)
	t.Cleanup(func() { r.Close(); srv.Close() })
	c := dialBrowser(t, "ws://"+srv.Listener.Addr().String()+"/rtc", mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	gw.request(t)
	// The browser now never reads.

	select {
	case err := <-gwDone:
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("gateway write timed out: the relay never closed its connection")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("gateway still writing")
	}
	deadline := time.Now().Add(2 * time.Second)
	for r.tracked() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := r.tracked(); n != 0 {
		t.Fatalf("relay still holds %d connections", n)
	}
}

// tracked counts the connections the relay holds; zero once every
// ServeHTTP (and so every pipe) has returned.
func (r *Relay) tracked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

func TestAddressOutsideAllowIsRefused(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc, Allow: []netip.Prefix{netip.MustParsePrefix("10.255.0.0/16")}})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	if code := readClose(t, c, 2*time.Second); code != 1013 {
		t.Errorf("close code %d, want 1013", code)
	}
	if n := gw.conns.Load(); n != 0 {
		t.Errorf("gateway saw %d connections, want 0", n)
	}
}

func TestFirstMessageTooLargeOrLate(t *testing.T) {
	t.Run("too large", func(t *testing.T) {
		gw := fakeGateway(t, nil)
		loc := &fakeLocator{roomAddr: gw.addr}
		_, u := startRelay(t, Config{Locator: loc})
		c := dialBrowser(t, u, mintAgent(t, testSecret), false)
		_ = wsutil.WriteClientText(c, bytes.Repeat([]byte("x"), 17*1024))
		readClose(t, c, 2*time.Second)
		if rooms := loc.calls(); len(rooms) != 0 || gw.conns.Load() != 0 {
			t.Errorf("relayed an oversized first message: rooms=%v", rooms)
		}
	})
	t.Run("fragmented", func(t *testing.T) {
		loc := &fakeLocator{roomAddr: "127.0.0.1:1"}
		_, u := startRelay(t, Config{Locator: loc})
		c := dialBrowser(t, u, mintAgent(t, testSecret), false)
		_ = ws.WriteFrame(c, ws.MaskFrame(ws.NewFrame(ws.OpText, false, []byte(`{"type":`))))
		_ = ws.WriteFrame(c, ws.MaskFrame(ws.NewFrame(ws.OpContinuation, true, []byte(`"join","room":"r1"}`))))
		readClose(t, c, 2*time.Second)
		if rooms := loc.calls(); len(rooms) != 0 {
			t.Error("relayed a fragmented first message")
		}
	})
	t.Run("late", func(t *testing.T) {
		loc := &fakeLocator{roomAddr: "127.0.0.1:1"}
		r := New(Config{JWTSecret: testSecret, Locator: loc, Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
		r.firstWait = 200 * time.Millisecond
		srv := httptest.NewServer(r)
		t.Cleanup(func() { r.Close(); srv.Close() })
		c := dialBrowser(t, "ws://"+srv.Listener.Addr().String()+"/rtc", mintAgent(t, testSecret), false)
		readClose(t, c, 2*time.Second)
		if rooms := loc.calls(); len(rooms) != 0 {
			t.Error("relayed a socket that never sent a first message")
		}
	})
}

// A relayed socket lives for hours and is idle for long stretches: the
// first-message deadline must not outlive the first message, and nothing puts
// a read deadline on it afterwards.
func TestNoDeadlineAfterFirstMessage(t *testing.T) {
	eof := make(chan struct{})
	gw := fakeGateway(t, echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr}
	r := New(Config{JWTSecret: testSecret, Locator: loc, Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	r.firstWait = 100 * time.Millisecond
	srv := httptest.NewServer(r)
	t.Cleanup(func() { r.Close(); srv.Close() })
	c := dialBrowser(t, "ws://"+srv.Listener.Addr().String()+"/rtc", mintAgent(t, testSecret), false)
	send(t, c, `{"type":"join","room":"r1"}`)
	gw.request(t)
	time.Sleep(300 * time.Millisecond)
	send(t, c, "still here")
	if got := recv(t, c); got != "still here" {
		t.Fatalf("browser got %q", got)
	}
}

func TestCloseClosesRelayedSockets(t *testing.T) {
	eofA, eofB := make(chan struct{}), make(chan struct{})
	gwA, gwB := fakeGateway(t, echoUntilEOF(eofA)), fakeGateway(t, echoUntilEOF(eofB))
	locA := &fakeLocator{roomAddr: gwB.addr, byRoom: map[string]string{testTenant + "/ra": gwA.addr}}
	r, u := startRelay(t, Config{Locator: locA})

	a := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, a, `{"type":"join","room":"ra"}`)
	gwA.request(t)
	b := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, b, `{"type":"join","room":"r1"}`)
	gwB.request(t)

	r.Close()
	readClose(t, a, time.Second)
	readClose(t, b, time.Second)
	for i, eof := range []chan struct{}{eofA, eofB} {
		select {
		case <-eof:
		case <-time.After(time.Second):
			t.Fatalf("gateway %d connection still open after Close", i)
		}
	}

	_, err := tryDialBrowser(u, mintAgent(t, testSecret), false)
	var se ws.StatusError
	if !errors.As(err, &se) || int(se) != http.StatusServiceUnavailable {
		t.Errorf("dial after Close: %v, want 503", err)
	}
}

// syncBuffer is a bytes.Buffer safe for the relay's concurrent log lines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestNothingLogsTheToken(t *testing.T) {
	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	eof := make(chan struct{})
	gw := fakeGateway(t, echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr, byRoom: map[string]string{testTenant + "/r1": ""}}
	r, u := startRelay(t, Config{Locator: loc, Logger: log})
	tok := mintAgent(t, testSecret)

	// A relayed session, ended by the browser.
	c := dialBrowser(t, u, tok, true)
	send(t, c, `{"type":"join","room":"held"}`)
	gw.request(t)
	c.Close()
	<-eof
	// A failed one (Warn line).
	c2 := dialBrowser(t, u, tok, true)
	send(t, c2, `{"type":"join","room":"r1"}`)
	readClose(t, c2, 2*time.Second)
	r.Close()

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), "level=INFO") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "level=INFO") {
		t.Fatalf("expected a Warn and an Info line, got:\n%s", out)
	}
	if strings.Contains(out, tok) || strings.Contains(out, "token=") {
		t.Errorf("log carries the token:\n%s", out)
	}
}

func TestNoGoroutineLeft(t *testing.T) {
	gw := fakeGateway(t, func(_ []byte, c net.Conn) {
		for {
			if _, err := wsutil.ReadClientText(c); err != nil {
				return
			}
		}
	})
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	tok := mintAgent(t, testSecret)

	// Warm up so lazily started goroutines aren't counted as leaks.
	warm, err := tryDialBrowser(u, tok, false)
	if err != nil {
		t.Fatal(err)
	}
	send(t, warm, `{"type":"join","room":"r1"}`)
	gw.request(t)
	warm.Close()
	time.Sleep(100 * time.Millisecond)
	start := runtime.NumGoroutine()

	for i := range 20 {
		c, err := tryDialBrowser(u, tok, false)
		if err != nil {
			t.Fatal(err)
		}
		send(t, c, `{"type":"join","room":"r1"}`)
		gw.request(t)
		if i%2 == 0 {
			c.Close()
		} else {
			send(t, c, "bye")
			c.Close()
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > start && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > start {
		buf := make([]byte, 1<<16)
		t.Fatalf("goroutines: %d after, %d before\n%s", n, start, buf[:runtime.Stack(buf, true)])
	}
}

// TestClientIP: behind trusted proxies the api's realIP leaves a bare IP in
// RemoteAddr, which must still reach the gateway as X-Forwarded-For.
func TestClientIP(t *testing.T) {
	for remote, want := range map[string]string{
		"192.0.2.1:4000":  "192.0.2.1",
		"203.0.113.7":     "203.0.113.7",
		"[2001:db8::1]:9": "2001:db8::1",
		"2001:db8::1":     "2001:db8::1",
		"not an ip":       "",
		"":                "",
	} {
		if got := clientIP(remote); got != want {
			t.Errorf("clientIP(%q) = %q, want %q", remote, got, want)
		}
	}
}

// fakePresence records the sockets handed to it and answers each with ready,
// then holds it until the browser leaves.
type fakePresence struct {
	mu     sync.Mutex
	got    []string // the first message of each socket
	tokens []string
}

func (p *fakePresence) ServePresence(nc net.Conn, _ *http.Request, token string, first []byte) {
	p.mu.Lock()
	p.got = append(p.got, string(first))
	p.tokens = append(p.tokens, token)
	p.mu.Unlock()
	_ = wsutil.WriteServerText(nc, []byte(`{"type":"ready"}`))
	for {
		if _, err := wsutil.ReadClientText(nc); err != nil {
			return
		}
	}
}

func (p *fakePresence) firsts() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.got...), append([]string(nil), p.tokens...)
}

// errorReason reads the relay's answer to a socket it does not serve: one
// /rtc error message, then the close.
func errorReason(t *testing.T, c net.Conn) string {
	t.Helper()
	m := recv(t, c)
	var e struct{ Type, Reason string }
	if err := json.Unmarshal([]byte(m), &e); err != nil || e.Type != "error" {
		t.Fatalf("got %q, want an error message", m)
	}
	readClose(t, c, 2*time.Second)
	return e.Reason
}

// A register is served by this process's presence handler: no gateway is
// looked up or dialled.
func TestRegisterIsServedLocally(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	pres := &fakePresence{}
	_, u := startRelay(t, Config{Locator: loc, Presence: pres})
	tok := mintAgent(t, testSecret)
	c := dialBrowser(t, u, tok, true)
	first := `{"type":"register","standby":true}`
	send(t, c, first)
	if got := recv(t, c); got != `{"type":"ready"}` {
		t.Fatalf("browser got %q, want the presence handler's ready", got)
	}
	firsts, tokens := pres.firsts()
	if len(firsts) != 1 || firsts[0] != first || tokens[0] != tok {
		t.Fatalf("presence handler got %q (token match %v)", firsts, len(tokens) == 1 && tokens[0] == tok)
	}
	if rooms := loc.calls(); len(rooms) != 0 || gw.conns.Load() != 0 {
		t.Fatalf("a register reached a gateway: rooms=%v conns=%d", rooms, gw.conns.Load())
	}
}

// With no presence handler, a register is refused with an error and closed,
// never relayed.
func TestRegisterRefusedWithoutHandler(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	_, u := startRelay(t, Config{Locator: loc})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	send(t, c, `{"type":"register"}`)
	if got := errorReason(t, c); got != ReasonNoPresence {
		t.Fatalf("reason %q, want %q", got, ReasonNoPresence)
	}
	if rooms := loc.calls(); len(rooms) != 0 || gw.conns.Load() != 0 {
		t.Fatalf("a register reached a gateway: rooms=%v conns=%d", rooms, gw.conns.Load())
	}
}

// A first message that is neither a join nor a register, or a join the relay
// cannot route, is answered here; no gateway or presence handler sees it.
func TestGarbageFirstMessageAnsweredLocally(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	pres := &fakePresence{}
	_, u := startRelay(t, Config{Locator: loc, Presence: pres})
	for first, want := range map[string]string{
		`{"type":"hello"}`:          ReasonUnknownFirst,
		`not json`:                  ReasonUnknownFirst,
		`{"type":"decline"}`:        ReasonUnknownFirst,
		`{"type":"join","room":""}`: ReasonNoRoom,
		`{"type":"join","room":"` + strings.Repeat("r", 300) + `"}`: ReasonRoomTooLong,
	} {
		c := dialBrowser(t, u, mintVisitor(t), false)
		send(t, c, first)
		if got := errorReason(t, c); got != want {
			t.Errorf("%.40q: reason %q, want %q", first, got, want)
		}
	}
	if rooms := loc.calls(); len(rooms) != 0 || gw.conns.Load() != 0 {
		t.Fatalf("relayed: rooms=%v conns=%d", rooms, gw.conns.Load())
	}
	if firsts, _ := pres.firsts(); len(firsts) != 0 {
		t.Fatalf("presence handler got %q", firsts)
	}
}

// A join still goes to its room's gateway when the relay serves presence.
func TestJoinStillRelayed(t *testing.T) {
	eof := make(chan struct{})
	gw := fakeGateway(t, echoUntilEOF(eof))
	loc := &fakeLocator{roomAddr: gw.addr}
	pres := &fakePresence{}
	_, u := startRelay(t, Config{Locator: loc, Presence: pres})
	c := dialBrowser(t, u, mintAgent(t, testSecret), false)
	first := `{"type":"join","room":"r1"}`
	send(t, c, first)
	if req := gw.request(t); string(req.first) != first {
		t.Fatalf("gateway first message %q, want %q", req.first, first)
	}
	send(t, c, "ping")
	if got := recv(t, c); got != "ping" {
		t.Fatalf("echo %q", got)
	}
	if rooms := loc.calls(); len(rooms) != 1 || rooms[0] != testTenant+"/r1" {
		t.Fatalf("locator calls: %v", rooms)
	}
	if firsts, _ := pres.firsts(); len(firsts) != 0 {
		t.Fatalf("presence handler got %q", firsts)
	}
}

// A supervisor goes to its token's room even when it sends register: the
// gateway handles supervisors on their own.
func TestSupervisorRegisterGoesToItsRoom(t *testing.T) {
	gw := fakeGateway(t, nil)
	loc := &fakeLocator{roomAddr: gw.addr}
	pres := &fakePresence{}
	_, u := startRelay(t, Config{Locator: loc, Presence: pres})
	c := dialBrowser(t, u, mintSupervisor(t, "pinned"), false)
	send(t, c, `{"type":"register"}`)
	gw.request(t)
	if rooms := loc.calls(); len(rooms) != 1 || rooms[0] != testTenant+"/pinned" {
		t.Fatalf("locator calls: %v", rooms)
	}
	if firsts, _ := pres.firsts(); len(firsts) != 0 {
		t.Fatalf("presence handler got %q", firsts)
	}
}
