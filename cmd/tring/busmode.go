package main

import (
	"fmt"
	"strings"
)

// checkGatewayBus decides whether the gateway role may start with the Redis
// parts that came up: the cache behind the presence store, the event
// publisher it sends rings on, and the hub it receives them with. Rings are
// decided from the presence store and delivered over the bus, so the two must
// be the same kind: all three on Redis (presence and rings shared with every
// gateway), or none (in-process store and bus, one gateway). Anything in
// between rings agents this gateway can never reach, or loses rings for
// agents on other gateways, without an error anywhere: refuse to start and
// name what failed.
func checkGatewayBus(cacheUp, publisherUp, hubUp bool) error {
	if cacheUp == publisherUp && publisherUp == hubUp {
		return nil
	}
	var up, down []string
	for _, p := range []struct {
		name string
		ok   bool
	}{
		{"cache (agent presence)", cacheUp},
		{"event publisher (agent rings out)", publisherUp},
		{"event subscriber (agent rings in)", hubUp},
	} {
		if p.ok {
			up = append(up, p.name)
		} else {
			down = append(down, p.name)
		}
	}
	return fmt.Errorf("gateway: Redis is only partly reachable (up: %s; failed: %s); "+
		"presence and agent rings must both use Redis or both run in-process — "+
		"fix TRING_REDIS_ADDR / Redis, or unset it to run a single gateway without Redis",
		strings.Join(up, ", "), strings.Join(down, ", "))
}
