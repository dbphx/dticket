package orders

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Money is an amount in VND: int64 in Go, a JSON string of digits on the wire (01 §3.2, 02 §9).
type Money int64

func (m Money) MarshalJSON() ([]byte, error) {
	return []byte(`"` + strconv.FormatInt(int64(m), 10) + `"`), nil
}

func (m *Money) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("money: %w", err)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("money: %w", err)
	}
	*m = Money(n)
	return nil
}

// RulesVersion names the pricing rules of 02 §2.2 (stored in pricing_snapshot).
const RulesVersion = "pricing@1"

// PriceLine is one ticket of the order (02 §2.1 items[]): Key orders ties deterministically.
type PriceLine struct {
	Key          string `json:"key"`
	TicketTypeID string `json:"ticketTypeId"`
	UnitPrice    int64  `json:"unitPrice"`
}

const (
	ServiceFeePerTicket = "PER_TICKET_FIXED"
	ServiceFeePercent   = "PERCENT"
)

// ServiceFee is event.fee_policy.serviceFee (02 §1.5): PER_TICKET_FIXED Value, or PERCENT Bps capped by
// MaxPerTicket (0 = no cap).
type ServiceFee struct {
	Type         string `json:"type"`
	Value        int64  `json:"value,omitempty"`
	Bps          int    `json:"bps,omitempty"`
	MaxPerTicket int64  `json:"maxPerTicket,omitempty"`
}

// FeeConfig is the fee side of PricingInput: the payment method's payment_method_config row (fee_bps,
// fee_fixed), the event's passPaymentFee flag and service fee. The zero value charges no fee (no config
// row exists yet).
type FeeConfig struct {
	FeeBps         int         `json:"feeBps"`
	FeeFixed       int64       `json:"feeFixed"`
	PassToCustomer bool        `json:"passToCustomer"`
	ServiceFee     *ServiceFee `json:"serviceFee,omitempty"`
}

// PricedItem is one priced line. Discount is always 0 (promotions are out of scope).
type PricedItem struct {
	Key        string `json:"key"`
	UnitPrice  int64  `json:"unitPrice"`
	Discount   int64  `json:"discount"`
	ServiceFee int64  `json:"serviceFee"`
}

// Pricing is PricingResult (02 §2.1).
type Pricing struct {
	Items               []PricedItem `json:"items"`
	Subtotal            int64        `json:"subtotal"`
	Discount            int64        `json:"discount"`
	ServiceFee          int64        `json:"serviceFee"`
	PaymentFee          int64        `json:"paymentFee"`
	Total               int64        `json:"total"`
	ProviderFeeEstimate int64        `json:"providerFeeEstimate"`
	RulesVersion        string       `json:"rulesVersion"`
}

// pct is x·bps/10000 rounded half up to 1 VND (02 §2.2).
func pct(x int64, bps int) int64 { return (x*int64(bps) + 5000) / 10000 }

// PriceOrder is the pure pricing function of 02 §2.2 without promotions: subtotal, per-item service fee on
// the net price, payment fee on base = subtotal − discount + serviceFee for a chosen method ("" = not
// chosen yet: paymentFee 0, the create-order case), total = base + paymentFee.
func PriceOrder(lines []PriceLine, method string, cfg FeeConfig) Pricing {
	p := Pricing{Items: make([]PricedItem, len(lines)), RulesVersion: RulesVersion}
	for i, l := range lines {
		it := PricedItem{Key: l.Key, UnitPrice: l.UnitPrice}
		net := l.UnitPrice - it.Discount
		if sf := cfg.ServiceFee; sf != nil {
			switch sf.Type {
			case ServiceFeePerTicket:
				if net > 0 {
					it.ServiceFee = sf.Value
				}
			case ServiceFeePercent:
				it.ServiceFee = pct(net, sf.Bps)
				if sf.MaxPerTicket > 0 && it.ServiceFee > sf.MaxPerTicket {
					it.ServiceFee = sf.MaxPerTicket
				}
			}
		}
		p.Items[i] = it
		p.Subtotal += it.UnitPrice
		p.Discount += it.Discount
		p.ServiceFee += it.ServiceFee
	}
	base := p.Subtotal - p.Discount + p.ServiceFee
	if method != "" && base > 0 {
		p.ProviderFeeEstimate = pct(base, cfg.FeeBps) + cfg.FeeFixed
		if cfg.PassToCustomer {
			p.PaymentFee = p.ProviderFeeEstimate
		}
	}
	p.Total = base + p.PaymentFee
	return p
}
