package platform

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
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
	if err := VerifySearchPath(ctx, pool, sp); err != nil {
		pool.Close()
		return nil, err
	}
	slog.Default().Info("pg pool", "user", cfg.ConnConfig.User, "search_path", sp, "search_path_from_dsn", fromDSN,
		"max_conns", cfg.MaxConns)
	return pool, nil
}

// VerifySearchPath checks that a connection of pool really runs with search_path want (compared without
// double quotes and spaces). Behind a transaction pooler (PgBouncer) a DSN startup parameter is not reliably
// kept, so the schema must come from the role's default (ALTER ROLE … SET search_path, migration 00030); this
// is the check that the role default and the pool agree.
func VerifySearchPath(ctx context.Context, pool *pgxpool.Pool, want string) error {
	var got string
	if err := pool.QueryRow(ctx, `SHOW search_path`).Scan(&got); err != nil {
		return fmt.Errorf("show search_path: %w", err)
	}
	norm := func(s string) string { return strings.NewReplacer(`"`, "", " ", "").Replace(s) }
	if norm(got) != norm(want) {
		return fmt.Errorf("pg search_path is %q, want %q: behind a transaction pooler the role default applies "+
			"(ALTER ROLE … SET search_path); a pool on another schema must connect directly", got, want)
	}
	return nil
}

// WithSearchPath returns the postgres URL raw with its search_path parameter set to searchPath (replacing
// one already there). For a second pool of one process on another schema (the monolith's ticketing pool in
// TICKETING_MODE=inprocess).
func WithSearchPath(raw, searchPath string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", fmt.Errorf("not a postgres URL")
	}
	q := u.Query()
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// SearchPathOf is the search_path parameter of the postgres URL raw ("" when it has none or raw does not parse).
func SearchPathOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Query().Get("search_path")
}
