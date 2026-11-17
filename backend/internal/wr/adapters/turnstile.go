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
)

type TurnstileVerifier interface {
	// Verify reports whether the bot check passed; an empty token never passes.
	Verify(ctx context.Context, token string, action TurnstileAction, ip string) bool
}

type MockTurnstileVerifier struct{}

func (MockTurnstileVerifier) Verify(_ context.Context, token string, _ TurnstileAction, _ string) bool {
	return token == "pass"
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

func (r *RealTurnstileVerifier) Verify(ctx context.Context, token string, action TurnstileAction, ip string) bool {
	if token == "" {
		return false
	}
	form := url.Values{"secret": {r.secret}, "response": {token}, "remoteip": {ip}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TurnstileSiteverifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := r.client.Do(req)
	if err != nil {
		return false // fail closed
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return false
	}
	var j struct {
		Success bool   `json:"success"`
		Action  string `json:"action"`
	}
	if json.NewDecoder(res.Body).Decode(&j) != nil {
		return false
	}
	return j.Success && j.Action == string(action)
}
