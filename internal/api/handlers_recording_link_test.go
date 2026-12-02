package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/blobstore"
	"github.com/shridarpatil/tring/internal/dbtest"
)

// linkServer is an api whose tenants all store recordings in one fake S3
// bucket; signing is computed locally, so no S3 server is needed.
func linkServer(f *dbtest.Fixture, ttl time.Duration) *Server {
	cfg := blobstore.Config{Bucket: "rec", Region: "ap-south-1", Endpoint: "s3.example.com",
		AccessKey: "AKIAEXAMPLE", SecretKey: "secret", UseSSL: true, Prefix: "recordings", LinkTTL: ttl}
	return NewServer(Config{
		DB:               f.DB,
		JWTSecret:        "test-secret",
		GatewayPublicURL: "http://gw.test",
		Blob:             blobstore.NewResolver(func(context.Context, string) (blobstore.Config, error) { return cfg, nil }, nil),
	})
}

// seedRecordedCall inserts an ended call for tenant with a recording; s3Key ""
// leaves it on local disk.
func seedRecordedCall(t *testing.T, f *dbtest.Fixture, tenant uuid.UUID, s3Key string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.DB.Pool.QueryRow(context.Background(), `
		INSERT INTO calls (tenant_id, direction, status, from_number, to_number, leg_id, source, recording_url, recording_s3_key)
		VALUES ($1, 'inbound', 'ended', 'ref', 'flow', $2, 'web', 'x', NULLIF($3, '')) RETURNING id`,
		tenant, uuid.NewString(), s3Key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A recording in the tenant's S3 gets a pre-signed link valid for the
// tenant's link expiry.
func TestRecordingLinkSignsS3Recording(t *testing.T) {
	f := dbtest.Setup(t)
	s := linkServer(f, 15*time.Minute)
	key := "recordings/" + f.TenantID.String() + "/2026/12/02/leg.ogg"
	id := seedRecordedCall(t, f, f.TenantID, key)

	before := time.Now()
	rec := serve(t, s, f, http.MethodGet, "/v1/calls/"+id.String()+"/recording-link", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.URL, "https://s3.example.com/rec/"+key+"?") || !strings.Contains(got.URL, "X-Amz-Expires=900") {
		t.Fatalf("url = %q, want a 15 min signed link to %s", got.URL, key)
	}
	want := before.Add(15 * time.Minute)
	if got.ExpiresAt.Before(want.Add(-2*time.Second)) || got.ExpiresAt.After(want.Add(2*time.Second)) {
		t.Fatalf("expires_at = %v, want about %v", got.ExpiresAt, want)
	}
}

// A recording on local disk has no S3 link: 404, so the client falls back to
// GET /v1/calls/{id}/recording. Another tenant's call is not found.
func TestRecordingLinkNotFound(t *testing.T) {
	f := dbtest.Setup(t)
	s := linkServer(f, time.Hour)
	local := seedRecordedCall(t, f, f.TenantID, "")
	other, _, _ := otherTenant(t, f)
	foreign := seedRecordedCall(t, f, other, "recordings/x/leg.ogg")

	rec := serve(t, s, f, http.MethodGet, "/v1/calls/"+local.String()+"/recording-link", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not in S3") {
		t.Fatalf("local: got %d %s, want 404 not in S3", rec.Code, rec.Body.String())
	}
	rec = serve(t, s, f, http.MethodGet, "/v1/calls/"+foreign.String()+"/recording-link", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "call not found") {
		t.Fatalf("foreign: got %d %s, want 404 call not found", rec.Code, rec.Body.String())
	}
	if rec := serve(t, s, f, http.MethodGet, "/v1/calls/not-a-uuid/recording-link", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id: got %d, want 400", rec.Code)
	}
}
