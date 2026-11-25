package orders

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/require"
)

func lines(prices ...int64) []PriceLine {
	out := make([]PriceLine, len(prices))
	for i, p := range prices {
		out[i] = PriceLine{Key: string(rune('a' + i)), TicketTypeID: "tt", UnitPrice: p}
	}
	return out
}

func TestPct(t *testing.T) {
	require.Equal(t, int64(0), pct(0, 250))
	require.Equal(t, int64(1), pct(1, 5000)) // 0.5 rounds half up
	require.Equal(t, int64(0), pct(1, 4999)) // 0.4999 rounds down
	require.Equal(t, int64(25_000), pct(1_000_000, 250))
	require.Equal(t, int64(12_346), pct(1_234_567, 100)) // 12345.67
}

func TestPriceOrderTable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lines  []PriceLine
		method string
		cfg    FeeConfig
		want   Pricing
	}{
		{name: "no fee config: total = subtotal", lines: lines(500_000, 500_000),
			want: Pricing{Subtotal: 1_000_000, Total: 1_000_000}},
		{name: "method not chosen: no payment fee", lines: lines(1_000_000),
			cfg:  FeeConfig{FeeBps: 200, FeeFixed: 1_000, PassToCustomer: true},
			want: Pricing{Subtotal: 1_000_000, Total: 1_000_000}},
		{name: "passed payment fee", lines: lines(1_000_000), method: "VNPAY_QR",
			cfg:  FeeConfig{FeeBps: 200, FeeFixed: 1_000, PassToCustomer: true},
			want: Pricing{Subtotal: 1_000_000, PaymentFee: 21_000, ProviderFeeEstimate: 21_000, Total: 1_021_000}},
		{name: "absorbed payment fee", lines: lines(1_000_000), method: "VNPAY_QR",
			cfg:  FeeConfig{FeeBps: 200, FeeFixed: 1_000},
			want: Pricing{Subtotal: 1_000_000, ProviderFeeEstimate: 21_000, Total: 1_000_000}},
		{name: "per-ticket service fee skips free tickets", lines: lines(0, 300_000),
			cfg:  FeeConfig{ServiceFee: &ServiceFee{Type: ServiceFeePerTicket, Value: 10_000}},
			want: Pricing{Subtotal: 300_000, ServiceFee: 10_000, Total: 310_000}},
		{name: "percent service fee with cap", lines: lines(1_000_000, 100_000),
			cfg:  FeeConfig{ServiceFee: &ServiceFee{Type: ServiceFeePercent, Bps: 500, MaxPerTicket: 20_000}},
			want: Pricing{Subtotal: 1_100_000, ServiceFee: 25_000, Total: 1_125_000}},
		{name: "free order: no provider fee", lines: lines(0), method: "VNPAY_QR",
			cfg:  FeeConfig{FeeBps: 200, FeeFixed: 1_000, PassToCustomer: true},
			want: Pricing{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PriceOrder(tc.lines, tc.method, tc.cfg)
			require.Equal(t, RulesVersion, got.RulesVersion)
			require.Len(t, got.Items, len(tc.lines))
			got.Items, got.RulesVersion = nil, ""
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMoneyJSON(t *testing.T) {
	b, err := json.Marshal(struct{ M Money }{1_500_000})
	require.NoError(t, err)
	require.JSONEq(t, `{"M":"1500000"}`, string(b))
	var v struct{ M Money }
	require.NoError(t, json.Unmarshal([]byte(`{"M":"42"}`), &v))
	require.Equal(t, Money(42), v.M)
}

// pricingInput is a random PriceOrder input for testing/quick (02 §11.2 generator, promotions out of scope).
type pricingInput struct {
	Lines  []PriceLine
	Method string
	Cfg    FeeConfig
}

func (pricingInput) Generate(r *rand.Rand, _ int) reflect.Value {
	n := 1 + r.Intn(10)
	in := pricingInput{Lines: make([]PriceLine, n)}
	for i := range in.Lines {
		p := r.Int63n(50_000_001)
		if r.Intn(2) == 0 {
			p -= p % 1000
		}
		if r.Intn(10) == 0 {
			p = 0
		}
		in.Lines[i] = PriceLine{Key: string(rune('a' + i)), TicketTypeID: "tt", UnitPrice: p}
	}
	if r.Intn(2) == 0 {
		in.Method = "VNPAY_QR"
	}
	in.Cfg = FeeConfig{FeeBps: r.Intn(501), FeeFixed: r.Int63n(10_001), PassToCustomer: r.Intn(2) == 0}
	switch r.Intn(3) {
	case 1:
		in.Cfg.ServiceFee = &ServiceFee{Type: ServiceFeePerTicket, Value: r.Int63n(50_001)}
	case 2:
		sf := &ServiceFee{Type: ServiceFeePercent, Bps: []int{1, 9999, 10000, r.Intn(10001)}[r.Intn(4)]}
		if r.Intn(2) == 0 {
			sf.MaxPerTicket = r.Int63n(100_001)
		}
		in.Cfg.ServiceFee = sf
	}
	return reflect.ValueOf(in)
}

func TestPriceOrderProperties(t *testing.T) {
	prop := func(in pricingInput) bool {
		p := PriceOrder(in.Lines, in.Method, in.Cfg)
		var sub, disc, fee int64
		for i, it := range p.Items {
			if it.Key != in.Lines[i].Key || it.UnitPrice != in.Lines[i].UnitPrice || it.Discount != 0 || it.ServiceFee < 0 {
				return false
			}
			if in.Cfg.ServiceFee != nil && in.Cfg.ServiceFee.Type == ServiceFeePerTicket && it.UnitPrice == 0 && it.ServiceFee != 0 {
				return false
			}
			sub += it.UnitPrice
			disc += it.Discount
			fee += it.ServiceFee
		}
		for _, v := range []int64{p.Subtotal, p.Discount, p.ServiceFee, p.PaymentFee, p.Total, p.ProviderFeeEstimate} {
			if v < 0 {
				return false
			}
		}
		if p.Subtotal != sub || p.Discount != disc || p.ServiceFee != fee {
			return false
		}
		if p.Total != p.Subtotal-p.Discount+p.ServiceFee+p.PaymentFee {
			return false
		}
		if (in.Method == "" || !in.Cfg.PassToCustomer) && p.PaymentFee != 0 {
			return false
		}
		// deterministic, and independent of the line order for the totals
		rev := make([]PriceLine, len(in.Lines))
		for i, l := range in.Lines {
			rev[len(in.Lines)-1-i] = l
		}
		q := PriceOrder(rev, in.Method, in.Cfg)
		return q.Total == p.Total && q.ServiceFee == p.ServiceFee && reflect.DeepEqual(PriceOrder(in.Lines, in.Method, in.Cfg), p)
	}
	require.NoError(t, quick.Check(prop, &quick.Config{MaxCount: 2000}))
}
