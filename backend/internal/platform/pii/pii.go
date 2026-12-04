// Package pii masks personal data and drops secrets before a record is stored outside the service that owns it
// (the event log, docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md): an e-mail keeps its first
// character and its domain, a phone its last 3 digits, and a field whose key names a token, secret, signature,
// password, OTP or card is removed. Ids and IPs are kept (they are what a trace is looked up by).
package pii

import (
	"regexp"
	"strings"
	"unicode"
)

// denied are the substrings of a normalised key (lower case, letters and digits only) that drop its field.
var denied = []string{"token", "secret", "signature", "password", "passwd", "otp", "card", "cvv", "cvc",
	"authorization", "cookie", "apikey", "privatekey", "securehash"}

var (
	emailRe     = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
	emailInText = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneRe     = regexp.MustCompile(`^\+?[0-9][0-9 .\-()]{6,18}[0-9]$`)
)

func normKey(k string) string {
	var b strings.Builder
	for _, r := range k {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// Denied reports whether a field named key is dropped ("accessToken", "card_number", "otp", "X-Signature" …).
func Denied(key string) bool {
	k := normKey(key)
	for _, d := range denied {
		if strings.Contains(k, d) {
			return true
		}
	}
	return false
}

// Email masks an e-mail address: "an.nguyen@example.com" → "a***@example.com". A value without a local part
// and a domain becomes "***".
func Email(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return "***"
	}
	first := []rune(s[:at])[0]
	return string(first) + "***@" + s[at+1:]
}

// Phone masks a phone number to its last 3 digits: "+84912345678" → "***678". Fewer than 4 digits → "***".
func Phone(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	var digits []rune
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) < 4 {
		return "***"
	}
	return "***" + string(digits[len(digits)-3:])
}

// Text masks every e-mail address inside free text (an error message, a payload that is not JSON).
func Text(s string) string {
	return emailInText.ReplaceAllStringFunc(s, Email)
}

// Mask returns v (the result of decoding JSON: map[string]any, []any, string, json.Number, bool, nil) with
// every level masked: denied keys removed, a string under a key naming an e-mail or a phone masked, any other
// string that is an e-mail address masked, e-mail addresses inside longer strings masked. Maps and slices
// are rebuilt, v is not changed.
func Mask(v any) any { return mask("", v) }

func mask(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, c := range x {
			if Denied(k) {
				continue
			}
			out[k] = mask(k, c)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, c := range x {
			out[i] = mask(key, c) // the elements of "emails": […] are e-mails
		}
		return out
	case string:
		return maskString(normKey(key), x)
	default:
		return v
	}
}

func maskString(key, s string) string {
	switch {
	case s == "":
		return s
	case strings.Contains(key, "email") || strings.Contains(key, "toaddr"):
		return Email(s)
	case strings.Contains(key, "phone") || strings.Contains(key, "msisdn") || strings.Contains(key, "mobile"):
		if phoneRe.MatchString(strings.TrimSpace(s)) {
			return Phone(s)
		}
		return s // "phoneVerified"-like flags are not strings; a non-number under a phone key is left as it is
	case emailRe.MatchString(s):
		return Email(s)
	default:
		return Text(s)
	}
}
