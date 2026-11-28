package api

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/authtoken"
)

func TestIssueSupervisorToken(t *testing.T) {
	s := &Server{jwtSecret: []byte("k")}
	tenant := uuid.New()
	raw, exp, err := s.IssueSupervisorToken(tenant, "room-x", "user-9", "Sam", 2*time.Minute)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if time.Until(exp) <= 0 {
		t.Fatal("exp must be in the future")
	}
	c, err := authtoken.ParseSupervisor(raw, s.jwtSecret)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.TenantID != tenant || c.Room != "room-x" || c.Name != "Sam" || c.Subject != "user-9" || c.ID == "" {
		t.Fatalf("bad claims: %+v", c)
	}
}
