package risk

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func rulesOf(hits []Hit) []Rule {
	out := []Rule{}
	for _, h := range hits {
		out = append(out, h.Rule)
	}
	return out
}

func sp(s string) *string { return &s }

var t0 = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

func TestSuperhumanCheckout(t *testing.T) {
	for _, c := range []struct {
		name  string
		gap   time.Duration
		fires bool
	}{
		{"200 ms", 200 * time.Millisecond, true},
		{"1 499 ms", 1499 * time.Millisecond, true},
		{"1 500 ms (threshold)", 1500 * time.Millisecond, false},
		{"5 s", 5 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			iat := t0.Add(-c.gap)
			hits := EvaluateCheckout(CheckoutEvent{CreatedAt: t0, AdmissionIssuedAt: &iat}, CheckoutRecent{})
			if c.fires {
				require.Equal(t, []Rule{SuperhumanCheckout}, rulesOf(hits))
				require.Equal(t, 40, hits[0].Score)
				require.Equal(t, c.gap.Milliseconds(), hits[0].Details["gapMs"])
			} else {
				require.Empty(t, hits)
			}
		})
	}
	t.Run("no admission (waiting room OFF) → never", func(t *testing.T) {
		require.Empty(t, EvaluateCheckout(CheckoutEvent{CreatedAt: t0}, CheckoutRecent{}))
	})
}

func TestTypeSweep(t *testing.T) {
	onSale := []string{"a", "b", "c"}
	for _, c := range []struct {
		name   string
		items  []OrderLine
		onSale []string
		fires  bool
	}{
		{"every on-sale type, same qty", []OrderLine{{"a", 1}, {"b", 1}, {"c", 1}}, onSale, true},
		{"order of lines does not matter", []OrderLine{{"c", 2}, {"a", 2}, {"b", 2}}, onSale, true},
		{"one type missing", []OrderLine{{"a", 1}, {"b", 1}}, onSale, false},
		{"different quantities", []OrderLine{{"a", 1}, {"b", 2}, {"c", 1}}, onSale, false},
		{"2 types (threshold)", []OrderLine{{"a", 1}, {"b", 1}}, []string{"a", "b"}, true},
		{"1 type: a normal order", []OrderLine{{"a", 1}}, []string{"a"}, false},
		{"a type not on sale", []OrderLine{{"a", 1}, {"x", 1}}, []string{"a", "b"}, false},
		{"duplicate lines of one type", []OrderLine{{"a", 1}, {"a", 1}}, []string{"a", "b"}, false},
		{"seat order (no items)", nil, onSale, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			hits := EvaluateCheckout(CheckoutEvent{CreatedAt: t0, Items: c.items, OnSaleTypes: c.onSale}, CheckoutRecent{})
			if c.fires {
				require.Equal(t, []Rule{TypeSweep}, rulesOf(hits))
				require.Equal(t, 20, hits[0].Score)
			} else {
				require.Empty(t, hits)
			}
		})
	}
}

func TestIPFanoutOrder(t *testing.T) {
	ev := CheckoutEvent{CreatedAt: t0, IP: sp("1.2.3.4")}
	require.Empty(t, EvaluateCheckout(ev, CheckoutRecent{IPCustomers: 5}), "5 customers: not more than 5")
	hits := EvaluateCheckout(ev, CheckoutRecent{IPCustomers: 6})
	require.Equal(t, []Rule{IPFanoutOrder}, rulesOf(hits))
	require.Equal(t, 30, hits[0].Score)
	require.Equal(t, map[string]any{"ip": "1.2.3.4", "customers": 6, "windowMin": 10}, hits[0].Details)
	require.Empty(t, EvaluateCheckout(CheckoutEvent{CreatedAt: t0}, CheckoutRecent{IPCustomers: 99}), "unknown IP")
}

func TestDeviceFanoutOrder(t *testing.T) {
	ev := CheckoutEvent{CreatedAt: t0, DeviceHash: sp("dev-1")}
	require.Empty(t, EvaluateCheckout(ev, CheckoutRecent{DeviceCustomers: 2}))
	hits := EvaluateCheckout(ev, CheckoutRecent{DeviceCustomers: 3})
	require.Equal(t, []Rule{DeviceFanoutOrder}, rulesOf(hits))
	require.Equal(t, 50, hits[0].Score)
	require.Empty(t, EvaluateCheckout(CheckoutEvent{CreatedAt: t0}, CheckoutRecent{DeviceCustomers: 99}), "no device hash")
}

func TestPaymentFanout(t *testing.T) {
	fp := "NCB/ATM/970419xxxxxx0001"
	require.Empty(t, EvaluatePayment(fp, 3))
	hits := EvaluatePayment(fp, 4)
	require.Equal(t, []Rule{PaymentFanout}, rulesOf(hits))
	require.Equal(t, 50, hits[0].Score)
	// a fingerprint that names a bank / wallet type only is shared by many honest buyers: never counted
	require.Empty(t, EvaluatePayment("NCB/ATM", 100))
	require.Empty(t, EvaluatePayment("momo/qr", 100))
	require.Empty(t, EvaluatePayment("mock", 100))
	require.Empty(t, EvaluatePayment("", 100))
}

func TestPayerSpecific(t *testing.T) {
	require.True(t, PayerSpecific("NCB/ATM/970419xxxxxx0001"))
	require.True(t, PayerSpecific("VCB/CC/4111xxxxxxxx1111"))
	require.False(t, PayerSpecific("NCB/ATM"))
	require.False(t, PayerSpecific("NCB/ATM/"))
	require.False(t, PayerSpecific("NCB/ATM/xxxx"))
	require.False(t, PayerSpecific("momo/qr"))
}

func TestTurnstileHit(t *testing.T) {
	h := TurnstileFailed("invalid", "log")
	require.Equal(t, TurnstileLowScore, h.Rule)
	require.Equal(t, 20, h.Score)
	require.Equal(t, map[string]any{"reason": "invalid", "mode": "log"}, h.Details)
}

func TestScoreAndBlock(t *testing.T) {
	iat := t0.Add(-100 * time.Millisecond)
	// the auto-buy script: superhuman + sweep + turnstile = 80 → blocked at the default threshold
	hits := EvaluateCheckout(CheckoutEvent{CreatedAt: t0, AdmissionIssuedAt: &iat,
		Items: []OrderLine{{"a", 1}, {"b", 1}}, OnSaleTypes: []string{"a", "b"}}, CheckoutRecent{})
	hits = append(hits, TurnstileFailed("missing", "log"))
	require.Equal(t, 80, Total(hits))
	require.True(t, Blocked(80, DefaultBlockScore))
	require.False(t, Blocked(79, DefaultBlockScore))
	require.False(t, Blocked(1000, 0), "threshold 0 = enforcement off")
	require.Equal(t, 0, Total(nil))
}

func TestScoresTable(t *testing.T) {
	require.Equal(t, map[Rule]int{SuperhumanCheckout: 40, TypeSweep: 20, IPFanoutOrder: 30, DeviceFanoutOrder: 50,
		PaymentFanout: 50, TurnstileLowScore: 20}, Scores)
	require.Equal(t, 80, DefaultBlockScore)
}
