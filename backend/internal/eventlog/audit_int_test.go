//go:build int

package eventlog

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
)

// payModule mounts handlers on the real server stack (api.NewServer: request id, request log, the audit
// middleware, the recoverer) that do what the order and payment handlers do for the audit log: name the
// customer, the order and the attempt, call a gateway, answer.
type payModule struct{ order, customer string }

func (m payModule) Mount(r chi.Router) {
	r.Post("/v1/me/orders", func(w http.ResponseWriter, r *http.Request) {
		auditlog.With(r.Context(), auditlog.KeyCustomerID, m.customer)
		auditlog.With(r.Context(), auditlog.KeyOrderID, m.order)
		auditlog.With(r.Context(), auditlog.KeyAdmissionJTI, "jti-a")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"orderId":"` + m.order + `","secret":"RESPONSE-BODY"}`))
	})
	r.Post("/v1/me/orders/{id}/payments", func(w http.ResponseWriter, r *http.Request) {
		auditlog.With(r.Context(), auditlog.KeyCustomerID, m.customer)
		auditlog.With(r.Context(), auditlog.KeyOrderID, chi.URLParam(r, "id"))
		auditlog.With(r.Context(), auditlog.KeyAttemptID, "att-1")
		time.Sleep(3 * time.Millisecond) // a record made inside a request is later than the request's start
		auditlog.Emit(r.Context(), auditlog.Record{Kind: auditlog.KindGateway, Provider: "VNPAY", Operation: "create", ProviderRef: "DTA-1",
			Status: "SUCCESS", Duration: 20 * time.Millisecond, Request: map[string]string{"ref": "DTA-1", "vnp_SecureHash": "SIGNATURE-VALUE"}})
		_, _ = w.Write([]byte(`{"payUrl":"https://pay.example/?vnp_SecureHash=SIGNATURE-VALUE"}`))
	})
	r.Get("/v1/payments/{provider}/ipn", func(w http.ResponseWriter, r *http.Request) {
		auditlog.With(r.Context(), auditlog.KeyOrderID, m.order)
		auditlog.With(r.Context(), auditlog.KeyAttemptID, "att-1")
		yes := true
		time.Sleep(3 * time.Millisecond)
		auditlog.Emit(r.Context(), auditlog.Record{Kind: auditlog.KindGateway, Provider: "VNPAY", Operation: "ipn", ProviderRef: "DTA-1",
			ProviderTxnID: "14099001", ResultCode: "00", Status: "APPLIED", SignatureValid: &yes,
			Request: map[string]string{"vnp_TxnRef": "DTA-1", "vnp_SecureHash": "SIGNATURE-VALUE", "vnp_TransactionNo": "14099001"}})
		_, _ = w.Write([]byte(`{"RspCode":"00"}`))
	})
	r.Post("/wr/v1/redeem", func(w http.ResponseWriter, r *http.Request) {
		auditlog.With(r.Context(), auditlog.KeyCustomerID, m.customer)
		time.Sleep(3 * time.Millisecond)
		auditlog.Limit(r.Context(), "wr.account_limit", "REFUSED", "RATE_LIMITED", map[string]string{"route": "redeem"})
		api.RenderError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests.", nil)
	})
	r.Get("/v1/events", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"items":[]}`)) })
}

// A request through the real server stack → an audit record on Kafka (the real producer client) → the
// eventlog consumer → ClickHouse → the trace API returns it, interleaved in time with the domain events of
// the same order, and findable by request id, IP, device hash and gateway transaction.
func TestAuditRecordsReachTheTraceInterleavedWithDomainEvents(t *testing.T) {
	ch := testkit.StartClickHouse(t)
	brokers := testkit.StartKafka(t)
	ctx := context.Background()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.RequiredAcks(kgo.AllISRAcks()))
	require.NoError(t, err)
	defer cl.Close()
	adm := kadm.NewClient(cl)
	require.NoError(t, kafkax.EnsureTopics(ctx, adm, "development"))
	s := intStore(t, ch, "ev_audit", 90, 400)
	require.Eventually(t, func() bool { return s.Ping(ctx) == nil }, 60*time.Second, 200*time.Millisecond)
	_, err = s.Migrate(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	producer, err := auditlog.New(auditlog.Config{Enabled: true, Service: "commerce", Instance: "commerce-test-1", Brokers: []string{brokers},
		HashSalt: "int-test-salt-0123456789", Log: log})
	require.NoError(t, err)
	prev := auditlog.SetDefault(producer)
	defer auditlog.SetDefault(prev)

	const (
		order    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		customer = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		code     = "DT261204AUDIT1"
	)
	srv := httptest.NewServer(api.NewServer(api.Deps{Log: log, Service: "commerce", Orders: payModule{order, customer},
		Audit: auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.77" }})}))
	defer srv.Close()
	call := func(method, path, reqID string) int {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(`{"note":"REQUEST-BODY"}`))
		require.NoError(t, err)
		req.Header.Set("X-Request-Id", reqID)
		req.Header.Set("X-Device-Hash", "device-hash-1")
		req.Header.Set("Authorization", "Bearer ACCESS-TOKEN-VALUE")
		req.Header.Set("Idempotency-Key", "idem-key-1")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}
	// the order's story, in time order: the http records are stamped now, the domain events are produced
	// between the requests with the time of that moment (as the outbox relay stamps created_at)
	produce := func(rec *kgo.Record) {
		require.NoError(t, cl.ProduceSync(ctx, rec).FirstErr())
		time.Sleep(15 * time.Millisecond)
	}
	require.Equal(t, 201, call("POST", "/v1/me/orders", "req-create-1"))
	time.Sleep(15 * time.Millisecond)
	produce(kMsg(t, outboxrelay.TopicOrder, order, "order.created", time.Now(), &eventsv1.OrderCreated{OrderId: order, CustomerId: customer, AdmissionJti: "jti-a"}))
	require.Equal(t, 200, call("POST", "/v1/me/orders/"+order+"/payments", "req-pay-1"))
	time.Sleep(15 * time.Millisecond)
	require.Equal(t, 200, call("GET", "/v1/payments/vnpay/ipn?vnp_TxnRef=DTA-1&vnp_SecureHash=SIGNATURE-VALUE", "req-ipn-1"))
	time.Sleep(15 * time.Millisecond)
	produce(kMsg(t, outboxrelay.TopicOrder, order, "order.paid", time.Now(), &eventsv1.OrderPaid{OrderId: order, CustomerId: customer, PaidAttemptId: "att-1",
		Snapshot: &eventsv1.OrderSnapshot{OrderId: order, OrderCode: code}}))
	produce(kMsg(t, outboxrelay.TopicTicket, order, "tickets.issued", time.Now(), &eventsv1.TicketsIssued{OrderId: order, CustomerId: customer, OrderCode: code}))
	require.Equal(t, 429, call("POST", "/wr/v1/redeem", "req-redeem-1"))
	require.Equal(t, 200, call("GET", "/v1/events", "req-catalogue-1")) // not a logged route
	producer.Close()                                                    // the shutdown flush: everything queued is on Kafka now
	require.EqualValues(t, 0, auditlog.Dropped(auditlog.ReasonKafka)+auditlog.Dropped(auditlog.ReasonQueueFull), "nothing dropped")

	cons, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Sink: s, Log: log, FlushInterval: 100 * time.Millisecond})
	require.NoError(t, err)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = cons.Run(runCtx) }()
	defer func() { stop(); <-done }()
	require.Eventually(t, func() bool { lag, _, ok := lagOf(adm, Group, Topics()); return ok && lag == 0 }, 60*time.Second, 200*time.Millisecond)
	// 3 domain events; http: create, pay, ipn, redeem; gateway: create, ipn; limit: 1
	require.EqualValues(t, 10, count(t, s, "SELECT count() FROM ev_audit.events FINAL"))
	require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_audit.rejected FINAL"))
	require.EqualValues(t, 4, count(t, s, "SELECT count() FROM ev_audit.events FINAL WHERE source = 'http'"))
	require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_audit.events FINAL WHERE payload LIKE '%SIGNATURE-VALUE%' OR payload LIKE '%ACCESS-TOKEN%' "+
		"OR payload LIKE '%REQUEST-BODY%' OR payload LIKE '%RESPONSE-BODY%' OR payload LIKE '%idem-key-1%'"), "no secret, no body")

	m := NewModule(s, staffOK{}, log)
	tsrv := httptest.NewServer(http.HandlerFunc(m.trace))
	defer tsrv.Close()
	trace := func(q string) TraceResponse {
		res, err := http.Get(tsrv.URL + "/v1/admin/trace?" + q)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode, q)
		var body TraceResponse
		require.NoError(t, jsonDecode(res.Body, &body))
		return body
	}
	line := func(r TraceResponse) (out []string) {
		for _, it := range r.Items {
			out = append(out, it.Source+" "+it.Type)
		}
		return out
	}
	// the order's trace: what the buyer asked, what the system recorded, what the gateway said, in time order
	want := []string{
		"http POST /v1/me/orders",
		"domain order.created",
		"http POST /v1/me/orders/{id}/payments", // the request starts before the gateway call it makes
		"gateway vnpay.create",
		"http GET /v1/payments/{provider}/ipn",
		"gateway vnpay.ipn",
		"domain order.paid",
		"domain tickets.issued",
	}
	byOrder := trace("orderId=" + order)
	require.Equal(t, want, line(byOrder))
	require.Equal(t, want, line(trace("orderCode="+code)), "the code finds the order, then every record of it")
	for _, it := range byOrder.Items {
		if it.Source == "domain" {
			continue
		}
		require.Equal(t, "commerce", it.Service)
		require.Equal(t, "203.0.113.77", it.IP)
		require.Equal(t, "device-hash-1", it.DeviceHash)
		require.NotEmpty(t, it.RequestID)
	}
	create := byOrder.Items[0]
	require.Equal(t, "201", create.Status)
	require.Equal(t, customer, create.CustomerID)
	require.Equal(t, "jti-a", create.AdmissionJTI)
	require.NotEqual(t, "req-create-1", create.RequestID, "the server's id, not the client's X-Request-Id")
	require.Contains(t, string(create.Payload), `"client_request_id":"req-create-1"`)
	gw := byOrder.Items[5]
	require.Equal(t, "VNPAY", gw.Provider)
	require.Equal(t, "14099001", gw.ProviderTxnID)
	require.Equal(t, "APPLIED", gw.Status)
	require.Equal(t, "att-1", gw.AttemptID)
	require.Contains(t, string(gw.Payload), `"signatureValid":true`)

	// the other lookups phase 1 could not answer
	payReq := byOrder.Items[2].RequestID
	require.NotEmpty(t, payReq)
	require.Equal(t, []string{"http POST /v1/me/orders/{id}/payments", "gateway vnpay.create"}, line(trace("requestId="+url.QueryEscape(payReq))))
	require.Empty(t, trace("requestId=req-pay-1").Items, "a client's own id finds nothing: it is not a trace key")
	require.Equal(t, []string{"gateway vnpay.ipn"}, line(trace("txn=14099001")))
	require.Equal(t, []string{"gateway vnpay.create", "gateway vnpay.ipn"}, line(trace("txn=DTA-1")), "by the provider reference")
	from := "&from=" + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	byIP := trace("ip=203.0.113.77" + from)
	require.Len(t, byIP.Items, 7, "every audit record of that address: 4 http, 2 gateway, 1 limit")
	require.Len(t, trace("deviceHash=device-hash-1"+from).Items, 7)
	var redeemReq string
	for _, it := range byIP.Items {
		if it.Type == "POST /wr/v1/redeem" {
			redeemReq = it.RequestID
		}
	}
	refused := trace("requestId=" + url.QueryEscape(redeemReq))
	require.Equal(t, []string{"http POST /wr/v1/redeem", "limit wr.account_limit"}, line(refused))
	require.Equal(t, "429", refused.Items[0].Status)
	require.Equal(t, "RATE_LIMITED", refused.Items[0].ErrorCode, "read from the error envelope")
	require.Equal(t, "REFUSED", refused.Items[1].Status)
	require.Equal(t, "RATE_LIMITED", refused.Items[1].ErrorCode)
	require.Equal(t, customer, refused.Items[1].CustomerID)
	require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_audit.events FINAL WHERE type LIKE '%/v1/events%'"), "a catalogue read is not logged")
	require.Len(t, trace("customerId="+customer).Items, 8, "everything but the gateway's own callback, which has no customer")
}
