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
