package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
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
	// TurnstileUnavailable: siteverify could not answer (network error, timeout, non-2xx, unreadable body).
	TurnstileUnavailable
)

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
func NewRealTurnstileVerifierWith(secret string, client HTTPDoer, opts TurnstileOptions) *RealTurnstileVerifier {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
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

// Check posts the token to siteverify with secret, response, remoteip and an idempotency_key (single use: a
// token verifies once; a reused or expired one answers success=false timeout-or-duplicate → Fail). Pass needs
// success, the expected action and, when configured, an allowed hostname and a fresh challenge_ts. The caller
// bounds the wait with ctx; no answer in time is Unavailable, never Fail.
func (r *RealTurnstileVerifier) Check(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict {
	if token == "" || len(token) > maxTokenLen {
		return TurnstileFail
	}
	form := url.Values{"secret": {r.secret}, "response": {token}, "idempotency_key": {uuid.NewString()}}
	if ip != "" {
		form.Set("remoteip", ip)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.urlOrDefault(), strings.NewReader(form.Encode()))
	if err != nil {
		return TurnstileUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := r.client.Do(req)
	if err != nil {
		return TurnstileUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return TurnstileUnavailable
	}
	var j struct {
		Success     bool     `json:"success"`
		Action      string   `json:"action"`
		Hostname    string   `json:"hostname"`
		ChallengeTS string   `json:"challenge_ts"`
		ErrorCodes  []string `json:"error-codes"`
	}
	if json.NewDecoder(res.Body).Decode(&j) != nil {
		return TurnstileUnavailable
	}
	if !j.Success {
		// internal-error: Cloudflare could not judge the token (its own fault, not the buyer's)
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
