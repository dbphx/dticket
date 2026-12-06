package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Mock is the dev / test gateway (02 §8.1 FakeProvider). Its pay page (GET /v1/payments/mock/pay) posts a
// form to its IPN signed with HMAC-SHA256(MOCK_SECRET, "ref|outcome|amount|txn"). Query answers what SetResult
// recorded for the reference (in memory; PENDING otherwise): a signed callback does not change it, like a real
// gateway whose state is not ours to write. Refunds succeed. The api
// refuses it outside APP_ENV=development|test (api.LoadConfig) and serves its page only when it is enabled.
type Mock struct {
	secret []byte
	base   string

	mu      sync.Mutex
	results map[string]VerifiedResult
	refunds map[string]RefundResult
}

func NewMock(secret, publicBaseURL string) *Mock {
	return &Mock{secret: []byte(secret), base: strings.TrimRight(publicBaseURL, "/"),
		results: map[string]VerifiedResult{}, refunds: map[string]RefundResult{}}
}

func (m *Mock) Method() Method { return MethodMock }

func (m *Mock) mac(ref string, o Outcome, amount int64, txn string) string {
	h := hmac.New(sha256.New, m.secret)
	h.Write([]byte(ref + "|" + string(o) + "|" + strconv.FormatInt(amount, 10) + "|" + txn))
	return hex.EncodeToString(h.Sum(nil))
}

// SignForm is the signed IPN form for one button of the pay page (and for tests).
func (m *Mock) SignForm(ref string, o Outcome, amount int64, txn string) url.Values {
	return url.Values{"ref": {ref}, "outcome": {string(o)}, "amount": {strconv.FormatInt(amount, 10)}, "txn": {txn},
		"sig": {m.mac(ref, o, amount, txn)}}
}

// SetResult makes Query answer r for its reference (the gateway "knows" a payment no IPN reported).
func (m *Mock) SetResult(r VerifiedResult) {
	r.Provider = MethodMock
	m.mu.Lock()
	m.results[r.ProviderRef] = r
	m.mu.Unlock()
}

func (m *Mock) CreatePayment(_ context.Context, a Attempt) (string, error) {
	// the pay page is the buyer's browser page on our side: it follows the buyer's origin like a return URL
	return returnBase(a, m.base) + "/v1/payments/mock/pay?ref=" + url.QueryEscape(a.ProviderRef), nil
}

func (m *Mock) VerifyCallback(q url.Values) (VerifiedResult, error) {
	o := Outcome(q.Get("outcome"))
	amount, err := strconv.ParseInt(q.Get("amount"), 10, 64)
	if err != nil || (o != OutcomeSuccess && o != OutcomeFailed && o != OutcomePending) {
		return VerifiedResult{}, ErrBadSignature
	}
	if !verifyHex(q.Get("sig"), m.mac(q.Get("ref"), o, amount, q.Get("txn"))) {
		return VerifiedResult{}, ErrBadSignature
	}
	return VerifiedResult{Provider: MethodMock, ProviderRef: q.Get("ref"), ProviderTxnID: q.Get("txn"), Outcome: o,
		Amount: amount, ResultCode: string(o), PayerFingerprint: "mock", Raw: flatten(q)}, nil
}

func (m *Mock) IPNResponse(res ApplyOutcome, err error) (int, []byte) {
	switch {
	case errors.Is(err, ErrBadSignature):
		return http.StatusBadRequest, []byte(`{"result":"INVALID_SIGNATURE"}`)
	case err != nil:
		return http.StatusInternalServerError, []byte(`{"result":"ERROR"}`)
	}
	b, _ := json.Marshal(map[string]string{"result": string(res)})
	return http.StatusOK, b
}

// mockNotPaidCodes: the mock's pending ResultCode (its callback and an unknown reference's query) means
// nothing was paid (R2 exemption, notPaidPendingKeys); a test can SetResult another pending code.
var mockNotPaidCodes = []string{string(OutcomePending)}

func (m *Mock) Query(_ context.Context, a Attempt) (VerifiedResult, error) {
	m.mu.Lock()
	r, ok := m.results[a.ProviderRef]
	m.mu.Unlock()
	if !ok {
		return VerifiedResult{Provider: MethodMock, ProviderRef: a.ProviderRef, Outcome: OutcomePending, ResultCode: string(OutcomePending),
			Source: SourceQuery}, nil
	}
	if r.Amount == 0 {
		r.Amount = a.Amount
	}
	r.Source = SourceQuery
	return r, nil
}

func (m *Mock) Refund(_ context.Context, rq RefundReq) (RefundResult, error) {
	if rq.Amount <= 0 {
		return RefundResult{Status: RefundFailed, Permanent: true}, fmt.Errorf("mock refund: amount %d", rq.Amount)
	}
	// One line per gateway call: with N replicas the mock's state is per replica, so this log is the only way to
	// count how often a refund reached the "gateway" (e2e/scale/README.md).
	slog.Info("mock refund call", "refundRef", rq.RefundRef, "amount", rq.Amount)
	r := RefundResult{Status: RefundSucceeded, ProviderRefundTxnID: "MOCKRF-" + rq.RefundRef, ResultCode: "0"}
	m.mu.Lock()
	m.refunds[rq.RefundRef] = r
	m.mu.Unlock()
	return r, nil
}

func (m *Mock) QueryRefund(_ context.Context, rq RefundReq) (RefundResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.refunds[rq.RefundRef]; ok {
		return r, nil
	}
	return RefundResult{Status: RefundNotFound}, nil
}
