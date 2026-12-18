package dial

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrNotAllowed is a well-formed number in a country this deployment doesn't
// dial (dial_allowed_prefixes).
var ErrNotAllowed = errors.New("calls to this country are not allowed")

// indiaCC is the country code whose numbers keep India's own stricter rules.
const indiaCC = "91"

var (
	countryCode   = regexp.MustCompile(`^[1-9]\d{0,2}$`)
	allowedPrefix = regexp.MustCompile(`^\+[1-9]\d{0,6}$`)
	// e164 is a full international number: + and 8 to 15 digits.
	e164 = regexp.MustCompile(`^\+[1-9]\d{7,14}$`)
)

// Rules decides which numbers a deployment dials and how a number written
// without a country code is read. The zero value is India only, which is what
// every deployment did before the rules could be set.
type Rules struct {
	// defaultCC is the country code given to a number written without one
	// ("" = India).
	defaultCC string
	// allowed are the "+<digits>" prefixes that may be dialed (nil = +91).
	// A leaked API key or agent login can place calls, so anything not listed
	// is refused rather than left to the carrier's bill.
	allowed []string
	// anyCountry lifts the country check: every well-formed number is dialed.
	anyCountry bool
}

// AnyCountry, as an allowed prefix, lets every country be dialed.
const AnyCountry = "*"

// NewRules builds the rules from config: defaultCC is a bare country code
// ("91", "972"), allowed a list of "+<digits>" prefixes, or AnyCountry for no
// country check. Empty values mean India. The default country is always
// dialable.
func NewRules(defaultCC string, allowed []string) (Rules, error) {
	defaultCC = strings.TrimPrefix(strings.TrimSpace(defaultCC), "+")
	if defaultCC == "" {
		defaultCC = indiaCC
	}
	if !countryCode.MatchString(defaultCC) {
		return Rules{}, fmt.Errorf("default country code %q: want 1-3 digits, like 91", defaultCC)
	}
	r := Rules{defaultCC: defaultCC, allowed: []string{"+" + defaultCC}}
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

// maxNational is the longest national number taken without a country code
// (China's and Brazil's mobiles are 11 digits). Anything longer is another
// country's number written without its +: adding our country code would dial
// a wrong number, so it is refused.
const maxNational = 11

// nationalToE164 reads digits, a number written without + or 00, as a number
// of country cc ("" = unusable). Written with the trunk prefix 0 it is
// national. Starting with the country code and too long to be national
// ("972501234567"), it already has its country code, as people often write it,
// and gets only the +. Anything else is national.
func nationalToE164(digits, cc string) string {
	if n := strings.TrimPrefix(digits, "0"); n != digits {
		if len(n) > maxNational {
			return ""
		}
		return "+" + cc + n
	}
	if strings.HasPrefix(digits, cc) && len(digits) >= 11 {
		return "+" + digits
	}
	if len(digits) > maxNational {
		return ""
	}
	return "+" + cc + digits
}

// Normalize turns a user-supplied number into E.164, or says why it can't be
// dialed. A number starting with + (or 00) is international and must be in an
// allowed country. Anything else is a national number of the default country.
// Indian numbers, however written, keep India's rules (mobiles only).
func (r Rules) Normalize(raw string) (string, error) {
	cc, allowed := r.defaultCC, r.allowed
	if cc == "" {
		cc, allowed = indiaCC, []string{"+" + indiaCC}
	}
	cleaned := stripper.ReplaceAllString(strings.TrimSpace(raw), "")
	if cleaned == "" {
		return "", ErrEmpty
	}
	if strings.HasPrefix(cleaned, "00") {
		cleaned = "+" + cleaned[2:]
	}
	if !strings.HasPrefix(cleaned, "+") {
		if cc == indiaCC {
			return India(cleaned)
		}
		cleaned = nationalToE164(cleaned, cc)
		if cleaned == "" {
			return "", ErrBadFormat
		}
	}
	if !e164.MatchString(cleaned) {
		return "", ErrBadFormat
	}
	ok := r.anyCountry
	for _, p := range allowed {
		if strings.HasPrefix(cleaned, p) {
			ok = true
			break
		}
	}
	if !ok {
		return "", ErrNotAllowed
	}
	if strings.HasPrefix(cleaned, "+"+indiaCC) {
		return India(cleaned)
	}
	return cleaned, nil
}
