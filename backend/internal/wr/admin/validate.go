package admin

// The admin input schemas (admin.service.ts, zod 3.25) ported by hand: a body is the JSON value the
// http layer parsed (numbers are float64), and a failed parse is a 400 with details.issues formatted as
// `${path}: ${message}` using zod's default English messages.

import (
	"fmt"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/wr/pg"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// issues collects zod issues in parse order.
type issues []string

func (is *issues) add(path, msg string) {
	if path == "" {
		path = "(body)"
	}
	*is = append(*is, path+": "+msg)
}

// parsedType is zod's getParsedType name for a JSON value.
func parsedType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		if math.IsNaN(x) {
			return "nan"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func typeMsg(expected string, v any, present bool) string {
	if !present {
		return "Required"
	}
	return fmt.Sprintf("Expected %s, received %s", expected, parsedType(v))
}

// jsNum formats a number bound the way zod interpolates it (JS Number → string).
func jsNum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// numRule is z.number() with .int() / .min() / .max(); nil bounds are unchecked.
type numRule struct {
	int      bool
	min, max *float64
}

func f64(v float64) *float64 { return &v }

// number checks v (zod runs every check and reports each failure). ok=false → issues were added.
func (n numRule) check(is *issues, path string, v any, present bool) (float64, bool) {
	f, isNum := v.(float64)
	if !present || !isNum || math.IsNaN(f) {
		is.add(path, typeMsg("number", v, present))
		return 0, false
	}
	ok := true
	if n.int && (f != math.Trunc(f) || math.IsInf(f, 0)) {
		is.add(path, "Expected integer, received float")
		ok = false
	}
	if n.min != nil && f < *n.min {
		is.add(path, "Number must be greater than or equal to "+jsNum(*n.min))
		ok = false
	}
	if n.max != nil && f > *n.max {
		is.add(path, "Number must be less than or equal to "+jsNum(*n.max))
		ok = false
	}
	return f, ok
}

var (
	rateRule        = numRule{int: true, min: f64(1), max: f64(2000)}
	positiveIntRule = numRule{int: true, min: f64(1)}
	holdRateRule    = numRule{int: true, min: f64(1), max: f64(100_000)}
	holdBudgetRule  = numRule{int: true, min: f64(1), max: f64(1_000)}
	admissionTtl    = numRule{int: true, min: f64(60), max: f64(86_400)}
	redeemWindow    = numRule{int: true, min: f64(30), max: f64(86_400)}
	dateNumRule     = numRule{int: true, min: f64(0)}
)

// jsLen is String.prototype.length (UTF-16 code units).
func jsLen(s string) int { return len(utf16.Encode([]rune(s))) }

// zod datetimeRegex({ offset: true }) with its leap-year aware date part; groups capture the pieces.
var datetimeRe = regexp.MustCompile(`^((\d\d[2468][048]|\d\d[13579][26]|\d\d0[48]|[02468][048]00|[13579][26]00)-02-29|\d{4}-((0[13578]|1[02])-(0[1-9]|[12]\d|3[01])|(0[469]|11)-(0[1-9]|[12]\d|30)|(02)-(0[1-9]|1\d|2[0-8])))T([01]\d|2[0-3]):[0-5]\d(:[0-5]\d(\.\d+)?)?(Z|([+-]\d{2}:?\d{2}))$`)

// parseDatetime is `new Date(s)` for a string datetimeRe accepted (ms precision, fraction truncated).
func parseDatetime(s string) (time.Time, bool) {
	t := strings.IndexByte(s, 'T')
	date, rest := s[:t], s[t+1:]
	y, _ := strconv.Atoi(date[:4])
	mo, _ := strconv.Atoi(date[5:7])
	d, _ := strconv.Atoi(date[8:10])
	h, _ := strconv.Atoi(rest[:2])
	mi, _ := strconv.Atoi(rest[3:5])
	rest = rest[5:]
	sec, ns := 0, 0
	if strings.HasPrefix(rest, ":") {
		sec, _ = strconv.Atoi(rest[1:3])
		rest = rest[3:]
		if strings.HasPrefix(rest, ".") {
			end := 1
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			frac := (rest[1:end] + "000")[:3] // JS Date keeps milliseconds
			ms, _ := strconv.Atoi(frac)
			ns = ms * int(time.Millisecond)
			rest = rest[end:]
		}
	}
	off := 0
	if rest != "Z" {
		sign := 1
		if rest[0] == '-' {
			sign = -1
		}
		z := strings.ReplaceAll(rest[1:], ":", "")
		oh, _ := strconv.Atoi(z[:2])
		om, _ := strconv.Atoi(z[2:4])
		if oh > 23 || om > 59 { // V8 rejects these: Invalid Date
			return time.Time{}, false
		}
		off = sign * (oh*3600 + om*60)
	}
	return time.Date(y, time.Month(mo), d, h, mi, sec, ns, time.FixedZone("", off)).UTC(), true
}

// dateField is `date`: an ISO datetime with offset, or epoch ms (int ≥ 0), → Date.
func dateField(is *issues, path string, v any, present bool) (time.Time, bool) {
	switch x := v.(type) {
	case string:
		if !datetimeRe.MatchString(x) {
			is.add(path, "Invalid datetime")
			return time.Time{}, false
		}
		t, ok := parseDatetime(x)
		if !ok {
			is.add(path, "Invalid date") // TS: an Invalid Date reaches PG and fails; reported here instead
		}
		return t, ok
	case float64:
		f, ok := dateNumRule.check(is, path, v, present)
		if !ok {
			return time.Time{}, false
		}
		return time.UnixMilli(int64(f)).UTC(), true
	}
	// no option matched the type: invalid_union
	is.add(path, "Invalid input")
	return time.Time{}, false
}

func boolField(is *issues, path string, v any, present bool) (bool, bool) {
	b, ok := v.(bool)
	if !present || !ok {
		is.add(path, typeMsg("boolean", v, present))
		return false, false
	}
	return b, true
}

// textMsg: SEC-B2, a string Postgres cannot store (U+0000 or invalid UTF-8) is a 400, not a 500.
const textMsg = "String must not contain U+0000 or invalid UTF-8"

// checkFlagFilter refuses a flag filter value Postgres cannot compare (SEC-B2).
func checkFlagFilter(f pg.FlagFilter) error {
	var is issues
	if f.Rule != nil && !platform.ValidText(*f.Rule) {
		is.add("rule", textMsg)
	}
	if f.Status != nil && !platform.ValidText(*f.Status) {
		is.add("status", textMsg)
	}
	if len(is) > 0 {
		return badRequest(map[string]any{"issues": []string(is)})
	}
	return nil
}

// messageField is z.string().max(2000).nullable(): nil = null.
func messageField(is *issues, path string, v any, present bool) (*string, bool) {
	if present && v == nil {
		return nil, true
	}
	s, ok := v.(string)
	if !present || !ok {
		is.add(path, typeMsg("string", v, present))
		return nil, false
	}
	if jsLen(s) > 2000 {
		is.add(path, "String must contain at most 2000 character(s)")
		return nil, false
	}
	if !platform.ValidText(s) {
		is.add(path, textMsg)
		return nil, false
	}
	return &s, true
}

var turnstileModes = []string{"managed", "strict"}

func turnstileField(is *issues, path string, v any, present bool) (string, bool) {
	s, ok := v.(string)
	if !present || !ok {
		if !present {
			is.add(path, "Required")
		} else {
			is.add(path, fmt.Sprintf("Expected 'managed' | 'strict', received %s", parsedType(v)))
		}
		return "", false
	}
	for _, m := range turnstileModes {
		if s == m {
			return s, true
		}
	}
	is.add(path, fmt.Sprintf("Invalid enum value. Expected 'managed' | 'strict', received '%s'", s))
	return "", false
}

// strictKeys adds zod's unrecognized_keys issue (after the shape's own issues).
func strictKeys(is *issues, body map[string]any, allowed []string) {
	var extra []string
	for k := range body {
		known := false
		for _, a := range allowed {
			if k == a {
				known = true
				break
			}
		}
		if !known {
			extra = append(extra, k)
		}
	}
	if len(extra) == 0 {
		return
	}
	sort.Strings(extra) // JS object key order is insertion order, which a Go map loses; sorted is stable
	q := make([]string, len(extra))
	for i, k := range extra {
		q[i] = "'" + k + "'"
	}
	is.add("", "Unrecognized key(s) in object: "+strings.Join(q, ", "))
}

// opt is a field that may be absent; Null = present with JSON null (only for nullable fields).
type opt[T any] struct {
	Set   bool
	Null  bool
	Value T
}

func (o opt[T]) ptr() *T {
	if !o.Set || o.Null {
		return nil
	}
	v := o.Value
	return &v
}

// field reads key: present=false when absent.
func field(body map[string]any, key string) (any, bool) {
	v, ok := body[key]
	return v, ok
}

func optInt(is *issues, body map[string]any, key string, r numRule, nullable bool) opt[int] {
	v, present := field(body, key)
	if !present {
		return opt[int]{}
	}
	if nullable && v == nil {
		return opt[int]{Set: true, Null: true}
	}
	f, ok := r.check(is, key, v, true)
	if !ok {
		return opt[int]{}
	}
	return opt[int]{Set: true, Value: int(f)}
}

func optBool(is *issues, body map[string]any, key string) opt[bool] {
	v, present := field(body, key)
	if !present {
		return opt[bool]{}
	}
	b, ok := boolField(is, key, v, true)
	return opt[bool]{Set: ok, Value: b}
}

func optMessage(is *issues, body map[string]any, key string) opt[string] {
	v, present := field(body, key)
	if !present {
		return opt[string]{}
	}
	s, ok := messageField(is, key, v, true)
	if !ok {
		return opt[string]{}
	}
	if s == nil {
		return opt[string]{Set: true, Null: true}
	}
	return opt[string]{Set: true, Value: *s}
}

func optDate(is *issues, body map[string]any, key string, nullable bool) opt[time.Time] {
	v, present := field(body, key)
	if !present {
		return opt[time.Time]{}
	}
	if nullable && v == nil {
		return opt[time.Time]{Set: true, Null: true}
	}
	t, ok := dateField(is, key, v, true)
	return opt[time.Time]{Set: ok, Value: t}
}

func optTurnstile(is *issues, body map[string]any, key string) opt[string] {
	v, present := field(body, key)
	if !present {
		return opt[string]{}
	}
	s, ok := turnstileField(is, key, v, true)
	return opt[string]{Set: ok, Value: s}
}

// ---------- createSchema ----------

var createKeys = []string{"opensAt", "prequeueAt", "closesAt", "rate", "burst", "maxActive", "holdRate", "holdBudget",
	"admissionTtlS", "redeemWindowS", "autoBrake", "requirePhoneVerified", "turnstileMode", "messageVi", "messageEn", "eventId"}

// eventIDRe: a session's eventId is a uuid (any version; lower-cased when stored).
var eventIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// createInput is z.output<typeof createSchema>.
type createInput struct {
	OpensAt              time.Time
	PrequeueAt           opt[time.Time]
	ClosesAt             opt[time.Time]
	Rate                 int
	Burst                opt[int]
	MaxActive            opt[int]
	HoldRate             opt[int]
	HoldBudget           opt[int]
	AdmissionTtlS        opt[int]
	RedeemWindowS        opt[int]
	AutoBrake            opt[bool]
	RequirePhoneVerified opt[bool]
	TurnstileMode        opt[string]
	MessageVi            opt[string]
	MessageEn            opt[string]
	EventID              opt[string] // a uuid: the event this session sells
}

func parseCreate(body map[string]any) (createInput, issues) {
	var is issues
	var in createInput
	v, present := field(body, "opensAt")
	if present {
		in.OpensAt, _ = dateField(&is, "opensAt", v, true)
	} else {
		is.add("opensAt", "Invalid input") // a union reports invalid_union, not "Required"
	}
	in.PrequeueAt = optDate(&is, body, "prequeueAt", false)
	in.ClosesAt = optDate(&is, body, "closesAt", true)
	if v, present := field(body, "rate"); present {
		f, _ := rateRule.check(&is, "rate", v, true)
		in.Rate = int(f)
	} else {
		in.Rate = 70
	}
	in.Burst = optInt(&is, body, "burst", positiveIntRule, true)
	in.MaxActive = optInt(&is, body, "maxActive", positiveIntRule, true)
	in.HoldRate = optInt(&is, body, "holdRate", holdRateRule, false)
	in.HoldBudget = optInt(&is, body, "holdBudget", holdBudgetRule, false)
	in.AdmissionTtlS = optInt(&is, body, "admissionTtlS", admissionTtl, false)
	in.RedeemWindowS = optInt(&is, body, "redeemWindowS", redeemWindow, false)
	in.AutoBrake = optBool(&is, body, "autoBrake")
	in.RequirePhoneVerified = optBool(&is, body, "requirePhoneVerified")
	in.TurnstileMode = optTurnstile(&is, body, "turnstileMode")
	in.MessageVi = optMessage(&is, body, "messageVi")
	in.MessageEn = optMessage(&is, body, "messageEn")
	if v, present := field(body, "eventId"); present {
		s, ok := v.(string)
		if !ok || !eventIDRe.MatchString(s) {
			is.add("eventId", "Invalid uuid")
		} else {
			in.EventID = opt[string]{Set: true, Value: strings.ToLower(s)}
		}
	}
	strictKeys(&is, body, createKeys)
	return in, is
}

// ---------- patchSchema ----------

// patchFields are the patchable fields in schema order, with their column (PATCH_COLUMNS).
var patchFields = []struct{ key, column string }{
	{"rate", "rate"}, {"holdRate", "hold_rate"}, {"holdBudget", "hold_budget"}, {"maxActive", "max_active"},
	{"burst", "burst"}, {"messageVi", "message_vi"}, {"messageEn", "message_en"}, {"autoBrake", "auto_brake"},
	{"closesAt", "closes_at"}, {"turnstileMode", "turnstile_mode"}, {"opensAt", "opens_at"}, {"prequeueAt", "prequeue_at"},
	// how long an admission lets the buyer stay on the checkout; applies to admissions issued from now on
	{"admissionTtlS", "admission_ttl_s"},
}

// patchValue is one present patch field: Value is the PG value (nil = NULL), JSON its audit/JSON form.
type patchValue struct {
	Key, Column string
	Value       any
}

type patchInput struct {
	Fields  []patchValue // present fields, schema order
	Confirm opt[bool]
}

func (p patchInput) get(key string) (patchValue, bool) {
	for _, f := range p.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return patchValue{}, false
}

func parsePatch(body map[string]any) (patchInput, issues) {
	var is issues
	var in patchInput
	addInt := func(key, col string, o opt[int]) {
		if !o.Set {
			return
		}
		var v any
		if !o.Null {
			v = o.Value
		}
		in.Fields = append(in.Fields, patchValue{key, col, v})
	}
	for _, f := range patchFields {
		switch f.key {
		case "rate":
			addInt(f.key, f.column, optInt(&is, body, f.key, rateRule, false))
		case "holdRate":
			addInt(f.key, f.column, optInt(&is, body, f.key, holdRateRule, false))
		case "holdBudget":
			addInt(f.key, f.column, optInt(&is, body, f.key, holdBudgetRule, false))
		case "maxActive", "burst":
			addInt(f.key, f.column, optInt(&is, body, f.key, positiveIntRule, true))
		case "admissionTtlS":
			addInt(f.key, f.column, optInt(&is, body, f.key, admissionTtl, false))
		case "messageVi", "messageEn":
			if o := optMessage(&is, body, f.key); o.Set {
				var v any
				if !o.Null {
					v = o.Value
				}
				in.Fields = append(in.Fields, patchValue{f.key, f.column, v})
			}
		case "autoBrake":
			if o := optBool(&is, body, f.key); o.Set {
				in.Fields = append(in.Fields, patchValue{f.key, f.column, o.Value})
			}
		case "closesAt", "opensAt", "prequeueAt":
			if o := optDate(&is, body, f.key, f.key == "closesAt"); o.Set {
				var v any
				if !o.Null {
					v = o.Value
				}
				in.Fields = append(in.Fields, patchValue{f.key, f.column, v})
			}
		case "turnstileMode":
			if o := optTurnstile(&is, body, f.key); o.Set {
				in.Fields = append(in.Fields, patchValue{f.key, f.column, o.Value})
			}
		}
	}
	in.Confirm = optBool(&is, body, "confirm")
	keys := make([]string, 0, len(patchFields)+1)
	for _, f := range patchFields {
		keys = append(keys, f.key)
	}
	strictKeys(&is, body, append(keys, "confirm"))
	return in, is
}

// ---------- actionOptsSchema ----------

type actionOpts struct {
	Force  bool
	Reason *string
}

// reasonField is z.string().trim().min(1).max(500).
func reasonField(is *issues, path string, v any, present bool) (string, bool) {
	s, ok := v.(string)
	if !present || !ok {
		is.add(path, typeMsg("string", v, present))
		return "", false
	}
	s = strings.TrimFunc(s, isJSWhitespace)
	n := jsLen(s)
	ok = true
	if n < 1 {
		is.add(path, "String must contain at least 1 character(s)")
		ok = false
	}
	if n > 500 {
		is.add(path, "String must contain at most 500 character(s)")
		ok = false
	}
	if !platform.ValidText(s) {
		is.add(path, textMsg)
		ok = false
	}
	return s, ok
}

// isJSWhitespace is the set String.prototype.trim strips (WhiteSpace + LineTerminator).
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func parseActionOpts(body map[string]any) (actionOpts, issues) {
	var is issues
	var o actionOpts
	if f := optBool(&is, body, "force"); f.Set {
		o.Force = f.Value
	}
	if v, present := field(body, "reason"); present {
		if s, ok := reasonField(&is, "reason", v, true); ok {
			o.Reason = &s
		}
	}
	strictKeys(&is, body, []string{"force", "reason"})
	return o, is
}

// ---------- revokeSchema ----------

var uuidRe = regexp.MustCompile(`^(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsUUID is z.string().uuid().
func IsUUID(s string) bool { return uuidRe.MatchString(s) }

type revokeInput struct {
	CustomerIDs []string
	Reason      string
}

func parseRevoke(body map[string]any) (revokeInput, issues) {
	var is issues
	var in revokeInput
	v, present := field(body, "customerIds")
	arr, isArr := v.([]any)
	switch {
	case !present || !isArr:
		is.add("customerIds", typeMsg("array", v, present))
	default:
		// ZodArray checks its length before the elements
		if len(arr) < 1 {
			is.add("customerIds", "Array must contain at least 1 element(s)")
		}
		if len(arr) > MaxRevoke {
			is.add("customerIds", fmt.Sprintf("Array must contain at most %d element(s)", MaxRevoke))
		}
		for i, x := range arr {
			p := "customerIds." + strconv.Itoa(i)
			s, ok := x.(string)
			if !ok {
				is.add(p, typeMsg("string", x, true))
				continue
			}
			if !IsUUID(s) {
				is.add(p, "Invalid uuid")
				continue
			}
			in.CustomerIDs = append(in.CustomerIDs, s)
		}
	}
	rv, present := field(body, "reason")
	in.Reason, _ = reasonField(&is, "reason", rv, present)
	strictKeys(&is, body, []string{"customerIds", "reason"})
	return in, is
}
