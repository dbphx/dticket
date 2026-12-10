//go:build int

package main

import (
	"bytes"
	"context"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/migrations"
)

// The command end to end on one instance: per-service mode (create, migrate, seed, roles, backfill; twice, then
// a down-to), and the deprecated legacy mode on the same instance's database dticket.
func TestRunBothModes(t *testing.T) {
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	dbURL := func(user, pw, db string) string {
		u, err := url.Parse(base)
		require.NoError(t, err)
		if user != "" {
			u.User = url.UserPassword(user, pw)
		}
		u.Path = "/" + db
		return u.String()
	}
	exec := func(env map[string]string, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(ctx, args, env, &out, &errb)
		return code, out.String(), errb.String()
	}

	env := map[string]string{"APP_ENV": "development", "SVC_DB_PASSWORD": "pw"}
	for _, d := range migrations.Databases {
		env[d.OwnerEnv()] = dbURL("", "", d.Name)
	}
	for range 2 {
		code, out, stderr := exec(env, "-create-databases", "-seed", "-backfill-event-state")
		require.Equal(t, 0, code, stderr)
		require.Contains(t, out, "event state backfill: 3 events")
		require.Contains(t, out, "svc_kratos_staff")
	}
	for _, d := range migrations.Databases {
		conn, err := pgx.Connect(ctx, dbURL(d.Role(), "pw", d.Name))
		require.NoError(t, err, "%s logs in to its own database", d.Role())
		require.NoError(t, conn.Close(ctx))
	}
	conn, err := pgx.Connect(ctx, dbURL("", "", "commerce"))
	require.NoError(t, err)
	defer conn.Close(ctx)
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM commerce.sale_event`).Scan(&n))
	require.Equal(t, 3, n)

	code, out, stderr := exec(env, "-down-to=1", "-service=commerce")
	require.Equal(t, 0, code, stderr)
	require.Contains(t, out, "commerce: version 5 → 1")
	code, _, stderr = exec(env, "-service=commerce")
	require.Equal(t, 0, code, stderr)

	// legacy mode: the monolith chains on database dticket, with its seed
	code, out, stderr = exec(map[string]string{"DATABASE_URL": dbURL("", "", "dticket"), "APP_ENV": "test"}, "-seed", "-backfill-event-state")
	require.Equal(t, 0, code, stderr)
	require.Contains(t, stderr, "DEPRECATED: legacy monolith mode (DATABASE_URL)")
	require.Contains(t, out, "event state backfill: 3 events")
}
