//go:build int

package platform_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/testkit"
)

// roleURL creates schema s1 and a LOGIN role sp_test whose default search_path is s1, and returns the
// database's URL for that role with the given search_path DSN parameter ("" = none).
func roleURL(t *testing.T, searchPath string) string {
	t.Helper()
	ctx := context.Background()
	base := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer conn.Close(ctx)
	for _, q := range []string{
		`CREATE SCHEMA s1`,
		`CREATE ROLE sp_test LOGIN PASSWORD 'sp-test'`,
		`GRANT USAGE ON SCHEMA s1 TO sp_test`,
		`ALTER ROLE sp_test SET search_path = s1`,
	} {
		_, err := conn.Exec(ctx, q)
		require.NoError(t, err, q)
	}
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.User = url.UserPassword("sp_test", "sp-test")
	q := u.Query()
	q.Del("search_path")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func TestNewPGPool_AcceptsRoleDefault(t *testing.T) {
	pool, err := platform.NewPGPool(context.Background(), roleURL(t, "s1"), 2, 0)
	require.NoError(t, err)
	pool.Close()
}

// A transaction pooler may drop the DSN's startup parameter: the connection then gets the role's default.
// A pool that wants another schema must refuse to start, and say that it has to connect directly.
func TestNewPGPool_RefusesSearchPathMismatch(t *testing.T) {
	ctx := context.Background()
	// not through NewPGPool: no search_path is pinned, the connection takes role sp_test's default (s1)
	pool, err := pgxpool.New(ctx, roleURL(t, ""))
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, platform.VerifySearchPath(ctx, pool, "s1"))
	err = platform.VerifySearchPath(ctx, pool, "s2")
	require.ErrorContains(t, err, `search_path is "s1", want "s2"`)
	require.ErrorContains(t, err, "connect directly")
}

// VerifyDatabase compares current_database() with the caller's own constant, never with the DSN's dbname: a
// pool on commerce's database passes for "commerce" and is refused for "catalog"; the combined test database
// (testkit.TestDatabase, dticket_test) passes only in development.
func TestVerifyDatabase(t *testing.T) {
	ctx := context.Background()
	dbs := testkit.StartServiceDBs(t)
	pool, err := pgxpool.New(ctx, dbs.Service(t, "commerce"))
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, platform.VerifyDatabase(ctx, pool, "commerce", false))
	require.NoError(t, platform.VerifyDatabase(ctx, pool, "commerce", true))
	err = platform.VerifyDatabase(ctx, pool, "catalog", true)
	require.ErrorContains(t, err, `pg database is "commerce", want "catalog": check CATALOG_DATABASE_URL`)

	combined, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer combined.Close()
	require.NoError(t, platform.VerifyDatabase(ctx, combined, "commerce", true), "dev: the combined test database")
	err = platform.VerifyDatabase(ctx, combined, "commerce", false)
	require.ErrorContains(t, err, `pg database is "dticket_test", want "commerce": check COMMERCE_DATABASE_URL`)
}

// TestServicePoolGauges: a real pool opened by NewNamedServicePGPool is on /metrics with db, pg_instance
// (PG_INSTANCE) and pool labels; a closed pool does not break the scrape and keeps its series (Stat does not panic).
func TestServicePoolGauges(t *testing.T) {
	t.Setenv("PG_INSTANCE", "pg-commerce")
	dbs := testkit.StartServiceDBs(t)
	pool, err := platform.NewNamedServicePGPool(context.Background(), dbs.Service(t, "commerce"), 3, 0, "commerce", true, "request")
	require.NoError(t, err)
	scrape := func() string {
		rec := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}
	require.Contains(t, scrape(), `dticket_pg_pool_max_conns{db="commerce",pg_instance="pg-commerce",pool="request"} 3`)
	pool.Close()
	out := scrape()
	require.Contains(t, out, "go_goroutines")
	require.Contains(t, out, `dticket_pg_pool_total_conns{db="commerce",pg_instance="pg-commerce",pool="request"} 0`, "closed: still scraped, no connection")
}
