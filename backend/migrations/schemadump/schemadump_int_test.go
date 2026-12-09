//go:build int

package schemadump_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/migrations/legacy"
	"github.com/dticket/backend/migrations/schemadump"
	"github.com/dticket/backend/migrations/schemadump/tcdump"
)

// TestDumpDetectsDiff: two databases built by the same legacy chains dump equal; one dropped default makes
// them differ (the harness sees a real schema change, not only noise).
func TestDumpDetectsDiff(t *testing.T) {
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	admin, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer admin.Close(ctx)
	urls := map[string]string{}
	for _, db := range []string{"a", "b"} {
		_, err := admin.Exec(ctx, "CREATE DATABASE "+db)
		require.NoError(t, err)
		u, err := url.Parse(base)
		require.NoError(t, err)
		u.Path = "/" + db
		urls[db] = u.String()
		require.NoError(t, legacy.UpAll(ctx, urls[db]), db)
	}

	da, err := tcdump.Dump(ctx, c, "a", "commerce")
	require.NoError(t, err)
	db, err := tcdump.Dump(ctx, c, "b", "commerce")
	require.NoError(t, err)
	require.Contains(t, da, "CREATE TABLE commerce.orders")
	require.Equal(t, da, db)

	facts := func(db string) string {
		conn, err := pgx.Connect(ctx, urls[db])
		require.NoError(t, err)
		defer conn.Close(ctx)
		f, err := schemadump.Facts(ctx, conn, "commerce")
		require.NoError(t, err)
		return f
	}
	fa := facts("a")
	require.True(t, strings.HasSuffix(fa, "\n"), "Facts ends every line with a newline, as Normalize does")
	require.Contains(t, fa, "default_acl")
	require.Contains(t, fa, "role_setting")
	require.Contains(t, fa, "public_acl {")
	require.Contains(t, fa, "role svc_commerce login=false inherit=true")
	require.Equal(t, fa, facts("b"))

	conn, err := pgx.Connect(ctx, urls["b"])
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `ALTER TABLE commerce.orders ALTER COLUMN status DROP DEFAULT`)
	require.NoError(t, err)

	db2, err := tcdump.Dump(ctx, c, "b", "commerce")
	require.NoError(t, err)
	require.NotEqual(t, da, db2)

	// the facts see public's ACL and the role's login attribute (neither is in pg_dump -n)
	_, err = conn.Exec(ctx, `GRANT CREATE ON SCHEMA public TO PUBLIC`)
	require.NoError(t, err)
	require.NotEqual(t, fa, facts("b"))
	_, err = conn.Exec(ctx, `REVOKE CREATE ON SCHEMA public FROM PUBLIC`)
	require.NoError(t, err)
	require.Equal(t, fa, facts("b"))
	_, err = admin.Exec(ctx, `ALTER ROLE svc_commerce LOGIN`)
	require.NoError(t, err)
	require.NotEqual(t, fa, facts("b"))
}
