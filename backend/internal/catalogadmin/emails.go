package catalogadmin

// The ticket e-mails in the backoffice (spec 02): list, read one (with its html and text) and resend one.
//
//	GET  /v1/admin/emails?orderId=&eventId=&status=&limit=   newest first (limit 50, max 200)
//	GET  /v1/admin/emails/{id}                               the item plus html and text
//	POST /v1/admin/emails/{id}/resend                        back to QUEUED, attempts 0, a new email.send job (audited)

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/mail"
)

var errEmailNotFound = fail(404, "EMAIL_NOT_FOUND", "E-mail not found.", nil)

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

const emailSelect = `SELECT m.id::text, m.order_id::text, o.event_id::text, m.to_addr, m.subject, m.status, m.attempts,
    m.last_error, m.created_at, m.sent_at,
    COALESCE((SELECT array_agg(t.code ORDER BY t.code) FROM ticketing.ticket t WHERE t.order_id = m.order_id), '{}')`

func scanEmail(row pgx.Row, detail bool) (EmailView, error) {
	var v EmailView
	dst := []any{&v.ID, &v.OrderID, &v.EventID, &v.To, &v.Subject, &v.Status, &v.Attempts, &v.LastError, &v.CreatedAt, &v.SentAt, &v.TicketCodes}
	if detail {
		var h, x string
		dst = append(dst, &h, &x)
		if err := row.Scan(dst...); err != nil {
			return v, err
		}
		v.HTML, v.Text = &h, &x
		return v, nil
	}
	err := row.Scan(dst...)
	return v, err
}

func (m *Module) listEmails(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	q := r.URL.Query()
	var issues []string
	order, event, status := q.Get("orderId"), q.Get("eventId"), q.Get("status")
	if order != "" && !uuidRe.MatchString(order) {
		issues = append(issues, "orderId: invalid format")
	}
	if event != "" && !uuidRe.MatchString(event) {
		issues = append(issues, "eventId: invalid format")
	}
	if status != "" && !emailStatuses[status] {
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
	rows, err := m.repo.pool.Query(ctx, emailSelect+` FROM email_message m JOIN orders o ON o.id = m.order_id
        WHERE ($1 = '' OR m.order_id = NULLIF($1, '')::uuid) AND ($2 = '' OR o.event_id = NULLIF($2, '')::uuid)
          AND ($3 = '' OR m.status = $3)
        ORDER BY m.created_at DESC, m.id LIMIT $4`, order, event, status, limit)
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

func (m *Module) getEmail(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	id, err := pathID(r, errEmailNotFound)
	if err != nil {
		return 0, nil, err
	}
	v, err := loadEmail(ctx, m.repo.pool, id)
	return 200, v, err
}

func loadEmail(ctx context.Context, q pgxQ, id string) (EmailView, error) {
	v, err := scanEmail(q.QueryRow(ctx, emailSelect+`, m.html, m.text FROM email_message m JOIN orders o ON o.id = m.order_id
        WHERE m.id = $1`, id), true)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, errEmailNotFound
	}
	return v, err
}

func (m *Module) resendEmail(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	b.only()
	id, err := pathID(r, errEmailNotFound)
	if err != nil {
		return 0, nil, err
	}
	var out EmailView
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		var orderStatus, prev string
		err := t.QueryRow(ctx, `SELECT o.status::text, m.status FROM email_message m JOIN orders o ON o.id = m.order_id
            WHERE m.id = $1 FOR UPDATE OF m`, id).Scan(&orderStatus, &prev)
		if errors.Is(err, pgx.ErrNoRows) {
			return errEmailNotFound
		}
		if err != nil {
			return err
		}
		if prev == "QUEUED" {
			// a job is already on its way: a second chain could send the mail twice
			return fail(409, "EMAIL_QUEUED", "The e-mail is already queued for delivery.", nil)
		}
		if orderStatus != "PAID" && orderStatus != "FULFILLED" {
			return fail(409, "ORDER_NOT_PAID", "The order is no longer paid, its tickets are not sent again.", map[string]any{"status": orderStatus})
		}
		if _, err := t.Exec(ctx, `UPDATE email_message SET status = 'QUEUED', attempts = 0, last_error = NULL, sent_at = NULL WHERE id = $1`, id); err != nil {
			return err
		}
		if err := mail.EnqueueResend(ctx, t, id, time.Now()); err != nil {
			return err
		}
		if err := audit(ctx, t, staff, "ADMIN_EMAIL_RESEND", id, map[string]any{"from": prev}); err != nil {
			return err
		}
		out, err = loadEmail(ctx, t, id)
		out.HTML, out.Text = nil, nil
		return err
	})
	return 200, out, err
}
