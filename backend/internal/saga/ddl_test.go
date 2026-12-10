package saga

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/dticket/backend/migrations/commerce"
)

// checkIn matches "<col> text NOT NULL CHECK (<col> IN ('a','b',…))" in the DDL.
var checkIn = regexp.MustCompile(`(\w+) text NOT NULL CHECK \((\w+) IN \(([^)]*)\)\)`)

// The constants written to commerce.saga / commerce.saga_step are exactly the values the CHECKs allow (spec
// §10.4: "a CHECK violation is impossible by construction").
func TestDDLMatchesConstants(t *testing.T) {
	b, err := fs.ReadFile(commerce.FS, "00005_saga.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("00005_saga.sql has no Down section")
	}
	got := map[string][]string{}
	for _, m := range checkIn.FindAllStringSubmatch(up, -1) {
		if m[1] != m[2] {
			t.Fatalf("CHECK on %s names column %s", m[1], m[2])
		}
		var vals []string
		for _, v := range strings.Split(m[3], ",") {
			vals = append(vals, strings.Trim(strings.TrimSpace(v), "'"))
		}
		got[m[1]] = vals
	}
	want := map[string][]string{
		"kind":   strs(Kinds),
		"state":  strs(States),
		"action": strs(Actions),
		"status": strs(StepStatuses),
	}
	if len(got) != len(want) {
		t.Fatalf("CHECK lists = %v, want the four of %v", got, want)
	}
	for col, w := range want {
		g := slices.Clone(got[col])
		slices.Sort(g)
		w = slices.Clone(w)
		slices.Sort(w)
		if !slices.Equal(g, w) {
			t.Errorf("CHECK (%s IN …) = %v, constants = %v", col, g, w)
		}
	}
}

func strs[T ~string](xs []T) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = string(x)
	}
	return out
}

func TestIDIsStable(t *testing.T) {
	key := "0b9c4d0e-6a4f-4d1e-9a51-6e1f2b3c4d5e"
	a, b := ID(KindPurchase, key), ID(KindPurchase, key)
	if a != b {
		t.Fatalf("same input, different ids: %s %s", a, b)
	}
	if r := ID(KindRefund, key); r == a {
		t.Fatalf("kind does not change the id: %s", r)
	}
	if o := ID(KindPurchase, key+"x"); o == a {
		t.Fatalf("key does not change the id: %s", o)
	}
	u, err := uuid.Parse(a)
	if err != nil {
		t.Fatal(err)
	}
	if u.Version() != 5 {
		t.Fatalf("version = %d, want 5", u.Version())
	}
	want := uuid.NewSHA1(uuid.MustParse("6f1d5b0a-9c1e-5e0b-8a55-64a1c0de5a9a"), []byte("purchase:"+key)).String()
	if a != want {
		t.Fatalf("ID = %s, want %s", a, want)
	}
}

func TestStepKeyRoundTrip(t *testing.T) {
	id := ID(KindRefund, "r1")
	for _, a := range Actions {
		k := StepKey(id, "GATEWAY_REFUND", a)
		if want := id + ":GATEWAY_REFUND:" + string(a); k != want {
			t.Fatalf("StepKey = %q, want %q", k, want)
		}
		gotID, s, ga, ok := ParseStepKey(k)
		if !ok || gotID != id || s != "GATEWAY_REFUND" || ga != a {
			t.Fatalf("ParseStepKey(%q) = %q %q %q %v", k, gotID, s, ga, ok)
		}
	}
	for _, bad := range []string{"", "x", id, id + ":FULFIL", id + "::execute", id + ":FULFIL:undo", "not-a-uuid:FULFIL:execute", ":FULFIL:execute"} {
		if _, _, _, ok := ParseStepKey(bad); ok {
			t.Errorf("ParseStepKey(%q) ok", bad)
		}
	}
}
