package auditlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

// fakeProducer is the Kafka client of a logger under test.
type fakeProducer struct {
	mu      sync.Mutex
	recs    []*kgo.Record
	fail    error         // every record fails with it
	hold    chan struct{} // TryProduce waits for it (a flusher that is busy)
	flushed bool
	closed  bool
	stuck   bool // Flush waits for its context
}

func (f *fakeProducer) TryProduce(r *kgo.Record, done func(error)) {
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	if f.fail == nil {
		f.recs = append(f.recs, r)
	}
	err := f.fail
	f.mu.Unlock()
	done(err)
}

func (f *fakeProducer) Flush(ctx context.Context) error {
	if f.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	f.flushed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeProducer) Close() { f.mu.Lock(); f.closed = true; f.mu.Unlock() }

func (f *fakeProducer) docs(t *testing.T) []map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.recs))
	for i, r := range f.recs {
		require.NoError(t, json.Unmarshal(r.Value, &out[i]), string(r.Value))
	}
	return out
}

func (f *fakeProducer) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.recs) }

func newTestLogger(t *testing.T, f *fakeProducer, queue int) *Logger {
	t.Helper()
	l, err := New(Config{Enabled: true, Service: "commerce", Instance: "pod-1", QueueSize: queue, HashSalt: "test-salt-0123456789",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), produce: f})
	require.NoError(t, err)
	t.Cleanup(l.Close)
	return l
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, time.Millisecond)
}

// The queue is full and the broker is dead (a real client, a port nothing listens on): Emit returns at once,
// from many goroutines, and every record is either queued or counted as dropped.
func TestEmitNeverBlocksWithAFullQueueAndADeadBroker(t *testing.T) {
	l, err := New(Config{Enabled: true, Service: "commerce", Brokers: []string{"127.0.0.1:1"}, QueueSize: 200,
		ShutdownFlush: 200 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	before := Dropped(ReasonQueueFull) + Dropped(ReasonKafka)
	emittedBefore := Emitted()
	const workers, each = 8, 25_000
	var slowest time.Duration
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var worst time.Duration
			for i := 0; i < each; i++ {
				t0 := time.Now()
				l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "POST", Route: "/v1/me/orders", Status: "201", OrderID: "o-1"})
				if d := time.Since(t0); d > worst {
					worst = d
				}
			}
			mu.Lock()
			slowest = max(slowest, worst)
			mu.Unlock()
		}()
	}
	wg.Wait()
	total := time.Since(start)
	require.Less(t, total, 5*time.Second, "200 000 emits against a dead broker")
	require.Less(t, slowest, 250*time.Millisecond, "one Emit never waits for the broker (scheduler pauses under -race aside)")
	closeStart := time.Now()
	l.Close()
	require.Less(t, time.Since(closeStart), 2*time.Second, "the shutdown flush is bounded")
	queued := Emitted() - emittedBefore
	lost := Dropped(ReasonQueueFull) + Dropped(ReasonKafka) + Dropped(ReasonShutdown) - before
	require.Greater(t, Dropped(ReasonQueueFull), int64(0))
	require.GreaterOrEqual(t, queued+Dropped(ReasonQueueFull), int64(workers*each)-1)
	require.Greater(t, lost, int64(0))
	// after Close, Emit is a no-op
	l.Emit(context.Background(), Record{Kind: KindHTTP})
}

func TestQueueFullDropsAndCounts(t *testing.T) {
	f := &fakeProducer{hold: make(chan struct{})}
	l := newTestLogger(t, f, 10)
	before := Dropped(ReasonQueueFull)
	// the flusher takes one record and waits in TryProduce; ten more fill the queue; the rest are dropped
	for i := 0; i < 111; i++ {
		l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "GET", Route: "/wr/v1/me"})
		if i == 0 {
			waitFor(t, func() bool { return len(l.q) == 0 })
		}
	}
	require.EqualValues(t, 100, Dropped(ReasonQueueFull)-before)
	close(f.hold)
	waitFor(t, func() bool { return f.count() == 11 })
}

func TestKafkaFailureIsCountedAndReportedOnce(t *testing.T) {
	var logs strings.Builder
	var mu sync.Mutex
	f := &fakeProducer{fail: errors.New("broker down")}
	l, err := New(Config{Enabled: true, Service: "identity", produce: f,
		Log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil))})
	require.NoError(t, err)
	before := Dropped(ReasonKafka)
	for i := 0; i < 50; i++ {
		l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "x"})
	}
	waitFor(t, func() bool { return Dropped(ReasonKafka)-before == 50 })
	l.Close()
	mu.Lock()
	out := logs.String()
	mu.Unlock()
	require.LessOrEqual(t, strings.Count(out, "audit records dropped"), 2, "one warning when the drops start, one at shutdown: %s", out)
	require.Contains(t, out, "kafka=")
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *strings.Builder
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func TestDisabledIsANoOp(t *testing.T) {
	l, err := New(Config{Enabled: false})
	require.NoError(t, err)
	require.False(t, l.Enabled())
	require.Nil(t, l.q)
	before := Emitted()
	l.Emit(context.Background(), Record{Kind: KindHTTP})
	l.Close()
	require.Equal(t, before, Emitted())
	// no logger at all
	var none *Logger
	none.Emit(context.Background(), Record{})
	none.Close()
	prev := SetDefault(nil)
	defer SetDefault(prev)
	Emit(context.Background(), Record{Kind: KindHTTP})
	require.False(t, Enabled())
	With(context.Background(), KeyOrderID, "o")
	require.Equal(t, before, Emitted())
	// the middleware of a disabled logger passes the request through untouched
	h := Middleware(HTTPOptions{Logger: func() *Logger { return l }})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Nil(t, scopeOf(r.Context()))
		w.WriteHeader(204)
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/v1/me/orders", nil))
	require.Equal(t, 204, rr.Code)
}

func TestCloseFlushesWhatIsQueued(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 1000)
	for i := 0; i < 500; i++ {
		l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "GET", Route: "/wr/v1/me"})
	}
	l.Close()
	require.Equal(t, 500, f.count())
	require.True(t, f.flushed)
	require.True(t, f.closed)
	l.Close() // twice is fine
}

func TestCloseIsBoundedWhenTheBrokerDoesNotAnswer(t *testing.T) {
	f := &fakeProducer{stuck: true}
	l, err := New(Config{Enabled: true, Service: "commerce", produce: f, ShutdownFlush: 150 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "x"})
	start := time.Now()
	l.Close()
	require.Less(t, time.Since(start), time.Second)
	require.True(t, f.closed)
	require.Equal(t, DefaultShutdownFlush, 2*time.Second)
}

func emitOne(t *testing.T, r Record) (map[string]any, *kgo.Record) {
	t.Helper()
	f := &fakeProducer{}
	l := newTestLogger(t, f, 10)
	l.Emit(context.Background(), r)
	waitFor(t, func() bool { return f.count() == 1 })
	return f.docs(t)[0], f.recs[0]
}

// Whatever a caller puts in a gateway record, no signature, secret, token, cookie or card field leaves the
// process, and signatureValid does.
func TestGatewayParametersAreMasked(t *testing.T) {
	yes := true
	doc, rec := emitOne(t, Record{Kind: KindGateway, Provider: "VNPAY", Operation: "ipn", OrderID: "0f5a7a3e-0000-4000-8000-000000000001",
		AttemptID: "att-1", ProviderRef: "DT1-1", ProviderTxnID: "14012345", ResultCode: "00", Status: "APPLIED", SignatureValid: &yes,
		Duration: 12 * time.Millisecond,
		Request: map[string]string{
			"vnp_TxnRef": "DT1-1", "vnp_Amount": "10000000", "vnp_SecureHash": "deadbeef", "vnp_SecureHashType": "HmacSHA512",
			"vnp_CardNumber": "9704198526191432198", "vnp_BankCode": "NCB", "signature": "momo-sig", "accessKey": "momo-access",
			"Authorization": "Bearer abc", "Cookie": "dt_wr=x", "Set-Cookie": "dt_wr=y", "jwt": "a.b.c", "bearer": "abc", "code": "oauth-code",
			"nonce": "n-1", "salt": "s-1", "hmac": "h-1", "sid": "sess-1", "sessionId": "sess-2", "hashSecret": "top", "vnp_HashSecret": "top2",
			"accessToken": "tok", "refresh_token": "tok2", "mac": "mock-mac", "otp": "123456", "email": "an.nguyen@example.com",
			"payUrl":    "https://pay.example/vpcpay.html?vnp_TxnRef=DT1-1&vnp_SecureHash=deadbeef&signature=x",
			"orderInfo": "Thanh toan don DT1 cho an.nguyen@example.com 0912345678",
		},
		Response: map[string]string{"resultCode": "0", "message": "Success", "signature": "resp-sig", "transId": "14012345"},
	})
	raw := string(rec.Value)
	for _, secret := range []string{"deadbeef", "momo-sig", "momo-access", "Bearer abc", "dt_wr", "a.b.c", "oauth-code", "n-1", "s-1", "h-1",
		"sess-1", "sess-2", "top", "tok", "mock-mac", "123456", "9704198526191432198", "resp-sig", "an.nguyen@example.com", "0912345678", "HmacSHA512"} {
		require.NotContains(t, raw, secret)
	}
	require.Equal(t, true, doc["signatureValid"], "the verdict of the signature check is kept")
	req := doc["request"].(map[string]any)
	require.Equal(t, "DT1-1", req["vnp_TxnRef"])
	require.Equal(t, "NCB", req["vnp_BankCode"])
	require.Equal(t, "a***@example.com", req["email"])
	require.Equal(t, "https://pay.example/vpcpay.html?vnp_TxnRef=DT1-1", req["payUrl"])
	require.Equal(t, "Thanh toan don DT1 cho a***@example.com ***678", req["orderInfo"])
	for _, k := range []string{"vnp_SecureHash", "signature", "accessKey", "Authorization", "Cookie", "Set-Cookie", "jwt", "bearer", "code", "nonce",
		"salt", "hmac", "sid", "sessionId", "hashSecret", "vnp_HashSecret", "accessToken", "mac", "otp", "vnp_CardNumber"} {
		require.NotContains(t, req, k)
	}
	resp := doc["response"].(map[string]any)
	require.Equal(t, map[string]any{"resultCode": "0", "message": "Success", "transId": "14012345"}, resp)
	require.Equal(t, "gateway", doc["kind"])
	require.Equal(t, "commerce", doc["service"])
	require.Equal(t, "pod-1", doc["instance"])
	require.EqualValues(t, 12, doc["durationMs"])
	// key = the order; headers name the schema, the kind and the time
	require.Equal(t, "0f5a7a3e-0000-4000-8000-000000000001", string(rec.Key))
	h := map[string]string{}
	for _, x := range rec.Headers {
		h[x.Key] = string(x.Value)
	}
	require.Equal(t, Schema, h["dt-schema"])
	require.Equal(t, "audit.gateway", h["dt-event-type"])
	require.NotEmpty(t, h["dt-occurred-at"])
	// a callback whose signature is wrong says so
	no := false
	doc, _ = emitOne(t, Record{Kind: KindGateway, Provider: "MOMO", Operation: "ipn", SignatureValid: &no})
	require.Equal(t, false, doc["signatureValid"])
	// and a record that never checked one has no such field
	doc, _ = emitOne(t, Record{Kind: KindGateway, Provider: "MOMO", Operation: "create"})
	require.NotContains(t, doc, "signatureValid")
}

func TestSubjectAndIdempotencyKeyLeaveOnlyAsSaltedHashes(t *testing.T) {
	a, recA := emitOne(t, Record{Kind: KindHTTP, Method: "POST", Route: "/v1/auth/password/login", Status: "401",
		Subject: " An.Nguyen@Example.com ", IdempotencyKey: "0d2c7c1e-key", RequestID: "req-1"})
	b, _ := emitOne(t, Record{Kind: KindHTTP, Subject: "an.nguyen@example.com", IdempotencyKey: "0d2c7c1e-key"})
	c, _ := emitOne(t, Record{Kind: KindHTTP, Subject: "+84 912 345 678"})
	d, _ := emitOne(t, Record{Kind: KindHTTP, Subject: "0912345678"})
	require.Len(t, a["subjectHash"], 32)
	require.Equal(t, a["subjectHash"], b["subjectHash"], "the same person gives the same hash")
	require.Equal(t, c["subjectHash"], d["subjectHash"], "+84 and 0 are one number")
	require.NotEqual(t, a["subjectHash"], c["subjectHash"])
	require.Equal(t, a["idempotencyKeyHash"], b["idempotencyKeyHash"])
	require.NotContains(t, string(recA.Value), "0d2c7c1e-key")
	require.NotContains(t, strings.ToLower(string(recA.Value)), "an.nguyen")
	require.Equal(t, "req-1", string(recA.Key), "no order, no customer: the request id is the key")
	// another salt, another hash
	f := &fakeProducer{}
	l, err := New(Config{Enabled: true, Service: "identity", produce: f, HashSalt: "another-salt-0123456789"})
	require.NoError(t, err)
	l.Emit(context.Background(), Record{Kind: KindHTTP, Subject: "an.nguyen@example.com"})
	l.Close()
	require.NotEqual(t, a["subjectHash"], f.docs(t)[0]["subjectHash"])
}

func TestBodiesAreCappedAt4KiB(t *testing.T) {
	big := map[string]string{}
	for i := 0; i < 200; i++ {
		big["field"+strings.Repeat("x", 3)+string(rune('a'+i%26))+strings.Repeat("y", i%7)+time.Duration(i).String()] = strings.Repeat("v", 100)
	}
	big["huge"] = strings.Repeat("z", 50_000)
	doc, rec := emitOne(t, Record{Kind: KindGateway, Provider: "MOMO", Operation: "query", Request: big, Response: big,
		UserAgent: strings.Repeat("u", 5000)})
	for _, k := range []string{"request", "response"} {
		b, _ := json.Marshal(doc[k])
		require.LessOrEqual(t, len(b), MaxBody, k)
		require.Contains(t, doc[k], "_truncated")
	}
	require.Len(t, doc["userAgent"], MaxUserAgent)
	require.Less(t, len(rec.Value), MaxRecord)
}

func TestKeyIsOrderThenCustomerThenRequest(t *testing.T) {
	_, r := emitOne(t, Record{Kind: KindHTTP, OrderID: "o", CustomerID: "c", RequestID: "r"})
	require.Equal(t, "o", string(r.Key))
	_, r = emitOne(t, Record{Kind: KindHTTP, CustomerID: "c", RequestID: "r"})
	require.Equal(t, "c", string(r.Key))
	_, r = emitOne(t, Record{Kind: KindHTTP, RequestID: "host/AbC-000001 \x00"})
	require.Equal(t, "host/AbC-000001", string(r.Key))
}

func TestErrorCodeOf(t *testing.T) {
	for in, want := range map[string]string{
		`{"error":{"code":"RATE_LIMITED","message":"Too many requests.","details":{"retryAfterMs":900}}}`: "RATE_LIMITED",
		`{"error": { "message":"x", "code" : "ADMISSION_REQUIRED"`:                                        "ADMISSION_REQUIRED",
		`{"code":"NOT_AN_ENVELOPE"}`: "",
		`<html>`:                     "",
		`{"error":{"code":"bad code with spaces"}}`: "",
		``: "",
	} {
		require.Equal(t, want, ErrorCodeOf([]byte(in)), in)
	}
}

func router(l *Logger, o HTTPOptions, mount func(r chi.Router)) http.Handler {
	o.Logger = func() *Logger { return l }
	r := chi.NewRouter()
	r.Use(RequestID, Middleware(o))
	mount(r)
	return r
}

// The record of a request: the route pattern (never the path), the ids the handlers know, the client IP as
// the service derives it, the device hash, and nothing of the bodies.
func TestMiddlewareRecordsThePatternAndTheIdsAndNoBody(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 100)
	h := router(l, HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.9" }}, func(r chi.Router) {
		r.Post("/v1/me/orders/{id}/payments", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			require.Contains(t, string(body), "REQUEST-BODY-SECRET")
			With(r.Context(), KeyCustomerID, "cust-1")
			With(r.Context(), KeyOrderID, chi.URLParam(r, "id"))
			With(context.WithoutCancel(r.Context()), KeyAttemptID, "att-9") // a detached context still reaches the request
			With(r.Context(), "method", "VNPAY")
			w.Header().Set("Set-Cookie", "dt_wr=RESPONSE-COOKIE-SECRET")
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"paymentUrl":"https://pay.example/?vnp_SecureHash=RESPONSE-BODY-SECRET"}`))
		})
		r.Post("/wr/v1/redeem", func(w http.ResponseWriter, r *http.Request) {
			With(r.Context(), KeyQueueID, "main")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":"RATE_LIMITED","message":"Too many requests.","details":{"retryAfterMs":1200}}}`))
		})
		r.Get("/wr/v1/status", func(w http.ResponseWriter, r *http.Request) {
			require.Nil(t, scopeOf(r.Context()), "the poll gets no scope at all")
		})
		r.Get("/v1/events/{slug}", func(w http.ResponseWriter, r *http.Request) {})
		r.Get("/v1/admin/sales", func(w http.ResponseWriter, r *http.Request) {})
		r.Post("/v1/admin/risk-flags/{id}/dismiss", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	})
	do := func(method, path string, hdr map[string]string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	rr := do("POST", "/v1/me/orders/0f5a7a3e-1111-4000-8000-000000000001/payments?x=QUERY-SECRET", map[string]string{
		"Authorization": "Bearer HEADER-TOKEN-SECRET", "Cookie": "dt_wr=COOKIE-SECRET", "X-Device-Hash": "dev-hash-1",
		"User-Agent": "UA/1.0", "Idempotency-Key": "IDEM-KEY-RAW", "X-Request-Id": "req-abc-1", "X-Forwarded-For": "198.51.100.1"},
		`{"method":"VNPAY","note":"REQUEST-BODY-SECRET"}`)
	require.Equal(t, 201, rr.Code)
	require.Contains(t, rr.Body.String(), "RESPONSE-BODY-SECRET", "the response is not changed")
	require.Equal(t, 429, do("POST", "/wr/v1/redeem", nil, `{}`).Code)
	require.Equal(t, 200, do("GET", "/wr/v1/status?ticket=x", nil, "").Code)
	require.Equal(t, 200, do("GET", "/v1/events/some-slug", nil, "").Code)
	require.Equal(t, 200, do("GET", "/v1/admin/sales", nil, "").Code)
	require.Equal(t, 204, do("POST", "/v1/admin/risk-flags/77/dismiss", nil, "").Code)
	require.Equal(t, 404, do("POST", "/nowhere", nil, "").Code)
	waitFor(t, func() bool { return f.count() == 3 })
	time.Sleep(20 * time.Millisecond)
	docs := f.docs(t)
	require.Len(t, docs, 3, "status, catalogue, admin read and 404 are not logged")
	pay := docs[0]
	require.Equal(t, "http", pay["kind"])
	require.Equal(t, "POST", pay["method"])
	require.Equal(t, "/v1/me/orders/{id}/payments", pay["route"])
	require.Equal(t, "201", pay["status"])
	require.Regexp(t, `^[^/]+/[A-Za-z0-9]+-\d{6}$`, pay["requestId"], "made by the server, not the client's X-Request-Id")
	require.Equal(t, "cust-1", pay["customerId"])
	require.Equal(t, "0f5a7a3e-1111-4000-8000-000000000001", pay["orderId"])
	require.Equal(t, "att-9", pay["attemptId"])
	require.Equal(t, "203.0.113.9", pay["ip"], "the service's own derivation, not X-Forwarded-For")
	require.Equal(t, "dev-hash-1", pay["deviceHash"])
	require.Equal(t, "UA/1.0", pay["userAgent"])
	require.Len(t, pay["idempotencyKeyHash"], 32)
	require.Equal(t, map[string]any{"method": "VNPAY", "client_request_id": "req-abc-1"}, pay["attrs"], "the client's id is kept beside it")
	require.NotContains(t, pay, "request")
	require.NotContains(t, pay, "response")
	all := string(f.recs[0].Value) + string(f.recs[1].Value) + string(f.recs[2].Value)
	for _, s := range []string{"SECRET", "IDEM-KEY-RAW", "198.51.100.1", "retryAfterMs", "Too many requests"} {
		require.NotContains(t, all, s)
	}
	redeem := docs[1]
	require.Equal(t, "/wr/v1/redeem", redeem["route"])
	require.Equal(t, "429", redeem["status"])
	require.Equal(t, "RATE_LIMITED", redeem["errorCode"])
	require.Equal(t, "main", redeem["queueId"])
	require.NotEmpty(t, redeem["requestId"], "chi's request id when the client sent none")
	require.Equal(t, "/v1/admin/risk-flags/{id}/dismiss", docs[2]["route"])
}

// A limit record emitted inside a request carries the request's identity.
func TestLimitRecordTakesItsIdentityFromTheRequest(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 100)
	prev := SetDefault(l)
	defer SetDefault(prev)
	h := router(l, HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.9" }}, func(r chi.Router) {
		r.Post("/wr/v1/redeem", func(w http.ResponseWriter, r *http.Request) {
			With(r.Context(), KeyCustomerID, "cust-7")
			Limit(r.Context(), "wr.account_limit", "REFUSED", "RATE_LIMITED", map[string]string{"route": "redeem", "limit": "300"})
			w.WriteHeader(429)
		})
	})
	req := httptest.NewRequest("POST", "/wr/v1/redeem", nil)
	req.Header.Set("X-Device-Hash", "dev-2")
	req.Header.Set("X-Request-Id", "rq-2")
	h.ServeHTTP(httptest.NewRecorder(), req)
	waitFor(t, func() bool { return f.count() == 2 })
	lim := f.docs(t)[0]
	require.Equal(t, "limit", lim["kind"])
	require.Equal(t, "wr.account_limit", lim["rule"])
	require.Equal(t, "REFUSED", lim["status"])
	require.Equal(t, "RATE_LIMITED", lim["errorCode"])
	require.Equal(t, "cust-7", lim["customerId"])
	require.Equal(t, "203.0.113.9", lim["ip"])
	require.Equal(t, "dev-2", lim["deviceHash"])
	require.NotEqual(t, "rq-2", lim["requestId"])
	require.Equal(t, f.docs(t)[1]["requestId"], lim["requestId"], "the request's own id, as on its http record")
	require.Equal(t, map[string]any{"route": "redeem", "limit": "300"}, lim["attrs"])
}

// Whatever breaks inside the library, the handler runs and the response is the handler's.
func TestAPanicInsideAuditlogNeverReachesTheHandler(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 100)
	before := Dropped(ReasonPanic)
	ran := 0
	handler := func(r chi.Router) {
		r.Post("/v1/me/orders", func(w http.ResponseWriter, r *http.Request) {
			ran++
			With(r.Context(), KeyOrderID, "o-1")
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":"o-1"}`))
		})
	}
	for name, o := range map[string]HTTPOptions{
		"the route policy panics": {Logged: func(string, string) bool { panic("policy") }},
		"the client IP panics":    {ClientIP: func(*http.Request) string { panic("ip") }},
	} {
		rr := httptest.NewRecorder()
		router(l, o, handler).ServeHTTP(rr, httptest.NewRequest("POST", "/v1/me/orders", nil))
		require.Equal(t, 201, rr.Code, name)
		require.Equal(t, `{"id":"o-1"}`, rr.Body.String(), name)
	}
	require.Equal(t, 2, ran)
	require.EqualValues(t, 2, Dropped(ReasonPanic)-before)
	// Emit with a record the encoder cannot take: dropped in the flusher, the caller sees nothing
	l.Emit(context.Background(), Record{Kind: KindGateway, Request: map[string]string{"x": strings.Repeat("v", 900)}, Response: nil,
		Attrs: map[string]string{"a\xff": "b\xff"}})
	// the handler's own abort is not swallowed by the middleware, and the request is still recorded
	h := router(l, HTTPOptions{}, func(r chi.Router) {
		r.Post("/v1/me/orders", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	})
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/me/orders", nil))
	})
	waitFor(t, func() bool { return f.count() == 2 })
}

func TestLoggedPolicy(t *testing.T) {
	for _, r := range []string{"POST /v1/me/orders", "POST /v1/me/orders/{id}/payments", "POST /v1/payments/{provider}/ipn",
		"GET /v1/payments/{provider}/ipn", "GET /v1/payments/{provider}/return", "POST /v1/auth/password/login", "POST /v1/auth/refresh",
		"POST /wr/v1/join", "POST /wr/v1/redeem", "POST /wr/v1/release", "GET /wr/v1/me", "POST /v1/admin/events",
		"PATCH /admin/v1/waiting-room/sessions/{id}", "DELETE /v1/admin/ticket-types/{id}"} {
		m, p, _ := strings.Cut(r, " ")
		require.True(t, Logged(m, p), r)
	}
	for _, r := range []string{"GET /healthz", "GET /wr/v1/status", "GET /v1/events", "GET /v1/events/{slug}", "GET /v1/shows/{id}/seats",
		"GET /v1/me/orders/{id}", "GET /v1/me/orders", "GET /v1/me", "GET /v1/admin/sales", "GET /admin/v1/waiting-room/sessions", "POST /dev/token",
		"POST /internal/redis-events", "GET /wr/v1/.well-known/jwks.json", "HEAD /v1/admin/sales"} {
		m, p, _ := strings.Cut(r, " ")
		require.False(t, Logged(m, p), r)
	}
}

func TestCandidateCoversEveryLoggedRoute(t *testing.T) {
	for r := range loggedRoutes {
		m, p, _ := strings.Cut(r, " ")
		path := strings.NewReplacer("{id}", "0f5a7a3e-1111-4000-8000-000000000001", "{provider}", "vnpay").Replace(p)
		require.True(t, Candidate(m, path), r)
	}
	for _, r := range []string{"POST /v1/admin/events", "PATCH /admin/v1/waiting-room/sessions/x", "DELETE /v1/admin/ticket-types/x", "PUT /v1/me/password"} {
		m, p, _ := strings.Cut(r, " ")
		require.True(t, Candidate(m, p), r)
	}
	// the reads that are polled or browsed never enter the middleware
	for _, p := range []string{"/v1/shows/x/seats", "/v1/events", "/v1/me/tickets", "/v1/admin/sales", "/v1/me", "/v1/me/ordersx"} {
		require.False(t, Candidate("GET", p), p)
	}
	// the buyer's order reads are rate limited per customer: admitted, so a limit refusal carries who and from where
	// (GO-API-144: the list too), but never an http record
	for _, p := range []string{"/v1/me/orders", "/v1/me/orders/0f5a7a3e-1111-4000-8000-000000000001"} {
		require.True(t, Candidate("GET", p), p)
	}
	require.False(t, Logged("GET", "/v1/me/orders"))
	f := &fakeProducer{}
	l := newTestLogger(t, f, 10)
	prev := SetDefault(l)
	defer SetDefault(prev)
	h := router(l, HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.9" }}, func(r chi.Router) {
		r.Get("/v1/shows/{id}/seats", func(w http.ResponseWriter, r *http.Request) {
			require.Nil(t, scopeOf(r.Context()))
			_, isWrapped := w.(middleware.WrapResponseWriter)
			require.False(t, isWrapped, "the response writer is the server's own")
		})
		// the order poll is admitted for the sake of its rate-limit record, and still gets no http record
		r.Get("/v1/me/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
			require.NotNil(t, scopeOf(r.Context()))
			With(r.Context(), KeyCustomerID, "cust-9")
			Limit(r.Context(), "rate_limit", "REFUSED", "RATE_LIMITED", map[string]string{"limit": "order.get"})
			w.WriteHeader(429)
		})
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/shows/x/seats", nil))
	require.Equal(t, 200, rr.Code)
	req := httptest.NewRequest("GET", "/v1/me/orders/0f5a7a3e-1111-4000-8000-000000000001", nil)
	req.Header.Set("X-Device-Hash", "dev-9")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	require.Equal(t, 429, rr.Code)
	waitFor(t, func() bool { return f.count() == 1 })
	time.Sleep(20 * time.Millisecond)
	docs := f.docs(t)
	require.Len(t, docs, 1, "the limit record only")
	require.Equal(t, "limit", docs[0]["kind"])
	require.Equal(t, "cust-9", docs[0]["customerId"])
	require.Equal(t, "203.0.113.9", docs[0]["ip"])
	require.Equal(t, "dev-9", docs[0]["deviceHash"])
	require.NotEmpty(t, docs[0]["requestId"])
	require.Equal(t, "cust-9", string(f.recs[0].Key))
}

// A record with no order, customer or request id has no key at all (nil, not empty): Kafka spreads such
// records over the partitions instead of hashing them all to one.
func TestRecordWithoutATraceKeyHasANilKey(t *testing.T) {
	_, rec := emitOne(t, Record{Kind: KindLimit, Rule: "rate_limit", Status: "REFUSED"})
	require.Nil(t, rec.Key)
}

// The limit records of one rule are capped a second: a flood of one rule's refusals is dropped and counted,
// and neither another rule nor the http records are touched.
func TestLimitRecordsAreCappedPerRule(t *testing.T) {
	f := &fakeProducer{}
	l, err := New(Config{Enabled: true, Service: "commerce", produce: f, LimitPerRule: 20, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	before := Dropped(ReasonLimitCapped)
	at := time.Now()
	for i := 0; i < 1000; i++ {
		l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "rate_limit", At: at})
	}
	for i := 0; i < 5; i++ {
		l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "guard", At: at})
		l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "POST", Route: "/v1/me/orders", At: at})
	}
	l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "rate_limit", At: at.Add(time.Second)}) // a second later the bucket has tokens again
	l.Close()
	require.EqualValues(t, 980, Dropped(ReasonLimitCapped)-before)
	n := map[string]int{}
	for _, d := range f.docs(t) {
		n[d["kind"].(string)+" "+fmt.Sprint(d["rule"])]++
	}
	require.Equal(t, map[string]int{"limit rate_limit": 21, "limit guard": 5, "http <nil>": 5}, n)
	require.Equal(t, DefaultLimitPerRule, 50)
	// more rules than the table holds share one bucket: the table cannot grow without bound
	for i := 0; i < 3*maxRules; i++ {
		l.allowLimit(&Record{Rule: fmt.Sprintf("rule-%d", i)}, at)
	}
	require.LessOrEqual(t, len(l.buckets), maxRules+1)
}

// Outcomes of one rule do not share a bucket: a burst of passes leaves the failure of the same second its
// place, and the refusals of the order poll leave those of payment creation theirs. Passes get a fifth of
// the cap.
func TestLimitCapIsPerRuleAndOutcome(t *testing.T) {
	f := &fakeProducer{}
	l, err := New(Config{Enabled: true, Service: "queue-http", produce: f, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	at := time.Now()
	for i := 0; i < 200; i++ {
		l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "turnstile", Status: "PASS", At: at, Attrs: map[string]string{"action": "wr-join"}})
	}
	l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "turnstile", Status: "FAIL", ErrorCode: "BOT_CHECK_FAILED", At: at})
	for i := 0; i < 200; i++ {
		l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "rate_limit", Status: "REFUSED", At: at, Attrs: map[string]string{"limit": "order.get"}})
	}
	l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "rate_limit", Status: "REFUSED", At: at, Attrs: map[string]string{"limit": "payment.create"}})
	l.Emit(context.Background(), Record{Kind: KindLimit, Rule: "rate_limit", Status: "REFUSED", At: at, Attrs: map[string]string{"limit": "order.create"}})
	l.Close()
	n := map[string]int{}
	for _, d := range f.docs(t) {
		k := d["rule"].(string) + " " + d["status"].(string)
		if a, ok := d["attrs"].(map[string]any); ok && a["limit"] != nil {
			k += " " + a["limit"].(string)
		}
		n[k]++
	}
	require.Equal(t, map[string]int{"turnstile PASS": DefaultLimitPerRule / passDivisor, "turnstile FAIL": 1, "rate_limit REFUSED order.get": DefaultLimitPerRule,
		"rate_limit REFUSED payment.create": 1, "rate_limit REFUSED order.create": 1}, n)
	require.Equal(t, 10, DefaultLimitPerRule/passDivisor)
}

// The queue is bounded by bytes too: large records stop being taken long before 10 000 of them are held.
func TestQueueIsBoundedByBytes(t *testing.T) {
	f := &fakeProducer{hold: make(chan struct{})}
	l, err := New(Config{Enabled: true, Service: "commerce", produce: f, QueueSize: 10_000, MaxBufferBytes: 1 << 20,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	before := Dropped(ReasonQueueFull)
	big := map[string]string{"blob": strings.Repeat("x", 20_000)}
	for i := 0; i < 500; i++ {
		l.Emit(context.Background(), Record{Kind: KindGateway, Provider: "MOMO", Operation: "query", Request: big})
	}
	held := l.qBytes.Load()
	require.LessOrEqual(t, held, int64(1<<20))
	require.Greater(t, held, int64(900_000))
	require.Less(t, len(l.q), 60, "about 1 MiB of 20 KB records")
	require.Greater(t, Dropped(ReasonQueueFull)-before, int64(430))
	close(f.hold)
	l.Close()
	require.Zero(t, l.qBytes.Load(), "what leaves the queue gives its bytes back")
	require.Equal(t, DefaultMaxBufferBytes, 32<<20)
	c, err := FromEnv(func(k string) string { return map[string]string{"AUDITLOG_MAX_BUFFER_BYTES": "8388608"}[k] }, "commerce", []string{"k:9092"}, zeroSec, false, nil)
	require.NoError(t, err)
	require.Equal(t, 8<<20, c.MaxBufferBytes)
	_, err = FromEnv(func(k string) string { return map[string]string{"AUDITLOG_MAX_BUFFER_BYTES": "12"}[k] }, "commerce", nil, zeroSec, false, nil)
	require.Error(t, err)
}

// neverProducer takes records and never calls back (a broker that does not answer), also after Close.
type neverProducer struct{ fakeProducer }

func (n *neverProducer) TryProduce(*kgo.Record, func(error)) {}

// At Close every record accepted and not delivered is counted as dropped (shutdown), exactly once, whether it
// was still queued or in the client without an answer; the final number is logged.
func TestCloseCountsEveryUndeliveredRecordOnce(t *testing.T) {
	var logs strings.Builder
	var mu sync.Mutex
	p := &neverProducer{}
	p.stuck = true
	l, err := New(Config{Enabled: true, Service: "commerce", produce: p, ShutdownFlush: 100 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil))})
	require.NoError(t, err)
	before, producedBefore := Dropped(ReasonShutdown), Produced()
	for i := 0; i < 300; i++ {
		l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "POST", Route: "/v1/me/orders"})
	}
	l.Close()
	require.EqualValues(t, 300, Dropped(ReasonShutdown)-before)
	require.Equal(t, producedBefore, Produced())
	l.settle(ReasonKafka) // a callback that arrives after Close counts nothing more
	l.settle("")
	require.EqualValues(t, 300, Dropped(ReasonShutdown)-before)
	require.Equal(t, producedBefore, Produced())
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, logs.String(), "not_delivered_at_shutdown=300")
}

// Close against a broker address that swallows packets (TEST-NET-1): bounded by the shutdown flush.
func TestCloseIsBoundedAgainstABlackholedBroker(t *testing.T) {
	l, err := New(Config{Enabled: true, Service: "commerce", Brokers: []string{"192.0.2.1:9092"}, ShutdownFlush: 300 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	before := Dropped(ReasonShutdown) + Dropped(ReasonKafka)
	for i := 0; i < 200; i++ {
		l.Emit(context.Background(), Record{Kind: KindHTTP, Method: "POST", Route: "/v1/me/orders", OrderID: "o"})
	}
	start := time.Now()
	l.Close()
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	require.EqualValues(t, 200, Dropped(ReasonShutdown)+Dropped(ReasonKafka)-before, "all of them counted")
}

// The response writer the handler gets still flushes and hijacks (queue-http and the gateways' callbacks do
// neither today; a streaming handler tomorrow must not lose it to the audit middleware).
func TestWrappedWriterKeepsFlusherAndHijacker(t *testing.T) {
	l := newTestLogger(t, &fakeProducer{}, 10)
	var flusher, hijacker bool
	srv := httptest.NewServer(router(l, HTTPOptions{}, func(r chi.Router) {
		r.Post("/v1/me/orders", func(w http.ResponseWriter, r *http.Request) {
			require.NotNil(t, scopeOf(r.Context()))
			_, flusher = w.(http.Flusher)
			_, hijacker = w.(http.Hijacker)
			w.WriteHeader(201)
			w.(http.Flusher).Flush()
		})
	}))
	defer srv.Close()
	res, err := http.Post(srv.URL+"/v1/me/orders", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, 201, res.StatusCode)
	require.True(t, flusher)
	require.True(t, hijacker)
}

// No recoverer inside the middleware (queue-http): a handler that panics before writing is recorded as 500,
// not as 200, and the panic goes on.
func TestAPanickingHandlerIsRecordedAs500(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 10)
	h := router(l, HTTPOptions{}, func(r chi.Router) {
		r.Post("/wr/v1/join", func(http.ResponseWriter, *http.Request) { panic("boom") })
		r.Post("/wr/v1/redeem", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202); panic("after the answer began") })
	})
	require.PanicsWithValue(t, "boom", func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/wr/v1/join", nil)) })
	require.Panics(t, func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/wr/v1/redeem", nil)) })
	waitFor(t, func() bool { return f.count() == 2 })
	docs := f.docs(t)
	require.Equal(t, "500", docs[0]["status"])
	require.Equal(t, "202", docs[1]["status"], "what was written stands")
}

// The client's X-Request-Id never becomes the request id; it is kept as an attr only when it is short and
// made of the allowed characters.
func TestClientRequestIDIsNeverTheTraceKey(t *testing.T) {
	f := &fakeProducer{}
	l := newTestLogger(t, f, 10)
	var seen []string
	h := router(l, HTTPOptions{}, func(r chi.Router) {
		r.Post("/v1/me/orders", func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, middleware.GetReqID(r.Context()), r.Header.Get("X-Request-Id"))
		})
	})
	for _, id := range []string{"victim-host/AbCdEf-000001", "has space", strings.Repeat("a", 65), ""} {
		req := httptest.NewRequest("POST", "/v1/me/orders", nil)
		if id != "" {
			req.Header.Set("X-Request-Id", id)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	waitFor(t, func() bool { return f.count() == 4 })
	docs := f.docs(t)
	ids := map[string]bool{}
	for i, d := range docs {
		id := d["requestId"].(string)
		require.NotEqual(t, "victim-host/AbCdEf-000001", id)
		require.Equal(t, id, seen[2*i], "the handler and the request log see the same server id")
		require.Empty(t, seen[2*i+1], "the header is gone before chi reads it")
		require.Equal(t, id, string(f.recs[i].Key))
		ids[id] = true
	}
	require.Len(t, ids, 4)
	require.Equal(t, map[string]any{"client_request_id": "victim-host/AbCdEf-000001"}, docs[0]["attrs"])
	for _, d := range docs[1:] {
		require.NotContains(t, d, "attrs")
	}
}

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := FromEnv(env(nil), "commerce", []string{"k:9092"}, zeroSec, false, nil)
	require.NoError(t, err)
	require.True(t, c.Enabled, "on by default outside production")
	c, err = FromEnv(env(nil), "commerce", []string{"k:9092"}, zeroSec, true, nil)
	require.NoError(t, err)
	require.False(t, c.Enabled, "production: off until it is turned on")
	_, err = FromEnv(env(map[string]string{"AUDITLOG_ENABLED": "true"}), "commerce", nil, zeroSec, true, nil)
	require.ErrorContains(t, err, "AUDITLOG_HASH_SALT")
	c, err = FromEnv(env(map[string]string{"AUDITLOG_ENABLED": "true", "AUDITLOG_HASH_SALT": "0123456789abcdef", "AUDITLOG_QUEUE_SIZE": "500",
		"AUDITLOG_KAFKA_BROKERS": "other:9092"}), "commerce", []string{"k:9092"}, zeroSec, true, nil)
	require.NoError(t, err)
	require.True(t, c.Enabled)
	require.Equal(t, 500, c.QueueSize)
	require.Equal(t, []string{"other:9092"}, c.Brokers)
	c, err = FromEnv(env(map[string]string{"AUDITLOG_ENABLED": "false"}), "commerce", nil, zeroSec, false, nil)
	require.NoError(t, err)
	require.False(t, c.Enabled)
	_, err = FromEnv(env(map[string]string{"AUDITLOG_ENABLED": "maybe"}), "commerce", nil, zeroSec, false, nil)
	require.Error(t, err)
}
