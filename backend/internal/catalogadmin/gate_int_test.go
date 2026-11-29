//go:build int

package catalogadmin

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// An event that is cancelled (directly, or by cancelling its last show) ends its waiting-room session in the
// same transaction: state ENDED (the controller ends it in Redis), audited WR_GATE_OFF with the reason.
func TestCancelEventEndsItsGate(t *testing.T) {
	e := startSeatEnv(t)
	gate := func(ev string) string {
		id := uuid.NewString()
		e.exec(`INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, created_by, event_id)
		  VALUES ($1, $2::text, 1, 'ACTIVE', now() - interval '1 hour', now(), NULL, 70, $3, $4::uuid)`, id, ev, uuid.NewString(), ev)
		return id
	}
	state := func(id string) string {
		return e.scalar(`SELECT state FROM waiting_room_session WHERE id = $1`, id).(string)
	}

	t.Run("cancel", func(t *testing.T) {
		ev := gaEvent(t, e, "huy-su-kien")
		other := gaEvent(t, e, "su-kien-khac")
		sid, otherSid := gate(ev), gate(other)
		r := e.api("POST", "/v1/admin/events/"+ev+"/cancel", map[string]any{"reason": "huỷ"})
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "ENDED", state(sid))
		require.Equal(t, "ACTIVE", state(otherSid), "only this event's gate")
		raw := e.scalar(`SELECT details::text FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev).(string)
		require.Contains(t, raw, "EVENT_CANCELLED")
		require.Contains(t, raw, sid)
	})

	t.Run("cancelling the last show cancels the event and ends the gate", func(t *testing.T) {
		ev := gaEvent(t, e, "huy-suat-cuoi")
		sid := gate(ev)
		showID := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, ev).(string)
		r := e.api("POST", "/v1/admin/shows/"+showID+"/cancel", map[string]any{"reason": "huỷ"})
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "ENDED", state(sid))
		require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev))
	})

	t.Run("an event without a gate cancels as before", func(t *testing.T) {
		ev := gaEvent(t, e, "khong-co-cong")
		require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+ev+"/cancel", map[string]any{"reason": "huỷ"}).code)
		require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev))
	})
}
