package routing

import (
	"context"
	"time"
)

// FilterAvailable keeps only agents that are present-available (online, not
// on_call) AND not currently reserved (being rung by another caller). Reading
// the SHARED presence store is what makes routing cross-plane: a phone call on
// the FreeSWITCH side marks an agent on_call, and the pion side filters it out
// here (and vice-versa). When presence is disabled it still excludes reserved
// agents — the caller decides whether filtering applies at all (e.g. the ESL
// plane skips it for the legacy direct-SIP transport, where FreeSWITCH fails
// dead legs itself). A nil reservation store skips the reservation check.
//
// The batched reads are bounded by filterReadTimeout, and a batched read that
// fails or times out leaves no one for this pass (fail closed): a queued
// caller re-checks every 250 ms, and falling back to one unbounded read per
// member against a Redis that just failed would hold the caller in silence
// for a read timeout per member. Without Redis, presence is either off or in
// process, and reservations are in process, so nothing here can fail.
func FilterAvailable(ctx context.Context, pres availability, res Reservations, tenantID string, sips []string) []string {
	// Fresh slice — do NOT reuse sips' backing array, which would corrupt the
	// caller's member list across queue-poll iterations.
	avail := make([]string, 0, len(sips))
	if len(sips) == 0 {
		return avail
	}
	rctx, cancel := context.WithTimeout(ctx, filterReadTimeout)
	defer cancel()
	// One round trip each for the team's reservations and presence when Redis
	// can batch them: per-member reads multiply fast on a busy day.
	var reserved map[string]bool
	if br, ok := res.(batchReserved); ok {
		keys := make([]string, len(sips))
		for i, sip := range sips {
			keys[i] = ResKey(tenantID, sip)
		}
		if reserved, ok = br.ReservedMany(rctx, keys); !ok {
			return avail
		}
	}
	presenceOn := pres != nil && pres.Enabled()
	var present map[string]bool
	if presenceOn {
		var ok bool
		if present, ok = pres.AvailableMany(rctx, tenantID, sips); !ok {
			return avail
		}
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
		if presenceOn && !present[sip] {
			continue
		}
		avail = append(avail, sip)
	}
	return avail
}

// filterReadTimeout bounds FilterAvailable's batched reads, as the gateway
// bounds every other Redis read on a ring path.
const filterReadTimeout = 500 * time.Millisecond

// availability is the presence FilterAvailable reads (*presence.Store).
type availability interface {
	Enabled() bool
	AvailableMany(ctx context.Context, tenant string, sips []string) (map[string]bool, bool)
}

// batchReserved is a Reservations that can check many keys at once.
type batchReserved interface {
	ReservedMany(ctx context.Context, keys []string) (map[string]bool, bool)
}
