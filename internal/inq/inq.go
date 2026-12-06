// Package inq is the inbound call queue. FreeSWITCH parks each inbound carrier
// call unanswered (ringing); the api adds it here once, and a gateway with a
// free slot pulls the oldest, asks the api to bridge it over, and admits only
// the INVITE it asked for. Gateways never get handed a call: they take one
// when they can serve it, so load spreads by capacity with no picker.
//
// A caller who hangs up before a gateway took the call becomes a missed call:
// it moves to a second list that a gateway reads to write the call record, so
// the record has one writer whether or not the call was ever answered.
//
// Every call has a marker (DID, caller, park time, and the gateway that pulled
// it) that lives as long as the call waits or is being bridged; the lists hold
// only IDs. Each step is one Lua script, so a hangup racing a pull, or a
// gateway dying mid-bridge, leaves no call both queued and in flight, and no
// ghost entries.
//
// No key outlives its call. Lists empty out as calls move on (Redis deletes an
// empty list); a marker goes when the call is taken or hangs up, a missed
// call's details when its record is written. Each also has a backstop for the
// step that never ran: markers and missed details expire, unread bridge
// requests expire, and Sweep removes list entries whose call is gone.
//
// The scripts build keys from arguments, so this needs a single
// Redis node, not Redis Cluster (like internal/cache).
package inq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	prefix            = "tring:inq:"
	waitingKey        = prefix + "waiting"
	bridgeKey         = prefix + "bridge"
	inflightPfx       = prefix + "inflight:"
	markPfx           = prefix + "call:"
	missedListKey     = prefix + "missed"
	missedInflightPfx = prefix + "missed:inflight:"
	missedPfx         = prefix + "missed:call:"
)

// markTTL bounds a marker whose hangup the api never saw (an ESL outage): no
// caller waits an hour. The sweeper drops queue entries whose marker is gone.
const markTTL = time.Hour

// missedTTL is how long a missed call waits for a gateway to record it. It
// covers a night with no gateway running; past that the record is given up.
const missedTTL = 24 * time.Hour

// requeueTimeout bounds giving back a call whose claim failed, on a fresh
// context: the caller's may be the one that just expired.
const requeueTimeout = 2 * time.Second

// Call is one parked inbound call.
type Call struct {
	ID       string    // FreeSWITCH UUID of the carrier leg
	DID      string    // the dialled number
	From     string    // the caller's number
	Source   string    // the channel it came in on: "phone" | "whatsapp"
	ParkedAt time.Time // when it parked: the call's start time if it is missed
}

// Missed is a call whose caller hung up before a gateway took it.
type Missed struct {
	Call
	EndedAt time.Time
}

// Queue is the inbound queue in one Redis.
type Queue struct{ rdb *redis.Client }

// New returns the queue in rdb.
func New(rdb *redis.Client) *Queue { return &Queue{rdb: rdb} }

func markKey(call string) string         { return markPfx + call }
func missedKey(call string) string       { return missedPfx + call }
func inflightKey(gw string) string       { return inflightPfx + gw }
func missedInflightKey(gw string) string { return missedInflightPfx + gw }
func gatewayOf(key, pfx string) string   { return strings.TrimPrefix(key, pfx) }
func ms(t time.Time) int64               { return t.UnixMilli() }
func fromMS(v any) time.Time {
	n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
	return time.UnixMilli(n)
}
func str(v any) string     { s, _ := v.(string); return s }
func isNil(err error) bool { return errors.Is(err, redis.Nil) }
func fresh() (context.Context, func()) {
	return context.WithTimeout(context.Background(), requeueTimeout)
}
func callOf(id string, f []any) Call {
	return Call{ID: id, DID: str(f[0]), From: str(f[1]), ParkedAt: fromMS(f[2]), Source: str(f[3])}
}
func complete(f []any, n int) bool { return len(f) >= n && f[0] != nil }
func scanAll(ctx context.Context, rdb *redis.Client, pattern string, fn func(key string) error) error {
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, pattern, 100).Result()
		if err != nil {
			return err
		}
		for _, k := range keys {
			if err := fn(k); err != nil {
				return err
			}
		}
		if cursor = next; cursor == 0 {
			return nil
		}
	}
}

var enqueueScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('HSET', KEYS[1], 'did', ARGV[2], 'from', ARGV[3], 'at', ARGV[4], 'src', ARGV[6])
redis.call('PEXPIRE', KEYS[1], ARGV[5])
redis.call('RPUSH', KEYS[2], ARGV[1])
return 1`)

// Enqueue adds a parked call at the back of the queue, once: a repeat (the
// call parked again after a failed bridge, or a resync) is a no-op and returns
// false.
func (q *Queue) Enqueue(ctx context.Context, c Call) (bool, error) {
	n, err := enqueueScript.Run(ctx, q.rdb, []string{markKey(c.ID), waitingKey},
		c.ID, c.DID, c.From, ms(c.ParkedAt), markTTL.Milliseconds(), c.Source).Int()
	return n == 1, err
}

// claimScript marks a moved call as gw's. It refuses a call that hung up
// meanwhile (dropping the moved ID) and one the sweeper already gave back.
var claimScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then
  redis.call('LREM', KEYS[2], 0, ARGV[1])
  return false
end
if not redis.call('LPOS', KEYS[2], ARGV[1]) then return false end
redis.call('HSET', KEYS[1], 'gw', ARGV[2])
return redis.call('HMGET', KEYS[1], 'did', 'from', 'at', 'src')`)

// Pull waits up to wait for the oldest call and moves it to gw's in-flight
// list. ok is false when none came (or it hung up as it was taken).
func (q *Queue) Pull(ctx context.Context, gw string, wait time.Duration) (c Call, ok bool, err error) {
	id, err := q.rdb.BLMove(ctx, waitingKey, inflightKey(gw), "LEFT", "RIGHT", wait).Result()
	if isNil(err) {
		return Call{}, false, nil
	}
	if err != nil {
		return Call{}, false, err
	}
	f, err := claimScript.Run(ctx, q.rdb, []string{markKey(id), inflightKey(gw)}, id, gw).Slice()
	if isNil(err) {
		return Call{}, false, nil
	}
	if err != nil {
		// The call is in gw's list but not gw's: give it back now, and if that
		// fails too the sweeper does (Sweep requeues unclaimed entries).
		rctx, cancel := fresh()
		defer cancel()
		_, _ = q.Requeue(rctx, gw, id)
		return Call{}, false, err
	}
	if !complete(f, 4) {
		return Call{}, false, nil
	}
	return callOf(id, f), true, nil
}

var requeueScript = redis.NewScript(`
if redis.call('LREM', KEYS[2], 0, ARGV[1]) == 0 then return 0 end
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
redis.call('HDEL', KEYS[1], 'gw')
redis.call('LPUSH', KEYS[3], ARGV[1])
return 1`)

// Requeue returns a call gw pulled but couldn't take (its INVITE never came,
// or gw died) to the FRONT of the queue: it has waited longest. A call that
// ended meanwhile, or that gw no longer holds, is left alone.
func (q *Queue) Requeue(ctx context.Context, gw, call string) (bool, error) {
	n, err := requeueScript.Run(ctx, q.rdb, []string{markKey(call), inflightKey(gw), waitingKey}, call).Int()
	return n == 1, err
}

var doneScript = redis.NewScript(`
if redis.call('LREM', KEYS[2], 0, ARGV[1]) == 0 then return 0 end
redis.call('DEL', KEYS[1])
return 1`)

// Done records that gw took the call (its INVITE arrived): it leaves the queue
// for good and gw now owns its call record. false when gw doesn't hold it
// (requeued, or hung up meanwhile): the INVITE must then be refused.
func (q *Queue) Done(ctx context.Context, gw, call string) (bool, error) {
	n, err := doneScript.Run(ctx, q.rdb, []string{markKey(call), inflightKey(gw)}, call).Int()
	return n == 1, err
}

// hangupScript turns a call still in the queue into a missed call. A call with
// no marker was taken by a gateway (Done) or already handled: nothing to do.
var hangupScript = redis.NewScript(`
redis.call('LREM', KEYS[2], 0, ARGV[1])
if redis.call('EXISTS', KEYS[1]) == 0 then return 0 end
local f = redis.call('HMGET', KEYS[1], 'did', 'from', 'at', 'src', 'gw')
if f[5] then redis.call('LREM', ARGV[2] .. f[5], 0, ARGV[1]) end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[3], 'did', f[1] or '', 'from', f[2] or '', 'at', f[3] or ARGV[3], 'src', f[4] or '', 'ended', ARGV[3])
redis.call('PEXPIRE', KEYS[3], ARGV[4])
redis.call('RPUSH', KEYS[4], ARGV[1])
return 1`)

// Hangup records that a call's carrier leg ended at the given time. missed is
// true when no gateway had taken it: the call is now on the missed list for a
// gateway to record. It is safe to call for every hangup FreeSWITCH reports.
func (q *Queue) Hangup(ctx context.Context, call string, at time.Time) (missed bool, err error) {
	n, err := hangupScript.Run(ctx, q.rdb,
		[]string{markKey(call), waitingKey, missedKey(call), missedListKey},
		call, inflightPfx, ms(at), missedTTL.Milliseconds()).Int()
	return n == 1, err
}

// PullMissed waits up to wait for the oldest missed call and moves it to gw's
// list until gw acknowledges it. ok is false when none came.
func (q *Queue) PullMissed(ctx context.Context, gw string, wait time.Duration) (m Missed, ok bool, err error) {
	id, err := q.rdb.BLMove(ctx, missedListKey, missedInflightKey(gw), "LEFT", "RIGHT", wait).Result()
	if isNil(err) {
		return Missed{}, false, nil
	}
	if err != nil {
		return Missed{}, false, err
	}
	f, err := q.rdb.HMGet(ctx, missedKey(id), "did", "from", "at", "src", "ended").Result()
	if err != nil {
		return Missed{}, false, err // stays in gw's list; the next pull or the sweeper retries
	}
	if !complete(f, 5) {
		// Its details expired: nothing left to record.
		return Missed{}, false, q.rdb.LRem(ctx, missedInflightKey(gw), 0, id).Err()
	}
	return Missed{Call: callOf(id, f), EndedAt: fromMS(f[4])}, true, nil
}

// RequeueMissed gives back a missed call gw could not record (the database
// was down), to the front of the missed list for the next attempt.
func (q *Queue) RequeueMissed(ctx context.Context, gw, call string) error {
	return requeueMissedScript.Run(ctx, q.rdb, []string{missedInflightKey(gw), missedKey(call), missedListKey}, call).Err()
}

// AckMissed records that gw wrote the missed call's record: it is gone.
func (q *Queue) AckMissed(ctx context.Context, gw, call string) error {
	pipe := q.rdb.TxPipeline()
	pipe.LRem(ctx, missedInflightKey(gw), 0, call)
	pipe.Del(ctx, missedKey(call))
	_, err := pipe.Exec(ctx)
	return err
}

var requeueMissedScript = redis.NewScript(`
if redis.call('LREM', KEYS[1], 0, ARGV[1]) == 0 then return 0 end
if redis.call('EXISTS', KEYS[2]) == 0 then return 0 end
redis.call('LPUSH', KEYS[3], ARGV[1])
return 1`)

// Bridge is a gateway's request to send it a call it pulled.
type Bridge struct {
	Call    string `json:"call"`    // FreeSWITCH UUID
	Gateway string `json:"gateway"` // gateway ID
	Target  string `json:"target"`  // the gateway's SIP address on the private network (host:port)
}

// bridgeTTL drops bridge requests nobody read: with the api down they would
// pile up, and each is useless once its gateway has given the call back.
const bridgeTTL = time.Minute

// RequestBridge asks the api to bridge a pulled call to the gateway.
func (q *Queue) RequestBridge(ctx context.Context, b Bridge) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	pipe := q.rdb.TxPipeline()
	pipe.RPush(ctx, bridgeKey, raw)
	pipe.Expire(ctx, bridgeKey, bridgeTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// Holds reports whether gw still holds call: pulled, not yet arrived, not
// given back and not hung up. The api checks it before moving the call, so a
// request read late never pulls away a call that is by now somewhere else.
func (q *Queue) Holds(ctx context.Context, gw, call string) (bool, error) {
	owner, err := q.rdb.HGet(ctx, markKey(call), "gw").Result()
	if isNil(err) {
		return false, nil
	}
	return owner == gw && gw != "", err
}

// NextBridge waits up to wait for a bridge request. ok is false when none came.
func (q *Queue) NextBridge(ctx context.Context, wait time.Duration) (b Bridge, ok bool, err error) {
	res, err := q.rdb.BLPop(ctx, wait, bridgeKey).Result()
	if isNil(err) {
		return Bridge{}, false, nil
	}
	if err != nil {
		return Bridge{}, false, err
	}
	if err := json.Unmarshal([]byte(res[1]), &b); err != nil {
		return Bridge{}, false, fmt.Errorf("inq: bad bridge request: %w", err)
	}
	return b, true, nil
}

// Sweep repairs the queue (the api runs it every few seconds). live reports
// whether a gateway is still running. Calls go back to the front when their
// gateway isn't live, or when it never finished claiming them (a Redis error
// between the two steps of a pull); a dead gateway's missed calls go back to
// the missed list; waiting entries whose call has no marker (its hangup was
// never seen) are dropped. It returns how many calls it requeued and dropped.
func (q *Queue) Sweep(ctx context.Context, live func(gw string) bool) (requeued, dropped int, err error) {
	err = scanAll(ctx, q.rdb, inflightPfx+"*", func(k string) error {
		gw := gatewayOf(k, inflightPfx)
		alive := live(gw)
		calls, err := q.rdb.LRange(ctx, k, 0, -1).Result()
		if err != nil {
			return err
		}
		// Oldest first ends up at the front: requeue in reverse.
		for i := len(calls) - 1; i >= 0; i-- {
			if alive {
				owner, err := q.rdb.HGet(ctx, markKey(calls[i]), "gw").Result()
				if err != nil && !isNil(err) {
					return err
				}
				if owner == gw {
					continue // claimed and on its way
				}
			}
			ok, err := q.Requeue(ctx, gw, calls[i])
			if err != nil {
				return err
			}
			if ok {
				requeued++
			}
		}
		return nil
	})
	if err != nil {
		return requeued, dropped, err
	}
	err = scanAll(ctx, q.rdb, missedInflightPfx+"*", func(k string) error {
		alive := live(gatewayOf(k, missedInflightPfx))
		calls, err := q.rdb.LRange(ctx, k, 0, -1).Result()
		if err != nil {
			return err
		}
		for i := len(calls) - 1; i >= 0; i-- {
			if alive {
				// Being recorded. Only an entry whose details expired is
				// dropped; the script below does that and nothing else.
				if n, err := q.rdb.Exists(ctx, missedKey(calls[i])).Result(); err != nil {
					return err
				} else if n == 1 {
					continue
				}
			}
			if err := requeueMissedScript.Run(ctx, q.rdb, []string{k, missedKey(calls[i]), missedListKey}, calls[i]).Err(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return requeued, dropped, err
	}
	// Missed calls no gateway recorded before their details expired.
	missed, err := q.rdb.LRange(ctx, missedListKey, 0, -1).Result()
	if err != nil {
		return requeued, dropped, err
	}
	for _, call := range missed {
		n, err := q.rdb.Exists(ctx, missedKey(call)).Result()
		if err != nil {
			return requeued, dropped, err
		}
		if n == 0 {
			if err := q.rdb.LRem(ctx, missedListKey, 0, call).Err(); err != nil {
				return requeued, dropped, err
			}
			dropped++
		}
	}
	waiting, err := q.rdb.LRange(ctx, waitingKey, 0, -1).Result()
	if err != nil {
		return requeued, dropped, err
	}
	for _, call := range waiting {
		n, err := q.rdb.Exists(ctx, markKey(call)).Result()
		if err != nil {
			return requeued, dropped, err
		}
		if n == 0 {
			if err := q.rdb.LRem(ctx, waitingKey, 0, call).Err(); err != nil {
				return requeued, dropped, err
			}
			dropped++
		}
	}
	return requeued, dropped, nil
}

// Known reports whether call is in the queue (waiting or being taken).
func (q *Queue) Known(ctx context.Context, call string) (bool, error) {
	n, err := q.rdb.Exists(ctx, markKey(call)).Result()
	return n == 1, err
}

// Depth returns how many calls wait for a gateway and how many missed calls
// wait to be recorded (for logs and the dashboard).
func (q *Queue) Depth(ctx context.Context) (waiting, missed int64, err error) {
	pipe := q.rdb.Pipeline()
	w, m := pipe.LLen(ctx, waitingKey), pipe.LLen(ctx, missedListKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, 0, err
	}
	return w.Val(), m.Val(), nil
}
