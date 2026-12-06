package auditlog

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/dticket/backend/internal/platform/reqinfo"
)

// Keys of With that fill a field of the request's records. Any other key goes to the records' attrs.
const (
	KeyCustomerID   = "customer_id" // from a verified access token only
	KeyOrderID      = "order_id"
	KeyAttemptID    = "attempt_id"
	KeyAdmissionJTI = "admission_jti"
	KeyQueueID      = "queue_id"
	KeyEventID      = "event_id"
	KeyShowID       = "show_id"
	// KeySubject is the e-mail address or phone number the request is about (a sign-in): hashed, never sent.
	KeySubject = "subject"
)

// scope is what one request's records share: the request and what its handlers said about it with With.
type scope struct {
	r        *http.Request
	clientIP func(*http.Request) string
	reqID    string

	mu     sync.Mutex
	fields [8]string // by fieldIndex
	attrs  map[string]string
}

type scopeKey struct{}

func fieldIndex(key string) int {
	switch key {
	case KeyCustomerID:
		return 0
	case KeyOrderID:
		return 1
	case KeyAttemptID:
		return 2
	case KeyAdmissionJTI:
		return 3
	case KeyQueueID:
		return 4
	case KeyEventID:
		return 5
	case KeyShowID:
		return 6
	case KeySubject:
		return 7
	}
	return -1
}

func scopeOf(ctx context.Context) *scope {
	if ctx == nil {
		return nil
	}
	sc, _ := ctx.Value(scopeKey{}).(*scope)
	return sc
}

// With tells the audit records of ctx's request an id the handler knows (KeyOrderID, KeyAdmissionJTI, …) or
// another small fact (any other key: it goes to attrs). Outside a request that went through Middleware, with
// an empty value, or while the log is off, it does nothing. It only writes memory: no I/O, no error.
func With(ctx context.Context, key, value string) {
	sc := scopeOf(ctx)
	if sc == nil || value == "" {
		return
	}
	sc.mu.Lock()
	if i := fieldIndex(key); i >= 0 {
		sc.fields[i] = value
	} else if len(sc.attrs) < 16 {
		if sc.attrs == nil {
			sc.attrs = make(map[string]string, 4)
		}
		sc.attrs[key] = value
	}
	sc.mu.Unlock()
}

// Get is the value a handler of ctx's request set with With for key ("" when none).
func Get(ctx context.Context, key string) string {
	sc := scopeOf(ctx)
	if sc == nil {
		return ""
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if i := fieldIndex(key); i >= 0 {
		return sc.fields[i]
	}
	return sc.attrs[key]
}

// fillFromContext fills the fields r leaves empty from the request of ctx.
func fillFromContext(ctx context.Context, r *Record) {
	sc := scopeOf(ctx)
	if sc == nil {
		return
	}
	sc.mu.Lock()
	f := sc.fields
	var attrs map[string]string
	if len(sc.attrs) > 0 && r.Kind == KindHTTP {
		attrs = make(map[string]string, len(sc.attrs)+len(r.Attrs))
		for k, v := range sc.attrs {
			attrs[k] = v
		}
	}
	sc.mu.Unlock()
	for i, dst := range []*string{&r.CustomerID, &r.OrderID, &r.AttemptID, &r.AdmissionJTI, &r.QueueID, &r.EventID, &r.ShowID, &r.Subject} {
		if *dst == "" {
			*dst = f[i]
		}
	}
	if attrs != nil {
		for k, v := range r.Attrs {
			attrs[k] = v
		}
		r.Attrs = attrs
	}
	if r.RequestID == "" {
		r.RequestID = sc.reqID
	}
	if sc.r == nil {
		return
	}
	if r.IP == "" && sc.clientIP != nil {
		r.IP = sc.clientIP(sc.r)
	}
	if r.DeviceHash == "" {
		if d := reqinfo.DeviceHash(sc.r); d != nil {
			r.DeviceHash = *d
		}
	}
}

// HTTPOptions configures Middleware.
type HTTPOptions struct {
	// ClientIP is the client address as the service derives it behind its trusted proxies ("" = unknown).
	// Required: the middleware does not read X-Forwarded-For itself.
	ClientIP func(*http.Request) string
	// Logged decides by method and route pattern (nil = Logged, the shared policy).
	Logged func(method, pattern string) bool
	// Logger is the logger to use (nil = the process logger at the time of each request).
	Logger func() *Logger
}

// skipPaths never get a scope: the polled and probed paths (volume), decided before routing.
var skipPaths = map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true, "/wr/v1/status": true,
	"/wr/v1/.well-known/jwks.json": true, "/v1/auth/.well-known/jwks.json": true}

// loggedRoutes are the buyer and gateway routes that get an http record ("METHOD pattern").
var loggedRoutes = map[string]bool{
	// commerce: orders and payments (IPN and return included; the mock gateway's page in dev)
	"POST /v1/me/orders":                 true,
	"POST /v1/me/orders/{id}/cancel":     true,
	"POST /v1/me/orders/{id}/payments":   true,
	"GET /v1/payments/{provider}/ipn":    true,
	"POST /v1/payments/{provider}/ipn":   true,
	"GET /v1/payments/{provider}/return": true,
	"GET /v1/payments/mock/pay":          true,
	// identity: sign-in, refresh, sign-out, and the writes of the account
	"POST /v1/auth/otp/request":    true,
	"POST /v1/auth/otp/verify":     true,
	"POST /v1/auth/password/login": true,
	"POST /v1/auth/refresh":        true,
	"POST /v1/auth/logout":         true,
	"PATCH /v1/me":                 true,
	"PUT /v1/me/account":           true,
	"PUT /v1/me/password":          true,
	// queue-http: the waiting room, without the status poll
	"POST /wr/v1/join":    true,
	"POST /wr/v1/redeem":  true,
	"POST /wr/v1/release": true,
	"GET /wr/v1/me":       true,
	"DELETE /wr/v1/me":    true,
}

// Logged is the shared policy of which routes get an http record: the routes of loggedRoutes, and every
// write (not GET, HEAD or OPTIONS) of the staff API (/v1/admin/…, /admin/v1/…). Not logged, for their volume
// or because they change nothing: health checks, the status poll (/wr/v1/status), JWKS, the catalogue and
// every other read, the dev routes, the internal routes.
func Logged(method, pattern string) bool {
	if loggedRoutes[method+" "+pattern] {
		return true
	}
	if strings.HasPrefix(pattern, "/v1/admin/") || strings.HasPrefix(pattern, "/admin/v1/") {
		return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
	}
	return false
}

// Candidate is the check before routing, on the raw path, that keeps the reads out of the middleware
// altogether (the order status poll, the seat map, the catalogue: no scope, no wrapper, nothing allocated): a
// request may be one of Logged's only when it is a write, or a GET of the payment callbacks or of /wr/v1/me.
// It never says no to a route Logged says yes to (TestCandidateCoversEveryLoggedRoute).
//
// Two reads are admitted although Logged keeps them out of the http records: GET /v1/me/orders/{id} and the
// buyer's order list GET /v1/me/orders (GO-API-144, exact path). Both are rate limited per customer, and the limit
// record of a customer hammering them must carry who and from where (customer, request id, IP, device): that needs
// the request's scope.
func Candidate(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		return true
	}
	return method == http.MethodGet && (path == "/wr/v1/me" || strings.HasPrefix(path, "/v1/payments/") || path == "/v1/me/orders" || strings.HasPrefix(path, "/v1/me/orders/"))
}

type clientRequestIDKey struct{}

// maxClientRequestID caps the client's own request id kept as an attr.
const maxClientRequestID = 64

// RequestID gives every request an id made by the server (chi's: "host/random-000001"; GetReqID reads it),
// whatever X-Request-Id the client sent: the id is a trace key, and a client must not be able to choose it,
// to collide with another request's or to hide in one. The client's value is kept beside it, as the attr
// client_request_id of the request's http record (letters, digits, . _ : / - only, at most 64 characters).
// Use it in place of chi's middleware.RequestID.
func RequestID(next http.Handler) http.Handler {
	withID := middleware.RequestID(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get(middleware.RequestIDHeader); v != "" {
			r.Header.Del(middleware.RequestIDHeader) // chi would take it as the request's id
			r = r.WithContext(context.WithValue(r.Context(), clientRequestIDKey{}, v))
		}
		withID.ServeHTTP(w, r)
	})
}

// clientRequestID is the client's X-Request-Id as it may be kept: "" unless every character is allowed.
func clientRequestID(ctx context.Context) string {
	v, _ := ctx.Value(clientRequestIDKey{}).(string)
	if v == "" || len(v) > maxClientRequestID {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if !requestIDByte(v[i]) {
			return ""
		}
	}
	return v
}

// errTee keeps the start of an error response, so that the encoder can read the error code of the envelope.
// A successful response is never copied.
type errTee struct {
	ww  middleware.WrapResponseWriter
	buf []byte
}

const errBodyPrefix = 256

func (t *errTee) Write(p []byte) (int, error) {
	if t.ww.Status() >= 400 && len(t.buf) < errBodyPrefix {
		t.buf = append(t.buf, p[:min(len(p), errBodyPrefix-len(t.buf))]...)
	}
	return len(p), nil
}

// Middleware emits one http record per request of a logged route, after the handler returned: method, route
// pattern, status, error code, duration, request id, the ids the handlers set with With, client IP, device
// hash, user agent and the hash of the idempotency key. Never a request or response body (of an error
// response only the code of its envelope is read). It adds no I/O to the request: a few small allocations
// before the handler, one in-memory enqueue after it; a read that cannot be a logged route (Candidate) passes
// through untouched. A failure of its own (a panic included) never reaches the handler or the response. Mount
// it after RequestID and outside the recoverer.
func Middleware(o HTTPOptions) func(http.Handler) http.Handler {
	logged := o.Logged
	if logged == nil {
		logged = Logged
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l := Default()
			if o.Logger != nil {
				l = o.Logger()
			}
			if !l.Enabled() || skipPaths[r.URL.Path] || (o.Logged == nil && !Candidate(r.Method, r.URL.Path)) {
				next.ServeHTTP(w, r)
				return
			}
			sc, ww, tee, ok := begin(w, r, o)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			r2 := r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc))
			// deferred: a handler that panics past this middleware (http.ErrAbortHandler, or any panic where no
			// recoverer sits inside, as in queue-http) is still recorded, as a 500 when nothing was written,
			// and its panic goes on
			returned := false
			defer func() { finish(l, logged, sc, ww, tee, r2, start, !returned) }()
			next.ServeHTTP(ww, r2)
			returned = true
		})
	}
}

// begin prepares a request's scope and response wrapper; ok false (it panicked): serve without the log.
func begin(w http.ResponseWriter, r *http.Request, o HTTPOptions) (sc *scope, ww middleware.WrapResponseWriter, tee *errTee, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	// the id the server made (RequestID); never the client's header
	sc = &scope{r: r, clientIP: o.ClientIP, reqID: middleware.GetReqID(r.Context())}
	if c := clientRequestID(r.Context()); c != "" {
		sc.attrs = map[string]string{"client_request_id": c}
	}
	ww = middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	tee = &errTee{ww: ww}
	ww.Tee(tee)
	return sc, ww, tee, true
}

// finish emits the request's record. It runs deferred, also while the handler's panic unwinds: its own
// recover only catches what it raised itself.
func finish(l *Logger, logged func(string, string) bool, sc *scope, ww middleware.WrapResponseWriter, tee *errTee, r *http.Request, start time.Time, panicked bool) {
	defer func() {
		if recover() != nil {
			l.drop(ReasonPanic, 1)
		}
	}()
	rc := chi.RouteContext(r.Context())
	if rc == nil {
		return
	}
	pattern := rc.RoutePattern()
	if pattern == "" || !logged(r.Method, pattern) {
		return
	}
	status := ww.Status()
	if status == 0 {
		status = http.StatusOK
		if panicked { // nothing was written: the server answers 500 or cuts the connection, never 200
			status = http.StatusInternalServerError
		}
	}
	rec := &Record{Kind: KindHTTP, At: start, Duration: time.Since(start), Method: r.Method, Route: pattern,
		Status: strconv.Itoa(status), UserAgent: r.UserAgent(), IdempotencyKey: r.Header.Get("Idempotency-Key"), errBody: tee.buf}
	fillFromContext(r.Context(), rec)
	l.enqueue(rec)
}

// Limit emits a limit record: rule refused, flagged or checked the request of ctx (status REFUSED, FLAGGED,
// PASS or FAIL; code is the error code answered, when there is one). The identity fields come from the
// request of ctx. Like Emit it only queues.
func Limit(ctx context.Context, rule, status, code string, attrs map[string]string) {
	Emit(ctx, Record{Kind: KindLimit, Rule: rule, Status: status, ErrorCode: code, Attrs: attrs})
}
