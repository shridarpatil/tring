package routing

import (
	"context"

	"github.com/shridarpatil/tring/internal/presence"
)

// FilterAvailable keeps only agents that are present-available (online, not
// on_call) AND not currently reserved (being rung by another caller). Reading
// the SHARED presence store is what makes routing cross-plane: a phone call on
// the FreeSWITCH side marks an agent on_call, and the pion side filters it out
// here (and vice-versa). When presence is disabled it still excludes reserved
// agents — the caller decides whether filtering applies at all (e.g. the ESL
// plane skips it for the legacy direct-SIP transport, where FreeSWITCH fails
// dead legs itself). A nil reservation store skips the reservation check.
func FilterAvailable(ctx context.Context, pres *presence.Store, res Reservations, tenantID string, sips []string) []string {
	// Fresh slice — do NOT reuse sips' backing array, which would corrupt the
	// caller's member list across queue-poll iterations.
	avail := make([]string, 0, len(sips))
	// One round trip each for the team's reservations and presence when Redis
	// can batch them: a queued caller re-checks every 250 ms, so per-member
	// reads multiply fast on a busy day. Per-member reads otherwise.
	var reserved, present map[string]bool
	if br, ok := res.(batchReserved); ok && len(sips) > 0 {
		keys := make([]string, len(sips))
		for i, sip := range sips {
			keys[i] = ResKey(tenantID, sip)
		}
		reserved, _ = br.ReservedMany(ctx, keys)
	}
	if pres != nil && pres.Enabled() && len(sips) > 0 {
		present, _ = pres.AvailableMany(ctx, tenantID, sips)
	}
	for _, sip := range sips {
		switch {
		case reserved != nil:
			if reserved[ResKey(tenantID, sip)] {
				continue
			}
		case res != nil && res.Reserved(ctx, ResKey(tenantID, sip)):
			continue
		}
		switch {
		case pres == nil || !pres.Enabled():
		case present != nil:
			if !present[sip] {
				continue
			}
		case !pres.Available(ctx, tenantID, sip):
			continue
		}
		avail = append(avail, sip)
	}
	return avail
}

// batchReserved is a Reservations that can check many keys at once.
type batchReserved interface {
	ReservedMany(ctx context.Context, keys []string) (map[string]bool, bool)
}
