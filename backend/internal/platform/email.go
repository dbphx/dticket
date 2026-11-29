package platform

import "strings"

// MaxEmailLen is the longest address accepted (RFC 5321 path limit).
const MaxEmailLen = 254

// NormalizeEmail trims spaces around an e-mail address a person typed and checks its basic RFC 5322 shape:
// exactly one "@", a non-empty local part (at most 64 bytes) and domain, a dot inside the domain (not first
// / last, no ".."), ASCII printable only (every byte 0x21–0x7e: no whitespace, no control character — a CR
// or LF would be header injection in a mail — and no non-ASCII), none of <>,;"()\, at most MaxEmailLen
// bytes. The text is kept as typed otherwise. Shared by the checkout's buyer e-mail (orders) and the
// buyer profile (identity).
func NormalizeEmail(s string) (string, bool) {
	s = strings.Trim(s, " ") // only spaces: a tab / CR / LF is refused below, not trimmed away
	if s == "" || len(s) > MaxEmailLen {
		return "", false
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e || r == '<' || r == '>' || r == ',' || r == ';' || r == '"' || r == '(' || r == ')' || r == '\\' {
			return "", false
		}
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at != strings.LastIndexByte(s, '@') || len(s[:at]) > 64 {
		return "", false
	}
	domain := s[at+1:]
	if len(domain) < 3 || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") ||
		strings.Contains(domain, "..") {
		return "", false
	}
	return s, true
}
