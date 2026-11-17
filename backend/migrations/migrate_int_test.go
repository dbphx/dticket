//go:build int

package migrations_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

// Expected columns transcribed from 00001_waiting_room.sql and 00002_admin.sql.
var expected = map[string][]string{
	"waiting_room_session":       {"id", "queue_id", "epoch", "state", "prequeue_at", "opens_at", "closes_at", "rate", "burst", "max_active", "hold_rate", "hold_budget", "admission_ttl_s", "redeem_window_s", "auto_brake", "hard_pause", "require_phone_verified", "turnstile_mode", "message_vi", "message_en", "issued_ceiling", "created_by", "created_at", "updated_at", "hard_pause_cleared_at"},
	"waiting_room_ticket":        {"session_id", "customer_id", "seq", "status", "first_try_at_clock", "joined_at", "updated_at", "client_ip", "device_hash"},
	"waiting_room_admission":     {"jti", "session_id", "customer_id", "seq", "kid", "token", "redeemed_at", "expires_at", "holds_used", "released_at", "revoked_at"},
	"waiting_room_revocation":    {"session_id", "customer_id", "reason", "by_staff", "created_at"},
	"waiting_room_serving_log":   {"session_id", "active_clock_ms", "serving", "issued", "at"},
	"waiting_room_open_batch":    {"session_id", "batch_no", "base_seq", "size", "seed", "status"},
	"waiting_room_flag":          {"id", "session_id", "customer_id", "rule", "score", "details", "status", "created_at"},
	"outbox":                     {"id", "aggregate", "type", "payload", "created_at"},
	"waiting_room_outbox_cursor": {"consumer", "last_id", "last_created_at"},
	"audit_log":                  {"id", "actor", "action", "target", "details", "created_at"},
}

func TestMigrationsMatchPrisma(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t) // already migrated once
	require.NoError(t, migrations.Up(ctx, url), "second Up must be a no-op")

	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)

	for table, want := range expected {
		rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema='public' AND table_name=$1`, table)
		require.NoError(t, err)
		var got []string
		for rows.Next() {
			var c string
			require.NoError(t, rows.Scan(&c))
			got = append(got, c)
		}
		rows.Close()
		sort.Strings(got)
		w := append([]string(nil), want...)
		sort.Strings(w)
		require.Equal(t, w, got, "columns of %s", table)
	}
}

// Guards the hand-transcribed list above against drift from the SQL files.
func TestExpectedColumnsCountMatchesSQL(t *testing.T) {
	b, err := migrations.FS.ReadFile("00001_waiting_room.sql")
	require.NoError(t, err)
	require.Equal(t, len(expected), strings.Count(string(b), "CREATE TABLE "))
}

// freshDB creates an empty database next to the testkit one and returns its URL.
func freshDB(t *testing.T, name string) string {
	t.Helper()
	ctx := context.Background()
	base := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	cfg, err := pgx.ParseConfig(base)
	require.NoError(t, err)
	return strings.Replace(base, "/"+cfg.Database+"?", "/"+name+"?", 1)
}

// prismaMigrate reproduces `pnpm db:migrate` (Prisma): the migration SQL plus _prisma_migrations rows.
func prismaMigrate(t *testing.T, url string, files ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `CREATE TABLE _prisma_migrations (id varchar(36) PRIMARY KEY, checksum varchar(64) NOT NULL,
    finished_at timestamptz, migration_name varchar(255) NOT NULL, logs text, rolled_back_at timestamptz,
    started_at timestamptz NOT NULL DEFAULT now(), applied_steps_count integer NOT NULL DEFAULT 0)`)
	require.NoError(t, err)
	for i, f := range files {
		b, err := migrations.FS.ReadFile(f)
		require.NoError(t, err)
		up, _, _ := strings.Cut(string(b), "-- +goose Down")
		_, err = conn.Exec(ctx, up)
		require.NoError(t, err, f)
		name := "000" + strings.TrimPrefix(strings.TrimSuffix(f, ".sql"), "0000")
		_, err = conn.Exec(ctx, `INSERT INTO _prisma_migrations (id, checksum, finished_at, migration_name, applied_steps_count)
      VALUES ($1, 'x', now(), $2, 1)`, strings.Repeat("0", 35)+string(rune('1'+i)), name)
		require.NoError(t, err)
	}
}

func gooseVersions(t *testing.T, url string) []int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT version_id FROM goose_db_version WHERE is_applied ORDER BY id`)
	require.NoError(t, err)
	v, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return v
}

// A dev database migrated by Prisma (`pnpm db:migrate` before the Go port) is adopted: its applied
// migrations are recorded in goose_db_version instead of being re-run (they would fail on CREATE TABLE).
func TestUpAdoptsPrismaMigratedDB(t *testing.T) {
	url := freshDB(t, "prisma_full")
	prismaMigrate(t, url, "00001_waiting_room.sql", "00002_admin.sql")
	require.NoError(t, migrations.Up(context.Background(), url))
	require.Equal(t, []int64{0, 1, 2}, gooseVersions(t, url))
	require.NoError(t, migrations.Up(context.Background(), url), "second Up is a no-op")
}

func TestUpAdoptsPartialPrismaDB(t *testing.T) {
	url := freshDB(t, "prisma_partial")
	prismaMigrate(t, url, "00001_waiting_room.sql")
	require.NoError(t, migrations.Up(context.Background(), url))
	require.Equal(t, []int64{0, 1, 2}, gooseVersions(t, url))
	conn, err := pgx.Connect(context.Background(), url)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	var n int
	require.NoError(t, conn.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.tables WHERE table_name='audit_log'`).Scan(&n))
	require.Equal(t, 1, n, "0002 applied by goose")
}
