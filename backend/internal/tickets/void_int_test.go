//go:build int

package tickets_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
)

// logBuf is a concurrency-safe slog JSON sink.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// voidEnv: the stateEnv pools with a consumer that logs into buf.
type voidEnv struct {
	*stateEnv
	buf *logBuf
	c   *tickets.Consumer
	svc *tickets.Service
}

func startVoidEnv(t *testing.T) *voidEnv {
	t.Helper()
	se := startStateEnv(t)
	buf := &logBuf{}
	log := slog.New(slog.NewJSONHandler(buf, nil))
	svc := tickets.NewService(se.svc, log)
	svc.Signer = testkit.TicketSigner(t)
	return &voidEnv{stateEnv: se, buf: buf, c: tickets.NewConsumer(se.svc, log), svc: svc}
}

// deliver hands one order event (source public, seq) to the consumer under event id id.
func (e *voidEnv) deliver(t *testing.T, typ, orderID, id string, seq int64, value []byte) {
	t.Helper()
	h := map[string]string{kafkax.HeaderEventID: id, kafkax.HeaderEventType: typ, "dt-seq": strconv.FormatInt(seq, 10), "dt-seq-src": "public"}
	require.NoError(t, e.c.Handle(bg, kafkax.Record{Topic: tickets.TopicOrder, Key: orderID, Value: value, Headers: h}))
}

// issued is a paid order of two items (GA, seated A-1) delivered and issued.
func (e *voidEnv) issued(t *testing.T) *eventsv1.OrderSnapshot {
	t.Helper()
	s := snapshot()
	s.Items = []*eventsv1.OrderSnapshotItem{s.Items[2], s.Items[0]} // GA, seated
	s.Items[0].TicketTypeNo, s.Items[1].TicketTypeNo = 3, 1
	e.deliver(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	require.NoError(t, e.svc.HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND status = 'VALID'`, s.OrderId))
	return s
}

func refundOf(t *testing.T, s *eventsv1.OrderSnapshot, kind string, items ...string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"orderId": s.OrderId, "customerId": s.CustomerId, "showId": s.ShowId,
		"refundId": uuid.NewString(), "amount": "1", "refundedAmount": "1", "orderItemIds": items, "refundKind": kind})
	require.NoError(t, err)
	return b
}

func (e *voidEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.owner.QueryRow(bg, sql, args...).Scan(&n))
	return n
}

type ticketRow struct {
	Status, Reason string
	ChangeSeq      int64
}

func (e *voidEnv) ticket(t *testing.T, itemID string) ticketRow {
	t.Helper()
	var r ticketRow
	require.NoError(t, e.owner.QueryRow(bg, `SELECT status, coalesce(void_reason, ''), change_seq FROM ticketing.ticket
      WHERE order_item_id = $1 ORDER BY issued_at DESC LIMIT 1`, itemID).Scan(&r.Status, &r.Reason, &r.ChangeSeq))
	return r
}

func TestRefundVoidsTickets(t *testing.T) {
	e := startVoidEnv(t)
	for _, c := range []struct{ kind, reason string }{{"SALE_CANCELLED", tickets.VoidShowCancelled}, {"CUSTOMER", tickets.VoidRefund}} {
		t.Run(c.kind, func(t *testing.T) {
			s := e.issued(t)
			ga, seat := s.Items[0].OrderItemId, s.Items[1].OrderItemId
			before := map[string]int64{ga: e.ticket(t, ga).ChangeSeq, seat: e.ticket(t, seat).ChangeSeq}
			id := eventID()
			v := refundOf(t, s, c.kind, ga, seat)
			e.deliver(t, "order.refunded", s.OrderId, id, 11, v)
			require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId))
			for _, item := range []string{ga, seat} {
				r := e.ticket(t, item)
				require.Equal(t, "VOID", r.Status)
				require.Equal(t, c.reason, r.Reason)
				require.Greater(t, r.ChangeSeq, before[item], "a status change takes a new change_seq")
			}
			require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND voided_at IS NOT NULL`, s.OrderId))
			rows, err := e.owner.Query(bg, `SELECT payload::text FROM ticketing.outbox WHERE type = 'ticket.voided' AND key = $1`, s.OrderId)
			require.NoError(t, err)
			payloads, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			require.Len(t, payloads, 2, "one ticket.voided per ticket")
			seen := map[string]bool{}
			for _, p := range payloads {
				var ev eventsv1.TicketVoided
				require.NoError(t, protojson.Unmarshal([]byte(p), &ev), p) // strict: every key is a field
				require.Equal(t, s.OrderId, ev.OrderId)
				require.Equal(t, s.ShowId, ev.ShowId)
				require.Equal(t, c.reason, ev.Reason)
				require.NotEmpty(t, ev.TicketId)
				seen[ev.OrderItemId] = true
			}
			require.Equal(t, map[string]bool{ga: true, seat: true}, seen)

			// redelivery (same event id: the inbox), and the same refund under another id (a replay): nothing new
			after := e.ticket(t, ga)
			e.deliver(t, "order.refunded", s.OrderId, id, 11, v)
			e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, v)
			require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'ticket.voided' AND key = $1`, s.OrderId))
			require.Equal(t, after, e.ticket(t, ga))
		})
	}

	t.Run("order.refunded without item ids voids every ticket of the order", func(t *testing.T) {
		s := e.issued(t)
		e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, refundValue(t, s.OrderId))
		require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND status = 'VOID' AND void_reason = 'REFUND'`, s.OrderId))
	})
}

func TestPartialRefundVoidsOnlyItsItems(t *testing.T) {
	e := startVoidEnv(t)
	s := e.issued(t)
	ga, seat := s.Items[0].OrderItemId, s.Items[1].OrderItemId
	before := e.ticket(t, ga).ChangeSeq
	e.deliver(t, "order.partially_refunded", s.OrderId, eventID(), 11, refundOf(t, s, "CUSTOMER", ga))
	require.Equal(t, tickets.StatusPartiallyRefunded, e.state(t, s.OrderId))
	got := e.ticket(t, ga)
	require.Equal(t, []string{"VOID", tickets.VoidRefund}, []string{got.Status, got.Reason})
	require.Greater(t, got.ChangeSeq, before, "the void takes a new change_seq")
	require.Equal(t, "VALID", e.ticket(t, seat).Status)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'ticket.voided' AND key = $1`, s.OrderId))

	// a partial refund without item ids voids nothing (it cannot know which)
	e.deliver(t, "order.partially_refunded", s.OrderId, eventID(), 12, refundOf(t, s, "CUSTOMER"))
	require.Equal(t, "VALID", e.ticket(t, seat).Status)
}

func TestRefundVoidsCheckedInOnlyForShowCancel(t *testing.T) {
	e := startVoidEnv(t)
	checkIn := func(t *testing.T, item string) {
		t.Helper()
		_, err := e.owner.Exec(bg, `UPDATE ticketing.ticket SET status = 'CHECKED_IN', checked_in_at = now(),
            change_seq = nextval('ticketing.ticket_change_seq') WHERE order_item_id = $1`, item)
		require.NoError(t, err)
	}

	t.Run("show cancelled: VOID, alert P1", func(t *testing.T) {
		s := e.issued(t)
		ga, seat := s.Items[0].OrderItemId, s.Items[1].OrderItemId
		checkIn(t, seat)
		e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, refundOf(t, s, "SALE_CANCELLED", ga, seat))
		require.Equal(t, "VOID", e.ticket(t, seat).Status)
		require.Equal(t, tickets.VoidShowCancelled, e.ticket(t, seat).Reason)
		require.Equal(t, "VOID", e.ticket(t, ga).Status)
		require.Contains(t, p1Lines(e.buf.String(), seat), "checked-in ticket voided")
	})

	t.Run("customer refund: stays CHECKED_IN, alert P1", func(t *testing.T) {
		s := e.issued(t)
		ga, seat := s.Items[0].OrderItemId, s.Items[1].OrderItemId
		checkIn(t, seat)
		before := e.ticket(t, seat)
		e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, refundOf(t, s, "CUSTOMER", ga, seat))
		require.Equal(t, before, e.ticket(t, seat), "unchanged")
		require.Equal(t, "VOID", e.ticket(t, ga).Status)
		require.Contains(t, p1Lines(e.buf.String(), seat), "refund of a checked-in ticket")
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'ticket.voided' AND key = $1`, s.OrderId))
	})
}

// p1Lines: the log lines with alert=P1 that name item.
func p1Lines(log, item string) string {
	var out bytes.Buffer
	for _, l := range bytes.Split([]byte(log), []byte("\n")) {
		if bytes.Contains(l, []byte(`"alert":"P1"`)) && bytes.Contains(l, []byte(item)) {
			out.Write(l)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// A refund whose payload does not decode, or names an item id that is not a uuid, still moves order_state
// (the refund happened: no issue may follow); only the void is skipped, with an alert P1 to void by hand.
func TestUndecodableRefundStillAppliesState(t *testing.T) {
	e := startVoidEnv(t)
	for name, value := range map[string]func(s *eventsv1.OrderSnapshot) []byte{
		"bad json":    func(*eventsv1.OrderSnapshot) []byte { return []byte(`{"orderId":`) },
		"bad item id": func(s *eventsv1.OrderSnapshot) []byte { return refundOf(t, s, "CUSTOMER", "not-a-uuid") },
	} {
		t.Run(name, func(t *testing.T) {
			s := e.issued(t)
			e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, value(s))
			require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId))
			require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND status = 'VALID'`, s.OrderId),
				"no ticket voided from a payload that cannot say which")
			require.Contains(t, p1Lines(e.buf.String(), s.OrderId), "tickets not voided")
		})
	}
}

// The refund lands before the job runs: the job finds REFUNDED and issues nothing; nothing to void.
func TestRefundBeforeIssueStillNoTickets(t *testing.T) {
	e := startVoidEnv(t)
	s := snapshot()
	e.deliver(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	e.deliver(t, "order.refunded", s.OrderId, eventID(), 11, refundOf(t, s, "SALE_CANCELLED"))
	require.NoError(t, e.svc.HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	require.Zero(t, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	require.Zero(t, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE key = $1`, s.OrderId))
}

// VoidOrderTickets directly (an admin void, in a tx on the ticketing search_path): nil items = all, an empty
// list = none, a second call voids nothing more.
func TestVoidOrderTicketsDirect(t *testing.T) {
	e := startVoidEnv(t)
	s := e.issued(t)
	o := uuid.MustParse(s.OrderId)
	void := func(items []uuid.UUID) int {
		var n int
		require.NoError(t, pgx.BeginFunc(bg, e.stateEnv.svc, func(tx pgx.Tx) (err error) {
			n, err = tickets.VoidOrderTickets(bg, tx, o, items, tickets.VoidAdmin)
			return err
		}))
		return n
	}
	require.Zero(t, void([]uuid.UUID{}))
	require.Equal(t, 2, void(nil))
	require.Zero(t, void(nil))
	require.Equal(t, 2, e.count(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND void_reason = 'ADMIN'`, s.OrderId))
	require.Error(t, pgx.BeginFunc(bg, e.stateEnv.svc, func(tx pgx.Tx) error {
		_, err := tickets.VoidOrderTickets(bg, tx, o, nil, "FRAUD")
		return err
	}), "unknown reason")
}
