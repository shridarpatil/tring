package main

import (
	"strings"
	"testing"
)

// TestCheckRedisBus: the gateway, and the api (which holds the agents'
// presence sockets), each start with every Redis part up or none; a partial
// Redis is a startup error naming the role and the parts that failed.
func TestCheckRedisBus(t *testing.T) {
	for _, role := range []string{"gateway", "api"} {
		for _, tc := range []struct {
			cache, pub, hub bool
			ok              bool
			failed          []string
		}{
			{true, true, true, true, nil},
			{false, false, false, true, nil},
			{true, true, false, false, []string{"event subscriber"}},
			{true, false, true, false, []string{"event publisher"}},
			{true, false, false, false, []string{"event publisher", "event subscriber"}},
			{false, true, true, false, []string{"cache"}},
			{false, true, false, false, []string{"cache", "event subscriber"}},
			{false, false, true, false, []string{"cache", "event publisher"}},
		} {
			err := checkRedisBus(role, tc.cache, tc.pub, tc.hub)
			if (err == nil) != tc.ok {
				t.Errorf("%s cache=%v pub=%v hub=%v: err = %v, want ok=%v", role, tc.cache, tc.pub, tc.hub, err, tc.ok)
				continue
			}
			if err == nil {
				continue
			}
			if !strings.HasPrefix(err.Error(), role+": ") {
				t.Errorf("%s: %q does not name the role", role, err)
			}
			_, failed, _ := strings.Cut(err.Error(), "failed: ")
			failed, _, _ = strings.Cut(failed, "); ")
			for _, name := range tc.failed {
				if !strings.Contains(failed, name) {
					t.Errorf("%s cache=%v pub=%v hub=%v: %q does not name %q as failed", role, tc.cache, tc.pub, tc.hub, err, name)
				}
			}
			if n := strings.Count(failed, ",") + 1; n != len(tc.failed) {
				t.Errorf("%s cache=%v pub=%v hub=%v: failed list %q, want %d parts", role, tc.cache, tc.pub, tc.hub, failed, len(tc.failed))
			}
			// Running without Redis is advice for one process with both
			// roles: each role names the one it would need beside it.
			other := map[string]string{"api": "gateway", "gateway": "api"}[role]
			if !strings.Contains(err.Error(), "also runs the "+other+" role") {
				t.Errorf("%s: %q does not say it may run without Redis only beside the %s role", role, err, other)
			}
		}
	}
}

// TestAPIHoldsPresence: the api holds presence sockets with Redis, or without
// it beside a gateway in the same process; an api alone without Redis does
// not (it refuses /rtc, as before).
func TestAPIHoldsPresence(t *testing.T) {
	for _, tc := range []struct {
		redis, gateway, want bool
	}{
		{true, true, true},
		{true, false, true},
		{false, true, true},
		{false, false, false},
	} {
		if got := apiHoldsPresence(tc.redis, tc.gateway); got != tc.want {
			t.Errorf("redis=%v gateway=%v: %v, want %v", tc.redis, tc.gateway, got, tc.want)
		}
	}
}
