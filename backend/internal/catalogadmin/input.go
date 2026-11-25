package catalogadmin

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dticket/backend/internal/platform"
)

var (
	slugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	codeRe = regexp.MustCompile(`^[A-Z0-9_-]{1,20}$`)
	uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// in reads one JSON object body: typed getters collect issues instead of failing on the first one.
// set[key] records which keys were present (PATCH applies only those).
type in struct {
	m      map[string]any
	issues []string
	set    map[string]bool
}

func newIn(m map[string]any) *in { return &in{m: m, set: map[string]bool{}} }

func (f *in) bad(key, msg string) { f.issues = append(f.issues, key+": "+msg) }

func (f *in) has(key string) bool { _, ok := f.m[key]; return ok }

// only refuses keys outside allowed (a typo in a PATCH must not silently do nothing).
func (f *in) only(allowed ...string) {
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	var extra []string
	for k := range f.m {
		if !ok[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		f.bad(k, "unknown field")
	}
}

// str: a string of [min, max] runes that Postgres can store (no U+0000, valid UTF-8). nullable: JSON null
// gives (nil, true). Absent: (nil, false) and an issue when required.
func (f *in) str(key string, required, nullable bool, min, max int) (*string, bool) {
	v, ok := f.m[key]
	if !ok {
		if required {
			f.bad(key, "required")
		}
		return nil, false
	}
	f.set[key] = true
	if v == nil {
		if !nullable {
			f.bad(key, "must not be null")
		}
		return nil, true
	}
	s, isStr := v.(string)
	if !isStr {
		f.bad(key, "must be a string")
		return nil, true
	}
	if !platform.ValidText(s) {
		f.bad(key, "must not contain U+0000 or invalid UTF-8")
		return nil, true
	}
	if n := utf8.RuneCountInString(s); n < min || n > max {
		f.bad(key, fmt.Sprintf("length must be %d..%d", min, max))
		return nil, true
	}
	return &s, true
}

func (f *in) match(key string, re *regexp.Regexp, required bool, max int) (*string, bool) {
	s, ok := f.str(key, required, false, 1, max)
	if s != nil && !re.MatchString(*s) {
		f.bad(key, "invalid format")
		return nil, true
	}
	return s, ok
}

func (f *in) id(key string, required bool) (*string, bool) { return f.match(key, uuidRe, required, 36) }

func (f *in) int(key string, required, nullable bool, min, max int64) (*int64, bool) {
	v, ok := f.m[key]
	if !ok {
		if required {
			f.bad(key, "required")
		}
		return nil, false
	}
	f.set[key] = true
	if v == nil {
		if !nullable {
			f.bad(key, "must not be null")
		}
		return nil, true
	}
	n, isNum := v.(float64)
	if !isNum || n != float64(int64(n)) {
		f.bad(key, "must be an integer")
		return nil, true
	}
	i := int64(n)
	if i < min || i > max {
		f.bad(key, fmt.Sprintf("must be %d..%d", min, max))
		return nil, true
	}
	return &i, true
}

func (f *in) time(key string, required, nullable bool) (*time.Time, bool) {
	v, ok := f.m[key]
	if !ok {
		if required {
			f.bad(key, "required")
		}
		return nil, false
	}
	f.set[key] = true
	if v == nil {
		if !nullable {
			f.bad(key, "must not be null")
		}
		return nil, true
	}
	s, isStr := v.(string)
	t, err := time.Parse(time.RFC3339, s)
	if !isStr || err != nil {
		f.bad(key, "must be an RFC 3339 date-time")
		return nil, true
	}
	return &t, true
}

func (f *in) boolean(key string) (*bool, bool) {
	v, ok := f.m[key]
	if !ok {
		return nil, false
	}
	f.set[key] = true
	b, isBool := v.(bool)
	if !isBool {
		f.bad(key, "must be a boolean")
		return nil, true
	}
	return &b, true
}

func (f *in) tags(key string) ([]string, bool) {
	v, ok := f.m[key]
	if !ok {
		return nil, false
	}
	f.set[key] = true
	arr, isArr := v.([]any)
	if !isArr || len(arr) > 20 {
		f.bad(key, "must be an array of at most 20 strings")
		return nil, true
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, isStr := x.(string)
		if !isStr || !platform.PlainText(s) || utf8.RuneCountInString(s) < 1 || utf8.RuneCountInString(s) > 40 {
			f.bad(key, "each tag: 1..40 plain characters")
			return nil, true
		}
		out = append(out, s)
	}
	return out, true
}

func (f *in) oneOf(key string, required bool, values ...string) (*string, bool) {
	s, ok := f.str(key, required, false, 1, 40)
	if s == nil {
		return s, ok
	}
	for _, v := range values {
		if *s == v {
			return s, true
		}
	}
	f.bad(key, fmt.Sprintf("must be one of %v", values))
	return nil, true
}

// nullableID: a UUID or JSON null (nil, true); absent (nil, false).
func (f *in) nullableID(key string) (*string, bool) {
	if v, ok := f.m[key]; ok && v == nil {
		f.set[key] = true
		return nil, true
	}
	s, ok := f.match(key, uuidRe, false, 36)
	if s != nil {
		l := strings.ToLower(*s)
		s = &l
	}
	return s, ok
}
