package main

import (
	"strings"
	"testing"
)

func TestCheckGatewayBus(t *testing.T) {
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
		err := checkGatewayBus(tc.cache, tc.pub, tc.hub)
		if (err == nil) != tc.ok {
			t.Errorf("cache=%v pub=%v hub=%v: err = %v, want ok=%v", tc.cache, tc.pub, tc.hub, err, tc.ok)
			continue
		}
		if err == nil {
			continue
		}
		_, failed, _ := strings.Cut(err.Error(), "failed: ")
		failed, _, _ = strings.Cut(failed, "); ")
		for _, name := range tc.failed {
			if !strings.Contains(failed, name) {
				t.Errorf("cache=%v pub=%v hub=%v: %q does not name %q as failed", tc.cache, tc.pub, tc.hub, err, name)
			}
		}
		if n := strings.Count(failed, ",") + 1; n != len(tc.failed) {
			t.Errorf("cache=%v pub=%v hub=%v: failed list %q, want %d parts", tc.cache, tc.pub, tc.hub, failed, len(tc.failed))
		}
	}
}
