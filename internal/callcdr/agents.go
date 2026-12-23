package callcdr

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/queries"
)

// Agents resolves a tenant's agents by SIP username: the lookup the call log
// attributes calls with, for a process that keeps no call log (the api checks
// the agent behind each presence socket with it). It reads and fills the same
// cache entries (AgentCacheKey) the call log does.
type Agents struct {
	db    *db.DB
	q     *queries.Queries
	cache *cache.Cache // nil = no caching
}

// NewAgents returns the agent lookup on d, cached in c (nil: uncached).
func NewAgents(d *db.DB, c *cache.Cache) Agents {
	return Agents{db: d, q: queries.MustLoad(), cache: c}
}

type agentEntry struct {
	ID    uuid.UUID `json:"id"`
	Label string    `json:"label"`
}

// bySIP resolves an agent's id + display label (falling back to the SIP
// username), from the cache when warm. An unknown SIP errors and isn't cached.
func (a Agents) bySIP(ctx context.Context, tenant uuid.UUID, sip string) (uuid.UUID, string, error) {
	key := AgentCacheKey(tenant, sip)
	var e agentEntry
	if b, ok := a.cache.Get(ctx, key); ok && json.Unmarshal(b, &e) == nil {
		return e.ID, e.Label, nil
	}
	if err := a.db.Pool.QueryRow(ctx, a.q.GetAgentBySIP, tenant, sip).Scan(&e.ID, &e.Label); err != nil {
		return uuid.Nil, "", err
	}
	if b, err := json.Marshal(e); err == nil {
		a.cache.Set(ctx, key, b, agentCacheTTL)
	}
	return e.ID, e.Label, nil
}

// AgentID returns the id of the tenant's user behind sip, from the cache when
// warm, or uuid.Nil with no error when there is none. The api drops the cache
// entry when it deletes the user or renames their SIP username, so a removed
// agent stops resolving at once.
func (a Agents) AgentID(ctx context.Context, tenant uuid.UUID, sip string) (uuid.UUID, error) {
	id, _, err := a.bySIP(ctx, tenant, sip)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	return id, err
}
