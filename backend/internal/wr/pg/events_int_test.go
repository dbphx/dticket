//go:build int

package pg

// Task 14: the waiting room's events (migrations/waitingroom/00003 triggers). Every write of a session that
// changes what the guard reads emits one waitingroom.session.state into waitingroom.outbox (key = queue id),
// whose payload is the protojson of dticket.events.v1.SessionState with a version that grows in commit order;
// writes the guard does not read (the issued ceiling, updated_at) emit nothing; every revocation and every
// admission revoked emits its event.

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/wr/core"
)

type outboxRow struct {
	id, key, typ, payload string
}

func (c *pgCtx) outboxSince(t *testing.T, seq int64) ([]outboxRow, int64) {
	t.Helper()
	rows, err := c.pool.Query(ctx, `SELECT id::text, key, type, payload::text, seq FROM waitingroom.outbox WHERE seq > $1 ORDER BY seq`, seq)
	require.NoError(t, err)
	var out []outboxRow
	last := seq
	for rows.Next() {
		var r outboxRow
		require.NoError(t, rows.Scan(&r.id, &r.key, &r.typ, &r.payload, &last))
		out = append(out, r)
	}
	return out, last
}

func TestSessionStateEvents(t *testing.T) {
	c := startPgCtx(t)
	c.truncateAll(t)
	repo := NewRepo(c.pool)
	ev := uuid.NewString()
	pre := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	hb, hr := 4, 90
	s, err := repo.CreateSession(ctx, NewSession{QueueID: ev, EventID: &ev, PrequeueAt: pre, OpensAt: pre.Add(10 * time.Minute),
		Rate: 70, HoldBudget: &hb, HoldRate: &hr, CreatedBy: uuid.NewString()}, nil)
	require.NoError(t, err)
	got, last := c.outboxSince(t, 0)
	require.Len(t, got, 1)
	require.Equal(t, []string{ev, "waitingroom.session.state"}, []string{got[0].key, got[0].typ})
	parsed, err := uuid.Parse(got[0].id)
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), parsed.Version(), "UUIDv7 event ids")
	var st eventsv1.SessionState
	require.NoError(t, protojson.Unmarshal([]byte(got[0].payload), &st))
	require.Equal(t, ev, st.GetQueueId())
	require.Equal(t, s.ID, st.GetSessionId())
	require.Equal(t, ev, st.GetEventId())
	require.Equal(t, "SCHEDULED", st.GetState())
	require.EqualValues(t, s.Epoch, st.GetEpoch())
	require.Equal(t, pre, st.GetPrequeueAt().AsTime())
	require.Equal(t, pre.Add(10*time.Minute), st.GetOpensAt().AsTime())
	require.Nil(t, st.GetClosesAt())
	require.Equal(t, []int32{4, 90}, []int32{st.GetHoldBudget(), st.GetHoldRate()})
	require.True(t, st.GetRequirePhoneVerified())
	require.Equal(t, "managed", st.GetTurnstileMode())
	v1 := st.GetVersion()
	require.Positive(t, v1)

	// what the guard does not read: no event
	require.NoError(t, repo.RaiseCeiling(ctx, s.ID, 500))
	_, err = c.pool.Exec(ctx, `UPDATE waiting_room_session SET updated_at = now(), issued_ceiling = issued_ceiling + 1 WHERE id = $1`, s.ID)
	require.NoError(t, err)
	got, last = c.outboxSince(t, last)
	require.Empty(t, got)

	// every write it reads, through any path (the controller's CAS, an admin transition, raw SQL): one event each, in order
	ok, err := repo.UpdateSessionState(ctx, s.ID, core.SessionPrequeue, []core.SessionState{core.SessionScheduled})
	require.NoError(t, err)
	require.True(t, ok)
	_, err = repo.ApplyAdminTransition(ctx, nil, AdminTransition{ID: s.ID, To: string(core.SessionEnded), At: time.Now()})
	require.NoError(t, err)
	_, err = c.pool.Exec(ctx, `UPDATE waiting_room_session SET hold_budget = 9 WHERE id = $1`, s.ID)
	require.NoError(t, err)
	got, _ = c.outboxSince(t, last)
	require.Len(t, got, 3)
	var states []string
	prev := v1
	for _, r := range got {
		var x eventsv1.SessionState
		require.NoError(t, protojson.Unmarshal([]byte(r.payload), &x))
		require.Greater(t, x.GetVersion(), prev, "version grows")
		prev = x.GetVersion()
		states = append(states, x.GetState())
	}
	require.Equal(t, []string{"PREQUEUE", "ENDED", "ENDED"}, states)
}

func TestRevocationEvents(t *testing.T) {
	c := startPgCtx(t)
	c.truncateAll(t)
	repo := NewRepo(c.pool)
	sid := c.seedSession(t, "ACTIVE", "main")
	var epoch int64
	require.NoError(t, c.pool.QueryRow(ctx, `SELECT epoch FROM waiting_room_session WHERE id = $1`, sid).Scan(&epoch))
	cid, jti := uuid.NewString(), uuid.NewString()
	require.NoError(t, repo.InsertAdmission(ctx, AdmissionRow{JTI: jti, SessionID: sid, CustomerID: cid, Seq: 1, KID: "k", Token: "t",
		RedeemedAt: time.Now(), ExpiresAt: time.Now().Add(10 * time.Minute)}))
	_, last := c.outboxSince(t, 0)
	_, err := repo.Revoke(ctx, sid, []string{cid}, "bot", uuid.NewString(), nil)
	require.NoError(t, err)
	got, _ := c.outboxSince(t, last)
	types := map[string]*eventsv1.Revocation{}
	for _, r := range got {
		var rv eventsv1.Revocation
		require.NoError(t, protojson.Unmarshal([]byte(r.payload), &rv))
		require.Equal(t, "main", r.key)
		types[r.typ] = &rv
	}
	require.Len(t, types, 2, "the customer's revocation and its admission's")
	cust, adm := types["waitingroom.customer.revoked"], types["waitingroom.admission.revoked"]
	require.Equal(t, []string{"main", sid, cid, "bot"}, []string{cust.GetQueueId(), cust.GetSessionId(), cust.GetCustomerId(), cust.GetReason()})
	require.Equal(t, epoch, cust.GetEpoch())
	require.NotNil(t, cust.GetRevokedAt())
	require.Equal(t, []string{"main", sid, cid, jti}, []string{adm.GetQueueId(), adm.GetSessionId(), adm.GetCustomerId(), adm.GetJti()})
	require.NotNil(t, adm.GetRevokedAt())
}
