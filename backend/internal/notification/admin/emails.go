package admin

// The ticket e-mails in the backoffice (spec 02): list, read one (with its html and text) and resend one.
//
//	GET  /v1/admin/emails?orderId=&eventId=&status=&limit=   newest first (limit 50, max 200)
//	GET  /v1/admin/emails/{id}                               the item plus html and text
//	POST /v1/admin/emails/{id}/resend                        back to QUEUED, attempts 0, a new email.send job (audited)
//
// Everything is read from email_message alone (event_id and ticket_codes come with tickets.issued). The resend
// asks commerce whether the order is still PAID / FULFILLED (OrderSource, 300 ms, retried read) before it takes
// the row lock, so no lock is held across the network; commerce unavailable → 503 SERVICE_UNAVAILABLE.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/mail"
)

var errEmailNotFound = fail(404, "EMAIL_NOT_FOUND", "E-mail not found.", nil)

var errEmailQueued = fail(409, "EMAIL_QUEUED", "The e-mail is already queued for delivery.", nil)

var emailStatuses = map[string]bool{"QUEUED": true, "SENT": true, "LOGGED": true, "FAILED": true}

// EmailView is one email_message with the codes of its order's tickets.
type EmailView struct {
	ID          string     `json:"id"`
	OrderID     string     `json:"orderId"`
	EventID     string     `json:"eventId"`
	To          string     `json:"to"`
	Subject     string     `json:"subject"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	LastError   *string    `json:"lastError"`
	CreatedAt   time.Time  `json:"createdAt"`
	SentAt      *time.Time `json:"sentAt"`
	TicketCodes []string   `json:"ticketCodes"`
	HTML        *string    `json:"html,omitempty"`
	Text        *string    `json:"text,omitempty"`
}

const emailSelect = `SELECT m.id::text, m.order_id::text, coalesce(m.event_id::text, ''), m.to_addr, m.subject, m.status, m.attempts,
    m.last_error, m.created_at, m.sent_at, m.ticket_codes`

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func scanEmail(row pgx.Row, detail bool) (EmailView, error) {
	var v EmailView
	var h, x string
	dst := []any{&v.ID, &v.OrderID, &v.EventID, &v.To, &v.Subject, &v.Status, &v.Attempts, &v.LastError, &v.CreatedAt, &v.SentAt, &v.TicketCodes}
	if detail {
		dst = append(dst, &h, &x)
	}
	if err := row.Scan(dst...); err != nil {
		return v, err
	}
	if detail {
		v.HTML, v.Text = &h, &x
	}
	if v.TicketCodes == nil {
		v.TicketCodes = []string{}
	}
	return v, nil
}

func (m *Module) listEmails(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	q := r.URL.Query()
	var issues []string
	order, event, st := q.Get("orderId"), q.Get("eventId"), q.Get("status")
	if order != "" && !uuidRe.MatchString(order) {
		issues = append(issues, "orderId: invalid format")
	}
	if event != "" && !uuidRe.MatchString(event) {
		issues = append(issues, "eventId: invalid format")
	}
	if st != "" && !emailStatuses[st] {
		issues = append(issues, "status: must be QUEUED, SENT, LOGGED or FAILED")
	}
	limit := 50
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 200 {
			issues = append(issues, "limit: must be 1..200")
		} else {
			limit = n
		}
	}
	if len(issues) > 0 {
		return 0, nil, fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": issues})
	}
	rows, err := m.pool.Query(ctx, emailSelect+` FROM email_message m
        WHERE ($1 = '' OR m.order_id = NULLIF($1, '')::uuid) AND ($2 = '' OR m.event_id = NULLIF($2, '')::uuid)
          AND ($3 = '' OR m.status = $3)
        ORDER BY m.created_at DESC, m.id LIMIT $4`, order, event, st, limit)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	items := []EmailView{}
	for rows.Next() {
		v, err := scanEmail(rows, false)
		if err != nil {
			return 0, nil, err
		}
		items = append(items, v)
	}
	return 200, map[string]any{"items": items}, rows.Err()
}

func (m *Module) getEmail(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	id, err := pathID(r, errEmailNotFound)
	if err != nil {
		return 0, nil, err
	}
	v, err := loadEmail(ctx, m.pool, id, true)
	return 200, v, err
}

func loadEmail(ctx context.Context, q queryer, id string, detail bool) (EmailView, error) {
	sql := emailSelect + ` FROM email_message m WHERE m.id = $1`
	if detail {
		sql = emailSelect + `, m.html, m.text FROM email_message m WHERE m.id = $1`
	}
	v, err := scanEmail(q.QueryRow(ctx, sql, id), detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, errEmailNotFound
	}
	return v, err
}

func (m *Module) resendEmail(ctx context.Context, r *http.Request, staff string, body map[string]any) (int, any, error) {
	if err := noFields(body); err != nil {
		return 0, nil, err
	}
	id, err := pathID(r, errEmailNotFound)
	if err != nil {
		return 0, nil, err
	}
	var orderID, prev string
	err = m.pool.QueryRow(ctx, `SELECT order_id::text, status FROM email_message WHERE id = $1`, id).Scan(&orderID, &prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errEmailNotFound
	}
	if err != nil {
		return 0, nil, err
	}
	if prev == "QUEUED" {
		// a job is already on its way: a second chain could send the mail twice
		return 0, nil, errEmailQueued
	}
	orderStatus, _, err := m.orders.OrderStatus(ctx, orderID)
	if err != nil {
		return 0, nil, err // ORDER_NOT_FOUND 404, commerce unavailable 503 SERVICE_UNAVAILABLE, …
	}
	if orderStatus != "PAID" && orderStatus != "FULFILLED" {
		return 0, nil, fail(409, "ORDER_NOT_PAID", "The order is no longer paid, its tickets are not sent again.", map[string]any{"status": orderStatus})
	}
	var out EmailView
	err = pgx.BeginFunc(ctx, m.pool, func(t pgx.Tx) error {
		// the row may have moved on while commerce answered: re-check under the lock
		if err := t.QueryRow(ctx, `SELECT status FROM email_message WHERE id = $1 FOR UPDATE`, id).Scan(&prev); err != nil {
			return err
		}
		if prev == "QUEUED" {
			return errEmailQueued
		}
		if _, err := t.Exec(ctx, `UPDATE email_message SET status = 'QUEUED', attempts = 0, last_error = NULL, sent_at = NULL WHERE id = $1`, id); err != nil {
			return err
		}
		if err := mail.EnqueueResend(ctx, t, id, m.now()); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "ADMIN_EMAIL_RESEND", id, map[string]any{"from": prev}); err != nil {
			return err
		}
		out, err = loadEmail(ctx, t, id, false)
		return err
	})
	return 200, out, err
}

func audit(ctx context.Context, t pgx.Tx, actor, action, target string, details any) error {
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = t.Exec(ctx, `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1,$2,$3,$4,$5)`,
		uuid.NewString(), actor, action, target, string(b))
	return err
}
