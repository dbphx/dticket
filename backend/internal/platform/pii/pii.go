// Package pii masks personal data and drops secrets before a record is stored outside the service that owns it
// (the event log, docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md):
//
//   - a field whose key names a token, secret, signature, password, credential, cookie, OTP, PIN or card is
//     removed. The long words are matched anywhere in the key, whatever its case and separators (accessToken,
//     refresh_token, passwordhash, clientsecret, vnp_SecureHash, creditcard); the short ones only as whole
//     words (otp, pin, card, cvv: not notPaid, shipping or discard). Dropping too much is accepted
//     (tokenizer, secretary); a key that must be kept and is dropped shows in TestDeniedKeepsTheEventKeys;
//   - an e-mail keeps its first character and its domain, a phone its last 3 digits, a person's name its
//     initials ("Nguyen Van A" → "N. V. A.");
//   - a value at a path the caller names is masked by the caller's rule (Rule: tickets[].code → its last 3
//     characters), for credentials whose key alone says nothing ("code");
//   - free text (a string with spaces: an error message, a reason) has its e-mail addresses and phone numbers
//     masked in place.
//
// HTTP material (the audit records of platform/auditlog: headers, gateway parameters, callback parameters) is
// masked with MaskHTTP, which also drops the keys that are credentials there and ordinary fields in a domain
// event: a bare "code" (an OAuth authorization code; a ticket type's code is a label), "sessionId" / "session_id"
// (the login session; a waiting-room session id is an id), "state" stays. In a URL value the query parameters
// with a denied name are removed (a VNPay pay URL carries vnp_SecureHash).
//
// One key is kept although it has a denied word: signatureValid (keepKeys), the boolean verdict of a signature
// check. Only its boolean value is kept: a string under that name is dropped.
//
// Ids and IPs are kept: they are what a trace is looked up by.
package pii

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// deniedParts drop a field when the key, lower-cased and reduced to letters and digits, contains one of them;
// deniedWords when one of them is a whole word of the key (too short to be matched inside other words).
var (
	deniedParts = []string{"token", "secret", "password", "passwd", "signature", "cookie", "authorization", "credential",
		"apikey", "privatekey", "securehash", "creditcard", "debitcard", "cardnumber", "cardholder",
		// HTTP material (GO-API-131 phase 2): MoMo's accessKey, bearer values, key material
		"accesskey", "bearer", "hashkey", "signingkey"}
	deniedWords = map[string]bool{"otp": true, "card": true, "cards": true, "pwd": true, "cvv": true, "cvc": true, "pin": true,
		// HTTP material: a JWT, a session id claim, a nonce, a salt, an HMAC (the mock gateway's "sig")
		"jwt": true, "jwts": true, "sid": true, "nonce": true, "salt": true, "hmac": true, "mac": true, "sig": true}
	// keepKeys are kept whatever their words say, by the key reduced to its words: only as a boolean.
	keepKeys = map[string]bool{"signaturevalid": true}
	// deniedHTTP are dropped from HTTP material only (MaskHTTP), by the whole key reduced to its words.
	deniedHTTP = map[string]bool{"code": true, "sessionid": true, "authcode": true, "oauthcode": true}
	// nameOwners: a key with the word "name" and one of these is a person's name (fullName, buyer_name); eventTitle,
	// showName, venueName, ticketTypeName are not.
	nameOwners = map[string]bool{"full": true, "buyer": true, "customer": true, "holder": true, "first": true, "last": true, "given": true,
		"family": true, "middle": true, "recipient": true, "attendee": true, "owner": true, "user": true, "staff": true, "display": true,
		"contact": true, "person": true, "payer": true, "cardholder": true, "billing": true, "shipping": true}
)

var (
	emailRe     = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
	emailInText = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneRe     = regexp.MustCompile(`^\+?[0-9][0-9 .\-()]{6,18}[0-9]$`)
	// a Vietnamese number inside text: +84 / 84 / 0, then 9 or 10 digits, optionally separated
	phoneInText = regexp.MustCompile(`(?:\+?84|0)(?:[ .\-]?[0-9]){9,10}`)
)

// Words splits a key into its lower-case words at camelCase humps, digits' edges and any other character:
// "vnp_SecureHash" → vnp, secure, hash; "X-Signature" → x, signature; "notPaid" → not, paid; "paymentURL" →
// payment, url.
func Words(key string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(key)
	for i, r := range rs {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
			continue
		case unicode.IsUpper(r) && len(cur) > 0:
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if !unicode.IsUpper(prev) || nextLower { // aB | ABc → A, Bc
				flush()
			}
		case unicode.IsDigit(r) != (len(cur) > 0 && unicode.IsDigit(cur[len(cur)-1])) && len(cur) > 0:
			flush()
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// Kept reports whether key is one of the keys kept although a word of it is denied (signatureValid). Only a
// boolean value is kept under it.
func Kept(key string) bool { return keepKeys[strings.Join(Words(key), "")] }

// DeniedHTTP reports whether a field named key is dropped from HTTP material: Denied, or one of the keys that
// are credentials only there (code, sessionId).
func DeniedHTTP(key string) bool {
	return Denied(key) || deniedHTTP[strings.Join(Words(key), "")]
}

// Denied reports whether a field named key is dropped.
func Denied(key string) bool {
	w := Words(key)
	joined := strings.Join(w, "")
	if keepKeys[joined] {
		return false
	}
	for _, p := range deniedParts {
		if strings.Contains(joined, p) {
			return true
		}
	}
	for _, x := range w {
		if deniedWords[x] {
			return true
		}
	}
	return false
}

func has(words []string, w string) bool {
	for _, x := range words {
		if x == w {
			return true
		}
	}
	return false
}

// personName reports whether key names a person's name.
func personName(words []string) bool {
	if has(words, "fullname") {
		return true
	}
	if !has(words, "name") {
		return false
	}
	for _, x := range words {
		if nameOwners[x] {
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
	first, _ := utf8.DecodeRuneInString(s)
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

// Initials masks a person's name to the first letter of each word: "Nguyen Van A" → "N. V. A.", "Nguyễn Thị
// Ánh" → "N. T. Á.". A name without a letter becomes "***".
func Initials(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	var out []string
	for _, f := range fields {
		for _, r := range f {
			if unicode.IsLetter(r) {
				out = append(out, string(unicode.ToUpper(r))+".")
				break
			}
		}
	}
	if len(out) == 0 {
		return "***"
	}
	return strings.Join(out, " ")
}

// Tail returns a mask that keeps the last n characters: Tail(3)("DY31QSN2WT") = "*******2WT". A value of n
// characters or fewer is all stars.
func Tail(n int) func(string) string {
	return func(s string) string {
		rs := []rune(s)
		if len(rs) <= n {
			return strings.Repeat("*", len(rs))
		}
		return strings.Repeat("*", len(rs)-n) + string(rs[len(rs)-n:])
	}
}

func wordByte(b byte) bool {
	return b == '-' || b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// Text masks every e-mail address inside s, and, when s is prose (it has a space), every Vietnamese phone
// number that stands alone (not glued to letters, digits, '-' or '_': an id is never touched).
func Text(s string) string {
	s = emailInText.ReplaceAllStringFunc(s, Email)
	if !strings.ContainsAny(s, " \t\n") {
		return s
	}
	locs := phoneInText.FindAllStringIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	prev := 0
	for _, l := range locs {
		if (l[0] > 0 && wordByte(s[l[0]-1])) || (l[1] < len(s) && wordByte(s[l[1]])) {
			continue
		}
		b.WriteString(s[prev:l[0]])
		b.WriteString(Phone(s[l[0]:l[1]]))
		prev = l[1]
	}
	b.WriteString(s[prev:])
	return b.String()
}

// Rule masks the string values at one path of a document. Path is the keys from the root joined by ".", an
// array level written as "[]" after its key: "tickets[].code", "snapshot.items[].note". Keys compare by their
// words (ticket_ids = ticketIds). A rule wins over the masking by key name; it never revives a denied key.
type Rule struct {
	Path string
	Mask func(string) string
}

type rule struct {
	segs []string // one per key, "[]" appended when the level below is an array
	mask func(string) string
}

func compile(rules []Rule) []rule {
	out := make([]rule, 0, len(rules))
	for _, r := range rules {
		var segs []string
		for _, p := range strings.Split(r.Path, ".") {
			arr := strings.HasSuffix(p, "[]")
			seg := strings.Join(Words(strings.TrimSuffix(p, "[]")), "")
			if arr {
				seg += "[]"
			}
			segs = append(segs, seg)
		}
		out = append(out, rule{segs: segs, mask: r.Mask})
	}
	return out
}

// Mask returns v (the result of decoding JSON: map[string]any, []any, string, json.Number, bool, nil) with
// every level masked as the package comment says. Maps and slices are rebuilt, v is not changed.
func Mask(v any, rules ...Rule) any {
	return mask(nil, nil, v, compile(rules), false)
}

// MaskHTTP is Mask for HTTP material: the keys of DeniedHTTP are dropped too, and a URL value loses its query
// parameters with a denied name.
func MaskHTTP(v any, rules ...Rule) any {
	return mask(nil, nil, v, compile(rules), true)
}

// URL returns the URL s without the query parameters whose name is denied for HTTP material, and without its
// userinfo and fragment. A value that does not parse loses everything from its "?".
func URL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		if i := strings.IndexAny(s, "?#"); i >= 0 {
			return s[:i]
		}
		return s
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			u.RawQuery = ""
		} else {
			for k := range q {
				if DeniedHTTP(k) {
					q.Del(k)
				}
			}
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}

// path is the normalised keys from the root; words the words of the innermost key.
func mask(path []string, words []string, v any, rules []rule, http bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, c := range x {
			if Denied(k) || (http && DeniedHTTP(k)) {
				continue
			}
			w := Words(k)
			if keepKeys[strings.Join(w, "")] {
				if b, ok := c.(bool); ok {
					out[k] = b
				}
				continue
			}
			out[k] = mask(append(path[:len(path):len(path)], strings.Join(w, "")), w, c, rules, http)
		}
		return out
	case []any:
		out := make([]any, len(x))
		p := path
		if len(p) > 0 {
			p = append(path[:len(path)-1:len(path)-1], path[len(path)-1]+"[]")
		}
		for i, c := range x {
			out[i] = mask(p, words, c, rules, http) // the elements of "emails": […] are e-mails
		}
		return out
	case string:
		for _, r := range rules {
			if equal(r.segs, path) {
				return r.mask(x)
			}
		}
		if http && (strings.HasPrefix(x, "http://") || strings.HasPrefix(x, "https://")) {
			return URL(x)
		}
		return maskString(words, x)
	default:
		return v
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func maskString(words []string, s string) string {
	switch {
	case s == "":
		return s
	case has(words, "email") || has(words, "emails") || has(words, "mail") || (has(words, "to") && has(words, "addr")):
		return Email(s)
	case has(words, "phone") || has(words, "phones") || has(words, "msisdn") || has(words, "mobile") || has(words, "tel"):
		if phoneRe.MatchString(strings.TrimSpace(s)) {
			return Phone(s)
		}
		return Text(s)
	case personName(words):
		return Initials(s)
	case emailRe.MatchString(s):
		return Email(s)
	default:
		return Text(s)
	}
}
