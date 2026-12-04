// Package identity is the buyer identity module of the api (spec 04 §4): OTP login (email / SMS),
// sessions with rotating refresh tokens, the access-token JWKS, and dev-only endpoints (IDENTITY_DEV=1).
package identity

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/proxyaddr"
)

// RefreshCookie is the buyer refresh-token cookie (Path=/v1/auth, HttpOnly, SameSite=Strict, Secure).
const (
	RefreshCookie     = "dt_rt"
	refreshCookiePath = "/v1/auth"
	maxBody           = 16 << 10
)

// Options wire the module.
type Options struct {
	Pool   *pgxpool.Pool
	Redis  *redis.Client
	Log    *slog.Logger
	Signer *Signer
	// Pepper is OTP_PEPPER: the HMAC key of code and destination hashes.
	Pepper string
	// Dev mounts /dev/token, /dev/otp/last and /dev/login (IDENTITY_DEV=1; config refuses it outside dev).
	Dev bool
	// CookieInsecure drops Secure from dt_rt (COOKIE_INSECURE=1, dev over plain http).
	CookieInsecure bool
	// OtpMode is OTP_MODE. Only "log" prints the code (config accepts it only in a dev env); any other
	// value logs the issue without the code.
	OtpMode string
	// TrustProxy picks the client IP for per-IP limits (TRUST_PROXY_HOPS / _CIDRS; zero = the socket).
	TrustProxy proxyaddr.TrustProxy
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Module is the identity api.Module.
type Module struct {
	pool     *pgxpool.Pool
	rdb      *redis.Client
	log      *slog.Logger
	signer   *Signer
	pepper   []byte
	dev      bool
	insecure bool
	otpMode  string
	tp       proxyaddr.TrustProxy
	now      func() time.Time
	lim      *limiter
	auth     func(http.Handler) http.Handler // BuyerAuth for /v1/me (WithAuth)
}

var _ api.Module = (*Module)(nil)

func New(o Options) *Module {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	dummyHash() // eager (once per process): the first unknown-username login costs one verify, not a hash + a verify
	return &Module{pool: o.Pool, rdb: o.Redis, log: o.Log, signer: o.Signer, pepper: []byte(o.Pepper),
		dev: o.Dev, insecure: o.CookieInsecure, otpMode: o.OtpMode, tp: o.TrustProxy, now: o.Now, lim: &limiter{rdb: o.Redis}}
}

// Keys is the in-process key lookup for api.BuyerAuthOptions.Keys.
func (m *Module) Keys(kid string) (ed25519.PublicKey, error) { return m.signer.PublicKey(kid) }

func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/auth/.well-known/jwks.json", m.jwks)
	// cookie-bearing POSTs: same-site JSON only (login CSRF, I3)
	r.With(sameSiteJSON).Post("/v1/auth/otp/request", m.otpRequest)
	r.With(sameSiteJSON).Post("/v1/auth/otp/verify", m.otpVerify)
	r.With(sameSiteJSON).Post("/v1/auth/password/login", m.passwordLogin)
	r.With(sameSiteJSON).Post("/v1/auth/refresh", m.refresh)
	r.With(sameSiteJSON).Post("/v1/auth/logout", m.logout)
	m.mountMe(r)
	if m.dev {
		m.mountDev(r)
	}
}

func (m *Module) jwks(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=60")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(m.signer.JWKS())
}

func (m *Module) otpRequest(w http.ResponseWriter, r *http.Request) {
	var in OtpRequest
	if !decode(w, r, &in) {
		return
	}
	auditlog.With(r.Context(), auditlog.KeySubject, in.Destination) // hashed by the audit log, never stored raw
	out, err := m.RequestOtp(r.Context(), in, m.clientIP(r), r.UserAgent())
	if err != nil {
		m.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *Module) otpVerify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ChallengeID string `json:"challengeId"`
		Code        string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.ChallengeID == "" || in.Code == "" {
		m.fail(w, r, validation("code", "challengeId and code are required"))
		return
	}
	res, err := m.VerifyOtp(r.Context(), in.ChallengeID, in.Code, m.clientIP(r), r.UserAgent())
	if err != nil {
		m.fail(w, r, err)
		return
	}
	auditlog.With(r.Context(), auditlog.KeyCustomerID, res.Customer.ID)
	m.setRefreshCookie(w, res)
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) passwordLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	auditlog.With(r.Context(), auditlog.KeySubject, in.Username) // hashed by the audit log, never stored raw
	res, err := m.PasswordLogin(r.Context(), in.Username, in.Password, m.clientIP(r), r.UserAgent())
	if err != nil {
		m.fail(w, r, err)
		return
	}
	auditlog.With(r.Context(), auditlog.KeyCustomerID, res.Customer.ID)
	m.setRefreshCookie(w, res)
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) refresh(w http.ResponseWriter, r *http.Request) {
	res, err := m.Refresh(r.Context(), refreshToken(r), m.clientIP(r), r.UserAgent())
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Code == errRefreshInvalid.Code {
			m.clearRefreshCookie(w)
		}
		m.fail(w, r, err)
		return
	}
	auditlog.With(r.Context(), auditlog.KeyCustomerID, res.Customer.ID)
	m.setRefreshCookie(w, res)
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) logout(w http.ResponseWriter, r *http.Request) {
	var in struct {
		All bool `json:"all"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	if err := m.Logout(r.Context(), refreshToken(r), in.All); err != nil {
		m.fail(w, r, err)
		return
	}
	m.clearRefreshCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func refreshToken(r *http.Request) string {
	c, err := r.Cookie(RefreshCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func (m *Module) setRefreshCookie(w http.ResponseWriter, res LoginResult) {
	if res.refreshToken == "" {
		return
	}
	maxAge := int((res.refreshUntil.Sub(m.now()) + time.Second/2) / time.Second) // round: no 2591999 from sub-ms skew
	http.SetCookie(w, &http.Cookie{Name: RefreshCookie, Value: res.refreshToken, Path: refreshCookiePath, MaxAge: maxAge,
		HttpOnly: true, Secure: !m.insecure, SameSite: http.SameSiteStrictMode})
}

func (m *Module) clearRefreshCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: RefreshCookie, Value: "", Path: refreshCookiePath, MaxAge: -1,
		HttpOnly: true, Secure: !m.insecure, SameSite: http.SameSiteStrictMode})
}

// fail renders an apiError; a Redis failure is 503 SERVICE_UNAVAILABLE (I4), as is a Postgres overload or
// failover error (pgerr.Unavailable) while the client is connected; anything else is logged and answered 500 INTERNAL.
func (m *Module) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		if ae.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(retrySeconds(ae.RetryAfter), 10))
		}
		var details any
		if ae.Details != nil {
			details = ae.Details
		}
		api.RenderError(w, ae.Status, ae.Code, ae.Message, details)
		if ae.Status == http.StatusTooManyRequests { // a sign-in / OTP / password limit: an abuse signal (memory only)
			auditlog.Limit(r.Context(), "identity.rate_limit", "REFUSED", ae.Code, nil)
		}
		return
	}
	if isRedisDown(err) {
		m.log.Warn("identity: redis unavailable", "path", r.URL.Path, "err", err.Error())
		m.fail(w, r, errUnavailable)
		return
	}
	if r.Context().Err() == nil && pgerr.Unavailable(err) {
		// overload or failover of Postgres (deadline, pooler queue timeout, connect error, 08 / 53300 / 57P0x)
		m.log.Warn("identity: database unavailable", "path", r.URL.Path, "err", err.Error())
		api.RenderUnavailable(w)
		return
	}
	m.log.Error("identity request failed", "path", r.URL.Path, "err", err.Error())
	api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
}

// decode reads a JSON body (at most 16 KiB); on failure it answers 400 VALIDATION_FAILED.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid JSON body.", nil)
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// clientIP is the client address behind the trusted proxies (proxyaddr, the queue's TRUST_PROXY_HOPS
// semantics: X-Forwarded-For walked back from the socket while the hop is trusted).
func (m *Module) clientIP(r *http.Request) string { return m.tp.RequestIP(r) }
