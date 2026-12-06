package main

import "testing"

func TestSIPTarget(t *testing.T) {
	for _, c := range []struct{ advertise, listen, want string }{
		{"10.0.1.7", ":5090", "10.0.1.7:5090"},
		{"127.0.0.1", "0.0.0.0:5091", "127.0.0.1:5091"},
		{"fd00::7", ":5090", "[fd00::7]:5090"},
	} {
		got, err := sipTarget(c.advertise, c.listen)
		if err != nil || got != c.want {
			t.Errorf("sipTarget(%q, %q) = %q, %v; want %q", c.advertise, c.listen, got, err, c.want)
		}
	}
	for _, c := range []struct{ advertise, listen string }{
		{"gateway.internal", ":5090"}, // a name: FreeSWITCH is told an IP
		{"0.0.0.0", ":5090"},
		{"", ":5090"},
		{"10.0.1.7", "5090"},
		{"10.0.1.7", "10.0.1.7:"},
	} {
		if got, err := sipTarget(c.advertise, c.listen); err == nil {
			t.Errorf("sipTarget(%q, %q) = %q, want an error", c.advertise, c.listen, got)
		}
	}
}

func TestGatewayCIDRs(t *testing.T) {
	got, err := gatewayCIDRs("127.0.0.0/8, 10.0.1.0/24")
	if err != nil || len(got) != 2 {
		t.Fatalf("gatewayCIDRs = %v, %v; want two prefixes", got, err)
	}
	for _, bad := range []string{"", " , ", "10.0.1.0/33", "not-a-cidr"} {
		if got, err := gatewayCIDRs(bad); err == nil {
			t.Errorf("gatewayCIDRs(%q) = %v, want an error", bad, got)
		}
	}
}
