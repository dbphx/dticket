package payments

import "strings"

// MaskCard masks a card number a gateway sent back before it is stored or logged (payer_fingerprint): only
// digits and mask characters (x, X, *) are accepted, at most the first 6 and the last 4 positions are kept and
// every other position becomes "x". A value that is not a card number (other characters) or has fewer than
// 12 positions (the shortest PAN; at 10 the 6 + 4 kept would be all of it) is dropped: "". An already masked value comes back normalised.
// We never store a full PAN, whatever the gateway sends.
func MaskCard(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 12 || len(s) > 32 {
		return ""
	}
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= '0' && c <= '9':
			if i >= 6 && i < len(b)-4 {
				b[i] = 'x'
			}
		case c == 'x' || c == 'X' || c == '*':
			b[i] = 'x'
		default:
			return ""
		}
	}
	return string(b)
}

// payerPart cleans one gateway payer field (bank code, card type, pay type) for the fingerprint: printable
// ASCII letters / digits / "_-." only, at most 32 bytes; anything else is dropped.
func payerPart(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 32 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return ""
		}
	}
	return s
}

// cardFields are gateway parameters that may carry a card number.
var cardFields = map[string]bool{"vnp_CardNumber": true, "cardNumber": true}

// redactParam is the value of gateway parameter k as it may be stored or logged (card numbers masked).
func redactParam(k, v string) string {
	if cardFields[k] {
		return MaskCard(v)
	}
	return v
}

// redactMap is a copy of a gateway parameter / response map safe to keep (VerifiedResult.Raw,
// RefundResult.Raw): card numbers masked by redactParam.
func redactMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = redactParam(k, v)
	}
	return out
}
