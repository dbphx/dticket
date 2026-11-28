package admin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
)

func TestParseCreate(t *testing.T) {
	in, is := parseCreate(map[string]any{"opensAt": "2026-12-01T10:00:00+07:00"})
	require.Empty(t, is)
	require.Equal(t, time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC), in.OpensAt)
	require.Equal(t, 70, in.Rate) // default
	require.False(t, in.Burst.Set)

	in, is = parseCreate(map[string]any{"opensAt": float64(1_800_000_000_123), "burst": nil, "messageVi": nil, "closesAt": nil})
	require.Empty(t, is)
	require.Equal(t, int64(1_800_000_000_123), in.OpensAt.UnixMilli())
	require.True(t, in.Burst.Set && in.Burst.Null)
	require.Nil(t, in.Burst.ptr())
	require.True(t, in.ClosesAt.Set && in.ClosesAt.Null)

	for body, want := range map[string][]string{
		`{}`:                                  {"opensAt: Invalid input"},
		`{"opensAt":true}`:                    {"opensAt: Invalid input"},
		`{"opensAt":"2026-12-01"}`:            {"opensAt: Invalid datetime"},
		`{"opensAt":"2026-02-29T10:00:00Z"}`:  {"opensAt: Invalid datetime"},
		`{"opensAt":-1}`:                      {"opensAt: Number must be greater than or equal to 0"},
		`{"opensAt":0,"rate":0}`:              {"rate: Number must be greater than or equal to 1"},
		`{"opensAt":0,"rate":2001}`:           {"rate: Number must be less than or equal to 2000"},
		`{"opensAt":0,"rate":1.5}`:            {"rate: Expected integer, received float"},
		`{"opensAt":0,"rate":"7"}`:            {"rate: Expected number, received string"},
		`{"opensAt":0,"turnstileMode":"x"}`:   {"turnstileMode: Invalid enum value. Expected 'managed' | 'strict', received 'x'"},
		`{"opensAt":0,"autoBrake":1}`:         {"autoBrake: Expected boolean, received number"},
		`{"opensAt":0,"state":"A","epoch":9}`: {"(body): Unrecognized key(s) in object: 'epoch', 'state'"},
		`{"opensAt":0,"admissionTtlS":59}`:    {"admissionTtlS: Number must be greater than or equal to 60"},
		`{"opensAt":0,"holdBudget":1001}`:     {"holdBudget: Number must be less than or equal to 1000"},
		`{"opensAt":0,"messageEn":"` + strings.Repeat("é", 2001) + `"}`: {"messageEn: String must contain at most 2000 character(s)"},
	} {
		var b map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &b))
		_, is := parseCreate(b)
		require.Equal(t, want, []string(is), body)
	}
}

func TestParseDatetime(t *testing.T) {
	for s, want := range map[string]int64{
		"2026-12-01T03:00Z":           time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC).UnixMilli(),
		"2026-12-01T03:00:00.123456Z": time.Date(2026, 12, 1, 3, 0, 0, 123e6, time.UTC).UnixMilli(),
		"2026-12-01T10:00:00.5+0700":  time.Date(2026, 12, 1, 3, 0, 0, 500e6, time.UTC).UnixMilli(),
		"2028-02-29T00:00:00-01:30":   time.Date(2028, 2, 29, 1, 30, 0, 0, time.UTC).UnixMilli(),
	} {
		require.True(t, datetimeRe.MatchString(s), s)
		got, ok := parseDatetime(s)
		require.True(t, ok, s)
		require.Equal(t, want, got.UnixMilli(), s)
	}
}

func TestParsePatchKeepsSchemaOrderAndNulls(t *testing.T) {
	in, is := parsePatch(map[string]any{"prequeueAt": float64(5), "maxActive": nil, "rate": float64(80), "confirm": true})
	require.Empty(t, is)
	var keys []string
	for _, f := range in.Fields {
		keys = append(keys, f.Key)
	}
	require.Equal(t, []string{"rate", "maxActive", "prequeueAt"}, keys)
	require.Nil(t, in.Fields[1].Value)
	require.True(t, in.Confirm.Value)
	_, is = parsePatch(map[string]any{"state": "ACTIVE"})
	require.Equal(t, []string{"(body): Unrecognized key(s) in object: 'state'"}, []string(is))
}

func TestParseRevokeAndActionOpts(t *testing.T) {
	_, is := parseRevoke(map[string]any{"customerIds": []any{}, "reason": "x"})
	require.Equal(t, []string{"customerIds: Array must contain at least 1 element(s)"}, []string(is))
	_, is = parseRevoke(map[string]any{"customerIds": []any{"nope", 3.0}})
	require.Equal(t, []string{"customerIds.0: Invalid uuid", "customerIds.1: Expected string, received number", "reason: Required"}, []string(is))
	in, is := parseRevoke(map[string]any{"customerIds": []any{"A0EEBC99-9C0B-4EF8-BB6D-6BB9BD380A11"}, "reason": "  r \n"})
	require.Empty(t, is)
	require.Equal(t, "r", in.Reason)

	_, is = parseActionOpts(map[string]any{"reason": "   "})
	require.Equal(t, []string{"reason: String must contain at least 1 character(s)"}, []string(is))
	o, is := parseActionOpts(map[string]any{"force": true, "reason": " sold out "})
	require.Empty(t, is)
	require.True(t, o.Force)
	require.Equal(t, "sold out", *o.Reason)
}

func TestTransitionFor(t *testing.T) {
	type c struct {
		action string
		from   core.SessionState
		ok     bool
		to     core.SessionState
		hp     *bool
	}
	for _, x := range []c{
		{"open-prequeue", core.SessionScheduled, true, core.SessionPrequeue, nil},
		{"open-prequeue", core.SessionPrequeue, false, "", nil},
		{"open", core.SessionPrequeue, true, core.SessionOpening, nil},
		{"pause", core.SessionActive, true, core.SessionPaused, nil},
		{"pause", core.SessionScheduled, false, "", nil},
		{"hard-pause", core.SessionPaused, true, core.SessionPaused, bp(true)},
		{"resume", core.SessionPaused, true, core.SessionActive, bp(false)},
		{"resume", core.SessionDraining, true, core.SessionDraining, bp(false)},
		{"resume", core.SessionScheduled, false, "", nil},
		{"drain", core.SessionPaused, true, core.SessionDraining, nil},
		{"end", core.SessionScheduled, true, core.SessionEnded, nil},
		{"end", core.SessionEnded, false, "", nil},
	} {
		tr, ok := transitionFor(x.action, &pg.SessionRow{State: x.from})
		require.Equal(t, x.ok, ok, "%s from %s", x.action, x.from)
		if ok {
			require.Equal(t, x.to, tr.to)
			require.Equal(t, x.hp, tr.hardPause)
		}
	}
}

func TestSessionJSON(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 123_456_789, time.UTC)
	row := &pg.SessionRow{ID: "s", QueueID: "main", Epoch: 2, State: core.SessionActive, PrequeueAt: at, OpensAt: at,
		CreatedAt: at, UpdatedAt: at, TurnstileMode: "managed"}
	b, err := json.Marshal(ToSession(row))
	require.NoError(t, err)
	require.Contains(t, string(b), `"opensAt":"2026-12-01T03:00:00.123Z"`)
	require.Contains(t, string(b), `"closesAt":null,`)
	require.Contains(t, string(b), `"burst":null,`)
	require.NotContains(t, string(b), "writerLagMs")

	b, _ = json.Marshal(ActionResult{Session: ToSession(row)})
	require.NotContains(t, string(b), "writerLagMs")
	b, _ = json.Marshal(ActionResult{Session: ToSession(row), HasWriterLag: true})
	require.True(t, strings.HasSuffix(string(b), `,"writerLagMs":null}`), string(b))
	lag := int64(45000)
	b, _ = json.Marshal(ActionResult{Session: ToSession(row), HasWriterLag: true, WriterLagMs: &lag})
	require.True(t, strings.HasSuffix(string(b), `,"writerLagMs":45000}`), string(b))
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
}

// SEC-B2: Postgres text / jsonb refuse U+0000 and invalid UTF-8: every admin free-text field answers 400
// with an issue, never 500.
func TestAdminTextRefusesNulAndInvalidUTF8(t *testing.T) {
	for _, bad := range []string{"a\x00b", "\x00", "a\xffb"} {
		_, is := parseCreate(map[string]any{"opensAt": float64(1_800_000_000_000), "messageVi": bad})
		require.NotEmpty(t, is, "%q", bad)
		require.Contains(t, is[0], "messageVi")
		_, is = parseCreate(map[string]any{"opensAt": float64(1_800_000_000_000), "messageEn": bad})
		require.NotEmpty(t, is, "%q", bad)
		_, is = parsePatch(map[string]any{"messageVi": bad})
		require.NotEmpty(t, is, "%q", bad)
		_, is = parseRevoke(map[string]any{"customerIds": []any{"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}, "reason": bad})
		require.NotEmpty(t, is, "%q", bad)
		_, is = parseActionOpts(map[string]any{"reason": bad})
		require.NotEmpty(t, is, "%q", bad)
		require.Error(t, checkFlagFilter(pg.FlagFilter{Rule: &bad}))
		require.Error(t, checkFlagFilter(pg.FlagFilter{Status: &bad}))
	}
	// newlines and non-ASCII stay fine
	_, is := parseCreate(map[string]any{"opensAt": float64(1_800_000_000_000), "messageVi": "Xin chào\nbạn"})
	require.Empty(t, is)
	ok := "IP_FANOUT"
	require.NoError(t, checkFlagFilter(pg.FlagFilter{Rule: &ok}))
}

// A session may name the event it sells (backoffice event page); the id is a uuid, stored lower-case.
func TestCreateSessionEventID(t *testing.T) {
	ok, is := parseCreate(map[string]any{"opensAt": "2026-12-01T12:00:00.000Z", "eventId": "01A220CB-18A2-734C-9BA4-A5F9D11CA26A"})
	if len(is) != 0 || !ok.EventID.Set || ok.EventID.Value != "01a220cb-18a2-734c-9ba4-a5f9d11ca26a" {
		t.Fatalf("valid eventId: %+v %v", ok.EventID, is)
	}
	if _, is := parseCreate(map[string]any{"opensAt": "2026-12-01T12:00:00.000Z"}); len(is) != 0 {
		t.Fatalf("eventId is optional: %v", is)
	}
	for _, bad := range []any{"x", 12, nil, "01a220cb-18a2-734c-9ba4-a5f9d11ca26"} {
		if _, is := parseCreate(map[string]any{"opensAt": "2026-12-01T12:00:00.000Z", "eventId": bad}); len(is) == 0 {
			t.Fatalf("eventId %v must be refused", bad)
		}
	}
	m := createAudit(ok, ok.OpensAt, 3)
	if m["eventId"] != "01a220cb-18a2-734c-9ba4-a5f9d11ca26a" {
		t.Fatalf("audit carries eventId: %v", m)
	}
}

// The time an admission lets a buyer stay on the checkout can be changed on a session (60 s … 24 h).
func TestPatchAdmissionTtl(t *testing.T) {
	in, is := parsePatch(map[string]any{"admissionTtlS": 300.0}) // JSON numbers decode as float64
	require.Empty(t, is)
	f, ok := in.get("admissionTtlS")
	require.True(t, ok)
	require.Equal(t, "admission_ttl_s", f.Column)
	require.Equal(t, 300, f.Value)
	for _, bad := range []any{59.0, 86_401.0, 1.5, "300", nil} {
		_, is := parsePatch(map[string]any{"admissionTtlS": bad})
		require.NotEmpty(t, is, "%v", bad)
	}
}
