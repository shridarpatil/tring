package brain

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/shridarpatil/tring/internal/media/ivrdrive"
	"github.com/shridarpatil/tring/internal/queuekeys"
	"github.com/shridarpatil/tring/internal/routing"
)

// Teams resolves team membership + queue config (flowstore.Teams satisfies it).
type Teams interface {
	TeamSIPs(ctx context.Context, tenant uuid.UUID, team string) ([]string, error)
	TeamConfig(ctx context.Context, tenant uuid.UUID, team string) (routing.TeamConfig, bool, error)
}

// RingTransport is what a plug supplies so the brain can ring agents on it: per
// transfer, the live candidate source + the routing Effects (how to ring/hold/
// detect-answer on this channel) + a cleanup run after the loop. The brain owns
// team resolution + the routing.Router queue/ring loop; the plug owns the wires.
// strategy is the resolved team strategy (e.g. "round_robin") so the transport
// can drive one-at-a-time vs ring-all behaviour inside its Effects adapter.
// members returns the target's current member SIPs (nil when ringAll); it is
// re-evaluated while the caller waits so agents added to a team mid-queue are
// rung.
type RingTransport interface {
	Prepare(ctx context.Context, roomID string, t ivrdrive.Target, ringAll bool, members func(context.Context) []string, strategy, moh string) (candidates func(context.Context) []string, eff routing.Effects, cleanup func())
}

// HandoffWaiter is an OPTIONAL transport capability. After an agent answers a
// transfer, the brain asks the transport to block until the bridged call ends,
// so a node wired to the transfer's "completed" edge runs AFTER the agent hangs
// up (to the caller only) rather than the instant the agent picks up. It returns
// resume=true when the caller is still on the line (continue the flow), or
// false when the call is over / the caller left (stop the flow). A
// transport that doesn't implement this keeps the legacy behaviour: "completed"
// fires as soon as an agent answers. On resume, outcome is the Transfer node
// outcome to continue with: "completed" once the agent left, or a failure
// ("queue_timeout" / "no_answer") when the agent handed the call on with a
// transfer nobody took.
type HandoffWaiter interface {
	AwaitHandoffEnd(ctx context.Context, roomID string) (outcome string, resume bool)
}

// QueueStints records each caller's wait in a team queue (one stint per
// routing.Router.Run) for SLA reporting; *callcdr.Log implements it.
// QueueEnter returns the stint id, or uuid.Nil when it couldn't be recorded;
// QueueLeave closes it with answered | timeout | transferred | abandoned.
// Best-effort: neither may affect routing.
type QueueStints interface {
	QueueEnter(ctx context.Context, roomID, team string, slaSeconds int) uuid.UUID
	QueueLeave(ctx context.Context, stintID uuid.UUID, roomID, team, outcome string)
}

// AgentRouter is the brain-owned implementation of ivrdrive.Agents: it sequences
// team resolution → RouteConfig → routing.Router.Run, transport-agnostically.
type AgentRouter struct {
	teams  Teams
	router *routing.Router
	tport  RingTransport
	stints QueueStints // nil = queue stints not recorded
	log    *slog.Logger

	// gen counts membership changes per tenant (MembersChanged). A queued
	// caller re-reads its team only when this moves, so a waiting call costs
	// no DB queries until a member is actually added or removed.
	mu  sync.Mutex
	gen map[string]uint64
}

// NewAgentRouter builds an AgentRouter. stints may be nil.
func NewAgentRouter(teams Teams, router *routing.Router, tport RingTransport, stints QueueStints, log *slog.Logger) *AgentRouter {
	if log == nil {
		log = slog.Default()
	}
	return &AgentRouter{teams: teams, router: router, tport: tport, stints: stints, log: log.With("component", "brain.route"), gen: map[string]uint64{}}
}

// Ring satisfies ivrdrive.Agents. roomID is the tenant-namespaced "<tenant>/<name>".
// A max_wait that runs out is "queue_timeout" (the Transfer node's "queue T/O"
// handle; ivr.Walk falls it back to no_answer when that isn't wired); any other
// failure is "no_answer".
func (a *AgentRouter) Ring(ctx context.Context, roomID string, t ivrdrive.Target) (string, error) {
	switch a.runRing(ctx, roomID, t) {
	case routing.OutcomeCompleted:
	case routing.OutcomeQueueTimeout:
		return routing.OutcomeQueueTimeout, nil
	default:
		return "no_answer", nil
	}
	if t.Answered != nil {
		t.Answered()
	}
	// An agent answered. If the transport can tell us when the handoff ends, wait
	// so a node wired to the transfer's "completed" edge runs AFTER the agent
	// disconnects (to the caller only). If the caller leaves first → end the flow.
	if hw, ok := a.tport.(HandoffWaiter); ok {
		outcome, resume := hw.AwaitHandoffEnd(ctx, roomID)
		if !resume {
			return "completed", ivrdrive.ErrCallEnded // answered; the caller has since left
		}
		return outcome, nil
	}
	return "completed", nil
}

// RingNoHandoff rings a target and returns as soon as the outcome is known, WITHOUT
// the IVR handoff-wait. Used by agent-initiated blind transfer: there is no IVR
// session to resume, and registering a handoff would strand the caller when the
// target later hangs up. "completed" = an agent answered; "queue_timeout" =
// the max_wait ran out; else "no_answer".
func (a *AgentRouter) RingNoHandoff(ctx context.Context, roomID string, t ivrdrive.Target) (string, error) {
	switch a.runRing(ctx, roomID, t) {
	case routing.OutcomeCompleted:
		return "completed", nil
	case routing.OutcomeQueueTimeout:
		return routing.OutcomeQueueTimeout, nil
	default:
		return "no_answer", nil
	}
}

// runRing resolves the target (single agent or team) to candidates + a RouteConfig,
// drives routing.Router.Run over the transport's Effects, and returns the raw
// outcome. A malformed room or a team that doesn't exist → OutcomeAbandoned at
// once; a team with no free members queues until max_wait like any other.
func (a *AgentRouter) runRing(ctx context.Context, roomID string, t ivrdrive.Target) string {
	tenant, _, ok := strings.Cut(roomID, "/")
	if !ok {
		a.log.Debug("route: malformed roomID", "room", roomID)
		return routing.OutcomeAbandoned
	}

	var members func(context.Context) []string
	ringAll := true
	if t.AgentSIP != "" {
		sips := []string{t.AgentSIP}
		members, ringAll = func(context.Context) []string { return sips }, false
	} else if t.Team != "" && a.teams != nil {
		tid, err := uuid.Parse(tenant)
		if err != nil {
			return routing.OutcomeAbandoned
		}
		// A team with no members yet still queues (until max_wait): an agent
		// added to the team while the caller waits must pick the call up.
		members, ringAll = a.teamMembers(tid, t.Team), false
	}

	rc := routing.RouteConfig{TenantID: tenant}
	if t.AgentSIP != "" {
		// Callers waiting for one agent queue only behind each other: on the shared
		// no-team line, a transfer to a busy agent would block one to a free agent.
		// Team lines key by team name; the "@agent/" prefix keeps these apart.
		rc.Line = "@agent/" + t.AgentSIP
		rc.MaxWait = t.MaxWait // the Transfer node's own wait; 0 keeps the router's default
	}
	var moh string // resolved team hold music, played to the caller while queued/ringing
	var sla int    // resolved team SLA seconds, snapshotted on the stint
	if !ringAll && t.Team != "" && a.teams != nil {
		// TODO(plug): make per-plug when a 2nd plug lands
		rc.Team, rc.Source = t.Team, queuekeys.SourceWeb
		if tid, err := uuid.Parse(tenant); err == nil {
			tc, ok, err := a.teams.TeamConfig(ctx, tid, t.Team)
			switch {
			case err != nil:
				// A failed lookup isn't proof the team is gone: queue on the
				// defaults rather than drop the caller over a DB blip.
				a.log.Warn("transfer: team config lookup failed", "team", t.Team, "err", err)
			case !ok:
				// Unlike an empty team, a missing one (typo, deleted team, bad
				// {{var}}) never gains members: fail over now instead of
				// holding the caller for the whole max_wait.
				a.log.Info("transfer: no such team", "team", t.Team)
				return routing.OutcomeAbandoned
			default:
				rc.Strategy = tc.Strategy
				rc.RingSeconds = time.Duration(tc.RingSeconds) * time.Second
				rc.MaxWait = time.Duration(tc.MaxWait) * time.Second
				moh = tc.MOH
				sla = tc.SLASeconds
			}
		}
	}

	candidates, eff, cleanup := a.tport.Prepare(ctx, roomID, t, ringAll, members, rc.Strategy, moh)
	var stint uuid.UUID
	recordStint := rc.Team != "" && a.stints != nil
	if recordStint {
		stint = a.stints.QueueEnter(ctx, roomID, rc.Team, sla)
	}
	outcome, transferred, _ := a.router.Run(ctx, rc, candidates, eff)
	if recordStint {
		a.stints.QueueLeave(ctx, stint, roomID, rc.Team, stintOutcome(outcome, transferred))
	}
	if cleanup != nil {
		cleanup()
	}
	return outcome
}

// MembersChanged tells queued callers of a tenant that team membership (or an
// agent's availability, which the member lookup filters on) changed, so each
// re-reads its team on its next check. Called from the api's team.members /
// agent.status events; per tenant rather than per team since changes are rare.
func (a *AgentRouter) MembersChanged(tenant string) {
	a.mu.Lock()
	a.gen[tenant]++
	a.mu.Unlock()
}

func (a *AgentRouter) generation(tenant string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gen[tenant]
}

// teamMembers returns a member lookup for one queued caller: it reads the team
// once, then again only after MembersChanged for its tenant. A failed read is
// retried on the next check; until then the last good list is kept so a DB
// blip doesn't empty the candidate pool mid-wait.
func (a *AgentRouter) teamMembers(tenant uuid.UUID, team string) func(context.Context) []string {
	var (
		mu     sync.Mutex
		sips   []string
		loaded bool
		seen   uint64
	)
	return func(ctx context.Context) []string {
		mu.Lock()
		defer mu.Unlock()
		g := a.generation(tenant.String())
		if loaded && g == seen {
			return sips
		}
		m, err := a.teams.TeamSIPs(ctx, tenant, team)
		if err != nil {
			a.log.Warn("transfer: team resolve failed", "team", team, "err", err)
			return sips
		}
		sips, loaded, seen = m, true, g
		return sips
	}
}

// stintOutcome maps a routing.Router.Run result to a queue stint outcome.
func stintOutcome(outcome string, transferred bool) string {
	switch {
	case transferred:
		return "transferred"
	case outcome == routing.OutcomeCompleted:
		return "answered"
	case outcome == routing.OutcomeQueueTimeout:
		return "timeout"
	}
	return "abandoned"
}
