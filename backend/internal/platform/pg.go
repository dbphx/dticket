package platform

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultSearchPath is the search_path of a pool whose DSN names none: the legacy schema, where the tables
// of a process not yet extracted live. A service's DSN sets its own (…?search_path=commerce). Without this
// pin the owner role's default (service schemas first, migration 00018) would apply, and an unqualified
// outbox/job/inbox/periodic_lease/audit_log would resolve to a service schema's empty table.
const DefaultSearchPath = "public"

// NewPGPool creates a pgx pool and pings it. search_path comes from the DSN (a runtime parameter), else
// DefaultSearchPath; the pool's user and search_path are logged.
func NewPGPool(ctx context.Context, url string, maxConns int32, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse pg url: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	if connectTimeout > 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	sp, fromDSN := cfg.ConnConfig.RuntimeParams["search_path"]
	if !fromDSN || sp == "" {
		sp, fromDSN = DefaultSearchPath, false
		cfg.ConnConfig.RuntimeParams["search_path"] = sp
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("new pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping pg: %w", err)
	}
	slog.Default().Info("pg pool", "user", cfg.ConnConfig.User, "search_path", sp, "search_path_from_dsn", fromDSN,
		"max_conns", cfg.MaxConns)
	return pool, nil
}
