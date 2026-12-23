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
	e, err := a.fromDB(ctx, tenant, sip)
	if err != nil {
		return uuid.Nil, "", err
	}
	a.fill(ctx, key, e)
	return e.ID, e.Label, nil
}

// fromDB reads the agent's entry from the database, bypassing the cache.
func (a Agents) fromDB(ctx context.Context, tenant uuid.UUID, sip string) (agentEntry, error) {
	var e agentEntry
	err := a.db.Pool.QueryRow(ctx, a.q.GetAgentBySIP, tenant, sip).Scan(&e.ID, &e.Label)
	return e, err
}

// fill caches e under key.
func (a Agents) fill(ctx context.Context, key string, e agentEntry) {
	if b, err := json.Marshal(e); err == nil {
		a.cache.Set(ctx, key, b, agentCacheTTL)
	}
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

// RecheckAgentID is AgentID read from the database, not the cache, for a
// periodic re-check of a live agent: the api drops the cache entry and kicks
// the agent's sockets when it deletes or renames a user, and a Redis blip
// that loses the kick usually loses the delete too. It corrects the cache
// entry to what it read (deleted when there is no such user, refilled when it
// differs or is missing), so the register and join checks that read the cache
// are corrected as well.
func (a Agents) RecheckAgentID(ctx context.Context, tenant uuid.UUID, sip string) (uuid.UUID, error) {
	key := AgentCacheKey(tenant, sip)
	e, err := a.fromDB(ctx, tenant, sip)
	if errors.Is(err, pgx.ErrNoRows) {
		// Best-effort: a delete that fails is tried again at the next re-check.
		_ = a.cache.Delete(ctx, key)
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, err
	}
	var cached agentEntry
	if b, ok := a.cache.Get(ctx, key); !ok || json.Unmarshal(b, &cached) != nil || cached != e {
		a.fill(ctx, key, e)
	}
	return e.ID, nil
}
