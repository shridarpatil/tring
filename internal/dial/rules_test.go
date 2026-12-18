package dial

import (
	"errors"
	"testing"
)

// The zero value and empty config both mean India only: what every
// deployment did before the rules could be set.
func TestRulesDefaultIsIndiaOnly(t *testing.T) {
	fromConfig, err := NewRules("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]Rules{"zero": {}, "empty config": fromConfig} {
		for _, c := range []struct {
			in, want string
			wantErr  error
		}{
			{"9876543210", "+919876543210", nil},
			{"09876543210", "+919876543210", nil},
			{"+91 98765-43210", "+919876543210", nil},
			{"00919876543210", "+919876543210", nil},
			{"5123456789", "", ErrNotIndian},
			{"+912212345678", "", ErrNotIndian}, // landline
			{"+14155551234", "", ErrNotAllowed},
			{"+972501234567", "", ErrNotAllowed},
			{"", "", ErrEmpty},
			{"call alice", "", ErrEmpty},
		} {
			got, err := r.Normalize(c.in)
			if got != c.want || !errors.Is(err, c.wantErr) {
				t.Errorf("%s: Normalize(%q) = %q, %v; want %q, %v", name, c.in, got, err, c.want, c.wantErr)
			}
		}
	}
}

// A deployment in another country: national numbers get its country code, and
// only listed countries can be dialed.
func TestRulesOtherCountry(t *testing.T) {
	r, err := NewRules("972", []string{"+91", " +1 "})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		in, want string
		wantErr  error
	}{
		{"050-123-4567", "+972501234567", nil}, // national, trunk 0 dropped
		{"501234567", "+972501234567", nil},    // national, no trunk prefix
		{"972501234567", "+972501234567", nil}, // country code already there, no +
		{"972-50-123-4567", "+972501234567", nil},
		{"97251234", "+97297251234", nil},  // short: a national number that starts 972
		{"919876543210", "", ErrBadFormat}, // another country's number without +
		{"0919876543210", "", ErrBadFormat},
		{"+972 50 123 4567", "+972501234567", nil},
		{"00972501234567", "+972501234567", nil},
		{"+14155551234", "+14155551234", nil},   // listed
		{"+919876543210", "+919876543210", nil}, // listed, India's rules
		{"+915123456789", "", ErrNotIndian},     // listed, but not an Indian mobile
		{"+442071234567", "", ErrNotAllowed},    // not listed
		{"+97250", "", ErrBadFormat},            // too short
		{"12", "", ErrBadFormat},
		{"+9725012345678901", "", ErrBadFormat}, // over 15 digits
	} {
		got, err := r.Normalize(c.in)
		if got != c.want || !errors.Is(err, c.wantErr) {
			t.Errorf("Normalize(%q) = %q, %v; want %q, %v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

// "*" lifts the country check, but not the format check or India's own rules.
func TestRulesAnyCountry(t *testing.T) {
	r, err := NewRules("972", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		in, want string
		wantErr  error
	}{
		{"+442071234567", "+442071234567", nil},
		{"+14155551234", "+14155551234", nil},
		{"050-123-4567", "+972501234567", nil},
		{"+919876543210", "+919876543210", nil},
		{"+915123456789", "", ErrNotIndian},
		{"+4420", "", ErrBadFormat},
	} {
		got, err := r.Normalize(c.in)
		if got != c.want || !errors.Is(err, c.wantErr) {
			t.Errorf("Normalize(%q) = %q, %v; want %q, %v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

// Whatever Normalize returns goes into a FreeSWITCH dial string.
func TestRulesOutputIsPlainNumber(t *testing.T) {
	r, _ := NewRules("972", []string{"+1"})
	for _, in := range []string{"+1415555|1234", "+1415,5551234", "050 123 4567\n+1", "+1[x=y]4155551234"} {
		if got, err := r.Normalize(in); err == nil && !IsNumber(got) {
			t.Errorf("Normalize(%q) = %q, not a plain number", in, got)
		}
	}
}

func TestNewRulesRejectsBadConfig(t *testing.T) {
	for _, c := range []struct {
		cc      string
		allowed []string
	}{
		{"abc", nil},
		{"0", nil},
		{"9721", nil},
		{"91", []string{"91"}}, // no +
		{"91", []string{"+"}},  // would allow everything
		{"91", []string{"+1 415"}},
		{"91", []string{"+12345678"}},
	} {
		if _, err := NewRules(c.cc, c.allowed); err == nil {
			t.Errorf("NewRules(%q, %v) accepted", c.cc, c.allowed)
		}
	}
	if r, err := NewRules("+972", nil); err != nil || r.defaultCC != "972" {
		t.Errorf("NewRules(+972) = %+v, %v; want country code 972", r, err)
	}
}
