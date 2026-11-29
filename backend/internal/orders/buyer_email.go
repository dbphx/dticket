package orders

import "github.com/dticket/backend/internal/platform"

// MaxEmailLen is the longest address accepted (RFC 5321 path limit).
const MaxEmailLen = platform.MaxEmailLen

// NormalizeBuyerEmail trims spaces around the e-mail the buyer typed for the ticket mail and checks its basic
// RFC 5322 shape (platform.NormalizeEmail: ASCII printable only, one "@", a dotted domain, at most
// MaxEmailLen bytes). The buyer profile (identity) applies the same rule.
func NormalizeBuyerEmail(s string) (string, bool) { return platform.NormalizeEmail(s) }
