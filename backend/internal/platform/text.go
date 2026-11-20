package platform

import (
	"strings"
	"unicode/utf8"
)

// ValidText reports whether s can be stored in a Postgres text / jsonb value: valid UTF-8 without U+0000
// (PG refuses both with SQLSTATE 22021 / 22P05, which an API would otherwise answer with 500).
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// PlainText is ValidText without any control character (C0, DEL, C1): for identifiers such as an email
// address or a phone number.
func PlainText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return false
		}
	}
	return true
}
