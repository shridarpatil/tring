package api

import (
	"bytes"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
)

// rtcStub records the request it was handed.
type rtcStub struct {
	hit        bool
	remoteAddr string
}

func (s *rtcStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.hit = true
	s.remoteAddr = r.RemoteAddr
	w.WriteHeader(http.StatusTeapot)
}

// TestRTCRouteBypassesRequestLog: the token in /rtc?token= never reaches the
// access log (chi's request logger logs the whole request URI). Not parallel:
// it swaps chi's package-level logger.
func TestRTCRouteBypassesRequestLog(t *testing.T) {
	var buf bytes.Buffer
	prev := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{Logger: log.New(&buf, "", 0), NoColor: true})
	t.Cleanup(func() { middleware.DefaultLogger = prev })

	stub := &rtcStub{}
	s := NewServer(Config{JWTSecret: "test-secret", RTC: stub, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	h := s.Router()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/rtc?token=SECRET", nil))
	if !stub.hit || rec.Code != http.StatusTeapot {
		t.Fatalf("/rtc did not reach the handler: hit=%v code=%d", stub.hit, rec.Code)
	}
	// Prove the buffer does capture the access log, so its silence on /rtc
	// means something.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nothing-here?probe=LOGGED", nil))
	if !strings.Contains(buf.String(), "LOGGED") {
		t.Fatalf("access log not captured: %q", buf.String())
	}
	if strings.Contains(buf.String(), "SECRET") {
		t.Fatalf("log contains the /rtc token: %q", buf.String())
	}
}

func TestRTCRouteAbsentWithoutHandler(t *testing.T) {
	s := NewServer(Config{JWTSecret: "test-secret"})
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/rtc", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/rtc without a handler = %d, want 404", rec.Code)
	}
}

// TestRTCRouteSeesRealIP: /rtc skips the request logger but not realIP, so the
// relay forwards the client's address, not the proxy's.
func TestRTCRouteSeesRealIP(t *testing.T) {
	stub := &rtcStub{}
	s := NewServer(Config{JWTSecret: "test-secret", RTC: stub, TrustedProxies: []string{"192.0.2.0/24"}})
	req := httptest.NewRequest("GET", "/rtc", nil)
	req.RemoteAddr = "192.0.2.10:4000"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	s.Router().ServeHTTP(httptest.NewRecorder(), req)
	if !stub.hit {
		t.Fatal("/rtc did not reach the handler")
	}
	if stub.remoteAddr != "203.0.113.7" {
		t.Fatalf("RemoteAddr = %q, want the forwarded client 203.0.113.7", stub.remoteAddr)
	}
}
