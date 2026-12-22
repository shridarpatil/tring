package gwbeat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/redis/go-redis/v9"
)

// ErrNoGateway means no live gateway can take the socket.
var ErrNoGateway = errors.New("gwbeat: no gateway available")

// RoomsKey is the Redis set of the rooms gateway id holds.
func RoomsKey(id string) string { return "tring:gw:" + id + ":rooms" }

// RoomKey is the Redis key naming the gateway a room was sent to.
func RoomKey(room string) string { return "tring:gw:room:" + room }

// HoldRoom records that gateway id holds room, for TTL: long enough for the
// gateway's next beat to list the room in its set. It overwrites.
func HoldRoom(ctx context.Context, rdb *redis.Client, id, room string) error {
	if err := rdb.Set(ctx, RoomKey(room), id, TTL).Err(); err != nil {
		return fmt.Errorf("gwbeat: hold room: %w", err)
	}
	return nil
}

// addressed keeps the gateways that can be relayed to, in ID order so every
// tie below breaks the same way for every api.
func addressed(live []Info) []Info {
	var out []Info
	for _, g := range live {
		if g.RTC != "" {
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func find(gws []Info, id string) (Info, bool) {
	for _, g := range gws {
		if g.ID == id {
			return g, true
		}
	}
	return Info{}, false
}

// Locate returns the gateway a socket for room is relayed to: the one that
// lists the room, else the one the room key names, else a new pick that is
// claimed with SET NX so every api (and every socket of the room) agrees.
func Locate(ctx context.Context, rdb *redis.Client, room string) (Info, error) {
	live, err := Live(ctx, rdb)
	if err != nil {
		return Info{}, err
	}
	gws := addressed(live)
	if len(gws) == 0 {
		return Info{}, ErrNoGateway
	}

	// The room set is the truth; one round trip asks every gateway.
	cmds := make([]*redis.BoolCmd, len(gws))
	_, err = rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, g := range gws {
			cmds[i] = p.SIsMember(ctx, RoomsKey(g.ID), room)
		}
		return nil
	})
	if err != nil {
		return Info{}, fmt.Errorf("gwbeat: locate room: %w", err)
	}
	for i, c := range cmds {
		if c.Val() {
			return gws[i], nil
		}
	}

	// Not listed yet: a room just sent to a gateway is only in its key until
	// the gateway's next beat. A draining gateway still holds its rooms.
	held, err := rdb.Get(ctx, RoomKey(room)).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return Info{}, fmt.Errorf("gwbeat: locate room: %w", err)
	}
	if g, ok := find(gws, held); ok {
		return g, nil
	}

	var pick *Info
	for i := range gws {
		g := &gws[i]
		if !g.Draining && (pick == nil || g.Calls < pick.Calls) {
			pick = g // gws is in ID order, so a tie keeps the lowest ID
		}
	}
	if pick == nil {
		return Info{}, ErrNoGateway
	}
	ok, err := rdb.SetNX(ctx, RoomKey(room), pick.ID, TTL).Result()
	if err != nil {
		return Info{}, fmt.Errorf("gwbeat: claim room: %w", err)
	}
	if !ok {
		// Another api claimed it first: follow that claim if it is still live.
		if id, err := rdb.Get(ctx, RoomKey(room)).Result(); err == nil {
			if g, ok := find(gws, id); ok {
				return g, nil
			}
		}
	}
	return *pick, nil
}

// Presence returns the gateway agent presence sockets are relayed to: the
// lowest ID that is not draining, or the lowest ID if all are. Every tab of an
// agent must land on one gateway, and the lowest ID is stable while the set of
// gateways is.
func Presence(ctx context.Context, rdb *redis.Client) (Info, error) {
	live, err := Live(ctx, rdb)
	if err != nil {
		return Info{}, err
	}
	gws := addressed(live)
	if len(gws) == 0 {
		return Info{}, ErrNoGateway
	}
	for _, g := range gws {
		if !g.Draining {
			return g, nil
		}
	}
	return gws[0], nil
}
