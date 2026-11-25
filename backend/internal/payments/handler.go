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
	"github.com/dticket/backend/internal/pgerr"
)

// IPNSignatureInvalid counts callbacks refused for their signature: the metric ipn_signature_invalid_total
// (05 §6.6; alert when it keeps growing). The repo has no metrics package yet (see inventory.CheckViolations).
var IPNSignatureInvalid atomic.Int64

const (
	// signatureBurst: more rejected signatures than this per gateway within signatureBurstWindow opens a
	// SIGNATURE_FAILURE_BURST incident (02 §4.2).
	signatureBurst       = 10
	signatureBurstWindow = 5 * time.Minute
	// maxCallbackBody bounds an IPN body (MoMo JSON, mock form).
	maxCallbackBody = 64 << 10
	// requestTimeout bounds a payments request after the client is gone (gateway ≤ 10 s + transactions).
	requestTimeout = 20 * time.Second
)

// Module mounts the payment routes (api.Module):
//
//	POST     /v1/me/orders/{id}/payments   BuyerAuth → idempotency lookup → Begin → create attempt (07 §3.2)
//	GET|POST /v1/payments/{provider}/ipn   no auth: the gateway's signature (02 §9.2)
//	GET      /v1/payments/{provider}/return verify + Apply, then 302 to /payment-result?orderId=…
//	GET      /v1/payments/mock/pay         the mock gateway's page (only when MOCK is enabled: dev / test)
type Module struct {
	svc      *Service
	auth     *api.BuyerAuth
	clientIP func(*http.Request) string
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
	r.With(m.auth.Middleware, lookup, begin).Post("/v1/me/orders/{id}/payments", m.create)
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
		Method string `json:"method"`
	}
	if err := decodeStrict(r, &req); err != nil {
		m.svc.renderErr(w, err)
		return
	}
	if req.Method == "" || len(req.Method) > 32 {
		m.svc.renderErr(w, &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: "method is required."})
		return
	}
	e, _ := idempotency.FromContext(r.Context())
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	body, err := m.svc.CreateAttempt(ctx, AttemptInput{OrderID: id, CustomerID: api.CustomerID(r.Context()),
		Method: strings.ToUpper(req.Method), Key: e.Key, Entry: e, ClientIP: m.clientIP(r), UserAgent: r.UserAgent()})
	if err != nil {
		m.svc.renderErr(w, err)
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

// renderErr maps a payments failure to the API answer (02 §9.4).
func (s *Service) renderErr(w http.ResponseWriter, err error) {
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
func callbackParams(r *http.Request) (url.Values, error) {
	if r.Method == http.MethodGet {
		return r.URL.Query(), nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCallbackBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCallbackBody {
		return nil, errors.New("callback body too large")
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/x-www-form-urlencoded" {
		return url.ParseQuery(string(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	q := url.Values{}
	for k, v := range m {
		q.Set(k, toString(v))
	}
	return q, nil
}

// refParams names the parameter carrying our reference in each gateway's callbacks.
var refParams = map[Method]string{MethodVNPay: "vnp_TxnRef", MethodMoMo: "orderId", MethodMock: "ref"}

// logCallback appends the raw callback to payment_callback_log BEFORE it is verified (02 §1.7), outside any
// business tx; finishCallback then records the verdict on that row. "" when the insert failed (logged).
func (s *Service) logCallback(ctx context.Context, p Method, channel string, q url.Values, ip string) string {
	var remote *string
	if net.ParseIP(ip) != nil {
		remote = &ip
	}
	payload := map[string]any{}
	for k := range q {
		payload[k] = q.Get(k)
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
	if _, err := s.pool.Exec(ctx, `UPDATE payment_callback_log SET signature_valid = $2, outcome = $3, response_body = $4
      WHERE id = $1`, id, sigValid, outcome, nonEmpty(string(response))); err != nil {
		s.log.Error("payments: callback log update failed", "id", id, "err", err.Error())
	}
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
// signatureBurst arrive for the gateway within signatureBurstWindow (one incident per window).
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
	q, perr := callbackParams(r)
	if perr != nil {
		q = url.Values{}
	}
	logID := m.svc.logCallback(ctx, p.Method(), "IPN", q, m.clientIP(r))
	var res VerifiedResult
	err := perr
	if err == nil {
		res, err = p.VerifyCallback(q)
	} else {
		err = ErrBadSignature // an unreadable body cannot carry a valid signature
	}
	var out ApplyOutcome
	sigValid := err == nil
	if errors.Is(err, ErrBadSignature) {
		m.svc.badSignature(ctx, p.Method())
	} else if err != nil {
		m.svc.log.Error("payments: IPN rejected", "provider", p.Method(), "err", err.Error())
	} else {
		res.Source = SourceIPN
		out, err = m.svc.Apply(ctx, res)
		if err != nil {
			m.svc.log.Error("payments: IPN apply failed", "provider", p.Method(), "ref", res.ProviderRef, "err", err.Error())
		}
	}
	status, body := p.IPNResponse(out, err)
	m.svc.finishCallback(ctx, logID, sigValid, logOutcome(out, err), body)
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

// ret is GET /v1/payments/{provider}/return: the buyer's browser coming back from the gateway. The signed
// parameters are verified and applied like any result (Apply re-checks reference, amount and state under its
// locks), then the browser is sent to the result page, which reads the order itself.
func (m *Module) ret(w http.ResponseWriter, r *http.Request) {
	p, ok := m.svc.providerOf(r)
	if !ok {
		api.RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), requestTimeout)
	defer cancel()
	q := r.URL.Query()
	logID := m.svc.logCallback(ctx, p.Method(), "RETURN", q, m.clientIP(r))
	res, err := p.VerifyCallback(q)
	if err != nil {
		if errors.Is(err, ErrBadSignature) {
			m.svc.badSignature(ctx, p.Method())
		}
		m.svc.finishCallback(ctx, logID, false, logOutcome("", err), nil)
		api.RenderError(w, http.StatusBadRequest, "INVALID_SIGNATURE", "The payment result could not be verified.", nil)
		return
	}
	res.Source = SourceReturn
	out, aerr := m.svc.Apply(ctx, res)
	if aerr != nil { // display only: the IPN / query worker settles the payment
		m.svc.log.Error("payments: return apply failed", "provider", p.Method(), "ref", res.ProviderRef, "err", aerr.Error())
	}
	m.svc.finishCallback(ctx, logID, true, logOutcome(out, aerr), nil)
	orderID := m.svc.orderOfRef(ctx, p.Method(), res.ProviderRef)
	if orderID == "" {
		api.RenderError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "Order not found.", nil)
		return
	}
	http.Redirect(w, r, "/payment-result?orderId="+url.QueryEscape(orderID), http.StatusFound)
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
		m.svc.renderErr(w, err)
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
		"Code": code, "Amount": strconv.FormatInt(amount, 10), "Status": status,
		"Payable": status == attemptCreated || status == attemptPending,
		"Forms":   []mockForm{form(OutcomeSuccess, "Thanh toán", "pay"), form(OutcomeFailed, "Thất bại", "fail")},
	})
}
