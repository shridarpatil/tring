package main

import (
	"fmt"
	"strings"
)

// checkRedisBus decides whether a role may start with the Redis parts that
// came up: the cache behind the presence store, the event publisher and the
// hub (the event subscriber). Rings are decided from the presence store and
// travel the bus between the gateway running a call and the api holding the
// agent's presence socket, declines and kicks the other way, so the store and
// the bus must be the same kind: all three on Redis (shared by every gateway
// and api), or none (in-process store and bus, both roles in one process).
// Anything in between rings agents nobody can reach, or loses rings, without
// an error anywhere: refuse to start and name what failed. role prefixes the
// error; it names no address or secret.
func checkRedisBus(role string, cacheUp, publisherUp, hubUp bool) error {
	if cacheUp == publisherUp && publisherUp == hubUp {
		return nil
	}
	var up, down []string
	for _, p := range []struct {
		name string
		ok   bool
	}{
		{"cache (agent presence)", cacheUp},
		{"event publisher (agent messages out)", publisherUp},
		{"event subscriber (agent messages in)", hubUp},
	} {
		if p.ok {
			up = append(up, p.name)
		} else {
			down = append(down, p.name)
		}
	}
	return fmt.Errorf("%s: Redis is only partly reachable (up: %s; failed: %s); "+
		"presence and agent rings must both use Redis or both run in-process — "+
		"fix TRING_REDIS_ADDR / Redis, %s",
		role, strings.Join(up, ", "), strings.Join(down, ", "), withoutRedisHint(role))
}

// withoutRedisHint says when role may run without Redis at all: only beside
// the other role in the same process, which an unset TRING_REDIS_ADDR alone
// does not give it.
func withoutRedisHint(role string) string {
	if role == "api" {
		return "or unset it only if this process also runs the gateway role " +
			"(an api alone without Redis refuses agents' presence sockets)"
	}
	return "or unset it only if this process also runs the api role " +
		"(a gateway alone without Redis can ring no agent)"
}

// apiHoldsPresence says whether the api role holds agents' presence sockets:
// with Redis (a gateway anywhere rings them over it), or without it beside the
// gateway role in the same process (one in-process bus and store). An api
// alone without Redis has no gateway that could ring an agent: it refuses
// register, as it refuses every /rtc socket.
func apiHoldsPresence(redisUp, hasGateway bool) bool { return redisUp || hasGateway }
