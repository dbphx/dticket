//go:build int

package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/notification"
	"github.com/dticket/backend/internal/notification/admin"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

const staff = "00000000-0000-4000-8000-0000000000a1"

var bg = context.Background()

// fakeOrders is commerce's order status (admin.OrderSource) as a map.
type fakeOrders struct {
	mu     sync.Mutex
	status map[string]string
	calls  int
}

func (f *fakeOrders) OrderStatus(_ context.Context, id string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	st, ok := f.status[id]
	if !ok {
		return "", "", grpcx.Error("ORDER_NOT_FOUND", nil, 0)
	}
	return st, "", nil
}

type env struct {
	pool   *pgxpool.Pool // svc_notification, search_path notification
	h      *chi.Mux
	orders *fakeOrders
}

func startEnv(t *testing.T, orders admin.OrderSource) *env {
	t.Helper()
	pool, err := platform.NewPGPool(bg, testkit.ServiceURL(t, testkit.StartPG(t), "notification"), 5, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e := &env{pool: pool, h: chi.NewRouter()}
	if orders == nil {
		e.orders = &fakeOrders{status: map[string]string{}}
		orders = e.orders
	}
	admin.New(pool, adapters.MockStaffAuth{}, orders, nil).Mount(e.h)
	return e
}

func (e *env) scalar(t *testing.T, sql string, args ...any) any {
	t.Helper()
	var v any
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&v), sql)
	return v
}

type resp struct {
	code int
	raw  string
	body map[string]any
	hdr  map[string][]string
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (e *env) call(method, path, staffID string) resp {
	req := httptest.NewRequest(method, path, nil)
	if staffID != "" {
		req.Header.Set("X-Dev-Staff", staffID)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String(), hdr: rec.Header()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func (e *env) api(method, path string) resp { return e.call(method, path, staff) }

// emailFor seeds the e-mail of a new order of event ev (status of the order in commerce: orderStatus), with two
// ticket codes, as tickets.issued leaves it.
func (e *env) emailFor(t *testing.T, ev, orderStatus, mailStatus string, n int) (orderID, mailID string) {
	t.Helper()
	orderID = uuid.NewString()
	if e.orders != nil {
		e.orders.mu.Lock()
		e.orders.status[orderID] = orderStatus
		e.orders.mu.Unlock()
	}
	codes := []string{fmt.Sprintf("C%dI0XXXXXX", n)[:10], fmt.Sprintf("C%dI1XXXXXX", n)[:10]}
	mailID = e.scalar(t, `INSERT INTO email_message (order_id, event_id, ticket_codes, to_addr, subject, html, text, status, attempts, last_error)
        VALUES ($1, $2, $3, 'buyer@test.local', 'Vé của bạn', '<p>Xin chào</p>', 'Xin chao', $4, 3, 'boom') RETURNING id::text`,
		orderID, ev, codes, mailStatus).(string)
	return
}

func TestAdminEmails(t *testing.T) {
	e := startEnv(t, nil)
	ev1, ev2 := uuid.NewString(), uuid.NewString()
	o1, m1 := e.emailFor(t, ev1, "PAID", "FAILED", 1)
	_, m2 := e.emailFor(t, ev2, "PAID", "LOGGED", 2)
	_, m3 := e.emailFor(t, ev2, "REFUNDED", "SENT", 3)

	ids := func(r resp) []string {
		require.Equal(t, 200, r.code, r.raw)
		out := []string{}
		for _, it := range r.body["items"].([]any) {
			out = append(out, it.(map[string]any)["id"].(string))
		}
		return out
	}
	require.Equal(t, 401, e.call("GET", "/v1/admin/emails", "").code)
	require.Equal(t, 401, e.call("POST", "/v1/admin/emails/"+m1+"/resend", "nope").code)

	require.Equal(t, []string{m3, m2, m1}, ids(e.api("GET", "/v1/admin/emails")), "newest first")
	require.Equal(t, []string{m1}, ids(e.api("GET", "/v1/admin/emails?orderId="+o1)))
	require.Equal(t, []string{m3, m2}, ids(e.api("GET", "/v1/admin/emails?eventId="+ev2)))
	require.Equal(t, []string{m2}, ids(e.api("GET", "/v1/admin/emails?eventId="+ev2+"&status=LOGGED")))
	require.Equal(t, []string{m3}, ids(e.api("GET", "/v1/admin/emails?limit=1")))
	for _, q := range []string{"orderId=x", "eventId=1", "status=NOPE", "limit=0", "limit=201", "limit=a"} {
		r := e.api("GET", "/v1/admin/emails?"+q)
		require.Equal(t, 400, r.code, q)
		require.Equal(t, "VALIDATION_FAILED", r.errCode())
	}

	r := e.api("GET", "/v1/admin/emails")
	it := r.body["items"].([]any)[2].(map[string]any)
	require.Equal(t, "buyer@test.local", it["to"])
	require.Equal(t, "FAILED", it["status"])
	require.EqualValues(t, 3, it["attempts"])
	require.Equal(t, "boom", it["lastError"])
	require.Equal(t, ev1, it["eventId"])
	require.Len(t, it["ticketCodes"], 2)
	require.NotContains(t, it, "html")

	// detail
	r = e.api("GET", "/v1/admin/emails/"+m1)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "<p>Xin chào</p>", r.body["html"])
	require.Equal(t, "Xin chao", r.body["text"])
	require.Equal(t, 404, e.api("GET", "/v1/admin/emails/00000000-0000-4000-8000-000000000999").code)
	require.Equal(t, 404, e.api("GET", "/v1/admin/emails/zzz").code)

	// resend: back to QUEUED with a new job (the old row keeps its key), audited
	_, err := e.pool.Exec(bg, `INSERT INTO job (queue, dedupe_key, payload, run_at) VALUES ('email.send', 'email.send:' || $1::text, '{}', now())`, m1)
	require.NoError(t, err)
	r = e.api("POST", "/v1/admin/emails/"+m1+"/resend")
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "QUEUED", r.body["status"])
	require.EqualValues(t, 0, r.body["attempts"])
	require.Nil(t, r.body["lastError"])
	require.Len(t, r.body["ticketCodes"], 2)
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM job WHERE queue = 'email.send' AND payload->>'messageId' = $1 OR dedupe_key = 'email.send:' || $1::text`, m1))
	raw := e.scalar(t, `SELECT details::text FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1 AND actor = $2`, m1, staff).(string)
	var d map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &d))
	require.Equal(t, "FAILED", d["from"])
	// any settled status may be resent
	require.Equal(t, 200, e.api("POST", "/v1/admin/emails/"+m2+"/resend").code)

	// the order is no longer paid: 409, nothing changes
	r = e.api("POST", "/v1/admin/emails/"+m3+"/resend")
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "ORDER_NOT_PAID", r.errCode())
	require.Equal(t, "SENT", e.scalar(t, `SELECT status FROM email_message WHERE id = $1`, m3))
	require.EqualValues(t, 0, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1`, m3))
	// FULFILLED orders may be resent; PARTIALLY_REFUNDED / CANCELLED may not
	_, m4 := e.emailFor(t, ev2, "FULFILLED", "SENT", 4)
	require.Equal(t, 200, e.api("POST", "/v1/admin/emails/"+m4+"/resend").code)
	for i, st := range []string{"PARTIALLY_REFUNDED", "CANCELLED"} {
		_, m := e.emailFor(t, ev2, st, "FAILED", 5+i)
		r = e.api("POST", "/v1/admin/emails/"+m+"/resend")
		require.Equal(t, 409, r.code, st)
		require.Equal(t, "ORDER_NOT_PAID", r.errCode(), st)
	}
	// commerce does not know the order: 404 ORDER_NOT_FOUND, nothing changes
	o7, m7 := e.emailFor(t, ev2, "PAID", "FAILED", 7)
	e.orders.mu.Lock()
	delete(e.orders.status, o7)
	e.orders.mu.Unlock()
	r = e.api("POST", "/v1/admin/emails/"+m7+"/resend")
	require.Equal(t, 404, r.code, r.raw)
	require.Equal(t, "ORDER_NOT_FOUND", r.errCode())
	// a QUEUED message is not queued twice (two job chains could double-send); m1 is QUEUED since its resend.
	// Refused before commerce is asked.
	jobsBefore := e.scalar(t, `SELECT count(*) FROM job WHERE queue = 'email.send'`)
	callsBefore := e.orders.calls
	r = e.api("POST", "/v1/admin/emails/"+m1+"/resend")
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "EMAIL_QUEUED", r.errCode())
	require.Equal(t, callsBefore, e.orders.calls)
	require.Equal(t, jobsBefore, e.scalar(t, `SELECT count(*) FROM job WHERE queue = 'email.send'`))
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'ADMIN_EMAIL_RESEND' AND target = $1`, m1))
	require.Equal(t, 404, e.api("POST", "/v1/admin/emails/00000000-0000-4000-8000-000000000999/resend").code)
}

// Commerce unreachable (nothing listens on its gRPC address): the resend answers 503 SERVICE_UNAVAILABLE with
// Retry-After within the 300 ms deadline (plus the retries inside it), and changes nothing.
func TestResendCommerceDown503(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close()) // a free port nobody listens on
	orders, err := notification.DialCommerce(bg, addr, grpcx.TLSFiles{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = orders.Close() })
	e := startEnv(t, orders)
	_, m := e.emailFor(t, uuid.NewString(), "PAID", "FAILED", 1)

	start := time.Now()
	r := e.api("POST", "/v1/admin/emails/"+m+"/resend")
	require.Less(t, time.Since(start), 2*time.Second)
	require.Equal(t, 503, r.code, r.raw)
	require.Equal(t, "SERVICE_UNAVAILABLE", r.errCode())
	require.NotEmpty(t, r.hdr["Retry-After"])
	require.Equal(t, "FAILED", e.scalar(t, `SELECT status FROM email_message WHERE id = $1`, m))
	require.EqualValues(t, 0, e.scalar(t, `SELECT count(*) FROM job WHERE queue = 'email.send'`))
	require.EqualValues(t, 0, e.scalar(t, `SELECT count(*) FROM audit_log`))
	// the reads do not need commerce
	require.Equal(t, 200, e.api("GET", "/v1/admin/emails/"+m).code)
	require.True(t, strings.HasPrefix(e.api("GET", "/v1/admin/emails").raw, `{"items":[`))
}
