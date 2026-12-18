package dial

import (
	"errors"
	"regexp"
	"strings"
)

// ErrNoCountryCode is a number written without its country code that isn't an
// Indian one.
var ErrNoCountryCode = errors.New("write the number with + and its country code")

// indiaPrefix is the one country whose numbers may be written without a
// country code, and which keeps its own stricter rules (India).
const indiaPrefix = "+91"

// e164 is a full international number: + and 8 to 15 digits.
var e164 = regexp.MustCompile(`^\+[1-9]\d{7,14}$`)

// Rules decides which numbers a deployment dials. The zero value is Indian
// mobile numbers only, which is what every deployment did before this could
// be set.
type Rules struct {
	// International also lets numbers of every other country be dialed
	// (dial_allow_international). They must carry their country code: guessing
	// another country's national format (its trunk prefix, whether a leading 0
	// is part of the number) dials wrong numbers. Off by default, because
	// anyone holding an API key or agent login can place calls and the
	// operator pays the carrier for them.
	International bool
}

// Normalize turns a user-supplied number into E.164, or says why it can't be
// dialed. Without International it is India's rules alone. With it, a number
// starting with + (or 00) carries its country code and is dialed as written;
// one without is an Indian number in any of the forms India accepts, or is
// refused. Indian numbers, however written, keep India's rules (mobiles only).
func (r Rules) Normalize(raw string) (string, error) {
	if !r.International {
		return India(raw)
	}
	cleaned := stripper.ReplaceAllString(strings.TrimSpace(raw), "")
	if cleaned == "" {
		return "", ErrEmpty
	}
	if strings.HasPrefix(cleaned, "00") {
		cleaned = "+" + cleaned[2:]
	}
	if !strings.HasPrefix(cleaned, "+") {
		number, err := India(cleaned)
		if err != nil {
			return "", ErrNoCountryCode
		}
		return number, nil
	}
	if !e164.MatchString(cleaned) {
		return "", ErrBadFormat
	}
	if strings.HasPrefix(cleaned, indiaPrefix) {
		return India(cleaned)
	}
	return cleaned, nil
}
