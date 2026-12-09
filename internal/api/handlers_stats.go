package api

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// ---- Dashboard stats ----------------------------------------------------
//
// "Today so far" aggregates for the Live Ops cockpit trend strip: running daily
// totals (calls / answered % / avg talk) plus a 12-hour calls-per-hour series.
// Read-only, tenant-scoped; cheap enough to poll alongside the other panels.

type statsHourBucket struct {
	Hour     time.Time `json:"hour"` // start of the hour, in the DB session timezone
	Count    int       `json:"count"`
	Breaches int       `json:"breaches"` // queue stints enqueued this hour that outlasted their SLA
}

type statsOverview struct {
	CallsToday     int               `json:"calls_today"`
	AnsweredPct    int               `json:"answered_pct"`     // 0–100; 0 when no calls today
	AbandonedToday int               `json:"abandoned_today"`  // callers who hung up while waiting
	FailedToday    int               `json:"failed_today"`     // calls that errored before connecting
	AvgWaitSeconds int               `json:"avg_wait_seconds"` // time-to-answer (start→connect) of answered calls
	AvgTalkSeconds int               `json:"avg_talk_seconds"` // average answer→end time of answered calls
	Hourly         []statsHourBucket `json:"hourly"`           // always 12 buckets, oldest→newest

	SLABreachesToday    int `json:"sla_breaches_today"`     // queue stints today that outlasted their team SLA
	AvgQueueWaitSeconds int `json:"avg_queue_wait_seconds"` // average time in queue of answered stints today
}

// statsOverview computes the dashboard "today so far" aggregates. The endpoint
// and the SSE recompute share it.
func (s *Server) statsOverview(ctx context.Context, tenantID uuid.UUID) (statsOverview, error) {
	return s.statsOverviewFor(ctx, tenantID, nil)
}

// statsOverviewFor is statsOverview limited to the calls and queue stints of
// teams (a team manager's dashboard); nil teams means the whole tenant.
func (s *Server) statsOverviewFor(ctx context.Context, tenantID uuid.UUID, teams []string) (statsOverview, error) {
	var (
		total     int
		answered  int
		abandoned int
		failed    int
		avgWait   float64
		avgTalk   float64
	)
	if err := s.db.Pool.QueryRow(ctx, s.q.StatsToday, tenantID, teams).Scan(&total, &answered, &abandoned, &failed, &avgWait, &avgTalk); err != nil {
		return statsOverview{}, err
	}
	out := statsOverview{
		CallsToday:     total,
		AbandonedToday: abandoned,
		FailedToday:    failed,
		AvgWaitSeconds: int(math.Round(avgWait)),
		AvgTalkSeconds: int(math.Round(avgTalk)),
		Hourly:         []statsHourBucket{},
	}
	if total > 0 {
		out.AnsweredPct = int(math.Round(float64(answered) / float64(total) * 100))
	}
	var avgQueue float64
	if err := s.db.Pool.QueryRow(ctx, s.q.StatsQueueToday, tenantID, teams).Scan(&out.SLABreachesToday, &avgQueue); err != nil {
		return statsOverview{}, err
	}
	out.AvgQueueWaitSeconds = int(math.Round(avgQueue))
	rows, err := s.db.Pool.Query(ctx, s.q.StatsHourly, tenantID, teams)
	if err != nil {
		return statsOverview{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var b statsHourBucket
		if err := rows.Scan(&b.Hour, &b.Count, &b.Breaches); err != nil {
			return statsOverview{}, err
		}
		out.Hourly = append(out.Hourly, b)
	}
	return out, nil
}

func (s *Server) handleStatsOverview(w http.ResponseWriter, r *http.Request) {
	t := tenantFromCtx(r.Context())
	out, err := s.statsOverview(r.Context(), t.ID)
	if err != nil {
		s.log.Error("stats overview failed", "err", err)
		writeError(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}
