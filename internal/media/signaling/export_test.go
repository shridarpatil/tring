package signaling

import (
	"net/http/httptest"
	"testing"
)

// APIFront is apiFront for the package's external tests: /rtc served as the
// api serves it in front of gateway s, with an agent presence-socket holder
// beside s on its bus and store.
func APIFront(t *testing.T, s *Server) *httptest.Server { return apiFront(t, s) }
