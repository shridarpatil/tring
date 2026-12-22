package main

import (
	"errors"
	"net/netip"
	"testing"
)

// TestRTCAdvertise: an explicit setting wins; otherwise the gateway announces
// its listen port on the address it reaches Redis from, and loopback when
// there is no Redis or the address cannot be found.
func TestRTCAdvertise(t *testing.T) {
	from := func(ip string) func(string) (netip.Addr, error) {
		return func(string) (netip.Addr, error) { return netip.MustParseAddr(ip), nil }
	}
	fails := func(string) (netip.Addr, error) { return netip.Addr{}, errors.New("no route") }
	for _, tc := range []struct {
		name, set, listen, redis string
		local                    func(string) (netip.Addr, error)
		want                     string
	}{
		{"explicit setting wins", "10.9.9.9:7000", ":8087", "10.0.0.2:6379", from("10.0.0.11"), "10.9.9.9:7000"},
		{"same box: redis over loopback", "", ":8087", "127.0.0.1:6379", from("127.0.0.1"), "127.0.0.1:8087"},
		{"own box: private address", "", ":8087", "10.0.0.2:6379", from("10.0.0.11"), "10.0.0.11:8087"},
		{"custom listen port", "", ":9000", "10.0.0.2:6379", from("10.0.0.11"), "10.0.0.11:9000"},
		{"wildcard listen host", "", "0.0.0.0:8087", "10.0.0.2:6379", from("10.0.0.11"), "10.0.0.11:8087"},
		{"listen host names one interface", "", "10.0.0.50:8087", "10.0.0.2:6379", from("10.0.0.11"), "10.0.0.50:8087"},
		{"no redis", "", ":8087", "", from("10.0.0.11"), "127.0.0.1:8087"},
		{"local address unknown", "", ":8087", "10.0.0.2:6379", fails, "127.0.0.1:8087"},
		{"ipv4-mapped is unmapped", "", ":8087", "10.0.0.2:6379", from("::ffff:10.0.0.11"), "10.0.0.11:8087"},
		{"ipv6", "", ":8087", "[fd00::2]:6379", from("fd00::11"), "[fd00::11]:8087"},
		{"unreadable listen address is passed through", "", "8087", "10.0.0.2:6379", from("10.0.0.11"), "8087"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rtcAdvertise(tc.set, tc.listen, tc.redis, tc.local); got != tc.want {
				t.Fatalf("rtcAdvertise = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLocalAddrForLoopback: reaching a loopback address uses loopback.
func TestLocalAddrForLoopback(t *testing.T) {
	a, err := localAddrFor("127.0.0.1:6379")
	if err != nil {
		t.Fatal(err)
	}
	if !a.IsLoopback() {
		t.Fatalf("local address for 127.0.0.1 = %v, want loopback", a)
	}
}
