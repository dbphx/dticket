package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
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

type MockTurnstileVerifier struct{}

func (MockTurnstileVerifier) Verify(_ context.Context, token string, _ TurnstileAction, _ string) bool {
	return token == "pass"
}

// Check: "pass" passes, anything else fails.
func (MockTurnstileVerifier) Check(_ context.Context, token string, _ TurnstileAction, _ string) TurnstileVerdict {
	if token == "pass" {
		return TurnstilePass
	}
	return TurnstileFail
}

const TurnstileSiteverifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// HTTPDoer is the fetch seam of RealTurnstileVerifier (*http.Client satisfies it).
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type RealTurnstileVerifier struct {
	secret string
	client HTTPDoer
}

func NewRealTurnstileVerifier(secret string, client HTTPDoer) *RealTurnstileVerifier {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &RealTurnstileVerifier{secret: secret, client: client}
}

// Verify fails closed: only a Pass verdict passes.
func (r *RealTurnstileVerifier) Verify(ctx context.Context, token string, action TurnstileAction, ip string) bool {
	return r.Check(ctx, token, action, ip) == TurnstilePass
}

// Check posts the token to siteverify (single use: a token verifies once). The caller bounds the wait with
// ctx.
func (r *RealTurnstileVerifier) Check(ctx context.Context, token string, action TurnstileAction, ip string) TurnstileVerdict {
	if token == "" {
		return TurnstileFail
	}
	form := url.Values{"secret": {r.secret}, "response": {token}, "remoteip": {ip}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TurnstileSiteverifyURL, strings.NewReader(form.Encode()))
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
		Success bool   `json:"success"`
		Action  string `json:"action"`
	}
	if json.NewDecoder(res.Body).Decode(&j) != nil {
		return TurnstileUnavailable
	}
	if j.Success && j.Action == string(action) {
		return TurnstilePass
	}
	return TurnstileFail
}
