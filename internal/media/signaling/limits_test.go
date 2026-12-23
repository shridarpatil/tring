package signaling

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/agentsock"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

func TestValidDTMF(t *testing.T) {
	for _, d := range []string{"0", "5", "9", "*", "#", "A", "D"} {
		if !validDTMF(d) {
			t.Errorf("validDTMF(%q) = false, want true", d)
		}
	}
	for _, d := range []string{"", "12", "E", "a", " ", "1&x=y", "{", "\x00", "١"} {
		if validDTMF(d) {
			t.Errorf("validDTMF(%q) = true, want false", d)
		}
	}
}

func limitsServer(t *testing.T, joinTimeout time.Duration) (*httptest.Server, string) {
	t.Helper()
	sf, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatalf("new sfu: %v", err)
	}
	secret := []byte("limits-secret")
	srv := New(Config{SFU: sf, JWTSecret: secret})
	if joinTimeout > 0 {
		srv.joinTimeout = joinTimeout // set before serving: no race with handlers
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"tenant": uuid.New().String(), "sip_user": "a",
		"iss": "tring", "aud": "tring.sdk",
		"exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString(secret)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return ts, strings.Replace(ts.URL, "http://", "ws://", 1) + "/rtc?token=" + tok
}

// waitClosed reports whether the server closes the socket within d.
func waitClosed(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	for {
		if _, err := wsutil.ReadServerText(c); err != nil {
			var ne net.Error
			return !(errors.As(err, &ne) && ne.Timeout())
		}
	}
}

// An authenticated socket that never sends its join/register is dropped.
func TestIdleBeforeJoinTimesOut(t *testing.T) {
	_, u := limitsServer(t, 200*time.Millisecond)
	c, _, _, err := ws.Dial(context.Background(), u)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if !waitClosed(c, 3*time.Second) {
		t.Fatal("idle socket still open after the join timeout")
	}
}

// One oversized message gets the connection closed, not buffered.
func TestOversizeMessageClosesConn(t *testing.T) {
	_, u := limitsServer(t, 0)
	c, _, _, err := ws.Dial(context.Background(), u)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	big := `{"type":"join","room":"` + strings.Repeat("r", agentsock.MaxMessageBytes) + `"}`
	_ = wsutil.WriteClientMessage(c, ws.OpText, []byte(big))
	if !waitClosed(c, 3*time.Second) {
		t.Fatal("socket still open after an oversize message")
	}
}
