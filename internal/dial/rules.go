package dial

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	// ErrNotAllowed is a well-formed number in a country this deployment
	// doesn't dial (dial_allowed_prefixes).
	ErrNotAllowed = errors.New("calls to this country are not allowed")
	// ErrNoCountryCode is a number written without its country code where
	// that can't be taken for an Indian one.
	ErrNoCountryCode = errors.New("write the number with + and its country code")
)

const (
	// indiaPrefix is the one country whose numbers may be written without a
	// country code, and which keeps its own stricter rules (India).
	indiaPrefix = "+91"
	// AnyCountry, as an allowed prefix, lets every country be dialed.
	AnyCountry = "*"
)

var (
	allowedPrefix = regexp.MustCompile(`^\+[1-9]\d{0,6}$`)
	// e164 is a full international number: + and 8 to 15 digits.
	e164 = regexp.MustCompile(`^\+[1-9]\d{7,14}$`)
)

// Rules decides which countries a deployment dials. The zero value is India
// only, which is what every deployment did before the rules could be set.
//
// Only Indian numbers may be written without a country code. Guessing another
// country's national format (its trunk prefix, whether a leading 0 is part of
// the number) dials wrong numbers, so every other number must carry its own.
type Rules struct {
	// allowed are the "+<digits>" prefixes that may be dialed (nil = +91).
	// A leaked API key or agent login can place calls, so anything not listed
	// is refused rather than left to the carrier's bill.
	allowed []string
	// anyCountry lifts the country check: every well-formed number is dialed.
	anyCountry bool
}

// NewRules builds the rules from config: a list of "+<digits>" prefixes that
// may be dialed, or AnyCountry for no country check. An empty list means
// India only.
func NewRules(allowed []string) (Rules, error) {
	var r Rules
	for _, p := range allowed {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if p == AnyCountry {
			r.anyCountry = true
			continue
		}
		if !allowedPrefix.MatchString(p) {
			return Rules{}, fmt.Errorf("allowed prefix %q: want + and up to 7 digits, like +91, or * for every country", p)
		}
		r.allowed = append(r.allowed, p)
	}
	return r, nil
}

// allows reports whether an E.164 number is in a country that may be dialed.
func (r Rules) allows(number string) bool {
	if r.anyCountry {
		return true
	}
	if len(r.allowed) == 0 {
		return strings.HasPrefix(number, indiaPrefix)
	}
	for _, p := range r.allowed {
		if strings.HasPrefix(number, p) {
			return true
		}
	}
	return false
}

// indiaOnly reports whether India is the only country dialed, which decides
// what a caller is told about a number that isn't an Indian one.
func (r Rules) indiaOnly() bool {
	return !r.anyCountry && (len(r.allowed) == 0 || len(r.allowed) == 1 && r.allowed[0] == indiaPrefix)
}

// Normalize turns a user-supplied number into E.164, or says why it can't be
// dialed. A number starting with + (or 00) carries its country code and must
// be in an allowed country. One without is an Indian number in any of the
// forms India accepts, or it is refused. Indian numbers, however written, keep
// India's rules (mobiles only).
func (r Rules) Normalize(raw string) (string, error) {
	cleaned := stripper.ReplaceAllString(strings.TrimSpace(raw), "")
	if cleaned == "" {
		return "", ErrEmpty
	}
	if strings.HasPrefix(cleaned, "00") {
		cleaned = "+" + cleaned[2:]
	}
	if !strings.HasPrefix(cleaned, "+") {
		number, err := India(cleaned)
		switch {
		case err != nil && r.indiaOnly():
			return "", err
		case err != nil:
			return "", ErrNoCountryCode
		case !r.allows(number):
			return "", ErrNoCountryCode // India isn't dialed here: not an Indian number
		}
		return number, nil
	}
	if !e164.MatchString(cleaned) {
		return "", ErrBadFormat
	}
	if !r.allows(cleaned) {
		return "", ErrNotAllowed
	}
	if strings.HasPrefix(cleaned, indiaPrefix) {
		return India(cleaned)
	}
	return cleaned, nil
}
