//go:build int

package tickets_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/internal/tickets/qr"
)

var bg = context.Background()

type env struct {
	pool  *pgxpool.Pool // the owner, search_path public: orders
	tpool *pgxpool.Pool // the owner, search_path ticketing: tickets.issue (the monolith's TICKETING_MODE=inprocess)
	npool *pgxpool.Pool // the owner, search_path notification: email_message, the email.send job
	log   *slog.Logger
	svc   *tickets.Service
}

func startEnv(t *testing.T) *env {
	t.Helper()
	url := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, url, 10, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	turl, err := platform.WithSearchPath(url, tickets.Schema)
	require.NoError(t, err)
	tpool, err := platform.NewPGPool(bg, turl, 10, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(tpool.Close)
	nurl, err := platform.WithSearchPath(url, mail.Schema)
	require.NoError(t, err)
	npool, err := platform.NewPGPool(bg, nurl, 10, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(npool.Close)
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	svc := tickets.NewService(tpool, log)
	svc.Signer = testkit.TicketSigner(t)
	return &env{pool: pool, tpool: tpool, npool: npool, log: log, svc: svc}
}

var seq atomic.Int64

// paidOrder creates an event "<title>" at venue "Nhà hát Lớn" (79), a show, three ticket types (seated, zone,
// plain GA) and an order of status with one seated item (A-1), one zone item and two GA units; total 1 500 000.
// Ticketing gets it as payments hands it over in TICKETING_MODE=inprocess (AcceptInProcess: snapshot, state
// PAID, the tickets.issue job); a status other than PAID is then set on order_state.
func (e *env) paidOrder(t *testing.T, title, status string, email *string) (orderID string, items int) {
	t.Helper()
	n := seq.Add(1)
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	var cat, venue, ev, show, seated, zone, ga, cust, code string
	q := func(dst *string, sql string, args ...any) {
		t.Helper()
		require.NoError(t, tx.QueryRow(bg, sql, args...).Scan(dst), sql)
	}
	q(&cat, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`)
	q(&venue, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát Lớn', '79') RETURNING id::text`)
	q(&ev, `INSERT INTO event (slug, title, category_id, organizer_name, status) VALUES ($1, $2, $3, 'BTC', 'ON_SALE') RETURNING id::text`,
		fmt.Sprintf("tk-%d-%d", time.Now().UnixNano()%1_000_000, n), title, cat)
	q(&show, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, '2026-12-28 13:00:00+00', '2026-12-28 16:00:00+00') RETURNING id::text`, ev, venue)
	tt := func(dst *string, seqNo int, code, name, mode string, zoneCode *string) {
		q(dst, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, zone_code, sale_starts_at, sale_ends_at)
          VALUES ($1, $2, $3, $4, 375000, $5::inventory_mode, CASE WHEN $5::inventory_mode = 'GA' THEN 100 END, $6, now() - interval '1 hour', now() + interval '1 day') RETURNING id::text`,
			show, seqNo, code, name, mode, zoneCode)
	}
	vip := "VIP-A"
	tt(&seated, 1, "SEAT", "Ghế ngồi", "SEATED", nil)
	tt(&zone, 2, "ZONE", "Khu đứng VIP", "GA", &vip)
	tt(&ga, 3, "GA", "Vé thường", "GA", nil)
	q(&cust, `INSERT INTO identity.customer (email) VALUES ($1) RETURNING id::text`, fmt.Sprintf("c%d@test.local", n))
	code = fmt.Sprintf("DT2611%08d", n)
	q(&orderID, `INSERT INTO orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot,
        buyer_email, paid_at) VALUES ($1, $2, $3, $4, $5, 1500000, 1500000, '{}', $6, now()) RETURNING id::text`,
		code, cust, ev, show, status, email)
	snap := &eventsv1.OrderSnapshot{OrderId: orderID, OrderCode: code, CustomerId: cust, EventId: ev, ShowId: show,
		EventTitle: title, VenueName: "Nhà hát Lớn", VenueAddress: "TP. Hồ Chí Minh", Total: 1500000,
		ShowStartsAt: timestamppb.New(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC))}
	if email != nil {
		snap.BuyerEmail = *email
	}
	seat := "A-1"
	for _, it := range []struct {
		tt, name, zone string
		seat           *string
		no             int32
	}{{seated, "Ghế ngồi", "", &seat, 1}, {zone, "Khu đứng VIP", vip, nil, 2}, {ga, "Vé thường", "", nil, 3}, {ga, "Vé thường", "", nil, 3}} {
		var id string
		q(&id, `INSERT INTO order_item (order_id, ticket_type_id, seat_label, unit_price) VALUES ($1, $2, $3, 375000) RETURNING id::text`,
			orderID, it.tt, it.seat)
		si := &eventsv1.OrderSnapshotItem{OrderItemId: id, TicketTypeId: it.tt, TicketTypeName: it.name, ZoneCode: it.zone, UnitPrice: 375000,
			TicketTypeNo: it.no}
		if it.seat != nil {
			si.SeatLabel = *it.seat
		}
		snap.Items = append(snap.Items, si)
		items++
	}
	b, err := protojson.Marshal(snap)
	require.NoError(t, err)
	require.NoError(t, tickets.AcceptInProcess(bg, tx, b, tickets.Version{Src: "public", Seq: n}, time.Now()))
	if status != "PAID" {
		_, err := tx.Exec(bg, `UPDATE ticketing.order_state SET status = $2 WHERE order_id = $1`, orderID, status)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(bg))
	return orderID, items
}

func payload(orderID string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"orderId":%q}`, orderID))
}

func (e *env) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&n))
	return n
}

func (e *env) codes(t *testing.T, orderID string) []string {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT code FROM ticketing.ticket WHERE order_id = $1 ORDER BY code`, orderID)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		require.NoError(t, rows.Scan(&c))
		out = append(out, c)
	}
	return out
}

// mail delivers the order's tickets.issued outbox rows to the notification effect (mail.ApplyIssued in its
// own tx, as the notification consumer does).
func (e *env) mail(t *testing.T, orderID string) {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT payload::text FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, orderID)
	require.NoError(t, err)
	vals, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	for _, v := range vals {
		var ev eventsv1.TicketsIssued
		require.NoError(t, protojson.Unmarshal([]byte(v), &ev))
		require.NoError(t, pgx.BeginFunc(bg, e.pool, func(tx pgx.Tx) error { return mail.ApplyIssued(bg, tx, &ev, time.Now(), e.log, "") }))
	}
}

func (e *env) messageOf(t *testing.T, orderID string) (id string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM notification.email_message WHERE order_id = $1`, orderID).Scan(&id))
	return id
}

type failing struct{ calls int }

func (f *failing) Send(context.Context, mail.Message) (mail.Delivery, error) {
	f.calls++
	return "", errors.New("smtp dial smtp.example.com:587: connection refused " + strings.Repeat("x", 600))
}

func TestIssue(t *testing.T) {
	e := startEnv(t)
	email := "buyer@example.com"

	t.Run("paid order: a ticket per item, one tickets.issued, one queued e-mail; LOGGED without SMTP; a re-run adds nothing", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc Trịnh", "PAID", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		e.mail(t, o)
		codes := e.codes(t, o)
		require.Len(t, codes, items)
		require.Equal(t, items, e.count(t, `SELECT count(DISTINCT order_item_id) FROM ticketing.ticket WHERE order_id = $1`, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, o))
		for _, c := range codes {
			require.Len(t, c, tickets.CodeLen)
			require.Empty(t, strings.Trim(c, tickets.Alphabet), c)
		}
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE order_id = $1 AND status = 'QUEUED'`, o))
		msg := e.messageOf(t, o)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.job WHERE queue = 'email.send' AND dedupe_key = $1`, "email.send:"+msg))
		var to, subject, html, text string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT to_addr, subject, html, text FROM notification.email_message WHERE id = $1`, msg).
			Scan(&to, &subject, &html, &text))
		require.Equal(t, email, to)
		require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", subject)
		for _, want := range append([]string{"Đêm nhạc Trịnh", "20:00, 28/12/2026", "Nhà hát Lớn", "TP. Hồ Chí Minh", "Ghế A-1",
			"Khu VIP-A", "Vé thường", "1.500.000 ₫", "Xuất trình mã vé tại cổng soát vé."}, codes...) {
			require.Contains(t, html, want)
			require.Contains(t, text, want)
		}

		// re-run, re-delivery of the event: same tickets, no second tickets.issued, same single message, no
		// second send job
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		e.mail(t, o)
		require.Equal(t, codes, e.codes(t, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE order_id = $1`, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.job WHERE queue = 'email.send' AND payload->>'messageId' = $1`, msg))

		// email.send without SMTP: LOGGED, sent_at set; again: done, unchanged
		ms := mail.NewService(e.npool, mail.LogSender{Log: e.log}, e.log)
		job := json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
		require.NoError(t, ms.HandleSend(bg, job))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE id = $1 AND status = 'LOGGED' AND sent_at IS NOT NULL
            AND attempts = 0`, msg))
		require.NoError(t, mail.NewService(e.npool, &failing{}, e.log).HandleSend(bg, job), "LOGGED is final")
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE id = $1 AND status = 'LOGGED'`, msg))
	})

	t.Run("no buyer e-mail: tickets only", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc không mail", "PAID", nil)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		e.mail(t, o)
		require.Len(t, e.codes(t, o), items)
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM notification.email_message WHERE order_id = $1`, o))
	})

	t.Run("not PAID: nothing", func(t *testing.T) {
		o, _ := e.paidOrder(t, "Đêm nhạc đã hoàn", "REFUNDED", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		require.Empty(t, e.codes(t, o))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE key = $1`, o))
		require.Error(t, e.svc.HandleIssue(bg, payload(uuid.NewString())), "no state yet: retried")
	})

	t.Run("concurrent runs: still one set and one e-mail", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc song song", "PAID", &email)
		errs := make(chan error, 4)
		for range 4 {
			go func() { errs <- e.svc.HandleIssue(bg, payload(o)) }()
		}
		for range 4 {
			require.NoError(t, <-errs)
		}
		e.mail(t, o)
		require.Len(t, e.codes(t, o), items)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE order_id = $1`, o))
	})

	t.Run("SMTP down: attempts climb, retried with backoff, FAILED after 5; the order stays PAID", func(t *testing.T) {
		o, _ := e.paidOrder(t, "Đêm nhạc lỗi mail", "PAID", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		e.mail(t, o)
		msg := e.messageOf(t, o)
		f := &failing{}
		ms := mail.NewService(e.npool, f, e.log)
		job := json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
		for i := 1; i < mail.MaxAttempts; i++ {
			err := ms.HandleSend(bg, job)
			var retry jobs.ErrRetryAt
			require.ErrorAs(t, err, &retry, "attempt %d", i)
			require.WithinDuration(t, time.Now().Add(mail.RetryDelay(i)), retry.At, 2*time.Second)
			require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE id = $1 AND status = 'QUEUED' AND attempts = $2`, msg, i))
		}
		require.NoError(t, ms.HandleSend(bg, job), "the 5th failure ends the job")
		var status, lastErr string
		var attempts int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status, attempts, last_error FROM notification.email_message WHERE id = $1`, msg).
			Scan(&status, &attempts, &lastErr))
		require.Equal(t, "FAILED", status)
		require.Equal(t, mail.MaxAttempts, attempts)
		require.Len(t, lastErr, 500)
		require.Contains(t, lastErr, "connection refused")
		require.NoError(t, ms.HandleSend(bg, job), "FAILED is final for the job")
		require.Equal(t, mail.MaxAttempts, f.calls)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND status = 'PAID'`, o))
		require.Len(t, e.codes(t, o), 4)
	})

	t.Run("through the job runners, e-mail from the tickets.issued event: LOGGED", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc qua hàng đợi", "PAID", &email)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.job WHERE dedupe_key = $1`, "tickets.issue:"+o))
		tr := jobs.NewRunner(e.tpool, e.log)
		tr.PollInterval = 50 * time.Millisecond
		ts := tickets.NewService(e.tpool, e.log)
		ts.Signer = testkit.TicketSigner(t)
		ts.Register(tr)
		mr := jobs.NewRunner(e.npool, e.log)
		mr.PollInterval = 50 * time.Millisecond
		mail.NewService(e.npool, mail.LogSender{Log: e.log}, e.log).Register(mr)
		ctx, cancel := context.WithCancel(bg)
		var wg sync.WaitGroup
		for _, r := range []*jobs.Runner{tr, mr} {
			wg.Add(1)
			go func() { defer wg.Done(); _ = r.Run(ctx) }()
		}
		defer func() { cancel(); wg.Wait() }()
		require.Eventually(t, func() bool { return len(e.codes(t, o)) == items }, 10*time.Second, 50*time.Millisecond)
		e.mail(t, o) // the notification consumer's effect of tickets.issued
		require.Eventually(t, func() bool {
			return e.count(t, `SELECT count(*) FROM notification.email_message WHERE order_id = $1 AND status = 'LOGGED'`, o) == 1
		}, 10*time.Second, 50*time.Millisecond)
		require.Len(t, e.codes(t, o), items)
	})
}

type stubSender struct {
	err   error
	block bool
	calls int
}

func (f *stubSender) Send(ctx context.Context, _ mail.Message) (mail.Delivery, error) {
	f.calls++
	if f.block {
		<-ctx.Done()
		return "", fmt.Errorf("smtp data: %w", ctx.Err())
	}
	return "", f.err
}

func TestSendFailures(t *testing.T) {
	e := startEnv(t)
	email := "buyer@example.com"
	queued := func(t *testing.T, title string) (msg string, job json.RawMessage) {
		t.Helper()
		o, _ := e.paidOrder(t, title, "PAID", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		e.mail(t, o)
		msg = e.messageOf(t, o)
		return msg, json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
	}
	row := func(t *testing.T, msg string) (status string, attempts int, lastErr string) {
		t.Helper()
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status, attempts, coalesce(last_error, '') FROM notification.email_message WHERE id = $1`, msg).
			Scan(&status, &attempts, &lastErr))
		return
	}

	t.Run("a title with a line break still mails", func(t *testing.T) {
		msg, job := queued(t, "Đêm nhạc\r\nBcc: x@y.vn")
		require.NoError(t, mail.NewService(e.npool, mail.LogSender{Log: e.log}, e.log).HandleSend(bg, job))
		st, _, _ := row(t, msg)
		require.Equal(t, "LOGGED", st)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM notification.email_message WHERE id = $1 AND subject = 'Vé của bạn — Đêm nhạc Bcc: x@y.vn'`, msg))
	})

	t.Run("permanent errors fail at once", func(t *testing.T) {
		smtpClosed, err := mail.NewSMTPSender(mail.SMTPConfig{Host: "127.0.0.1", Port: 1, From: "no-reply@dticket.local"})
		require.NoError(t, err)
		for name, c := range map[string]struct {
			sender mail.Sender
			toAddr string
			want   string
		}{
			"header injection": {&stubSender{err: fmt.Errorf("wrapped: %w", mail.ErrHeaderInjection)}, "", "CR / LF"},
			"bad recipient":    {smtpClosed, "not an address", "recipient"},
			"5xx reply":        {&stubSender{err: mail.Permanent(errors.New("smtp rcpt to: 550 5.1.1 no such user"))}, "", "550"},
		} {
			msg, job := queued(t, "Đêm nhạc "+name)
			if c.toAddr != "" {
				_, err := e.pool.Exec(bg, `UPDATE notification.email_message SET to_addr = $2 WHERE id = $1`, msg, c.toAddr)
				require.NoError(t, err)
			}
			require.NoError(t, mail.NewService(e.npool, c.sender, e.log).HandleSend(bg, job), name)
			st, attempts, lastErr := row(t, msg)
			require.Equal(t, "FAILED", st, name)
			require.Equal(t, 1, attempts, name)
			require.Contains(t, lastErr, c.want, name)
		}
	})

	t.Run("a send cut by the lease deadline counts as a failure; a shutdown does not", func(t *testing.T) {
		msg, job := queued(t, "Đêm nhạc chậm")
		ms := mail.NewService(e.npool, &stubSender{block: true}, e.log)
		ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
		err := ms.HandleSend(ctx, job)
		cancel()
		var retry jobs.ErrRetryAt
		require.ErrorAs(t, err, &retry)
		st, attempts, lastErr := row(t, msg)
		require.Equal(t, "QUEUED", st)
		require.Equal(t, 1, attempts)
		require.Contains(t, lastErr, "deadline exceeded")

		ctx, cancel = context.WithCancel(bg)
		go func() { time.Sleep(50 * time.Millisecond); cancel() }()
		require.ErrorIs(t, ms.HandleSend(ctx, job), context.Canceled)
		_, attempts, _ = row(t, msg)
		require.Equal(t, 1, attempts, "shutdown: not counted")
	})
}

// A tickets.issue job without its order's snapshot or state (a legacy job 00028 could not adopt: every live
// path writes them with the job) is a paid customer without tickets: each run logs alert=P1 and fails, so the
// runner retries it with backoff instead of dropping it silently.
func TestIssueWithoutSnapshotAlerts(t *testing.T) {
	e := startEnv(t)
	var buf strings.Builder
	var mu sync.Mutex
	log := slog.New(slog.NewJSONHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil))
	svc := tickets.NewService(e.tpool, log)
	noState := uuid.NewString()
	require.Error(t, svc.HandleIssue(bg, payload(noState)))
	noSnap := uuid.NewString()
	_, err := e.tpool.Exec(bg, `INSERT INTO order_state (order_id, status, version_seq) VALUES ($1, 'PAID', 0)`, noSnap)
	require.NoError(t, err)
	require.Error(t, svc.HandleIssue(bg, payload(noSnap)))
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	require.Equal(t, 2, strings.Count(out, `"alert":"P1"`), out)
	require.Contains(t, out, noState)
	require.Contains(t, out, noSnap)
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Every ticket is issued with its signed QR (spec 03 §2.3 step 5): the payload verifies with the signer's
// public keys and carries the snapshot's show, ticket type number and seat; the row is VALID, owned by the
// buyer, signed by the active kid. Without a signer the job fails (retried) and no ticket exists: never an
// unsigned ticket.
func TestIssueWritesSignedQR(t *testing.T) {
	e := startEnv(t)
	o, items := e.paidOrder(t, "Đêm nhạc có QR", "PAID", nil)

	unsigned := tickets.NewService(e.tpool, e.log)
	require.Error(t, unsigned.HandleIssue(bg, payload(o)), "no signer: retried")
	require.Empty(t, e.codes(t, o), "no unsigned ticket")

	require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
	var raw []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM ticketing.order_snapshot WHERE order_id = $1`, o).Scan(&raw))
	var snap eventsv1.OrderSnapshot
	require.NoError(t, protojson.Unmarshal(raw, &snap))
	byItem := map[string]*eventsv1.OrderSnapshotItem{}
	for _, it := range snap.Items {
		byItem[it.OrderItemId] = it
	}
	keys := testkit.TicketSigner(t).PublicKeys()
	rows, err := e.pool.Query(bg, `SELECT id, order_item_id::text, status, version, owner_customer_id::text, ticket_type_id::text,
        ticket_type_no, ticket_type_name, coalesce(seat_label, ''), coalesce(zone_code, ''), signing_kid, qr_payload, issued_at, change_seq
      FROM ticketing.ticket WHERE order_id = $1`, o)
	require.NoError(t, err)
	n := 0
	for rows.Next() {
		var id uuid.UUID
		var item, status, owner, ttID, ttName, seat, zone, text string
		var version, typeNo, kid int16
		var issuedAt time.Time
		var changeSeq int64
		require.NoError(t, rows.Scan(&id, &item, &status, &version, &owner, &ttID, &typeNo, &ttName, &seat, &zone, &kid, &text, &issuedAt, &changeSeq))
		it := byItem[item]
		require.NotNil(t, it, item)
		require.Equal(t, "VALID", status)
		require.EqualValues(t, 1, version)
		require.Equal(t, snap.CustomerId, owner)
		require.Equal(t, it.TicketTypeId, ttID)
		require.EqualValues(t, it.TicketTypeNo, typeNo)
		require.Equal(t, it.TicketTypeName, ttName)
		require.Equal(t, it.SeatLabel, seat)
		require.Equal(t, it.ZoneCode, zone)
		require.EqualValues(t, 1, kid)
		require.Positive(t, changeSeq)
		p, err := qr.Verify(text, keys)
		require.NoError(t, err, text)
		require.Equal(t, id, p.TicketID)
		require.Equal(t, snap.ShowId, p.ShowID.String())
		require.EqualValues(t, it.TicketTypeNo, p.TypeNo)
		require.Equal(t, it.SeatLabel, p.Seat)
		require.EqualValues(t, 1, p.Version)
		require.True(t, issuedAt.Equal(p.IssuedAt), "%v vs %v", issuedAt, p.IssuedAt)
		require.EqualValues(t, 7, id.Version(), "uuid v7")
		n++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, items, n)
}
