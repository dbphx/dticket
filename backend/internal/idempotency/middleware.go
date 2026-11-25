package idempotency

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform"
)

const (
	// HeaderKey is the request header carrying the client's key (≤ MaxKeyLen, platform.PlainText).
	HeaderKey = "Idempotency-Key"
	// CompletedHeader is set by a handler that called CompleteTx in its business tx before answering 2xx.
	// BeginMiddleware strips it from the response.
	CompletedHeader = "X-Idempotency-Completed"
	// ReplayedHeader marks a response replayed from the store.
	ReplayedHeader = "Idempotent-Replayed"
	MaxKeyLen      = 64
	// MaxBodyBytes bounds the body read for hashing (keyed routes take small JSON bodies).
	MaxBodyBytes = 1 << 20
)

// finishTimeout bounds Complete / Release after the handler, on a context that survives client disconnects.
const finishTimeout = 5 * time.Second

type ctxKey struct{}

// FromContext returns the request's Entry (set by LookupMiddleware); the handler passes it to CompleteTx.
func FromContext(ctx context.Context) (Entry, bool) {
	e, ok := ctx.Value(ctxKey{}).(Entry)
	return e, ok
}

func (s *Store) log() *slog.Logger {
	if s != nil && s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// LookupMiddleware validates the Idempotency-Key header, hashes the canonical body (the body stays
// readable for the handler), stores the Entry in the context and replays a COMPLETED key without calling
// next, so the admission guard mounted after it is not charged for a retry (07 §3.1). scope returns the
// key's owner, e.g. "customer:"+api.CustomerID(ctx); "" answers 401. Route is "METHOD path" (the concrete
// path: a key reused on another order's /payments is IDEMPOTENCY_KEY_REUSED).
//
// Mount order: BuyerAuth → LookupMiddleware → guard → BeginMiddleware → handler.
func LookupMiddleware(s *Store, scope func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get(HeaderKey)
			if key == "" {
				api.RenderError(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", "The Idempotency-Key header is required.", nil)
				return
			}
			if len(key) > MaxKeyLen || !platform.PlainText(key) {
				api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid Idempotency-Key header.",
					map[string]any{"field": HeaderKey, "maxLength": MaxKeyLen})
				return
			}
			sc := scope(r)
			if sc == "" {
				api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required.", nil)
				return
			}
			var body []byte
			if r.Body != nil {
				b, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
				_ = r.Body.Close()
				if err != nil {
					api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Could not read the request body.", nil)
					return
				}
				if len(b) > MaxBodyBytes {
					api.RenderError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "The request body is too large.",
						map[string]any{"maxBytes": MaxBodyBytes})
					return
				}
				body = b
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))

			e := Entry{Scope: sc, Key: key, Route: r.Method + " " + r.URL.Path, Hash: HashBody(body)}
			status, stored, done, err := s.Lookup(r.Context(), e)
			if err != nil {
				// Lookup only saves the guard a charge: Begin decides (and reports a DB outage)
				s.log().Warn("idempotency lookup failed", "err", err.Error())
			}
			if done {
				writeReplay(w, &Replay{Status: status, Body: stored})
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, e)))
		})
	}
}

// BeginMiddleware runs Store.Begin (07 §4.1 steps 1–2) for the Entry set by LookupMiddleware and, once the
// handler has answered:
//
//   - 2xx with CompletedHeader: the handler completed the key in its business tx; the header is stripped.
//   - 2xx without it: a handler bug (the result is not recorded): the key is released and an ERROR logged;
//     a retry runs again and relies on tier T2 (deterministic ids, 07 §4.2).
//   - other non-5xx (4xx): Complete in its own tx, before the response is sent (a body that is not JSON
//     cannot be stored and is released instead).
//   - 5xx or panic: Release; a panic is re-raised for the server's recoverer.
//
// The response is buffered until then, so a client never sees a 4xx before it is recorded.
func BeginMiddleware(s *Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			e, ok := FromContext(r.Context())
			if !ok {
				s.log().Error("idempotency: BeginMiddleware without LookupMiddleware", "path", r.URL.Path)
				api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
				return
			}
			replay, err := s.Begin(r.Context(), e)
			switch {
			case errors.Is(err, ErrInProgress):
				w.Header().Set("Retry-After", "1")
				api.RenderError(w, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", "A request with this Idempotency-Key is in progress.", nil)
				return
			case errors.Is(err, ErrKeyReused):
				api.RenderError(w, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED",
					"This Idempotency-Key was used for a different request.", nil)
				return
			case err != nil:
				s.log().Warn("idempotency begin failed", "err", err.Error())
				w.Header().Set("Retry-After", "1")
				api.RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
				return
			case replay != nil:
				writeReplay(w, replay)
				return
			}

			bw := newBufferedWriter(w)
			defer func() {
				if rec := recover(); rec != nil {
					s.release(r, e)
					panic(rec)
				}
			}()
			next.ServeHTTP(bw, r)

			switch st := bw.status(); {
			case st >= 500:
				s.release(r, e)
			case st >= 200 && st < 300:
				if !bw.completed() {
					s.log().Error("idempotency: 2xx without "+CompletedHeader+" (handler did not CompleteTx); key released",
						"route", e.Route, "status", st)
					s.release(r, e)
				}
			default:
				ctx, cancel := finishCtx(r)
				err := s.Complete(ctx, e, st, bw.buf.Bytes())
				cancel()
				if err != nil {
					s.log().Warn("idempotency complete failed; key released", "route", e.Route, "status", st, "err", err.Error())
					s.release(r, e)
				}
			}
			bw.flush()
		})
	}
}

func finishCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), finishTimeout)
}

func (s *Store) release(r *http.Request, e Entry) {
	ctx, cancel := finishCtx(r)
	defer cancel()
	if err := s.Release(ctx, e); err != nil {
		// the lease (30 s) still frees the key
		s.log().Warn("idempotency release failed", "route", e.Route, "err", err.Error())
	}
}

func writeReplay(w http.ResponseWriter, rp *Replay) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(ReplayedHeader, "true")
	w.WriteHeader(rp.Status)
	_, _ = w.Write(rp.Body)
}

// bufferedWriter holds the handler's response until BeginMiddleware has recorded or released the key.
// Header() is the underlying writer's map, so headers set by the handler are sent by flush.
type bufferedWriter struct {
	w    http.ResponseWriter
	code int
	buf  bytes.Buffer
}

func newBufferedWriter(w http.ResponseWriter) *bufferedWriter { return &bufferedWriter{w: w} }

func (b *bufferedWriter) Header() http.Header { return b.w.Header() }

func (b *bufferedWriter) WriteHeader(code int) {
	if b.code == 0 {
		b.code = code
	}
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.code == 0 {
		b.code = http.StatusOK
	}
	return b.buf.Write(p)
}

func (b *bufferedWriter) status() int {
	if b.code == 0 {
		return http.StatusOK
	}
	return b.code
}

func (b *bufferedWriter) completed() bool { return b.w.Header().Get(CompletedHeader) == "1" }

func (b *bufferedWriter) flush() {
	b.w.Header().Del(CompletedHeader)
	b.w.WriteHeader(b.status())
	_, _ = b.w.Write(b.buf.Bytes())
}
