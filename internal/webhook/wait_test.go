package webhook_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/webhook"
)

// Wait blocks until in-flight sends finish, so a gateway shutting down
// doesn't exit before a just-queued webhook (call.recording_ready for a call
// drained at shutdown) is delivered; it gives up when ctx does.
func TestWaitForInFlightSends(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	var hook uuid.UUID
	if err := fx.DB.Pool.QueryRow(ctx,
		`INSERT INTO webhooks (tenant_id, name, url, secret, headers, active) VALUES ($1, 'crm', $2, 'whsec_x', '', true) RETURNING id`,
		fx.TenantID, srv.URL).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	n := webhook.New(fx.DB).WithHTTPClient(srv.Client()) // loopback: bypass the SSRF guard

	n.Send(fx.TenantID, hook, webhook.EventCallRecordingReady, map[string]any{"call": nil})
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := n.Wait(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait with a send blocked = %v, want deadline exceeded", err)
	}

	close(release)
	long, cancel2 := context.WithTimeout(ctx, 10*time.Second)
	defer cancel2()
	if err := n.Wait(long); err != nil {
		t.Fatalf("Wait after the send finished = %v", err)
	}
	var status string
	if err := fx.DB.Pool.QueryRow(ctx, `SELECT status::text FROM webhook_deliveries WHERE webhook_id = $1`, hook).Scan(&status); err != nil || status != "success" {
		t.Fatalf("delivery status = %q (%v), want success once Wait returned", status, err)
	}
}
