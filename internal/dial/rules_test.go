package dial

import (
	"errors"
	"testing"
)

type ruleCase struct {
	in, want string
	wantErr  error
}

func checkRules(t *testing.T, name string, r Rules, cases []ruleCase) {
	t.Helper()
	for _, c := range cases {
		got, err := r.Normalize(c.in)
		if got != c.want || !errors.Is(err, c.wantErr) {
			t.Errorf("%s: Normalize(%q) = %q, %v; want %q, %v", name, c.in, got, err, c.want, c.wantErr)
		}
	}
}

// The zero value and empty config both mean India only: what every
// deployment did before the rules could be set.
func TestRulesDefaultIsIndiaOnly(t *testing.T) {
	fromConfig, err := NewRules(nil)
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := NewRules([]string{"+91"})
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]Rules{"zero": {}, "empty config": fromConfig, "+91": explicit} {
		checkRules(t, name, r, []ruleCase{
			{"9876543210", "+919876543210", nil},
			{"09876543210", "+919876543210", nil},
			{"919876543210", "+919876543210", nil},
			{"+91 98765-43210", "+919876543210", nil},
			{"00919876543210", "+919876543210", nil},
			{"5123456789", "", ErrNotIndian},
			{"+912212345678", "", ErrNotIndian}, // landline
			{"+14155551234", "", ErrNotAllowed},
			{"+972501234567", "", ErrNotAllowed},
			{"", "", ErrEmpty},
			{"call alice", "", ErrEmpty},
		})
	}
}

// Other countries are dialed only with their country code written out: no
// national format is guessed, so no number gets a wrong country code.
func TestRulesOtherCountries(t *testing.T) {
	r, err := NewRules([]string{"+91", " +972 ", "+1"})
	if err != nil {
		t.Fatal(err)
	}
	checkRules(t, "india + others", r, []ruleCase{
		{"+972 50 123 4567", "+972501234567", nil},
		{"00972501234567", "+972501234567", nil},
		{"+14155551234", "+14155551234", nil},
		{"9876543210", "+919876543210", nil},   // India may still be written bare
		{"919876543210", "+919876543210", nil}, // 91 is not added twice
		{"+915123456789", "", ErrNotIndian},    // allowed, but not an Indian mobile
		{"050-123-4567", "", ErrNoCountryCode}, // Israeli national format
		{"972501234567", "", ErrNoCountryCode}, // country code without +
		{"14155551234", "", ErrNoCountryCode},
		{"+442071234567", "", ErrNotAllowed},
		{"+97250", "", ErrBadFormat},            // too short
		{"+9725012345678901", "", ErrBadFormat}, // over 15 digits
	})
}

// A deployment that doesn't dial India takes no number without a country
// code: a bare 10-digit number must not be sent to India.
func TestRulesWithoutIndia(t *testing.T) {
	r, err := NewRules([]string{"+972"})
	if err != nil {
		t.Fatal(err)
	}
	checkRules(t, "israel only", r, []ruleCase{
		{"+972501234567", "+972501234567", nil},
		{"9876543210", "", ErrNoCountryCode},
		{"0501234567", "", ErrNoCountryCode},
		{"+919876543210", "", ErrNotAllowed},
	})
}

// "*" lifts the country check, but not the format check or India's own rules.
func TestRulesAnyCountry(t *testing.T) {
	r, err := NewRules([]string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	checkRules(t, "any", r, []ruleCase{
		{"+442071234567", "+442071234567", nil},
		{"+972501234567", "+972501234567", nil},
		{"9876543210", "+919876543210", nil},
		{"+915123456789", "", ErrNotIndian},
		{"050-123-4567", "", ErrNoCountryCode},
		{"+4420", "", ErrBadFormat},
	})
}

// Whatever Normalize returns goes into a FreeSWITCH dial string.
func TestRulesOutputIsPlainNumber(t *testing.T) {
	r, _ := NewRules([]string{"*"})
	for _, in := range []string{"+1415555|1234", "+1415,5551234", "+972 50 123 4567\n+1", "+1[x=y]4155551234"} {
		if got, err := r.Normalize(in); err == nil && !IsNumber(got) {
			t.Errorf("Normalize(%q) = %q, not a plain number", in, got)
		}
	}
}

func TestNewRulesRejectsBadConfig(t *testing.T) {
	for _, allowed := range [][]string{
		{"91"}, // no +
		{"+"},  // would allow everything
		{"+1 415"},
		{"+12345678"}, // over 7 digits
		{"+0"},
		{"all"},
	} {
		if _, err := NewRules(allowed); err == nil {
			t.Errorf("NewRules(%v) accepted", allowed)
		}
	}
}
