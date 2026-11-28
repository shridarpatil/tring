package authtoken

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var secret = []byte("test-secret-at-least-32-bytes-long!!")

func TestRoundTrip(t *testing.T) {
	tenant := uuid.New()
	raw, err := Sign(secret, GatewayCall{TenantID: tenant, FlowID: "f1", ClientRef: "c1",
		RegisteredClaims: Registered(AudGateway, tenant.String(), "jti-1", time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseGatewayCall(raw, secret)
	if err != nil {
		t.Fatal(err)
	}
	if c.TenantID != tenant || c.FlowID != "f1" || c.ClientRef != "c1" || c.ID != "jti-1" {
		t.Fatalf("claims = %+v", c)
	}
}

// Each audience is accepted only by its own parser, so no token can stand in
// for another.
func TestAudiencesDontCross(t *testing.T) {
	parsers := map[string]func(string, []byte) error{
		AudAgent:      func(r string, s []byte) error { _, err := ParseAgent(r, s); return err },
		AudGateway:    func(r string, s []byte) error { _, err := ParseGatewayCall(r, s); return err },
		AudSupervisor: func(r string, s []byte) error { _, err := ParseSupervisor(r, s); return err },
		AudControl:    func(r string, s []byte) error { _, err := ParseControl(r, s); return err },
		AudConsole:    func(r string, s []byte) error { _, err := ParseConsole(r, s); return err },
	}
	for aud := range parsers {
		raw, err := Sign(secret, Control{TenantID: uuid.New(), RegisteredClaims: Registered(aud, "", "", time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		for want, parse := range parsers {
			err := parse(raw, secret)
			if (want == aud) != (err == nil) {
				t.Errorf("token for %s, parser for %s: err = %v", aud, want, err)
			}
		}
	}
}

func TestRejects(t *testing.T) {
	sign := func(m jwt.SigningMethod, key any, claims jwt.MapClaims) string {
		raw, err := jwt.NewWithClaims(m, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	exp := time.Now().Add(time.Minute).Unix()
	cases := map[string]string{
		"expired":      sign(jwt.SigningMethodHS256, secret, jwt.MapClaims{"iss": Issuer, "aud": AudAgent, "exp": time.Now().Add(-time.Minute).Unix()}),
		"no exp":       sign(jwt.SigningMethodHS256, secret, jwt.MapClaims{"iss": Issuer, "aud": AudAgent}),
		"wrong issuer": sign(jwt.SigningMethodHS256, secret, jwt.MapClaims{"iss": "other", "aud": AudAgent, "exp": exp}),
		"wrong secret": sign(jwt.SigningMethodHS256, []byte("another-secret-also-32-bytes-long!!"), jwt.MapClaims{"iss": Issuer, "aud": AudAgent, "exp": exp}),
		"HS512":        sign(jwt.SigningMethodHS512, secret, jwt.MapClaims{"iss": Issuer, "aud": AudAgent, "exp": exp}),
		"alg none":     sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, jwt.MapClaims{"iss": Issuer, "aud": AudAgent, "exp": exp}),
		"garbage":      "not.a.jwt",
	}
	for name, raw := range cases {
		if _, err := ParseAgent(raw, secret); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
