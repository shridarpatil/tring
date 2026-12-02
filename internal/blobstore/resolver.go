package blobstore

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/shridarpatil/tring/internal/db"
	"github.com/shridarpatil/tring/internal/queries"
	"github.com/shridarpatil/tring/internal/secretbox"
)

// Loader returns a tenant's current S3 config.
type Loader func(ctx context.Context, tenant string) (Config, error)

// Resolver hands out each tenant's Store. The config is read on every call so
// a save in the console applies to the next recording, while the minio client
// (and its cached IAM credentials) is reused until that tenant's config changes.
type Resolver struct {
	load Loader
	dial DialFunc

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	cfg   Config
	store *Store
}

// NewResolver builds a Resolver; dial carries every tenant's S3 traffic (nil =
// minio's default).
func NewResolver(load Loader, dial DialFunc) *Resolver {
	return &Resolver{load: load, dial: dial, cache: map[string]cached{}}
}

// For returns the tenant's Store, or nil (not an error) when the tenant has no
// bucket: recordings stay on local disk. A nil Resolver also yields nil.
func (r *Resolver) For(ctx context.Context, tenant string) (*Store, error) {
	if r == nil {
		return nil, nil
	}
	cfg, err := r.load(ctx, tenant)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.cache[tenant]; ok && c.cfg == cfg {
		return c.store, nil
	}
	if cfg.Bucket == "" {
		delete(r.cache, tenant)
		return nil, nil
	}
	s, err := build(cfg, r.dial)
	if err != nil {
		return nil, err
	}
	r.cache[tenant] = cached{cfg: cfg, store: s}
	return s, nil
}

// Build makes a Store from cfg with the Resolver's dialer, without caching
// it: the api tests a config this way before saving it.
func (r *Resolver) Build(cfg Config) (*Store, error) { return build(cfg, r.dial) }

// errSealedNoKey: the stored secret is sealed but this process has no
// TRING_SECRETS_KEY to open it.
var errSealedNoKey = errors.New("s3 secret is encrypted but TRING_SECRETS_KEY is not set")

// DBLoader reads a tenant's config from tenants.s3_*, opening the sealed
// secret with box (nil box: only a plaintext secret can be used).
func DBLoader(d *db.DB, q *queries.Queries, box *secretbox.Box) Loader {
	return func(ctx context.Context, tenant string) (Config, error) {
		var c Config
		var ttl int
		if err := d.Pool.QueryRow(ctx, q.GetTenantS3, tenant).Scan(
			&c.Bucket, &c.Region, &c.Endpoint, &c.Prefix, &c.UseSSL, &c.AccessKey, &c.SecretKey, &ttl,
		); err != nil {
			return Config{}, err
		}
		c.LinkTTL = time.Duration(ttl) * time.Second
		if c.SecretKey == "" {
			return c, nil
		}
		if box == nil {
			if secretbox.IsSealed(c.SecretKey) {
				return Config{}, errSealedNoKey
			}
			return c, nil
		}
		sk, err := box.Open(c.SecretKey)
		if err != nil {
			return Config{}, err
		}
		c.SecretKey = sk
		return c, nil
	}
}
