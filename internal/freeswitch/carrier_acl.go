package freeswitch

// carrier_acl.go writes the addresses carriers may send inbound calls from,
// as set on trunks in the console, for FreeSWITCH's "carriers" ACL, plus the
// carriers_amr / carriers_g729 lists of trunks set to that codec. The file
// sits next to the gateway XMLs (the one dir both containers share); the
// freeswitch image's tring-carrier-acl script turns it into ACL nodes, and
// RescanExternalProfile reloads the ACL so a change applies without a restart.

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CarrierACLFile is the file name inside GatewayDir. Not *.xml: external.xml
// includes every dynamic/*.xml into the profile's gateways.
const CarrierACLFile = "carriers.acl"

// ParseCIDRs parses a comma-separated list of IPs and CIDRs (a bare IP is a
// single host) into canonical prefixes. A match-all prefix (/0) is refused:
// it would switch the ACL off for every trunk while looking like a setting.
func ParseCIDRs(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for f := range strings.SplitSeq(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(f, "/") {
			var err error
			if p, err = netip.ParsePrefix(f); err != nil {
				return nil, fmt.Errorf("%q is not an IP or CIDR", f)
			}
		} else {
			a, err := netip.ParseAddr(f)
			if err != nil || a.Zone() != "" {
				return nil, fmt.Errorf("%q is not an IP or CIDR", f)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("%q would allow every address", f)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// CarrierCodecs are the codecs a trunk's carrier leg can lead with. g711 is
// G.711 alone, in the carrier's order (no transcode); g729 and amr go first,
// with G.711 as fallback, and FreeSWITCH transcodes them to G.711. The
// values are fixed in the FS config: the carriers_<codec> ACL lists and
// SIPCodec's names in the dialplans.
var CarrierCodecs = []string{"g711", "g729", "amr"}

// ValidCarrierCodec reports whether c is one of CarrierCodecs.
func ValidCarrierCodec(c string) bool { return slices.Contains(CarrierCodecs, c) }

// SIPCodec is FreeSWITCH's name for a compressed carrier codec, as the
// outbound dialplan expects it in X-Tring-Carrier-Codec; "" for G.711 (or
// anything unknown), which sends no header.
func SIPCodec(c string) string {
	switch c {
	case "g729":
		return "G729"
	case "amr":
		return "AMR"
	}
	return ""
}

// CarrierSource is one address a trunk's carrier sends from, with the codec
// that trunk leads with on inbound calls.
type CarrierSource struct {
	Prefix netip.Prefix
	Codec  string
}

// WriteCarrierACL replaces the carrier ACL file with sources, one per line as
// "<cidr>" (G.711) or "<cidr> <codec>", sorted and de-duplicated so an
// unchanged set leaves the file byte-identical. An empty set writes an empty
// file, which the script reads as "accept any source" — the behaviour before
// any trunk has an address set.
func WriteCarrierACL(sources []CarrierSource) error {
	lines := make([]string, 0, len(sources))
	for _, s := range sources {
		l := s.Prefix.String()
		if SIPCodec(s.Codec) != "" {
			l += " " + s.Codec
		}
		lines = append(lines, l)
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	var body bytes.Buffer
	for _, l := range lines {
		body.WriteString(l)
		body.WriteByte('\n')
	}
	if err := os.MkdirAll(GatewayDir, 0o755); err != nil {
		return fmt.Errorf("mkdir gateway dir: %w", err)
	}
	path := filepath.Join(GatewayDir, CarrierACLFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}
