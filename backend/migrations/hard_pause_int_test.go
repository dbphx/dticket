//go:build int

package migrations_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

// waitingroom 00005 (GO-API-136): the backfill of who set a session's hard pause, from its latest pause audits.
func TestHardPauseAutoBackfill(t *testing.T) {
	ctx := context.Background()
	u := testkit.StartPG(t)
	owner := connPath(t, u, "public")
	waitingroomDownTo(t, u, 4)

	now := time.Now().UTC().Truncate(time.Millisecond)
	ago := func(s int) time.Time { return now.Add(-time.Duration(s) * time.Second) }
	session := func(name string, paused bool) string {
		var id string
		require.NoError(t, owner.QueryRow(ctx, `INSERT INTO waitingroom.waiting_room_session
		  (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by, hard_pause)
		  VALUES (gen_random_uuid(), $1, 1, 'ACTIVE', now() - interval '1 hour', now() - interval '30 minutes', 70, gen_random_uuid(), $2)
		  RETURNING id::text`, "q-"+name, paused).Scan(&id))
		return id
	}
	audit := func(sid, action string, createdAt time.Time, details string) {
		_, err := owner.Exec(ctx, `INSERT INTO waitingroom.audit_log (id, actor, action, target, details, created_at)
		  VALUES (gen_random_uuid(), '00000000-0000-0000-0000-000000000000', $1, $2, $3::jsonb, $4)`, action, sid, details, createdAt)
		require.NoError(t, err)
	}
	autoAudit := func(sid, reason string, pausedAt, createdAt time.Time) {
		audit(sid, "WR_AUTO_HARD_PAUSE", createdAt, fmt.Sprintf(`{"reason":%q,"pausedAtMs":%d}`, reason, pausedAt.UnixMilli()))
	}

	auto := session("auto", true) // the stuck live case: one automatic pause
	autoAudit(auto, "PG_UNWRITABLE", ago(60), ago(60))
	autoAfterManual := session("auto-after-manual", true) // admin paused, resumed, then the controller paused
	audit(autoAfterManual, "WR_HARD_PAUSE", ago(120), `{}`)
	audit(autoAfterManual, "WR_RESUME", ago(110), `{}`)
	autoAudit(autoAfterManual, "WRITER_LAG", ago(60), ago(60))
	lateFlush := session("late-flush", true) // auto pause pending while PG was down; the admin hard-paused meanwhile
	autoAudit(lateFlush, "PG_UNWRITABLE", ago(100), ago(10))
	audit(lateFlush, "WR_HARD_PAUSE", ago(50), `{}`)
	manual := session("manual", true)
	autoAudit(manual, "PG_UNWRITABLE", ago(120), ago(120))
	audit(manual, "WR_HARD_PAUSE", ago(60), `{}`)
	tie := session("tie", true)
	autoAudit(tie, "PG_UNWRITABLE", ago(60), ago(60))
	audit(tie, "WR_HARD_PAUSE", ago(60), `{}`)
	noAudit := session("no-audit", true)
	notPaused := session("not-paused", false)
	autoAudit(notPaused, "PG_UNWRITABLE", ago(60), ago(60))

	require.NoError(t, migrations.UpAll(ctx, u))

	type row struct {
		auto   bool
		reason *string
		at     *time.Time
	}
	get := func(id string) row {
		var r row
		require.NoError(t, owner.QueryRow(ctx, `SELECT hard_pause_auto, hard_pause_reason, hard_pause_at
		  FROM waitingroom.waiting_room_session WHERE id = $1`, id).Scan(&r.auto, &r.reason, &r.at))
		return r
	}
	check := func(id string, wantAuto bool, wantReason string, wantAt time.Time) {
		t.Helper()
		r := get(id)
		require.Equal(t, wantAuto, r.auto, id)
		require.NotNil(t, r.reason, id)
		require.Equal(t, wantReason, *r.reason, id)
		require.NotNil(t, r.at, id)
		require.Equal(t, wantAt.UnixMilli(), r.at.UnixMilli(), id)
	}
	check(auto, true, "PG_UNWRITABLE", ago(60))
	check(autoAfterManual, true, "WRITER_LAG", ago(60))
	check(lateFlush, false, "MANUAL", ago(50))
	check(manual, false, "MANUAL", ago(60))
	check(tie, false, "MANUAL", ago(60))
	for _, id := range []string{noAudit, notPaused} {
		r := get(id)
		require.False(t, r.auto, id)
		require.Nil(t, r.reason, id)
		require.Nil(t, r.at, id)
	}
}
