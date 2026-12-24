// Package gwbeat announces a live gateway in Redis. Each gateway keeps one
// key, tring:gw:<id>:alive, rewritten every few seconds with a short TTL: its
// live calls, its call limit and whether it is draining. While the key exists
// the gateway is alive; when the process dies it expires, which is how the
// api learns the gateway is gone and returns the calls it held to the inbound
// queue (internal/inq).
//
// A set, tring:gw:ids, lists the IDs so readers find the keys without scanning
// Redis; an ID whose key has expired is dropped from it.
//
// Two more keys let the api find the gateway holding a call room (rooms.go):
// tring:gw:<id>:rooms, the set of rooms gateway id holds, replaced whole on
// every beat so it cannot drift; and tring:gw:room:<room>, a short-lived claim
// written when a room is first sent to a gateway, covering the gap before that
// gateway's next beat lists it.
package gwbeat

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TTL is how long a gateway counts as alive after its last beat. Every is the
// refresh interval: three beats per TTL, so one slow Redis write doesn't make
// a live gateway look dead.
const (
	TTL   = 15 * time.Second
	Every = 5 * time.Second
)

const idsKey = "tring:gw:ids"

// Info is what a gateway announces about itself.
type Info struct {
	ID       string `json:"id"`
	Calls    int    `json:"calls"`         // load, for picking the least busy gateway; a phone call an agent has joined counts twice
	Phone    int    `json:"phone"`         // phone slots in use, counted as Max counts them (a connect call holds two)
	Max      int    `json:"max"`           // phone slots it has (0: no limit known)
	Draining bool   `json:"draining"`      // shutting down: takes no new calls
	RTC      string `json:"rtc,omitempty"` // private host:port of this gateway's /rtc; empty: cannot be relayed to
}

// NewID returns a fresh gateway ID. A gateway takes a new one on every start,
// so a restarted process never inherits work a dead one left behind.
func NewID() string { return uuid.NewString() }

// Key is the Redis key holding id's beat.
func Key(id string) string { return "tring:gw:" + id + ":alive" }

// Run beats every Every with what info and rooms return until ctx ends, then
// deletes the keys so the gateway is gone at once rather than after TTL. It
// blocks.
func Run(ctx context.Context, rdb *redis.Client, info func() Info, rooms func() []string) {
	t := time.NewTicker(Every)
	defer t.Stop()
	for {
		i := info()
		beat(ctx, rdb, i, rooms())
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = rdb.TxPipelined(dctx, func(p redis.Pipeliner) error {
				p.Del(dctx, Key(i.ID), RoomsKey(i.ID)) // best-effort: the TTL removes it anyway
				p.SRem(dctx, idsKey, i.ID)
				return nil
			})
			cancel()
			return
		case <-t.C:
		}
	}
}

// beat writes one heartbeat and, in the same transaction, replaces the room
// set with rooms. Replacing rather than editing means a missed beat can't
// leave a room listed that the gateway no longer holds.
func beat(ctx context.Context, rdb *redis.Client, i Info, rooms []string) {
	raw, _ := json.Marshal(i) // plain fields can't fail to marshal
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = rdb.TxPipelined(wctx, func(p redis.Pipeliner) error {
		p.Set(wctx, Key(i.ID), raw, TTL)
		p.SAdd(wctx, idsKey, i.ID)
		p.Del(wctx, RoomsKey(i.ID))
		if len(rooms) > 0 {
			args := make([]any, len(rooms))
			for n, r := range rooms {
				args[n] = r
			}
			p.SAdd(wctx, RoomsKey(i.ID), args...)
			p.Expire(wctx, RoomsKey(i.ID), TTL)
		}
		return nil
	})
}

// Live lists the live gateways, dropping IDs whose beat has expired.
func Live(ctx context.Context, rdb *redis.Client) ([]Info, error) {
	ids, err := rdb.SMembers(ctx, idsKey).Result()
	if err != nil {
		return nil, fmt.Errorf("gwbeat: list gateways: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = Key(id)
	}
	vals, err := rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("gwbeat: read gateways: %w", err)
	}
	var out []Info
	var dead []any
	for i, v := range vals {
		s, ok := v.(string)
		var info Info
		if !ok || json.Unmarshal([]byte(s), &info) != nil || info.ID != ids[i] {
			dead = append(dead, ids[i])
			continue
		}
		out = append(out, info)
	}
	if len(dead) > 0 {
		_ = rdb.SRem(ctx, idsKey, dead...).Err() // best-effort
	}
	return out, nil
}

// Full reports whether i has no free phone slot. A gateway with no known
// limit is never full.
func (i Info) Full() bool { return i.Max > 0 && i.Phone >= i.Max }
