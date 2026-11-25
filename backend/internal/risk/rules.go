// Package risk is the checkout anti-bot layer (07 §8.1, 05 §6.5): pure rules (this file) that score how a
// checkout looked, the flags they write (risk_flag, never on the hot transaction), the per-(customer, show)
// score that refuses new holds at RISK_BLOCK_SCORE, and the staff actions on a flag (dismiss, block the
// customer). Same philosophy as the waiting room's flags (06 §8.2): rules only flag; a paid order is never
// cancelled by a rule, people decide.
package risk

import (
	"sort"
	"strings"
	"time"
	"unicode"
)

type Rule string

const (
	SuperhumanCheckout Rule = "SUPERHUMAN_CHECKOUT"
	TypeSweep          Rule = "TYPE_SWEEP"
	IPFanoutOrder      Rule = "IP_FANOUT_ORDER"
	DeviceFanoutOrder  Rule = "DEVICE_FANOUT_ORDER"
	PaymentFanout      Rule = "PAYMENT_FANOUT"
	TurnstileLowScore  Rule = "TURNSTILE_LOWSCORE"
)

// Scores of the rules (07 §8.1 table).
var Scores = map[Rule]int{
	SuperhumanCheckout: 40, TypeSweep: 20, IPFanoutOrder: 30, DeviceFanoutOrder: 50, PaymentFanout: 50, TurnstileLowScore: 20,
}

const (
	// DefaultBlockScore is RISK_BLOCK_SCORE's default: at this (customer, show) score new holds are refused.
	DefaultBlockScore = 80
	// ScoreWindow: only OPEN flags this recent count toward the score.
	ScoreWindow = 24 * time.Hour

	// SuperhumanCheckoutMs: an order created this soon after its admission was issued is faster than a human
	// can load the page and pick tickets.
	SuperhumanCheckoutMs = 1500
	// IPWindow / ipMaxCustomers: more than 5 distinct customers ordering the same show from one IP in 10 min.
	IPWindow       = 10 * time.Minute
	ipMaxCustomers = 5
	// DeviceWindow / deviceMaxCustomers: more than 2 distinct customers with one X-Device-Hash on one show in 24 h.
	DeviceWindow       = 24 * time.Hour
	deviceMaxCustomers = 2
	// paymentMaxCustomers: more than 3 customers paid one show with the same payer-specific gateway fingerprint.
	paymentMaxCustomers = 3
	// typeSweepMinTypes: sweeping a show that sells one type is just an order.
	typeSweepMinTypes = 2
)

// Hit is one rule that fired.
type Hit struct {
	Rule    Rule
	Score   int
	Details map[string]any
}

func hit(r Rule, details map[string]any) Hit {
	if details == nil {
		details = map[string]any{}
	}
	return Hit{Rule: r, Score: Scores[r], Details: details}
}

// OrderLine is one GA line of the request (ticket type, quantity).
type OrderLine struct {
	TicketTypeID string
	Qty          int
}

// CheckoutEvent is a created order as the rules see it.
type CheckoutEvent struct {
	CreatedAt time.Time
	// AdmissionIssuedAt: the admission JWT's iat (nil: the waiting room was OFF, no admission).
	AdmissionIssuedAt *time.Time
	// Items: the GA lines (empty for a seat order).
	Items []OrderLine
	// OnSaleTypes: the show's GA ticket types on sale when the order was created.
	OnSaleTypes []string
	IP          *string
	DeviceHash  *string
}

// CheckoutRecent: distinct customers (this one included) that ordered the same show from the event's IP in
// IPWindow, and with its device hash in DeviceWindow.
type CheckoutRecent struct {
	IPCustomers     int
	DeviceCustomers int
}

// EvaluateCheckout returns the checkout rules that fire for one created order.
func EvaluateCheckout(ev CheckoutEvent, recent CheckoutRecent) []Hit {
	out := []Hit{}
	if ev.AdmissionIssuedAt != nil {
		if gap := ev.CreatedAt.Sub(*ev.AdmissionIssuedAt).Milliseconds(); gap < SuperhumanCheckoutMs {
			out = append(out, hit(SuperhumanCheckout, map[string]any{"gapMs": gap}))
		}
	}
	if isTypeSweep(ev.Items, ev.OnSaleTypes) {
		qty := ev.Items[0].Qty
		out = append(out, hit(TypeSweep, map[string]any{"types": len(ev.Items), "qty": qty}))
	}
	if ev.IP != nil && *ev.IP != "" && recent.IPCustomers > ipMaxCustomers {
		out = append(out, hit(IPFanoutOrder, map[string]any{"ip": *ev.IP, "customers": recent.IPCustomers,
			"windowMin": int(IPWindow / time.Minute)}))
	}
	if ev.DeviceHash != nil && *ev.DeviceHash != "" && recent.DeviceCustomers > deviceMaxCustomers {
		out = append(out, hit(DeviceFanoutOrder, map[string]any{"deviceHash": *ev.DeviceHash, "customers": recent.DeviceCustomers}))
	}
	return out
}

// isTypeSweep: the order takes every on-sale type (at least 2), each once, all with the same quantity.
func isTypeSweep(items []OrderLine, onSale []string) bool {
	if len(onSale) < typeSweepMinTypes || len(items) != len(onSale) {
		return false
	}
	got := make([]string, len(items))
	for i, it := range items {
		if it.Qty != items[0].Qty {
			return false
		}
		got[i] = it.TicketTypeID
	}
	want := append([]string(nil), onSale...)
	sort.Strings(got)
	sort.Strings(want)
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// EvaluatePayment: customers is the number of distinct customers (this one included) whose paid order of the
// show was paid with fingerprint. Only a payer-specific fingerprint counts (PayerSpecific).
func EvaluatePayment(fingerprint string, customers int) []Hit {
	if !PayerSpecific(fingerprint) || customers <= paymentMaxCustomers {
		return []Hit{}
	}
	return []Hit{hit(PaymentFanout, map[string]any{"fingerprint": fingerprint, "customers": customers})}
}

// PayerSpecific: the fingerprint names one payer (bank / card type / a masked card number with digits), not
// just a bank or a wallet type ("NCB/ATM", "momo/qr" are shared by thousands of honest buyers).
func PayerSpecific(fp string) bool {
	parts := strings.Split(fp, "/")
	if len(parts) < 3 {
		return false
	}
	return strings.IndexFunc(parts[len(parts)-1], unicode.IsDigit) >= 0
}

// TurnstileFailed is the TURNSTILE_LOWSCORE hit of a checkout whose Turnstile token was missing or did not
// verify (reason "missing" | "invalid"; mode "log" | "enforce").
func TurnstileFailed(reason, mode string) Hit {
	return hit(TurnstileLowScore, map[string]any{"reason": reason, "mode": mode})
}

// Total is the sum of the hits' scores.
func Total(hits []Hit) int {
	n := 0
	for _, h := range hits {
		n += h.Score
	}
	return n
}

// Blocked: score reaches threshold (threshold ≤ 0 = enforcement off).
func Blocked(score, threshold int) bool { return threshold > 0 && score >= threshold }
