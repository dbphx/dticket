//go:build int

package tickets_test

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
)

// stateEnv is PG only: the consumer's Handle is called with records as the relay builds them.
type stateEnv struct {
	svc, owner *pgxpool.Pool
	c          *tickets.Consumer
}

func startStateEnv(t *testing.T) *stateEnv {
	t.Helper()
	t.Parallel()
	base := testkit.StartPG(t)
	pool := func(url string) *pgxpool.Pool {
		p, err := platform.NewPGPool(bg, url, 5, 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(p.Close)
		return p
	}
	svc := pool(testkit.ServiceURL(t, base, tickets.Schema))
	return &stateEnv{svc: svc, owner: pool(base), c: tickets.NewConsumer(svc, nil)}
}

// handle delivers one order event of source src ("" = no dt-seq-src) and seq (0 = no dt-seq).
func (e *stateEnv) handle(t *testing.T, typ, orderID, src string, seq int64, value []byte) {
	t.Helper()
	h := map[string]string{kafkax.HeaderEventID: eventID(), kafkax.HeaderEventType: typ}
	if seq > 0 {
		h["dt-seq"] = strconv.FormatInt(seq, 10)
	}
	if src != "" {
		h["dt-seq-src"] = src
	}
	require.NoError(t, e.c.Handle(bg, kafkax.Record{Topic: tickets.TopicOrder, Key: orderID, Value: value, Headers: h}))
}

func (e *stateEnv) state(t *testing.T, orderID string) string {
	t.Helper()
	var s string
	require.NoError(t, e.owner.QueryRow(bg, `SELECT coalesce((SELECT status FROM ticketing.order_state WHERE order_id = $1), '')`, orderID).Scan(&s))
	return s
}

func refundValue(t *testing.T, orderID string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"orderId": orderID, "refundId": uuid.NewString(), "amount": "1", "refundedAmount": "1"})
	require.NoError(t, err)
	return b
}

// A refund from another outbox (commerce.outbox after Task 12, a second writer during a rollout) has a seq
// of its own sequence, lower than the paid one: it is applied by its meaning, and the job issues nothing.
// Headerless records (an older relay) follow the same rule.
func TestCrossSourceRefundAfterPaidApplied(t *testing.T) {
	e := startStateEnv(t)
	s := snapshot()
	e.handle(t, "order.paid", s.OrderId, "public", 900_000, paidValue(t, s))
	require.Equal(t, tickets.StatusPaid, e.state(t, s.OrderId))
	e.handle(t, "order.refunded", s.OrderId, "commerce", 12, refundValue(t, s.OrderId))
	require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId), "a newer event of another source is not dropped")
	e.handle(t, "order.paid", s.OrderId, "public", 900_000, paidValue(t, s)) // the old paid, replayed
	require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId), "REFUNDED never goes back to PAID")
	require.NoError(t, tickets.NewService(e.svc, nil).HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	var n int
	require.NoError(t, e.owner.QueryRow(bg, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId).Scan(&n))
	require.Zero(t, n)

	// headerless: a cancel after a headerless paid lands; an expired of an unknown order creates no row
	s2 := snapshot()
	e.handle(t, "order.paid", s2.OrderId, "", 0, paidValue(t, s2))
	e.handle(t, "order.cancelled", s2.OrderId, "", 0, refundValue(t, s2.OrderId))
	require.Equal(t, tickets.StatusCancelled, e.state(t, s2.OrderId))
	o3 := uuid.NewString()
	e.handle(t, "order.expired", o3, "public", 5, refundValue(t, o3))
	require.Equal(t, "", e.state(t, o3), "order.expired creates no order_state row")
}

// Within one source the seq decides: an older event (a DLQ replay) is not applied, and that is logged and
// counted (dticket_ticketing_stale_order_event_total), never silent.
func TestSameSourceStaleIgnoredAndCounted(t *testing.T) {
	e := startStateEnv(t)
	s := snapshot()
	e.handle(t, "order.paid", s.OrderId, "public", 10, paidValue(t, s))
	e.handle(t, "order.refunded", s.OrderId, "public", 11, refundValue(t, s.OrderId))
	before := tickets.StaleEvents()
	e.handle(t, "order.paid", s.OrderId, "public", 10, paidValue(t, s)) // another event id: the inbox lets it in
	require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId))
	require.GreaterOrEqual(t, tickets.StaleEvents(), before+1, "the stale event is counted (process-wide counter: parallel tests add to it)")
	var src string
	var seq int64
	require.NoError(t, e.owner.QueryRow(bg, `SELECT version_src, version_seq FROM ticketing.order_state WHERE order_id = $1`, s.OrderId).
		Scan(&src, &seq))
	require.Equal(t, "public", src)
	require.Equal(t, int64(11), seq)
}

// Retention drops the snapshot (PII) of a final order but keeps its order_state as a tombstone: a DLQ replay
// of the order.paid weeks later (after the inbox forgot it) cannot revive the refunded order.
func TestRetentionKeepsTombstoneAgainstLateReplay(t *testing.T) {
	e := startStateEnv(t)
	s := snapshot()
	e.handle(t, "order.paid", s.OrderId, "public", 10, paidValue(t, s))
	e.handle(t, "order.refunded", s.OrderId, "public", 11, refundValue(t, s.OrderId))
	_, err := e.owner.Exec(bg, `UPDATE ticketing.order_snapshot SET received_at = now() - interval '31 days' WHERE order_id = $1`, s.OrderId)
	require.NoError(t, err)
	_, err = e.owner.Exec(bg, `UPDATE ticketing.order_state SET updated_at = now() - interval '31 days' WHERE order_id = $1`, s.OrderId)
	require.NoError(t, err)
	// the job of the paid order ran long ago and its row was cleaned (7 days), the inbox forgot the event (14 days)
	_, err = e.owner.Exec(bg, `DELETE FROM ticketing.job; DELETE FROM ticketing.inbox`)
	require.NoError(t, err)
	n, err := tickets.CleanupOrders(bg, e.svc)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	var snaps, states int
	require.NoError(t, e.owner.QueryRow(bg, `SELECT (SELECT count(*) FROM ticketing.order_snapshot WHERE order_id = $1),
	  (SELECT count(*) FROM ticketing.order_state WHERE order_id = $1)`, s.OrderId).Scan(&snaps, &states))
	require.Equal(t, []int{0, 1}, []int{snaps, states}, "snapshot gone, tombstone kept")

	before := tickets.StaleEvents()
	e.handle(t, "order.paid", s.OrderId, "public", 10, paidValue(t, s)) // the DLQ replay
	require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId))
	require.GreaterOrEqual(t, tickets.StaleEvents(), before+1, "counted stale")
	require.NoError(t, e.owner.QueryRow(bg, `SELECT (SELECT count(*) FROM ticketing.order_snapshot WHERE order_id = $1),
	  (SELECT count(*) FROM ticketing.job)`, s.OrderId).Scan(&snaps, &states))
	require.Equal(t, []int{0, 0}, []int{snaps, states}, "no snapshot written back, no job queued")
	require.NoError(t, tickets.NewService(e.svc, nil).HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	var tk int
	require.NoError(t, e.owner.QueryRow(bg, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId).Scan(&tk))
	require.Zero(t, tk, "no tickets for a refunded order")
}
