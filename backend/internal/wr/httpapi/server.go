package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/store"
)

// BodyLimit is Fastify's bodyLimit on queue-http (http.module.ts).
const BodyLimit = 16 * 1024

// Server is the queue-http handler plus the work it owns (ticket writer, writer-lag publisher, flag
// recorder). NewServer starts that work (TS createHttpApp → app.init()); Close stops it (app.close()).
type Server struct {
	d      Deps
	log    *slog.Logger
	router chi.Router
	tp     trustProxy
	queues *queueSet
	// svc and status are the default queue's (Deps.Qid); requests pick theirs with queueOf.
	svc     *QueueService
	status  *StatusService
	flags   *FlagRecorder
	writerL *WriterLifecycle
	// admin is nil when the admin routes are off.
	admin *admin.Service
	// limits: the per-account limits of /me, /redeem, /release (GO-API-124 F6)
	limits AccountLimits
}

// NewServer builds the routes and starts the writer, the writer-lag publisher and the flag flusher.
// The error is a bad TrustProxyCIDRs entry (Fastify fails app creation the same way).
func NewServer(d Deps) (*Server, error) {
	tp, err := newTrustProxy(d.TrustProxyHops, d.TrustProxyCIDRs)
	if err != nil {
		return nil, err
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Qid == "" {
		d.Qid = "main"
	}
	if d.PGTimeout <= 0 {
		d.PGTimeout = HTTPPGQueryTimeout
	}
	if d.WriterLagInterval <= 0 {
		d.WriterLagInterval = 5 * time.Second
	}
	adm, err := newAdmin(d)
	if err != nil {
		return nil, err
	}
	repo := NewDeadlineRepo(d.Repo, d.PGTimeout)
	d.Repo = repo
	s := &Server{d: d, log: d.Log.With("role", "queue-http"), tp: tp, admin: adm, limits: d.AccountLimits.withDefaults()}
	s.flags = newFlagRecorder(d, repo, s.log)
	s.queues = newQueueSet(d, repo, s.flags, s.log)
	s.svc, s.status = s.queues.main.svc, s.queues.main.status
	s.writerL = newWriterLifecycle(d, s.log)
	s.router = s.routes()
	s.writerL.start()
	s.flags.start()
	return s, nil
}

// newAdmin builds the admin service when the routes are on (TS: adminEnabled ?? nodeEnv !== 'production').
// Its PG calls run under the http role's PGTimeout like every other http-path query.
func newAdmin(d Deps) (*admin.Service, error) {
	on := d.NodeEnv != "production"
	if d.AdminEnabled != nil {
		on = *d.AdminEnabled
	}
	if !on {
		return nil, nil
	}
	repo, st := d.AdminRepo, d.AdminStore
	if repo == nil {
		repo, _ = d.Repo.(admin.Repo)
	}
	if st == nil {
		st, _ = d.Store.(admin.Store)
	}
	if repo == nil || st == nil {
		return nil, errors.New("httpapi: admin routes enabled but Deps.AdminRepo / Deps.AdminStore are not set")
	}
	if d.Redis == nil {
		return nil, errors.New("httpapi: admin routes enabled but Deps.Redis is not set")
	}
	stores := store.NewRegistry(d.Redis)
	return admin.New(admin.Deps{Repo: repo, Store: st, Stores: stores, Qid: d.Qid, Logger: d.Log.With("role", "queue-http"), PGTimeout: d.PGTimeout,
		Customers: d.Customers}), nil
}

// RouteTable is the queue-http router as a dev / non-production process mounts it (admin routes on), built
// without dependencies or background work, for route listings only (cmd/routes): its handlers must never be
// called.
func RouteTable() chi.Router {
	s := &Server{d: Deps{NodeEnv: "development", Log: slog.Default()}, log: slog.Default(), admin: new(admin.Service)}
	return s.routes()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.router.ServeHTTP(w, r) }

// Flags is the flag recorder (tests settle and flush it).
func (s *Server) Flags() *FlagRecorder { return s.flags }

// Close stops the background work: the writer flushes a last time first (tickets are durable queue
// positions), then flag evaluations settle and flush, best effort, for whatever is left of ctx.
// The caller stops accepting connections first (http.Server.Shutdown).
func (s *Server) Close(ctx context.Context) error {
	err := s.writerL.stopAll(ctx)
	s.flags.stop(ctx)
	return err
}

func (s *Server) routes() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.GetHead) // Fastify exposes HEAD for every GET route
	// the audit log (platform/auditlog; GO-API-131 phase 2): a request id, then one http record per request of
	// join / redeem / release / me and of the admin writes, queued in memory after the handler returned. The
	// status poll and the JWKS never enter it. No response is changed.
	r.Use(middleware.RequestID, auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(req *http.Request) string {
		if ip := clientIP(req, s.tp, s.d.TrustCloudfrontHeader); ip != nil {
			return *ip
		}
		return ""
	}}))
	notFound := func(w http.ResponseWriter, req *http.Request) {
		writeError(w, &ApiError{Code: CodeNotFound, Status: 404, Message: "Cannot " + req.Method + " " + req.URL.RequestURI()}, s.log)
	}
	r.NotFound(notFound)
	r.MethodNotAllowed(notFound) // Fastify: an unknown method on a known path is a 404 too

	// Public routes: no auth, no cfg gate (§7).
	r.Get("/wr/v1/status", s.getStatus)
	r.Get("/wr/v1/.well-known/jwks.json", s.getJWKS)

	// Spec 06 §7.2–7.5.
	r.Post("/wr/v1/join", s.withBody(s.postJoin))
	r.Post("/wr/v1/redeem", s.withBody(s.postRedeem))
	r.Post("/wr/v1/release", s.withBody(s.postRelease))
	r.Get("/wr/v1/me", s.getMe)
	r.Delete("/wr/v1/me", s.withBody(func(w http.ResponseWriter, r *http.Request, _ any) { s.deleteMe(w, r) }))

	r.Post("/internal/redis-events", s.withBody(s.postRedisEvent))
	if s.d.NodeEnv != "production" {
		r.Post("/internal/dev/health", s.withBody(s.postDevHealth))
	}

	// Spec 06 §7.7 admin API: deliberate deviation, served by queue-http (the spec puts it on `api`).
	if s.admin != nil {
		admin.Register(r, s.admin, admin.HTTP{
			ParseBody:  parseBody,
			WriteJSON:  writeJSON,
			WriteError: func(w http.ResponseWriter, err error) { writeError(w, err, s.log) },
			StaffAuth:  s.d.Adapters.StaffAuth,
		})
	}
	return r
}

// ---------- body parsing (Fastify's content-type parsers: application/json and text/plain) ----------

var (
	errBodyTooLarge = &ApiError{Code: CodeBadRequest, Status: 413, Message: "Request body is too large"}
	errMediaType    = &ApiError{Code: CodeBadRequest, Status: 415, Message: "Unsupported Media Type"}
	errEmptyJSON    = &ApiError{Code: CodeBadRequest, Status: 400, Message: "Body cannot be empty when content-type is set to 'application/json'"}
	errInvalidJSON  = &ApiError{Code: CodeBadRequest, Status: 400, Message: "Body is not valid JSON but content-type is set to 'application/json'"}
)

// noBody marks a request without a body (TS: body undefined).
type noBody struct{}

// parseBody returns the parsed JSON value, the text/plain string, or noBody{}.
func parseBody(r *http.Request) (any, error) {
	ct := r.Header.Get("Content-Type")
	_, hasLen := r.Header["Content-Length"]
	chunked := len(r.TransferEncoding) > 0
	if ct == "" {
		if !chunked && (!hasLen || r.ContentLength == 0) {
			return noBody{}, nil
		}
		return nil, errMediaType
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || (mt != "application/json" && mt != "text/plain") {
		return nil, errMediaType
	}
	if r.ContentLength > BodyLimit {
		return nil, errBodyTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, BodyLimit+1))
	if err != nil {
		return nil, &ApiError{Code: CodeBadRequest, Status: 400, Message: err.Error()}
	}
	if len(raw) > BodyLimit {
		return nil, errBodyTooLarge
	}
	if mt == "text/plain" {
		return string(raw), nil
	}
	if len(raw) == 0 {
		return nil, errEmptyJSON
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, errInvalidJSON
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errInvalidJSON
	}
	return normaliseNumbers(v), nil
}

// normaliseNumbers turns json.Number into float64 (JS numbers).
func normaliseNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normaliseNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normaliseNumbers(e)
		}
	}
	return v
}

func (s *Server) withBody(h func(http.ResponseWriter, *http.Request, any)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := parseBody(r)
		if err != nil {
			writeError(w, err, s.log)
			return
		}
		h(w, r, body)
	}
}

// obj is `obj(b)` in queue.routes.ts: the body as an object, {} for anything else.
func obj(b any) map[string]any {
	if m, ok := b.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// ---------- response helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // JSON.stringify does not escape <, >, &
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

func writeRawJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
