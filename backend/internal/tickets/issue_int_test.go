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
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
)

var bg = context.Background()

type env struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	svc  *tickets.Service
}

func startEnv(t *testing.T) *env {
	t.Helper()
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 10, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return &env{pool: pool, log: log, svc: tickets.NewService(pool, log)}
}

var seq atomic.Int64

// paidOrder creates an event "<title>" at venue "Nhà hát Lớn" (79), a show, three ticket types (seated, zone,
// plain GA) and an order of status with one seated item (A-1), one zone item and two GA units; total 1 500 000.
func (e *env) paidOrder(t *testing.T, title, status string, email *string) (orderID string, items int) {
	t.Helper()
	n := seq.Add(1)
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	var cat, venue, ev, show, seated, zone, ga, cust string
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
	q(&cust, `INSERT INTO customer (email) VALUES ($1) RETURNING id::text`, fmt.Sprintf("c%d@test.local", n))
	q(&orderID, `INSERT INTO orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot,
        buyer_email, paid_at) VALUES ($1, $2, $3, $4, $5, 1500000, 1500000, '{}', $6, now()) RETURNING id::text`,
		fmt.Sprintf("DT2611%08d", n), cust, ev, show, status, email)
	seat := "A-1"
	for _, it := range []struct {
		tt   string
		seat *string
	}{{seated, &seat}, {zone, nil}, {ga, nil}, {ga, nil}} {
		_, err := tx.Exec(bg, `INSERT INTO order_item (order_id, ticket_type_id, seat_label, unit_price) VALUES ($1, $2, $3, 375000)`,
			orderID, it.tt, it.seat)
		require.NoError(t, err)
		items++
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
	rows, err := e.pool.Query(bg, `SELECT code FROM ticket WHERE order_id = $1 ORDER BY code`, orderID)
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

func (e *env) messageOf(t *testing.T, orderID string) (id string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM email_message WHERE order_id = $1`, orderID).Scan(&id))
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

	t.Run("paid order: a ticket per item and one queued e-mail; LOGGED without SMTP; a re-run adds nothing", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc Trịnh", "PAID", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		codes := e.codes(t, o)
		require.Len(t, codes, items)
		require.Equal(t, items, e.count(t, `SELECT count(DISTINCT order_item_id) FROM ticket WHERE order_id = $1`, o))
		for _, c := range codes {
			require.Len(t, c, tickets.CodeLen)
			require.Empty(t, strings.Trim(c, tickets.Alphabet), c)
		}
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1 AND status = 'QUEUED'`, o))
		msg := e.messageOf(t, o)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'email.send' AND dedupe_key = $1`, "email.send:"+msg))
		var to, subject, html, text string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT to_addr, subject, html, text FROM email_message WHERE id = $1`, msg).
			Scan(&to, &subject, &html, &text))
		require.Equal(t, email, to)
		require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", subject)
		for _, want := range append([]string{"Đêm nhạc Trịnh", "20:00, 28/12/2026", "Nhà hát Lớn", "TP. Hồ Chí Minh", "Ghế A-1",
			"Khu VIP-A", "Vé thường", "1.500.000 ₫", "Xuất trình mã vé tại cổng soát vé."}, codes...) {
			require.Contains(t, html, want)
			require.Contains(t, text, want)
		}

		// re-delivery: same tickets, same single message, no second send job
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		require.Equal(t, codes, e.codes(t, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1`, o))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'email.send' AND payload->>'messageId' = $1`, msg))

		// email.send without SMTP: LOGGED, sent_at set; again: done, unchanged
		ms := mail.NewService(e.pool, mail.LogSender{Log: e.log}, e.log)
		job := json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
		require.NoError(t, ms.HandleSend(bg, job))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE id = $1 AND status = 'LOGGED' AND sent_at IS NOT NULL
            AND attempts = 0`, msg))
		require.NoError(t, mail.NewService(e.pool, &failing{}, e.log).HandleSend(bg, job), "LOGGED is final")
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE id = $1 AND status = 'LOGGED'`, msg))
	})

	t.Run("no buyer e-mail: tickets only", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc không mail", "PAID", nil)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		require.Len(t, e.codes(t, o), items)
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1`, o))
	})

	t.Run("not PAID: nothing", func(t *testing.T) {
		o, _ := e.paidOrder(t, "Đêm nhạc chưa trả", "PENDING_PAYMENT", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		require.Empty(t, e.codes(t, o))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1`, o))
		require.NoError(t, e.svc.HandleIssue(bg, payload(uuid.NewString())), "unknown order: done")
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
		require.Len(t, e.codes(t, o), items)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1`, o))
	})

	t.Run("SMTP down: attempts climb, retried with backoff, FAILED after 5; the order stays PAID", func(t *testing.T) {
		o, _ := e.paidOrder(t, "Đêm nhạc lỗi mail", "PAID", &email)
		require.NoError(t, e.svc.HandleIssue(bg, payload(o)))
		msg := e.messageOf(t, o)
		f := &failing{}
		ms := mail.NewService(e.pool, f, e.log)
		job := json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
		for i := 1; i < mail.MaxAttempts; i++ {
			err := ms.HandleSend(bg, job)
			var retry jobs.ErrRetryAt
			require.ErrorAs(t, err, &retry, "attempt %d", i)
			require.WithinDuration(t, time.Now().Add(mail.RetryDelay(i)), retry.At, 2*time.Second)
			require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE id = $1 AND status = 'QUEUED' AND attempts = $2`, msg, i))
		}
		require.NoError(t, ms.HandleSend(bg, job), "the 5th failure ends the job")
		var status, lastErr string
		var attempts int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status, attempts, last_error FROM email_message WHERE id = $1`, msg).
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

	t.Run("through the job runner: tickets.issue then email.send ends LOGGED", func(t *testing.T) {
		o, items := e.paidOrder(t, "Đêm nhạc qua hàng đợi", "PAID", &email)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		require.NoError(t, tickets.Enqueue(bg, tx, o, time.Now()))
		require.NoError(t, tickets.Enqueue(bg, tx, o, time.Now()), "a replay is a no-op")
		require.NoError(t, tx.Commit(bg))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1`, "tickets.issue:"+o))
		r := jobs.NewRunner(e.pool, e.log)
		r.PollInterval = 50 * time.Millisecond
		e.svc.Register(r)
		mail.NewService(e.pool, mail.LogSender{Log: e.log}, e.log).Register(r)
		ctx, cancel := context.WithCancel(bg)
		done := make(chan struct{})
		go func() { _ = r.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		require.Eventually(t, func() bool {
			return e.count(t, `SELECT count(*) FROM email_message WHERE order_id = $1 AND status = 'LOGGED'`, o) == 1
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
		msg = e.messageOf(t, o)
		return msg, json.RawMessage(fmt.Sprintf(`{"messageId":%q}`, msg))
	}
	row := func(t *testing.T, msg string) (status string, attempts int, lastErr string) {
		t.Helper()
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status, attempts, coalesce(last_error, '') FROM email_message WHERE id = $1`, msg).
			Scan(&status, &attempts, &lastErr))
		return
	}

	t.Run("a title with a line break still mails", func(t *testing.T) {
		msg, job := queued(t, "Đêm nhạc\r\nBcc: x@y.vn")
		require.NoError(t, mail.NewService(e.pool, mail.LogSender{Log: e.log}, e.log).HandleSend(bg, job))
		st, _, _ := row(t, msg)
		require.Equal(t, "LOGGED", st)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM email_message WHERE id = $1 AND subject = 'Vé của bạn — Đêm nhạc Bcc: x@y.vn'`, msg))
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
				_, err := e.pool.Exec(bg, `UPDATE email_message SET to_addr = $2 WHERE id = $1`, msg, c.toAddr)
				require.NoError(t, err)
			}
			require.NoError(t, mail.NewService(e.pool, c.sender, e.log).HandleSend(bg, job), name)
			st, attempts, lastErr := row(t, msg)
			require.Equal(t, "FAILED", st, name)
			require.Equal(t, 1, attempts, name)
			require.Contains(t, lastErr, c.want, name)
		}
	})

	t.Run("a send cut by the lease deadline counts as a failure; a shutdown does not", func(t *testing.T) {
		msg, job := queued(t, "Đêm nhạc chậm")
		ms := mail.NewService(e.pool, &stubSender{block: true}, e.log)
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
