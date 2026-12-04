package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/wr/adapters"
)

var tNow = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

const tStaff = "00000000-0000-4000-8000-0000000000e2"

func parse(t *testing.T, qs string) (Query, []string) {
	t.Helper()
	v, err := url.ParseQuery(qs)
	require.NoError(t, err)
	return ParseQuery(v, tNow)
}

func TestParseQueryDefaults(t *testing.T) {
	q, issues := parse(t, "orderCode=dt261204tffzqk")
	require.Empty(t, issues)
	require.Equal(t, Query{OrderCode: "DT261204TFFZQK", From: tNow.Add(-30 * 24 * time.Hour), To: tNow, Limit: 200}, q)

	q, issues = parse(t, "orderId="+strings.ToUpper(tOrder)+"&customerId="+tCustomer+"&txn=15758914&requestId=req-1&jti=a.b:c&limit=1000"+
		"&from=2026-12-01T00:00:00%2B07:00&to=2026-12-02T00:00:00Z")
	require.Empty(t, issues)
	require.Equal(t, tOrder, q.OrderID)
	require.Equal(t, tCustomer, q.CustomerID)
	require.Equal(t, "15758914", q.Txn)
	require.Equal(t, "req-1", q.RequestID)
	require.Equal(t, "a.b:c", q.JTI)
	require.Equal(t, 1000, q.Limit)
	require.True(t, q.From.Equal(time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)))
	require.True(t, q.To.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)))

	q, issues = parse(t, "ip=::ffff:203.0.113.9&from=2026-12-01T00:00:00Z")
	require.Empty(t, issues)
	require.Equal(t, "203.0.113.9", q.IP)
	require.True(t, q.To.Equal(tNow))
}

func TestParseQueryIssues(t *testing.T) {
	for qs, want := range map[string]string{
		"":                                        "one of orderId, orderCode, txn, customerId, requestId, jti, deviceHash, ip is required",
		"limit=10":                                "one of orderId",
		"orderId=abc":                             "orderId: must be a UUID",
		"customerId=1":                            "customerId: must be a UUID",
		"orderCode=DT-1%27":                       "orderCode: must be 6 to 32 letters and digits",
		"txn=a%20b":                               "txn: must be 1 to 128 characters",
		"jti=" + strings.Repeat("a", 129):         "jti: must be 1 to 128 characters",
		"requestId=%27%3B+DROP":                   "requestId: must be",
		"ip=999.1.1.1&from=2026-12-01T00:00:00Z":  "ip: must be an IPv4 or IPv6 address",
		"ip=203.0.113.9":                          "from: required with ip or deviceHash",
		"deviceHash=abc123":                       "from: required with ip or deviceHash",
		"orderCode=DT261204TFFZQK&limit=1001":     "limit: must be 1 to 1000",
		"orderCode=DT261204TFFZQK&limit=0":        "limit: must be 1 to 1000",
		"orderCode=DT261204TFFZQK&limit=x":        "limit: must be 1 to 1000",
		"orderCode=DT261204TFFZQK&from=yesterday": "from: must be an RFC 3339 time",
		"orderCode=DT261204TFFZQK&to=2026-12-04":  "to: must be an RFC 3339 time",
		"orderCode=DT261204TFFZQK&from=2026-12-05T00:00:00Z":                         "from: must be before to",
		"orderCode=DT261204TFFZQK&from=2026-12-03T00:00:00Z&to=2026-12-02T00:00:00Z": "from: must be before to",
		"orderCode=DT261204TFFZQK&email=a@b.vn":                                      "email: unknown parameter",
		"orderCode=DT261204TFFZQK&orderCode=DT261204AAAAAA":                          "orderCode: given more than once",
	} {
		_, issues := parse(t, qs)
		require.NotEmpty(t, issues, qs)
		require.Contains(t, strings.Join(issues, "\n"), want, qs)
	}
}

func TestWhereBindsEveryValue(t *testing.T) {
	q, issues := parse(t, "orderId="+tOrder+"&orderCode=DT261204TFFZQK&txn=15758914&customerId="+tCustomer+"&requestId=r1&jti=j1&deviceHash=d1&ip=203.0.113.9&from=2026-12-01T00:00:00Z")
	require.Empty(t, issues)
	sql, args := q.where("eventlog.events")
	require.Len(t, args, 10)
	for _, v := range []string{tOrder, "DT261204TFFZQK", "15758914", tCustomer, "203.0.113.9"} {
		require.NotContains(t, sql, v, "values are bound, never in the SQL text")
	}
	require.Contains(t, sql, "order_id = {orderId:String}")
	require.Contains(t, sql, "order_id IN (SELECT order_id FROM eventlog.events WHERE order_code = {orderCode:String} AND order_id != '')")
	require.Contains(t, sql, "(provider_txn_id = {txn:String} OR provider_ref = {txn:String})")
	require.Contains(t, sql, "admission_jti = {jti:String}")

	q, _ = parse(t, "customerId="+tCustomer)
	sql, args = q.where("eventlog.events")
	require.Equal(t, "ts >= fromUnixTimestamp64Milli({from:Int64}, 'UTC') AND ts <= fromUnixTimestamp64Milli({to:Int64}, 'UTC') AND customer_id = {customerId:String}", sql)
	require.Len(t, args, 3)
}

type fakeTracer struct {
	rows []Row
	err  error
	got  []Query
	wait time.Duration
}

func (f *fakeTracer) Trace(ctx context.Context, q Query) ([]Row, error) {
	f.got = append(f.got, q)
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	rows := f.rows
	if len(rows) > q.Limit+1 {
		rows = rows[:q.Limit+1]
	}
	return rows, nil
}

func traceServer(f *fakeTracer) http.Handler {
	m := NewModule(f, adapters.MockStaffAuth{}, nil)
	m.now = func() time.Time { return tNow }
	return api.NewServer(api.Deps{Service: "eventlog", Trace: m})
}

func get(h http.Handler, path, staff string) (*httptest.ResponseRecorder, map[string]any) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if staff != "" {
		req.Header.Set("X-Dev-Staff", staff)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w, body
}

func TestTraceRouteAuthValidationAndAnswer(t *testing.T) {
	f := &fakeTracer{rows: []Row{
		{TS: tNow.Add(-2 * time.Minute), Source: "domain", Service: "commerce", Type: "order.created", Topic: "dticket.commerce.order.v1", Partition: 1, Offset: 10,
			OrderID: tOrder, CustomerID: tCustomer, Payload: `{"orderId":"` + tOrder + `"}`},
		{TS: tNow.Add(-time.Minute), Source: "domain", Service: "ticketing", Type: "tickets.issued", Topic: "dticket.ticketing.ticket.v1", Offset: 3,
			OrderID: tOrder, OrderCode: "DT261204TFFZQK", CustomerID: tCustomer, TicketID: tTicket, Payload: `{"buyerEmail":"a***@example.com"}`},
		{TS: tNow, Source: "domain", Service: "notification", Type: "email.sent", Topic: "dticket.notification.email.v1", Offset: 4, OrderID: tOrder,
			Status: "SENT", Payload: `not json`},
	}}
	h := traceServer(f)

	w, body := get(h, "/v1/admin/trace?orderCode=DT261204TFFZQK", "")
	require.Equal(t, 401, w.Code)
	require.Equal(t, "UNAUTHENTICATED", body["error"].(map[string]any)["code"])
	require.Empty(t, f.got, "no query before the staff check")

	w, body = get(h, "/v1/admin/trace", tStaff)
	require.Equal(t, 400, w.Code)
	e := body["error"].(map[string]any)
	require.Equal(t, "VALIDATION_FAILED", e["code"])
	require.Contains(t, e["details"].(map[string]any)["issues"].([]any)[0], "is required")
	require.Empty(t, f.got)

	w, body = get(h, "/v1/admin/trace?orderCode=DT261204TFFZQK", tStaff)
	require.Equal(t, 200, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.Equal(t, "DT261204TFFZQK", f.got[0].OrderCode)
	items := body["items"].([]any)
	require.Len(t, items, 3)
	first := items[0].(map[string]any)
	require.Equal(t, "order.created", first["type"])
	require.Equal(t, "commerce", first["service"])
	require.Equal(t, "2026-12-04T09:58:00Z", first["ts"])
	require.Equal(t, tOrder, first["orderId"])
	require.Equal(t, map[string]any{"orderId": tOrder}, first["payload"])
	require.Equal(t, "SENT", items[2].(map[string]any)["status"])
	require.Equal(t, "not json", items[2].(map[string]any)["payload"], "a payload that is not JSON is given as a string")
	require.Equal(t, false, body["truncated"])
	links := body["links"].(map[string]any)
	require.Equal(t, []any{tOrder}, links["orderIds"])
	require.Equal(t, []any{"DT261204TFFZQK"}, links["orderCodes"])
	require.Equal(t, []any{tCustomer}, links["customerIds"])
	require.Equal(t, []any{tTicket}, links["ticketIds"])
	require.Equal(t, []any{}, links["attemptIds"])

	w, body = get(h, "/v1/admin/trace?orderCode=DT261204TFFZQK&limit=2", tStaff)
	require.Equal(t, 200, w.Code)
	require.Len(t, body["items"].([]any), 2)
	require.Equal(t, true, body["truncated"])

	w, _ = get(h, "/v1/admin/trace/x", tStaff)
	require.Equal(t, 404, w.Code)
}

func TestTraceRouteStoreDownIs503(t *testing.T) {
	h := traceServer(&fakeTracer{err: errors.New("dial tcp: connection refused")})
	w, body := get(h, "/v1/admin/trace?orderId="+tOrder, tStaff)
	require.Equal(t, 503, w.Code)
	require.Equal(t, "5", w.Header().Get("Retry-After"))
	require.Equal(t, "EVENTLOG_UNAVAILABLE", body["error"].(map[string]any)["code"])
	require.NotContains(t, w.Body.String(), "connection refused", "the cause is logged, not shown")
}

func TestSchemaFilesAndStatements(t *testing.T) {
	files, err := schemaFiles()
	require.NoError(t, err)
	require.NotEmpty(t, files)
	require.EqualValues(t, 1, files[0].version)
	require.Equal(t, "0001_init", files[0].name)
	for i, f := range files {
		require.EqualValues(t, i+1, f.version, "versions are consecutive")
		for _, s := range f.statements("evtest") {
			require.NotContains(t, s, "{db}")
			require.NotContains(t, s, "--")
			require.False(t, strings.HasSuffix(s, ";"))
			require.Contains(t, s, "IF NOT EXISTS", "every statement is idempotent: %s", s)
			require.Contains(t, s, "evtest.")
		}
	}
	require.Len(t, files[0].statements("evtest"), 2)
}

func TestOpenStoreValidates(t *testing.T) {
	_, err := OpenStore(StoreConfig{TTLShortDays: 90, TTLLongDays: 400})
	require.ErrorContains(t, err, "address")
	_, err = OpenStore(StoreConfig{Addr: "127.0.0.1:1", Database: "x; DROP", TTLShortDays: 90, TTLLongDays: 400})
	require.ErrorContains(t, err, "database name")
	_, err = OpenStore(StoreConfig{Addr: "127.0.0.1:1"})
	require.ErrorContains(t, err, "TTL")
	s, err := OpenStore(StoreConfig{Addr: "127.0.0.1:1", TTLShortDays: 90, TTLLongDays: 400})
	require.NoError(t, err)
	require.Equal(t, "eventlog.events", s.table("events"))
	require.Error(t, s.Ping(context.Background()), "nothing listens: an error, not a hang or a panic")
}
