package auditlog

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/pii"
)

// Schema is the proto message of a record's value (the dt-schema header).
const Schema = "dticket.events.v1.AuditRecord"

var errTooLarge = errors.New("auditlog: record too large")

const (
	maxID    = 128  // ids, codes and other short fields
	maxValue = 1024 // one value of a parameter map
)

// encode turns r into the record's key and value: the AuditRecord as protojson, then masked as HTTP material
// (platform/pii MaskHTTP: tokens, signatures, secrets, cookies and card fields dropped by key, e-mail
// addresses and phone numbers masked, denied query parameters removed from URLs), each parameter map capped
// at MaxBody. The flusher calls it, never a request.
func (l *Logger) encode(r *Record) (key string, value []byte, err error) {
	m := &eventsv1.AuditRecord{
		Kind: string(r.Kind), Service: l.cfg.Service, Instance: l.cfg.Instance, At: timestamppb.New(r.At.UTC()),
		RequestId: cleanRequestID(r.RequestID), CustomerId: short(r.CustomerID), OrderId: short(r.OrderID), AttemptId: short(r.AttemptID),
		AdmissionJti: short(r.AdmissionJTI), QueueId: short(r.QueueID), EventId: short(r.EventID), ShowId: short(r.ShowID),
		Ip: short(r.IP), DeviceHash: short(r.DeviceHash), Status: short(r.Status), ErrorCode: short(r.ErrorCode),
		Method: short(r.Method), Route: cut(r.Route, 256), UserAgent: cut(r.UserAgent, MaxUserAgent),
		Provider: short(r.Provider), Operation: short(r.Operation), ProviderRef: short(r.ProviderRef), ProviderTxnId: short(r.ProviderTxnID),
		ResultCode: short(r.ResultCode), SignatureValid: r.SignatureValid, Rule: short(r.Rule),
		Request: clean(r.Request), Response: clean(r.Response), Attrs: clean(r.Attrs),
	}
	if d := r.Duration.Milliseconds(); d > 0 {
		m.DurationMs = uint32(min(d, 1<<32-1))
	}
	if m.ErrorCode == "" && len(r.errBody) > 0 {
		m.ErrorCode = short(ErrorCodeOf(r.errBody))
	}
	if r.IdempotencyKey != "" {
		m.IdempotencyKeyHash = l.hash(r.IdempotencyKey)
	}
	if s := normalSubject(r.Subject); s != "" {
		m.SubjectHash = l.hash(s)
	}
	raw, err := protojson.Marshal(m)
	if err != nil {
		return "", nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return "", nil, err
	}
	masked, _ := pii.MaskHTTP(doc).(map[string]any)
	for _, k := range []string{"request", "response", "attrs"} {
		if sub, ok := masked[k].(map[string]any); ok {
			masked[k] = capMap(sub, MaxBody)
		}
	}
	value, err = json.Marshal(masked)
	if err != nil {
		return "", nil, err
	}
	if len(value) > MaxRecord {
		return "", nil, errTooLarge
	}
	// the trace key: every record of one order (else one customer, else one request) lands on one partition
	key = m.OrderId
	if key == "" {
		key = m.CustomerId
	}
	if key == "" {
		key = m.RequestId
	}
	return key, value, nil
}

// hash is HMAC-SHA256(salt, s) cut to 128 bits (32 hex characters): the same value gives the same hash, and
// without the salt a hash can neither be read back nor be computed for a guessed value.
func (l *Logger) hash(s string) string {
	h := hmac.New(sha256.New, l.salt)
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// normalSubject makes one person's e-mail address or phone number one string: lower case, no spaces; a phone
// number keeps its digits, with a leading +84 / 84 written 0.
func normalSubject(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || strings.Contains(s, "@") {
		return s
	}
	var d []byte
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			d = append(d, s[i])
		}
	}
	if len(d) < 7 {
		return s
	}
	if len(d) >= 11 && d[0] == '8' && d[1] == '4' {
		d = append([]byte{'0'}, d[2:]...)
	}
	return string(d)
}

// cleanRequestID keeps the characters a trace lookup accepts (letters, digits, . _ : / -), at most 128.
func cleanRequestID(s string) string {
	ok := true
	for i := 0; i < len(s); i++ {
		if !requestIDByte(s[i]) {
			ok = false
			break
		}
	}
	if ok && len(s) <= maxID {
		return s
	}
	b := make([]byte, 0, min(len(s), maxID))
	for i := 0; i < len(s) && len(b) < maxID; i++ {
		if requestIDByte(s[i]) {
			b = append(b, s[i])
		}
	}
	return string(b)
}

func requestIDByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '/' || c == '-'
}

func short(s string) string { return cut(s, maxID) }

// cut is s as valid UTF-8 of at most n bytes (cut on a rune boundary).
func cut(s string, n int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "?")
	}
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// clean is a copy of m with valid UTF-8 keys and values, each value at most maxValue bytes (nil for an empty
// map). The caller's map is not changed.
func clean(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[cut(k, maxID)] = cut(v, maxValue)
	}
	return out
}

// capMap keeps the entries of m, in key order, while their JSON stays within limit bytes; when some are left
// out, "_truncated" says how many.
func capMap(m map[string]any, limit int) map[string]any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(m))
	size, left := 2, 0
	for _, k := range keys {
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(m[k])
		if err != nil || size+len(kb)+len(vb)+2 > limit-32 {
			left++
			continue
		}
		size += len(kb) + len(vb) + 2
		out[k] = m[k]
	}
	if left > 0 {
		out["_truncated"] = strconv.Itoa(left)
	}
	return out
}

// ErrorCodeOf reads the code of an error envelope ({"error":{"code":"X",…}}) from the start of a response
// body; "" when there is none.
func ErrorCodeOf(body []byte) string {
	i := bytes.Index(body, []byte(`"error"`))
	if i < 0 {
		return ""
	}
	rest := body[i:]
	j := bytes.Index(rest, []byte(`"code"`))
	if j < 0 {
		return ""
	}
	rest = bytes.TrimLeft(rest[j+len(`"code"`):], " \t\r\n")
	if len(rest) == 0 || rest[0] != ':' {
		return ""
	}
	rest = bytes.TrimLeft(rest[1:], " \t\r\n")
	if len(rest) == 0 || rest[0] != '"' {
		return ""
	}
	rest = rest[1:]
	end := bytes.IndexByte(rest, '"')
	if end < 0 || end > 64 {
		return ""
	}
	for _, c := range rest[:end] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			return ""
		}
	}
	return string(rest[:end])
}
