package adapters

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

type TurnstileAction string

const (
	TurnstileJoin   TurnstileAction = "wr-join"
	TurnstileRedeem TurnstileAction = "wr-redeem"
	// TurnstileCheckout: POST /v1/me/orders (07 §8.1).
	TurnstileCheckout TurnstileAction = "checkout"
)

type TurnstileVerifier interface {
	// Verify reports whether the bot check passed; an empty token never passes.
	Verify(ctx context.Context, token string, action TurnstileAction, ip string) bool
}

// TurnstileVerdict is the three-way result of Check.
type TurnstileVerdict int

const (
	// TurnstilePass: siteverify accepted the token for this action.
	TurnstilePass TurnstileVerdict = iota
	// TurnstileFail: a definitive no (empty token, success=false, wrong action).
	TurnstileFail
	// TurnstileUnavailable: siteverify could not answer (network error, timeout, 5xx, 429, internal-error).
	// Nothing a client sends can produce it (GO-API-132 review I1).
	TurnstileUnavailable
	// TurnstileMisconfigured: siteverify refused our secret (invalid-input-secret / missing-input-secret). Only
	// Siteverify returns it; Check reports it as Unavailable. Never a fail-open, never a 403 for everyone.
	TurnstileMisconfigured
)

// TurnstileSiteverifier is the four-way check of the waiting room (Misconfigured apart from Unavailable).
type TurnstileSiteverifier interface {
	Siteverify(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict
}

// TurnstileProber is the waiting room breaker's active probe: is siteverify answering at all?
type TurnstileProber interface {
	Probe(ctx context.Context) bool
}

// TurnstileMisconfiguredTotal counts siteverify answers that refused the secret (metric of the queue / api).
var TurnstileMisconfiguredTotal atomic.Int64

// TurnstileChecker tells a failed token apart from an unreachable siteverify (the checkout answers 403 for
// the first and 503 for the second in enforce mode). Both verifiers implement it.
type TurnstileChecker interface {
	Check(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict
}

// MockTurnstileVerifier (dev / test only) accepts "pass" (load tests, e2e, unit tests) and Cloudflare's dummy
// token, which a browser gets from a test site key (TurnstileDummyToken): a page built with the always-pass test
// site key runs against the mock without a secret.
type MockTurnstileVerifier struct{}

// TurnstileDummyToken is the token every Cloudflare test site key produces (developers.cloudflare.com/turnstile/
// troubleshooting/testing); test secret keys accept only it.
const TurnstileDummyToken = "XXXX.DUMMY.TOKEN.XXXX"

func mockPasses(token string) bool { return token == "pass" || token == TurnstileDummyToken }

func (MockTurnstileVerifier) Verify(_ context.Context, token string, _ TurnstileAction, _ string) bool {
	return mockPasses(token)
}

// Check: "pass" and the dummy token pass, anything else fails.
func (MockTurnstileVerifier) Check(_ context.Context, token string, _ TurnstileAction, _ string) TurnstileVerdict {
	if mockPasses(token) {
		return TurnstilePass
	}
	return TurnstileFail
}

// Siteverify: as Check (the mock never sees an outage).
func (m MockTurnstileVerifier) Siteverify(ctx context.Context, token string, a TurnstileAction, ip string) TurnstileVerdict {
	return m.Check(ctx, token, a, ip)
}

const TurnstileSiteverifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// TurnstileTokenMaxAge: a token is valid 300 s after it was minted (Cloudflare); challenge_ts older than this
// (plus TurnstileClockSkew) is refused even if siteverify still says success.
const (
	TurnstileTokenMaxAge = 300 * time.Second
	TurnstileClockSkew   = 30 * time.Second
)

// Cloudflare's test secret keys (always pass / always fail / token already spent). Their siteverify answers
// carry hostname "example.com" and no action, so a verifier with TestSecretsOK skips the action, hostname and
// freshness checks for them; production refuses them (adapters.New).
var turnstileTestSecrets = map[string]bool{
	"1x0000000000000000000000000000000AA": true,
	"2x0000000000000000000000000000000AA": true,
	"3x0000000000000000000000000000000AA": true,
}

// IsTurnstileTestSecret reports whether secret is one of Cloudflare's documented test secret keys.
func IsTurnstileTestSecret(secret string) bool { return turnstileTestSecrets[secret] }

// TurnstileOptions are the waiting room's extra siteverify checks (the checkout's verifier runs without them).
type TurnstileOptions struct {
	// Hostnames: the answer's hostname must be one of these (case-insensitive); empty = not checked.
	Hostnames []string
	// MaxAge: challenge_ts must be at most this old (plus TurnstileClockSkew); 0 = not checked.
	MaxAge time.Duration
	// URL of siteverify; empty = TurnstileSiteverifyURL (tests point it at a fake server).
	URL string
	// TestSecretsOK: a Cloudflare test secret skips the action / hostname / freshness checks (dev only).
	TestSecretsOK bool
	// Now is the clock of the freshness check (tests); nil = time.Now.
	Now func() time.Time
}

// HTTPDoer is the fetch seam of RealTurnstileVerifier (*http.Client satisfies it).
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type RealTurnstileVerifier struct {
	secret string
	client HTTPDoer
	opts   TurnstileOptions
}

// NewRealTurnstileVerifier checks success and action only (the checkout's verifier, 07 §8.1).
func NewRealTurnstileVerifier(secret string, client HTTPDoer) *RealTurnstileVerifier {
	return NewRealTurnstileVerifierWith(secret, client, TurnstileOptions{})
}

// NewRealTurnstileVerifierWith also checks what opts names (the waiting room: hostname allow-list, freshness).
// NewTurnstileTransport is the verifier's own connection pool (review I1): a join flood reuses kept-alive TLS
// connections to challenges.cloudflare.com (and resumes TLS sessions) instead of paying a handshake per join
// and running into the 2 s bound.
func NewTurnstileTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   2 * time.Second,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, ClientSessionCache: tls.NewLRUClientSessionCache(256)},
	}
}

func NewRealTurnstileVerifierWith(secret string, client HTTPDoer, opts TurnstileOptions) *RealTurnstileVerifier {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, Transport: NewTurnstileTransport()}
	}
	if opts.URL == "" {
		opts.URL = TurnstileSiteverifyURL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	hs := make([]string, 0, len(opts.Hostnames))
	for _, h := range opts.Hostnames {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hs = append(hs, h)
		}
	}
	opts.Hostnames = hs
	return &RealTurnstileVerifier{secret: secret, client: client, opts: opts}
}

// Verify fails closed: only a Pass verdict passes.
func (r *RealTurnstileVerifier) Verify(ctx context.Context, token string, action TurnstileAction, ip string) bool {
	return r.Check(ctx, token, action, ip) == TurnstilePass
}

// maxTokenLen: siteverify refuses longer responses (Cloudflare: 2048 characters); not worth a round trip.
const maxTokenLen = 2048

// TurnstileProbeToken is the fixed response of the breaker's probe: siteverify answers it 200 success:false.
const TurnstileProbeToken = "dticket.breaker.probe"

// Check is Siteverify with Misconfigured reported as Unavailable (the checkout: 503 in enforce mode, 07 §8.1).
func (r *RealTurnstileVerifier) Check(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict {
	if v := r.Siteverify(ctx, token, action, ip); v != TurnstileMisconfigured {
		return v
	}
	return TurnstileUnavailable
}

// Siteverify posts the token with secret, response, remoteip and an idempotency_key (single use: a reused or
// expired token answers success:false timeout-or-duplicate → Fail). Pass needs success, the expected action and,
// when configured, an allowed hostname and a fresh challenge_ts. The body is read whatever the status (review I1):
//   - 5xx, 429, a network error or the caller's deadline → Unavailable (Cloudflare's side, never the client's);
//   - invalid-input-secret / missing-input-secret → Misconfigured;
//   - any other 4xx, an unreadable 2xx body, success:false (except internal-error alone) → Fail.
func (r *RealTurnstileVerifier) Siteverify(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict {
	if token == "" || len(token) > maxTokenLen {
		return TurnstileFail
	}
	j, status, err := r.post(ctx, token, ip)
	if err != nil {
		return TurnstileUnavailable
	}
	if status >= 500 || status == http.StatusTooManyRequests {
		return TurnstileUnavailable
	}
	if j == nil {
		return TurnstileFail // a non-5xx answer that is not siteverify JSON
	}
	if slices.Contains(j.ErrorCodes, "invalid-input-secret") || slices.Contains(j.ErrorCodes, "missing-input-secret") {
		TurnstileMisconfiguredTotal.Add(1)
		return TurnstileMisconfigured
	}
	if status < 200 || status > 299 {
		return TurnstileFail
	}
	if !j.Success {
		// internal-error alone: Cloudflare could not judge the token (its own fault, not the buyer's)
		if len(j.ErrorCodes) == 1 && j.ErrorCodes[0] == "internal-error" {
			return TurnstileUnavailable
		}
		return TurnstileFail
	}
	if r.opts.TestSecretsOK && IsTurnstileTestSecret(r.secret) {
		return TurnstilePass // a test secret's answer has no action and hostname example.com
	}
	if j.Action != string(action) || !r.hostAllowed(j.Hostname) || !r.fresh(j.ChallengeTS) {
		return TurnstileFail
	}
	return TurnstilePass
}

// Probe asks siteverify about TurnstileProbeToken: any 2xx / 4xx JSON answer (success:false included) means
// Cloudflare answers; a network error, a timeout, 5xx or 429 means it does not.
func (r *RealTurnstileVerifier) Probe(ctx context.Context) bool {
	j, status, err := r.post(ctx, TurnstileProbeToken, "")
	if err != nil || status >= 500 || status == http.StatusTooManyRequests || j == nil {
		return false
	}
	if slices.Contains(j.ErrorCodes, "invalid-input-secret") || slices.Contains(j.ErrorCodes, "missing-input-secret") {
		TurnstileMisconfiguredTotal.Add(1)
	}
	return true
}

type siteverifyAnswer struct {
	Success     bool     `json:"success"`
	Action      string   `json:"action"`
	Hostname    string   `json:"hostname"`
	ChallengeTS string   `json:"challenge_ts"`
	ErrorCodes  []string `json:"error-codes"`
}

// post: the answer (nil when the body is not siteverify JSON) and the status; err only when no answer came.
func (r *RealTurnstileVerifier) post(ctx context.Context, token, ip string) (*siteverifyAnswer, int, error) {
	form := url.Values{"secret": {r.secret}, "response": {token}, "idempotency_key": {uuid.NewString()}}
	if ip != "" {
		form.Set("remoteip", ip)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.urlOrDefault(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := r.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, err // cut off mid-body by the deadline: no answer
		}
		return nil, res.StatusCode, nil
	}
	var j siteverifyAnswer
	if json.Unmarshal(body, &j) != nil {
		return nil, res.StatusCode, nil
	}
	return &j, res.StatusCode, nil
}

func (r *RealTurnstileVerifier) urlOrDefault() string {
	if r.opts.URL == "" {
		return TurnstileSiteverifyURL
	}
	return r.opts.URL
}

func (r *RealTurnstileVerifier) hostAllowed(h string) bool {
	if len(r.opts.Hostnames) == 0 {
		return true
	}
	h = strings.ToLower(h)
	for _, ok := range r.opts.Hostnames {
		if h == ok {
			return true
		}
	}
	return false
}

// fresh: challenge_ts (ISO 8601) no older than MaxAge (+ skew) and not from the future (beyond the skew).
func (r *RealTurnstileVerifier) fresh(ts string) bool {
	if r.opts.MaxAge <= 0 {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return false
	}
	now := time.Now
	if r.opts.Now != nil {
		now = r.opts.Now
	}
	age := now().Sub(t)
	return age <= r.opts.MaxAge+TurnstileClockSkew && age >= -TurnstileClockSkew
}
