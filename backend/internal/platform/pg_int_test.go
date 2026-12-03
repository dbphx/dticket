//go:build int

package platform_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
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
