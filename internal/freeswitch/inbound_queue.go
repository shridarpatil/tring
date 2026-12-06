package freeswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/percipia/eslgo"
	"github.com/percipia/eslgo/command"

	"github.com/shridarpatil/tring/internal/inq"
)

// The inbound queue, FreeSWITCH side (internal/inq). FreeSWITCH parks each
// inbound carrier call ringing (dialplan public.xml) and marks the channel
// tring_queue=1. This hears the park over ESL and queues the call; a gateway
// that pulls it asks for a bridge, and this sends the call there (dialplan
// tring_pull.xml). A call that hangs up while still queued becomes a missed
// call for a gateway to record. ESL stays on loopback: gateways never reach it.

// Channel variables the dialplans set on a queued call.
const (
	queueVar  = "variable_tring_queue"  // "1" on a queued inbound call
	didVar    = "variable_tring_did"    // the dialed number
	sourceVar = "variable_tring_source" // "phone" | "whatsapp"; unset means phone
)

// undef is FreeSWITCH's reply to uuid_getvar for a variable that isn't set.
const undef = "_undef_"

// bridgeWorkers bounds concurrent bridges: each is two ESL commands on fresh
// connections, and a burst of pulls must not open hundreds at once.
const bridgeWorkers = 16

// sweepEvery is how often the queue is repaired (internal/inq Sweep).
const sweepEvery = 5 * time.Second

// resyncEvery is how often parked calls are re-read from FreeSWITCH, so one
// whose park event was lost (a missed ESL frame, a failed Redis write) still
// gets queued rather than ringing until its park limit.
const resyncEvery = 10 * time.Second

// ParsePrefixes reads a comma-separated list of CIDRs: the private addresses
// gateways run on, the only places a queued call may be sent.
func ParsePrefixes(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range strings.Split(list, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, fmt.Errorf("gateway CIDR %q: %w", item, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// RunInboundQueue serves the inbound queue until ctx ends: it queues parked
// calls, turns ones that hang up into missed calls, bridges pulled calls to
// their gateway, and sweeps calls stranded on a dead gateway back into the
// queue. live reports the gateways that are running; allow is where a call may
// be sent (ParsePrefixes). It blocks.
func (c *Client) RunInboundQueue(ctx context.Context, q *inq.Queue, live func(context.Context) (map[string]bool, error), allow []netip.Prefix, log *slog.Logger) {
	log = log.With("component", "inbound-queue")
	go c.watchParks(ctx, q, log)
	go c.bridgeCalls(ctx, q, allow, log)
	go func() {
		t := time.NewTicker(resyncEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				resyncParked(ctx, c.Command, q, log)
			}
		}
	}()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			gws, err := live(ctx)
			if err != nil {
				log.Warn("sweep skipped: live gateways unknown", "err", err)
				continue
			}
			requeued, dropped, err := q.Sweep(ctx, func(gw string) bool { return gws[gw] })
			if err != nil {
				log.Warn("sweep failed", "err", err)
			} else if requeued+dropped > 0 {
				log.Warn("swept the inbound queue", "requeued", requeued, "dropped", dropped)
			}
		}
	}
}

// watchParks keeps an ESL event connection open (reconnecting with backoff),
// queueing parked calls and marking hung-up ones. Each (re)connect first
// re-reads the calls already parked: events sent while it was down are lost.
func (c *Client) watchParks(ctx context.Context, q *inq.Queue, log *slog.Logger) {
	backoff := time.Second
	for ctx.Err() == nil {
		gone := make(chan struct{})
		conn, err := eslgo.Dial(c.addr, c.password, func() { close(gone) })
		if err != nil {
			log.Error("ESL event connection failed; parked calls are not queued", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 30*time.Second)
			continue
		}
		backoff = time.Second
		conn.RegisterEventListener(eslgo.EventListenAll, func(ev *eslgo.Event) { onQueueEvent(ctx, q, ev, log) })
		if _, err := conn.SendCommand(ctx, command.Event{Format: "plain", Listen: []string{"CHANNEL_PARK", "CHANNEL_HANGUP_COMPLETE"}}); err != nil {
			log.Error("ESL event subscribe failed", "err", err)
			conn.Close()
			continue
		}
		resyncParked(ctx, connAPI(conn), q, log)
		select {
		case <-ctx.Done():
			conn.Close()
			return
		case <-gone:
			log.Warn("ESL event connection lost; reconnecting")
		}
	}
}

// eventTime is when FreeSWITCH raised ev (Event-Date-Timestamp, microseconds),
// or now if it carries none.
func eventTime(ev *eslgo.Event) time.Time {
	if us, err := strconv.ParseInt(ev.GetHeader("Event-Date-Timestamp"), 10, 64); err == nil && us > 0 {
		return time.UnixMicro(us)
	}
	return time.Now()
}

// sourceOr returns a queued call's channel, phone unless the dialplan said
// otherwise.
func sourceOr(v string) string {
	if v == "" || v == undef {
		return "phone"
	}
	return v
}

// onQueueEvent queues a parked queued call, and reports the hangup of any
// queued call: one no gateway took becomes a missed call (inq.Hangup), one a
// gateway took is that gateway's and nothing happens here.
func onQueueEvent(ctx context.Context, q *inq.Queue, ev *eslgo.Event, log *slog.Logger) {
	if ev.GetHeader(queueVar) != "1" {
		return
	}
	call := ev.GetHeader("Unique-ID")
	if _, err := uuid.Parse(call); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch ev.GetName() {
	case "CHANNEL_PARK":
		c := inq.Call{
			ID: call, DID: ev.GetHeader(didVar), From: ev.GetHeader("Caller-Caller-ID-Number"),
			Source: sourceOr(ev.GetHeader(sourceVar)), ParkedAt: eventTime(ev),
		}
		if _, err := q.Enqueue(ctx, c); err != nil {
			log.Error("could not queue a parked call; the resync will retry", "call", call, "err", err)
		}
	case "CHANNEL_HANGUP_COMPLETE":
		missed, err := q.Hangup(ctx, call, eventTime(ev))
		if err != nil {
			log.Warn("could not mark an ended call; it is dropped when its marker expires", "call", call, "err", err)
		} else if missed {
			log.Info("call ended before a gateway took it: missed", "call", call)
		}
	}
}

// apiFunc runs one FreeSWITCH API command and returns its reply.
type apiFunc func(ctx context.Context, cmd, args string) (string, error)

// connAPI runs API commands on an open ESL connection.
func connAPI(conn *eslgo.Conn) apiFunc {
	return func(ctx context.Context, cmd, args string) (string, error) {
		resp, err := conn.SendCommand(ctx, command.API{Command: cmd, Arguments: args})
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(resp.GetReply()), nil
	}
}

// resyncParked queues the queued calls parked in FreeSWITCH that the queue
// doesn't know (Enqueue is idempotent; known ones aren't even looked at).
func resyncParked(ctx context.Context, api apiFunc, q *inq.Queue, log *slog.Logger) {
	reply, err := api(ctx, "show", "channels as json")
	if err != nil {
		log.Warn("parked-call resync failed", "err", err)
		return
	}
	var out struct {
		Rows []struct {
			UUID        string `json:"uuid"`
			Application string `json:"application"`
			CIDNum      string `json:"cid_num"`
			Created     string `json:"created_epoch"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(reply), &out); err != nil {
		return // no channels: FreeSWITCH answers "+OK" rather than JSON rows
	}
	for _, r := range out.Rows {
		if r.Application != "park" {
			continue
		}
		if _, err := uuid.Parse(r.UUID); err != nil {
			continue
		}
		if known, err := q.Known(ctx, r.UUID); err != nil || known {
			continue
		}
		queued, err1 := api(ctx, "uuid_getvar", r.UUID+" tring_queue")
		did, err2 := api(ctx, "uuid_getvar", r.UUID+" tring_did")
		source, err3 := api(ctx, "uuid_getvar", r.UUID+" tring_source")
		if err1 != nil || err2 != nil || err3 != nil || queued != "1" {
			continue
		}
		parked := time.Now()
		if sec, err := strconv.ParseInt(r.Created, 10, 64); err == nil && sec > 0 {
			parked = time.Unix(sec, 0)
		}
		c := inq.Call{ID: r.UUID, DID: did, From: r.CIDNum, Source: sourceOr(source), ParkedAt: parked}
		if ok, err := q.Enqueue(ctx, c); err != nil {
			log.Warn("parked-call resync: queue failed", "call", r.UUID, "err", err)
		} else if ok {
			log.Warn("parked call was missing from the queue; queued", "call", r.UUID)
		}
	}
}

// bridgeCalls sends each pulled call to the gateway that asked for it.
func (c *Client) bridgeCalls(ctx context.Context, q *inq.Queue, allow []netip.Prefix, log *slog.Logger) {
	sem := make(chan struct{}, bridgeWorkers)
	for ctx.Err() == nil {
		b, ok, err := q.NextBridge(ctx, 2*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("bridge request read failed", "err", err)
				time.Sleep(time.Second)
			}
			continue
		}
		if !ok {
			continue
		}
		sem <- struct{}{}
		go func() {
			defer func() { <-sem }()
			err := bridgeToGateway(ctx, c.Command, q, allow, b)
			switch {
			case errors.Is(err, errNotHeld):
				// Read late: the gateway gave the call back, or the caller left.
				log.Info("bridge request skipped: the gateway no longer holds the call", "call", b.Call, "gateway", b.Gateway)
			case err != nil:
				// The gateway's pull times out and requeues the call (or the
				// sweeper does, if it died); a call that hung up is just gone.
				log.Warn("bridge to gateway failed", "call", b.Call, "gateway", b.Gateway, "err", err)
			}
		}()
	}
}

var (
	// errBadBridge is a bridge request that names no valid call, or an address
	// that is not a gateway's.
	errBadBridge = errors.New("invalid bridge request")
	// errNotHeld is a bridge request whose gateway no longer holds the call.
	errNotHeld = errors.New("gateway does not hold the call")
)

// bridgeToGateway moves a parked call into the tring_pull context, which
// bridges it to target with X-Tring-Call naming it. Both values reach ESL, so
// they are checked strictly here first, and the target must be an address
// gateways run on: Redis is not trusted to say where a caller is sent. The
// call is moved only while the asking gateway still holds it, so a request
// read late never pulls a call away from the gateway that has since taken it.
func bridgeToGateway(ctx context.Context, api apiFunc, q *inq.Queue, allow []netip.Prefix, b inq.Bridge) error {
	if _, err := uuid.Parse(b.Call); err != nil {
		return fmt.Errorf("%w: call %q", errBadBridge, b.Call)
	}
	target, err := netip.ParseAddrPort(b.Target)
	if err != nil {
		return fmt.Errorf("%w: target %q", errBadBridge, b.Target)
	}
	allowed := false
	for _, p := range allow {
		allowed = allowed || p.Contains(target.Addr().Unmap())
	}
	if !allowed {
		return fmt.Errorf("%w: target %s is outside the gateway addresses", errBadBridge, target)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	held, err := q.Holds(ctx, b.Gateway, b.Call)
	if err != nil {
		return err
	}
	if !held {
		return errNotHeld
	}
	if _, err := api(ctx, "uuid_setvar_multi", b.Call+" tring_target="+target.String()+";tring_call="+b.Call); err != nil {
		return err
	}
	_, err = api(ctx, "uuid_transfer", b.Call+" tring_pull XML tring_pull")
	return err
}
