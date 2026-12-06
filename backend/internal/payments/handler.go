package payments

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/ratelimit"
)

// IPNSignatureInvalid counts callbacks refused for their signature: the metric
// dticket_ipn_signature_invalid_total (05 §6.6, exported by metrics.go; alert when it keeps growing).
var IPNSignatureInvalid atomic.Int64

const (
	// signatureBurst: more rejected signatures than this per gateway within signatureBurstWindow opens a
	// SIGNATURE_FAILURE_BURST incident (02 §4.2).
	signatureBurst       = 10
	signatureBurstWindow = 5 * time.Minute
	// maxCallbackBody bounds an IPN body (MoMo JSON, mock form).
	maxCallbackBody = 64 << 10
	// maxRejectedPayload: the logged payload of a callback that failed verification is cut to about this many
	// bytes (the kept text is half of it: JSON escaping may double it).
	maxRejectedPayload = 4096
	// returnQueryTimeout bounds the gateway query of a return URL (02 §4.2).
	returnQueryTimeout = 3 * time.Second
	// requestTimeout bounds a payments request after the client is gone (gateway ≤ 10 s + transactions).
	requestTimeout = 20 * time.Second
)

// Module mounts the payment routes (api.Module):
//
//	POST     /v1/me/orders/{id}/payments   BuyerAuth → rate limit (10/min) → idempotency lookup → Begin → create attempt (07 §3.2)
//	GET|POST /v1/payments/{provider}/ipn   no auth: the gateway's signature (02 §9.2)
//	GET      /v1/payments/{provider}/return verify + Apply, then 302 to /payment-result?orderId=…
//	GET      /v1/payments/mock/pay         the mock gateway's page (only when MOCK is enabled: dev / test)
type Module struct {
	svc      *Service
	auth     *api.BuyerAuth
	clientIP func(*http.Request) string
	limiter  *ratelimit.Limiter
	// returnOrigins: the origins a gateway may send the buyer's browser back to (PAYMENT_RETURN_ORIGINS)
	returnOrigins map[string]bool
}

var _ api.Module = (*Module)(nil)

func New(svc *Service, auth *api.BuyerAuth) *Module {
	if svc == nil || auth == nil {
		panic("payments.New: service and buyer auth are required")
	}
	return &Module{svc: svc, auth: auth, clientIP: socketIP}
}

// WithClientIP sets how the client IP is read (proxyaddr.TrustProxy.RequestIP behind the edge).
func (m *Module) WithClientIP(f func(*http.Request) string) *Module {
	if f != nil {
		m.clientIP = f
	}
	return m
}

// WithRateLimit limits POST /v1/me/orders/{id}/payments to 10/min per customer (07 §8.1; 429 RATE_LIMITED).
func (m *Module) WithRateLimit(l *ratelimit.Limiter) *Module {
	m.limiter = l
	return m
}

// WithReturnOrigins sets the allow-list of buyer origins (api.Config.PaymentReturnOrigins, normalized): the
// return URL of an attempt follows the origin its POST came from when listed, else the public base.
func (m *Module) WithReturnOrigins(origins []string) *Module {
	m.returnOrigins = map[string]bool{}
	for _, o := range origins {
		if n, ok := api.NormalizeOrigin(o); ok {
			m.returnOrigins[n] = true
		}
	}
	return m
}

// returnOrigin is the browser origin of r (Origin header; when absent or "null", the origin of Referer) if it
// is in the allow-list, else "" (the public base). Never anything outside the list: no open redirect.
func (m *Module) returnOrigin(r *http.Request) string {
	if len(m.returnOrigins) == 0 {
		return ""
	}
	o := strings.TrimSpace(r.Header.Get("Origin"))
	if o == "" || o == "null" {
		ref, err := url.Parse(strings.TrimSpace(r.Header.Get("Referer")))
		if err != nil || ref.User != nil || ref.Host == "" {
			return ""
		}
		o = ref.Scheme + "://" + ref.Host
	}
	if n, ok := api.NormalizeOrigin(o); ok && m.returnOrigins[n] {
		return n
	}
	return ""
}

func socketIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (m *Module) Mount(r chi.Router) {
	scope := func(r *http.Request) string {
		if cid := api.CustomerID(r.Context()); cid != "" {
			return "customer:" + cid
		}
		return ""
	}
	lookup := idempotency.LookupMiddleware(m.svc.idem, scope)
	begin := idempotency.BeginMiddleware(m.svc.idem)
	limit := func(next http.Handler) http.Handler { return next }
	if m.limiter != nil {
		limit = m.limiter.Middleware(ratelimit.PaymentCreate, func(r *http.Request) string { return api.CustomerID(r.Context()) })
	}
	r.With(m.auth.Middleware, limit, lookup, begin).Post("/v1/me/orders/{id}/payments", m.create)
	r.Get("/v1/payments/{provider}/ipn", m.ipn)
	r.Post("/v1/payments/{provider}/ipn", m.ipn)
	r.Get("/v1/payments/{provider}/return", m.ret)
	if _, ok := m.svc.providers[MethodMock]; ok {
		r.Get("/v1/payments/mock/pay", m.mockPay)
	}
}

func (m *Module) create(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		api.RenderError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "Order not found.", nil)
		return
	}
	var req struct {
		Method     string  `json:"method"`
		BuyerEmail *string `json:"buyerEmail"`
	}
	if err := decodeStrict(r, &req); err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	if req.Method == "" || len(req.Method) > 32 {
		m.svc.renderErr(w, r, &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "method is required."})
		return
	}
	email := ""
	if req.BuyerEmail != nil {
		var ok bool
		if email, ok = orders.NormalizeBuyerEmail(*req.BuyerEmail); !ok {
			m.svc.renderErr(w, r, &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Invalid request.",
				Details: map[string]any{"issues": []string{"buyerEmail: not a valid e-mail address"}, "field": "buyerEmail"}})
			return
		}
	}
	e, _ := idempotency.FromContext(r.Context())
	auditlog.With(r.Context(), auditlog.KeyOrderID, id)
	auditlog.With(r.Context(), "method", strings.ToUpper(req.Method))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	body, err := m.svc.CreateAttempt(ctx, AttemptInput{OrderID: id, CustomerID: api.CustomerID(r.Context()),
		Method: strings.ToUpper(req.Method), Key: e.Key, Entry: e, ClientIP: m.clientIP(r), UserAgent: r.UserAgent(), BuyerEmail: email,
		ReturnBase: m.returnOrigin(r)})
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	w.Header().Set(idempotency.CompletedHeader, "1")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func decodeStrict(r *http.Request, v any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Could not read the request body."}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Invalid request body.",
			Details: map[string]any{"reason": err.Error()}}
	}
	if _, err := dec.Token(); err != io.EOF {
		return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "Invalid request body.",
			Details: map[string]any{"reason": "trailing data"}}
	}
	return nil
}

// renderErr maps a payments failure to the API answer (02 §9.4). An overload or failover error
// (pgerr.Unavailable) while the client is still connected is 503 + Retry-After, not 500.
func (s *Service) renderErr(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		api.RenderError(w, ae.Status, ae.Code, ae.Message, ae.Details)
	case errors.Is(err, idempotency.ErrNotOwned):
		idempotency.Skip(w)
		w.Header().Set("Retry-After", "1")
		api.RenderError(w, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", "A request with this Idempotency-Key is in progress.", nil)
	case errors.Is(err, inventory.ErrBusy) || pgerr.Code(err) == "55P03" || pgerr.Code(err) == "57014":
		w.Header().Set("Retry-After", "1")
		api.RenderError(w, http.StatusServiceUnavailable, "INVENTORY_BUSY", "Too many buyers right now, try again shortly.", nil)
	case r.Context().Err() == nil && pgerr.Unavailable(err):
		s.log.Warn("payments: database unavailable", "err", err.Error())
		api.RenderUnavailable(w)
	default:
		s.log.Error("payments: request failed", "err", err.Error())
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
	}
}

// providerOf resolves {provider} (lower case in URLs) to an enabled gateway.
func (s *Service) providerOf(r *http.Request) (Provider, bool) {
	p, ok := s.providers[Method(strings.ToUpper(chi.URLParam(r, "provider")))]
	return p, ok
}

// callbackParams reads a callback: the query string (GET: VNPay, returns), a form (the mock page) or a JSON
// object (MoMo IPN), flattened to strings (JSON numbers keep their digits for the signature).
// The raw body (at most maxCallbackBody bytes) is returned too, for the log when it cannot be parsed.
func callbackParams(r *http.Request) (url.Values, []byte, error) {
	if r.Method == http.MethodGet {
		return r.URL.Query(), nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCallbackBody+1))
	if err != nil {
		return nil, raw, err
	}
	if len(raw) > maxCallbackBody {
		return nil, raw[:maxCallbackBody], errors.New("callback body too large")
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/x-www-form-urlencoded" {
		q, err := url.ParseQuery(string(raw))
		return q, raw, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, raw, err
	}
	q := url.Values{}
	for k, v := range m {
		q.Set(k, toString(v))
	}
	return q, raw, nil
}

// refParams names the parameter carrying our reference in each gateway's callbacks.
var refParams = map[Method]string{MethodVNPay: "vnp_TxnRef", MethodMoMo: "orderId", MethodMock: "ref"}

// logCallback appends the raw callback to payment_callback_log BEFORE it is verified (02 §1.7), outside any
// business tx; finishCallback then records the verdict on that row. "" when the insert failed (logged).
// raw, when not nil, is an unparseable body: it is stored as text under "_raw".
func (s *Service) logCallback(ctx context.Context, p Method, channel string, q url.Values, raw []byte, ip string) string {
	var remote *string
	if net.ParseIP(ip) != nil {
		remote = &ip
	}
	payload := map[string]any{}
	for k := range q {
		payload[jsonbText(k)] = jsonbText(redactParam(k, q.Get(k))) // never a full card number at rest
	}
	if raw != nil {
		payload = map[string]any{"_raw": jsonbText(string(raw))}
	}
	var id string
	if err := s.pool.QueryRow(ctx, `INSERT INTO payment_callback_log (provider, channel, provider_ref, payload, signature_valid,
        outcome, remote_ip) VALUES ($1::payment_provider, $2, $3, $4, false, 'ERROR', $5::inet) RETURNING id::text`,
		string(p), channel, nonEmpty(trimRef(q.Get(refParams[p]))), payload, remote).Scan(&id); err != nil {
		s.log.Error("payments: callback log failed", "provider", p, "err", err.Error())
		return ""
	}
	return id
}

func (s *Service) finishCallback(ctx context.Context, id string, sigValid bool, outcome string, response []byte) {
	if id == "" {
		return
	}
	// a callback that failed verification is attacker-controlled: keep at most ~4 KB of it
	if _, err := s.pool.Exec(ctx, `UPDATE payment_callback_log SET signature_valid = $2, outcome = $3, response_body = $4,
        payload = CASE WHEN NOT $2 AND octet_length(payload::text) > $5
                       THEN jsonb_build_object('_truncated', left(payload::text, $6)) ELSE payload END
      WHERE id = $1`, id, sigValid, outcome, nonEmpty(string(response)), maxRejectedPayload, maxRejectedPayload/2); err != nil {
		s.log.Error("payments: callback log update failed", "id", id, "err", err.Error())
	}
}

// jsonbText makes untrusted text storable in jsonb, which takes neither invalid UTF-8 nor NUL.
func jsonbText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

// logOutcome is payment_callback_log.outcome for an Apply result.
func logOutcome(out ApplyOutcome, err error) string {
	switch {
	case errors.Is(err, ErrBadSignature):
		return "REJECTED_SIGNATURE"
	case err != nil:
		return "ERROR"
	case out == Duplicate:
		return "DUPLICATE"
	case out == NotFound:
		return "NOT_FOUND"
	case out == AmountMismatch:
		return "AMOUNT_MISMATCH"
	}
	return "APPLIED"
}

// badSignature counts a rejected callback and opens a SIGNATURE_FAILURE_BURST incident when more than
// signatureBurst arrive for the gateway within signatureBurstWindow (one incident per window). Call it after
// finishCallback recorded this callback's verdict (the count includes it); the partial index
// payment_callback_log_rejected keeps the count off a table scan.
func (s *Service) badSignature(ctx context.Context, p Method) {
	IPNSignatureInvalid.Add(1)
	s.log.Warn("payments: callback with an invalid signature", "provider", p)
	if _, err := s.pool.Exec(ctx, `INSERT INTO payment_incident (type, details)
      SELECT 'SIGNATURE_FAILURE_BURST', jsonb_build_object('provider', $1::text, 'count', n)
        FROM (SELECT count(*) n FROM payment_callback_log WHERE provider = $1::payment_provider
               AND outcome = 'REJECTED_SIGNATURE' AND received_at > now() - make_interval(secs => $2)) c
       WHERE n > $3 AND NOT EXISTS (SELECT 1 FROM payment_incident WHERE type = 'SIGNATURE_FAILURE_BURST'
               AND details->>'provider' = $1::text AND created_at > now() - make_interval(secs => $2))`,
		string(p), signatureBurstWindow.Seconds(), signatureBurst); err != nil {
		s.log.Error("payments: signature burst check failed", "err", err.Error())
	}
}

// ipn is GET|POST /v1/payments/{provider}/ipn: log, verify, Apply in the request (< 2 s), answer the
// gateway's code (02 §4.2). Never authenticated, never rate limited, never behind the waiting room.
func (m *Module) ipn(w http.ResponseWriter, r *http.Request) {
	p, ok := m.svc.providerOf(r)
	if !ok {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	started := time.Now()
	q, raw, perr := callbackParams(r)
	if perr != nil {
		q = url.Values{}
	} else {
		raw = nil
	}
	logID := m.svc.logCallback(ctx, p.Method(), "IPN", q, raw, m.clientIP(r))
	var res VerifiedResult
	err := perr
	if err == nil {
		res, err = p.VerifyCallback(q)
	} else {
		err = ErrBadSignature // an unreadable body cannot carry a valid signature
	}
	var out ApplyOutcome
	sigValid := err == nil
	if err != nil && !errors.Is(err, ErrBadSignature) {
		m.svc.log.Error("payments: IPN rejected", "provider", p.Method(), "err", err.Error())
	} else if err == nil {
		if mock, ok := p.(*Mock); ok { // the mock gateway now "knows" this payment: its query answers it
			mock.SetResult(res)
		}
		res.Source = SourceIPN
		out, err = m.svc.Apply(ctx, res)
		if err != nil {
			m.svc.log.Error("payments: IPN apply failed", "provider", p.Method(), "ref", res.ProviderRef, "err", err.Error())
		}
	}
	status, body := p.IPNResponse(out, err)
	m.svc.finishCallback(ctx, logID, sigValid, logOutcome(out, err), body)
	// the answer is decided: the callback's gateway record (queued in memory, never waited for)
	auditCallback(ctx, p.Method(), "ipn", q, res, sigValid, logOutcome(out, err), statusOr(status), started)
	if !sigValid && errors.Is(err, ErrBadSignature) && logID != "" {
		m.svc.badSignature(ctx, p.Method())
	}
	// the mock page's own form: back to the result page, like a gateway's return URL
	if p.Method() == MethodMock && q.Get("browser") == "1" && sigValid && err == nil && out != NotFound {
		if orderID := m.svc.orderOfRef(ctx, MethodMock, res.ProviderRef); orderID != "" {
			http.Redirect(w, r, "/payment-result?orderId="+url.QueryEscape(orderID), http.StatusSeeOther)
			return
		}
	}
	if len(body) > 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Service) orderOfRef(ctx context.Context, p Method, ref string) string {
	var id string
	if err := s.pool.QueryRow(ctx, `SELECT order_id::text FROM payment_attempt WHERE provider = $1::payment_provider
      AND provider_ref = $2`, string(p), ref).Scan(&id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log.Error("payments: order lookup failed", "err", err.Error())
	}
	return id
}

// ret is GET /v1/payments/{provider}/return: the buyer's browser coming back from the gateway. Its data never
// changes state (02 §4.2, 05 §6.6): once its signature verifies, the gateway is queried (≤ 3 s) and only a
// SUCCESS answer is applied (source RETURN_QUERY); a failed or pending answer, or a query error, changes
// nothing (the IPN / payment.query settle it; a failure here never counts toward the 5-failure cancel). The
// browser then goes to the result page, which polls the order.
func (m *Module) ret(w http.ResponseWriter, r *http.Request) {
	p, ok := m.svc.providerOf(r)
	if !ok {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	q := r.URL.Query()
	started := time.Now()
	logID := m.svc.logCallback(ctx, p.Method(), "RETURN", q, nil, m.clientIP(r))
	res, err := p.VerifyCallback(q)
	if err != nil {
		m.svc.finishCallback(ctx, logID, false, logOutcome("", err), nil)
		auditCallback(ctx, p.Method(), "return", q, res, false, logOutcome("", err), http.StatusBadRequest, started)
		if errors.Is(err, ErrBadSignature) && logID != "" {
			m.svc.badSignature(ctx, p.Method())
		}
		api.RenderError(w, http.StatusBadRequest, "INVALID_SIGNATURE", "The payment result could not be verified.", nil)
		return
	}
	orderID, outcome := m.svc.returnQuery(ctx, p, res.ProviderRef)
	m.svc.finishCallback(ctx, logID, true, outcome, nil)
	auditlog.With(ctx, auditlog.KeyOrderID, orderID) // known from the attempt of the reference
	if orderID == "" {
		auditCallback(ctx, p.Method(), "return", q, res, true, outcome, http.StatusNotFound, started)
	} else {
		auditCallback(ctx, p.Method(), "return", q, res, true, outcome, http.StatusFound, started)
	}
	if orderID == "" {
		api.RenderError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "Order not found.", nil)
		return
	}
	http.Redirect(w, r, "/payment-result?orderId="+url.QueryEscape(orderID), http.StatusFound)
}

// returnQuery queries the gateway for the attempt of ref and applies a SUCCESS answer. It returns the
// attempt's order ("" when unknown) and the callback log outcome.
func (s *Service) returnQuery(ctx context.Context, p Provider, ref string) (string, string) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id::text FROM payment_attempt WHERE provider = $1::payment_provider AND provider_ref = $2`,
		string(p.Method()), ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "NOT_FOUND"
	}
	if err != nil {
		s.log.Error("payments: return lookup failed", "err", err.Error())
		return "", "ERROR"
	}
	a, err := loadAttempt(ctx, s.pool, id)
	if err != nil {
		s.log.Error("payments: return lookup failed", "err", err.Error())
		return "", "ERROR"
	}
	if !a.awaitsResult() { // an EXPIRED attempt is still asked: the buyer may have paid after the hold ran out
		return a.OrderID, "DUPLICATE"
	}
	qctx, cancel := context.WithTimeout(ctx, returnQueryTimeout)
	qr, err := auditedQuery(qctx, p, a)
	cancel()
	if err != nil {
		s.log.Warn("payments: return query failed", "provider", p.Method(), "attemptId", a.ID, "err", err.Error())
		return a.OrderID, "ERROR"
	}
	if qr.Outcome != OutcomeSuccess {
		return a.OrderID, "DUPLICATE" // nothing applied
	}
	qr.Provider, qr.ProviderRef, qr.Source = a.Provider, a.ProviderRef, SourceReturn
	out, err := s.Apply(ctx, qr)
	if err != nil {
		s.log.Error("payments: return apply failed", "attemptId", a.ID, "err", err.Error())
	}
	return a.OrderID, logOutcome(out, err)
}

var mockPage = template.Must(template.New("pay").Parse(`<!doctype html>
<html lang="vi"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Cổng thanh toán thử</title>
<style>body{font-family:system-ui,sans-serif;max-width:28rem;margin:3rem auto;padding:0 1rem;color:#111}
.box{border:1px solid #ddd;border-radius:.5rem;padding:1.25rem}.amt{font-size:1.5rem;font-weight:600}
form{display:inline-block;margin:1rem .5rem 0 0}button{font-size:1rem;padding:.6rem 1.2rem;border-radius:.4rem;border:0;cursor:pointer}
.pay{background:#16a34a;color:#fff}.fail{background:#dc2626;color:#fff}.note{color:#666;font-size:.85rem}</style></head>
<body><div class="box"><p class="note">MOCK gateway (dev / test only)</p>
<p>Đơn hàng <strong>{{.Code}}</strong></p><p class="amt">{{.Amount}} ₫</p>
{{if .Payable}}{{range .Forms}}<form method="post" action="/v1/payments/mock/ipn">{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}<button class="{{.Class}}" type="submit">{{.Label}}</button></form>{{end}}
{{else}}<p>Lượt thanh toán đã kết thúc ({{.Status}}).</p>{{end}}
</div></body></html>`))

// groupVND writes an amount the Vietnamese way: 1500000 → "1.500.000".
func groupVND(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

type mockForm struct {
	Label, Class string
	Fields       map[string]string
}

// mockPay serves the mock gateway page: Pay / Fail buttons posting a signed IPN form. No script, no
// external asset; CSP allows only inline style and form posts to this origin.
func (m *Module) mockPay(w http.ResponseWriter, r *http.Request) {
	mock, ok := m.svc.providers[MethodMock].(*Mock)
	if !ok {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	ref := r.URL.Query().Get("ref")
	var amount int64
	var status, code string
	err := m.svc.pool.QueryRow(r.Context(), `SELECT a.amount, a.status::text, o.code FROM payment_attempt a
      JOIN orders o ON o.id = a.order_id WHERE a.provider = 'MOCK' AND a.provider_ref = $1`, ref).Scan(&amount, &status, &code)
	if errors.Is(err, pgx.ErrNoRows) {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	txn := "MOCK-" + strings.ToUpper(hex.EncodeToString(b))
	form := func(o Outcome, label, class string) mockForm {
		f := mockForm{Label: label, Class: class, Fields: map[string]string{"browser": "1"}}
		for k, v := range mock.SignForm(ref, o, amount, txn) {
			f.Fields[k] = v[0]
		}
		return f
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; style-src 'unsafe-inline'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	_ = mockPage.Execute(w, map[string]any{
		"Code": code, "Amount": groupVND(amount), "Status": status,
		"Payable": status == attemptCreated || status == attemptPending,
		"Forms":   []mockForm{form(OutcomeSuccess, "Thanh toán", "pay"), form(OutcomeFailed, "Thất bại", "fail")},
	})
}
