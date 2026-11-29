//go:build int

package catalogadmin

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// emailFor seeds a customer, an order of status with two tickets and its e-mail of status for event ev.
func emailFor(t *testing.T, e *env, ev, status, mailStatus string, n int) (orderID, mailID string) {
	t.Helper()
	show := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, ev).(string)
	tt := e.scalar(`SELECT id::text FROM ticket_type WHERE show_id = $1`, show).(string)
	cust := e.scalar(`INSERT INTO customer (email) VALUES ($1) RETURNING id::text`, fmt.Sprintf("em%d-%s@test.local", n, ev[:6])).(string)
	orderID = e.scalar(`INSERT INTO orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot, buyer_email, paid_at)
        VALUES ($1, $2, $3, $4, $5, 200000, 200000, '{}', 'buyer@test.local', now()) RETURNING id::text`,
		fmt.Sprintf("DTEM%07d", n), cust, ev, show, status).(string)
	for i := 0; i < 2; i++ {
		item := e.scalar(`INSERT INTO order_item (order_id, ticket_type_id, unit_price) VALUES ($1, $2, 100000) RETURNING id::text`, orderID, tt).(string)
		e.exec(`INSERT INTO ticketing.ticket (order_id, order_item_id, event_id, show_id, code) VALUES ($1, $2, $3, $4, $5)`,
			orderID, item, ev, show, fmt.Sprintf("C%dI%dXXXXXXXX", n, i)[:10])
	}
	mailID = e.scalar(`INSERT INTO email_message (order_id, to_addr, subject, html, text, status, attempts, last_error)
        VALUES ($1, 'buyer@test.local', 'Vé của bạn', '<p>Xin chào</p>', 'Xin chao', $2, 3, 'boom') RETURNING id::text`, orderID, mailStatus).(string)
	return
}

func TestAdminEmails(t *testing.T) {
	e := startSeatEnv(t)
	ev1, ev2 := gaEvent(t, e, "mail-mot"), gaEvent(t, e, "mail-hai")
	o1, m1 := emailFor(t, e, ev1, "PAID", "FAILED", 1)
	_, m2 := emailFor(t, e, ev2, "PAID", "LOGGED", 2)
	_, m3 := emailFor(t, e, ev2, "REFUNDED", "SENT", 3)

	ids := func(r resp) []string {
		require.Equal(t, 200, r.code, r.raw)
		out := []string{}
		for _, it := range r.body["items"].([]any) {
			out = append(out, it.(map[string]any)["id"].(string))
		}
		return out
	}
	require.Equal(t, 401, e.call("GET", "/v1/admin/emails", nil, "", "").code)
	require.Equal(t, 401, e.call("POST", "/v1/admin/emails/"+m1+"/resend", nil, "nope", "").code)

	require.Equal(t, []string{m3, m2, m1}, ids(e.api("GET", "/v1/admin/emails", nil)), "newest first")
	require.Equal(t, []string{m1}, ids(e.api("GET", "/v1/admin/emails?orderId="+o1, nil)))
	require.Equal(t, []string{m3, m2}, ids(e.api("GET", "/v1/admin/emails?eventId="+ev2, nil)))
	require.Equal(t, []string{m2}, ids(e.api("GET", "/v1/admin/emails?eventId="+ev2+"&status=LOGGED", nil)))
	require.Equal(t, []string{m3}, ids(e.api("GET", "/v1/admin/emails?limit=1", nil)))
	for _, q := range []string{"orderId=x", "eventId=1", "status=NOPE", "limit=0", "limit=201", "limit=a"} {
		r := e.api("GET", "/v1/admin/emails?"+q, nil)
		require.Equal(t, 400, r.code, q)
		require.Equal(t, "VALIDATION_FAILED", r.errCode())
	}

	r := e.api("GET", "/v1/admin/emails", nil)
	it := r.body["items"].([]any)[2].(map[string]any)
	require.Equal(t, "buyer@test.local", it["to"])
	require.Equal(t, "FAILED", it["status"])
	require.EqualValues(t, 3, it["attempts"])
	require.Equal(t, "boom", it["lastError"])
	require.Equal(t, ev1, it["eventId"])
	require.Len(t, it["ticketCodes"], 2)
	require.NotContains(t, it, "html")

	// detail
	r = e.api("GET", "/v1/admin/emails/"+m1, nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "<p>Xin chào</p>", r.body["html"])
	require.Equal(t, "Xin chao", r.body["text"])
	require.Equal(t, 404, e.api("GET", "/v1/admin/emails/00000000-0000-4000-8000-000000000999", nil).code)
	require.Equal(t, 404, e.api("GET", "/v1/admin/emails/zzz", nil).code)

	// resend: back to QUEUED with a new job (the old row keeps its key), audited
	e.exec(`INSERT INTO job (queue, dedupe_key, payload, run_at) VALUES ('email.send', 'email.send:' || $1::text, '{}', now())`, m1)
	r = e.api("POST", "/v1/admin/emails/"+m1+"/resend", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "QUEUED", r.body["status"])
	require.EqualValues(t, 0, r.body["attempts"])
	require.Nil(t, r.body["lastError"])
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM job WHERE queue = 'email.send' AND payload->>'messageId' = $1 OR dedupe_key = 'email.send:' || $1::text`, m1))
	raw := e.scalar(`SELECT details::text FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1 AND actor = $2`, m1, staff).(string)
	var d map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &d))
	require.Equal(t, "FAILED", d["from"])
	// any settled status may be resent
	require.Equal(t, 200, e.api("POST", "/v1/admin/emails/"+m2+"/resend", nil).code)

	// the order is no longer paid: 409, nothing changes
	r = e.api("POST", "/v1/admin/emails/"+m3+"/resend", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "ORDER_NOT_PAID", r.errCode())
	require.Equal(t, "SENT", e.scalar(`SELECT status FROM email_message WHERE id = $1`, m3))
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1`, m3))
	// FULFILLED orders may be resent; PARTIALLY_REFUNDED / CANCELLED may not
	_, m4 := emailFor(t, e, ev2, "FULFILLED", "SENT", 4)
	require.Equal(t, 200, e.api("POST", "/v1/admin/emails/"+m4+"/resend", nil).code)
	for i, st := range []string{"PARTIALLY_REFUNDED", "CANCELLED"} {
		_, m := emailFor(t, e, ev2, st, "FAILED", 5+i)
		r = e.api("POST", "/v1/admin/emails/"+m+"/resend", nil)
		require.Equal(t, 409, r.code, st)
		require.Equal(t, "ORDER_NOT_PAID", r.errCode(), st)
	}
	// a QUEUED message is not queued twice (two job chains could double-send); m1 is QUEUED since its resend
	jobsBefore := e.scalar(`SELECT count(*) FROM job WHERE queue = 'email.send'`)
	r = e.api("POST", "/v1/admin/emails/"+m1+"/resend", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "EMAIL_QUEUED", r.errCode())
	require.Equal(t, jobsBefore, e.scalar(`SELECT count(*) FROM job WHERE queue = 'email.send'`))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1`, m1))
	require.Equal(t, 404, e.api("POST", "/v1/admin/emails/00000000-0000-4000-8000-000000000999/resend", nil).code)
}
