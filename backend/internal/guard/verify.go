package guard

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/dticket/backend/internal/platform/jwks"
	"github.com/dticket/backend/internal/wr/core"
)

const (
	AdmissionIssuer   = "dticket-wr"
	AdmissionAudience = "dticket-api"
	AdmissionHeader   = "X-Admission-Token"
	AdmissionCookie   = "dt_wr"
)

// clockTolerance on exp / nbf (jose clockTolerance 5).
const clockTolerance = 5 * time.Second

// VerifiedAdmission holds the claims the guard uses.
type VerifiedAdmission struct {
	// Qid is the queue the admission was minted in (claim qid; "main" when absent: admissions minted before
	// per-event queues).
	Qid string
	Sub string
	Jti string
	Ep  int64
	Seq *int64
	Exp int64
	// IssuedAt is the iatMs claim (Unix ms, minted by the queue), else iat (fractional seconds kept); zero
	// when neither. The checkout rules time the order against it (risk SUPERHUMAN_CHECKOUT).
	IssuedAt time.Time
}

// ExtractToken: §7.9 step 2: X-Admission-Token first, then the dt_wr cookie ("" = none).
func ExtractToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get(AdmissionHeader)); h != "" {
		return h
	}
	c, err := r.Cookie(AdmissionCookie)
	if err != nil {
		return ""
	}
	v := c.Value
	if d, err := url.PathUnescape(v); err == nil { // decodeURIComponent; keep raw on error
		v = d
	}
	return strings.TrimSpace(v)
}

type VerifierOptions struct {
	// JwksURL: the queue's GET /wr/v1/.well-known/jwks.json.
	JwksURL string
	Now     func() time.Time
	// MaxAge of the JWKS cache (default 10 min, §5.2).
	MaxAge time.Duration
	// FetchTimeout of one JWKS fetch (default 500 ms).
	FetchTimeout time.Duration
	HTTPClient   *http.Client
	Log          *slog.Logger
}

// Verifier: §7.9 step 3, signature and registered claims; ep / sub against the session / customer are the
// guard's job. The JWKS (package jwks) keeps the last set fetched successfully; when a refetch fails for an
// infrastructure reason (queue down, timeout, non-200) that last good set keeps verifying, so a stale cache
// never turns into an outage. Real signature or claim failures stay INVALID. With no last good set an
// infrastructure failure is a transient 503 INVENTORY_BUSY. Token errors never count as JWKS failures (M3).
type Verifier struct {
	set *jwks.Set
	now func() time.Time
	log *slog.Logger
}

func NewVerifier(o VerifierOptions) *Verifier {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = 500 * time.Millisecond
	}
	set := jwks.New(o.JwksURL, jwks.Options{FetchTimeout: o.FetchTimeout, MaxAge: o.MaxAge, HTTPClient: o.HTTPClient, Now: o.Now})
	return &Verifier{set: set, now: o.Now, log: logOrDiscard(o.Log)}
}

type outcome int

const (
	outOK outcome = iota
	outExpired
	outInvalid
	outInfra // the JWKS fetch failed and no key could be found
	outNoKey // no key for the kid, no fetch failure
)

var errNoKey = errors.New("no matching key")

// attempt verifies token with keys from lookup.
func (v *Verifier) attempt(token string, lookup func(kid string) (ed25519.PublicKey, error)) (jwt.MapClaims, outcome, error) {
	claims := jwt.MapClaims{}
	var infra error
	var noKey bool
	_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		// jose rejects a crit extension it does not know; this verifier knows none
		if _, ok := t.Header["crit"]; ok {
			return nil, errors.New("unsupported crit header")
		}
		kid, _ := t.Header["kid"].(string)
		k, err := lookup(kid)
		if k == nil {
			if err != nil {
				infra = err
				return nil, err
			}
			noKey = true
			return nil, errNoKey
		}
		if err != nil {
			// a refresh failed but the last good set still has the kid
			v.log.Warn("admission guard: JWKS refresh failed, verifying with the last good set", "err", err.Error())
		}
		return k, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(AdmissionIssuer), jwt.WithAudience(AdmissionAudience),
		jwt.WithLeeway(clockTolerance), jwt.WithTimeFunc(v.now), jwt.WithExpirationRequired())
	switch {
	case err == nil:
		return claims, outOK, nil
	case infra != nil:
		return nil, outInfra, infra
	case noKey:
		return nil, outNoKey, err
	case errors.Is(err, jwt.ErrTokenExpired) && !errors.Is(err, jwt.ErrTokenInvalidIssuer) &&
		!errors.Is(err, jwt.ErrTokenInvalidAudience) && !errors.Is(err, jwt.ErrTokenNotValidYet):
		return nil, outExpired, err
	}
	return nil, outInvalid, err
}

// Verify returns the admission or a *core.WrError: ADMISSION_EXPIRED, ADMISSION_INVALID, or
// INVENTORY_BUSY (JWKS unavailable and no last good set).
func (v *Verifier) Verify(_ context.Context, token string) (VerifiedAdmission, error) {
	// TS viaLocal: a refetch failed recently, so Key serves the last good set without fetching
	viaLocal := v.set.HasKeys() && v.set.BackingOff()
	claims, out, err := v.attempt(token, v.set.Key)
	if out == outNoKey && viaLocal {
		// M3: the last good set may predate a key rotation: an unknown kid gets one try against the remote set
		claims, out, err = v.attempt(token, v.set.RetryKey)
		if out == outInfra {
			v.log.Warn("admission guard: JWKS refetch for an unknown kid failed", "err", err.Error())
			return VerifiedAdmission{}, busy()
		}
	}
	switch out {
	case outExpired:
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionExpired, nil)
	case outInvalid, outNoKey:
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionInvalid, nil)
	case outInfra:
		v.log.Warn("admission guard: JWKS / verification infrastructure failure", "err", err.Error())
		if !v.set.HasKeys() {
			return VerifiedAdmission{}, busy()
		}
		// the last good set does not have the kid (TS: retried against it → no matching key)
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionInvalid, nil)
	}
	return admissionOf(claims)
}

func admissionOf(c jwt.MapClaims) (VerifiedAdmission, error) {
	invalid := core.NewWrError(core.ErrAdmissionInvalid, nil)
	sub, _ := c["sub"].(string)
	jti, _ := c["jti"].(string)
	ep, okEp := c["ep"].(float64)
	exp, okExp := c["exp"].(float64)
	if sub == "" || jti == "" || !okEp || ep != math.Trunc(ep) || math.IsInf(ep, 0) || !okExp {
		return VerifiedAdmission{}, invalid
	}
	qid := core.MainQid
	if q, present := c["qid"]; present {
		s, ok := q.(string)
		if !ok || !core.ValidQid(s) {
			return VerifiedAdmission{}, invalid
		}
		qid = s
	}
	a := VerifiedAdmission{Qid: qid, Sub: sub, Jti: jti, Ep: int64(ep), Exp: int64(exp)}
	if s, ok := c["seq"].(float64); ok {
		n := int64(s)
		a.Seq = &n
	}
	if ms, ok := c["iatMs"].(float64); ok && !math.IsInf(ms, 0) && !math.IsNaN(ms) && ms > 0 {
		a.IssuedAt = time.UnixMilli(int64(ms))
	} else if iat, ok := c["iat"].(float64); ok && !math.IsInf(iat, 0) && !math.IsNaN(iat) && iat > 0 {
		a.IssuedAt = time.UnixMilli(int64(math.Round(iat * 1000)))
	}
	return a, nil
}

// encodeURIComponent is JS encodeURIComponent: everything but A-Z a-z 0-9 - _ . ! ~ * ' ( ) is %XX (UTF-8).
func encodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
