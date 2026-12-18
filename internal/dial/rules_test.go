package dial

import (
	"errors"
	"testing"
)

type ruleCase struct {
	in, want string
	wantErr  error
}

func checkRules(t *testing.T, r Rules, cases []ruleCase) {
	t.Helper()
	for _, c := range cases {
		got, err := r.Normalize(c.in)
		if got != c.want || !errors.Is(err, c.wantErr) {
			t.Errorf("Normalize(%q) = %q, %v; want %q, %v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

// The zero value is India only: what every deployment did before
// international calls could be turned on.
func TestRulesDefaultIsIndiaOnly(t *testing.T) {
	checkRules(t, Rules{}, []ruleCase{
		{"9876543210", "+919876543210", nil},
		{"09876543210", "+919876543210", nil},
		{"919876543210", "+919876543210", nil},
		{"+91 98765-43210", "+919876543210", nil},
		{"5123456789", "", ErrNotIndian},
		{"+912212345678", "", ErrNotIndian}, // landline
		{"+14155551234", "", ErrNotIndian},
		{"+972501234567", "", ErrNotIndian},
		{"", "", ErrEmpty},
	})
}

// With international calls on, any country is dialed, but only with its
// country code written out: no national format is guessed, so no number gets
// a wrong country code.
func TestRulesInternational(t *testing.T) {
	checkRules(t, Rules{International: true}, []ruleCase{
		{"+972 50 123 4567", "+972501234567", nil},
		{"00972501234567", "+972501234567", nil},
		{"+14155551234", "+14155551234", nil},
		{"+442071234567", "+442071234567", nil},
		{"9876543210", "+919876543210", nil},   // India may still be written bare
		{"919876543210", "+919876543210", nil}, // 91 is not added twice
		{"+91 98765-43210", "+919876543210", nil},
		{"+915123456789", "", ErrNotIndian},    // not an Indian mobile
		{"+912212345678", "", ErrNotIndian},    // Indian landline
		{"050-123-4567", "", ErrNoCountryCode}, // Israeli national format
		{"972501234567", "", ErrNoCountryCode}, // country code without +
		{"14155551234", "", ErrNoCountryCode},
		{"+97250", "", ErrBadFormat},            // too short
		{"+9725012345678901", "", ErrBadFormat}, // over 15 digits
		{"+0123456789", "", ErrBadFormat},
		{"", "", ErrEmpty},
		{"call alice", "", ErrEmpty},
	})
}

// Whatever Normalize returns goes into a FreeSWITCH dial string.
func TestRulesOutputIsPlainNumber(t *testing.T) {
	r := Rules{International: true}
	for _, in := range []string{"+1415555|1234", "+1415,5551234", "+972 50 123 4567\n+1", "+1[x=y]4155551234"} {
		if got, err := r.Normalize(in); err == nil && !IsNumber(got) {
			t.Errorf("Normalize(%q) = %q, not a plain number", in, got)
		}
	}
}
