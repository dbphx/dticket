package saga

import (
	"math/rand"
	"slices"
	"strings"
	"testing"
	"testing/quick"
	"time"
)

// The fixture definition: A (local) → B (remote, 5 min, vertical "ticketing" only) → done. Replies "b.done" /
// "b.failed" answer B; "pivot" crosses the pivot into B.
const (
	stepA Step = "A"
	stepB Step = "B"

	trigCreate  Trigger = "created"
	trigPivot   Trigger = "pivot"
	trigCancel  Trigger = "cancel"
	trigLate    Trigger = "late"
	trigFlag    Trigger = "flag"
	trigBDone   Trigger = "b.done"
	trigBFailed Trigger = "b.failed"
)

var (
	cutoff = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now    = cutoff.Add(time.Hour)
	before = cutoff.Add(-time.Hour)
	after  = cutoff.Add(time.Minute)
)

func ptr[T any](v T) *T { return &v }

func fixture() Definition {
	at := func(s State, st Step) Pos { return Pos{State: s, Step: st} }
	return Definition{
		Kind: KindPurchase,
		Transitions: []Transition{
			{Missing: true, Trigger: trigCreate, To: Target{State: Running, Step: stepA}},
			{From: []Pos{at(Running, stepA)}, Trigger: trigPivot, To: Target{State: Running, Step: stepB, Pivot: true}},
			{From: []Pos{at(Running, stepA)}, Trigger: trigCancel, To: Target{State: Compensated}},
			{From: []Pos{at(Compensated, "")}, Trigger: trigLate, To: Target{State: Running, Step: stepB, Pivot: true}},
			{From: []Pos{at(Running, stepB), at(Stuck, stepB)}, Trigger: trigBDone, To: Target{State: Completed}},
			{From: []Pos{at(Running, stepA), at(Completed, ""), at(Compensated, "")}, Trigger: trigBDone, NoOp: true},
			{From: []Pos{at(Running, stepB), at(Stuck, stepB)}, Trigger: trigBFailed, To: Target{State: WaitingHuman}},
			{From: []Pos{at(Running, stepB)}, Trigger: TrigDeadline, To: Target{State: Stuck}},
			{From: []Pos{at(Completed, "")}, Trigger: TrigDeadline, NoOp: true},
			{From: []Pos{at(Stuck, stepB), at(WaitingHuman, stepB), at(Running, stepB)}, Trigger: TrigRetry, To: Target{State: Running}},
			{From: []Pos{at(WaitingHuman, stepA)}, Trigger: TrigRetry, To: Target{State: Running}},
			{From: []Pos{at(Stuck, stepB), at(WaitingHuman, stepB)}, Trigger: TrigResolve, To: Target{State: Completed, Done: []Step{stepB}}},
			{From: []Pos{at(Completed, "")}, Trigger: trigFlag, To: Target{State: Completed, Flag: ptr(true)}},
		},
		Remote: func(s Step, vertical string) (time.Duration, bool) {
			if s == stepB && vertical == "ticketing" {
				return 5 * time.Minute, true
			}
			return 0, false
		},
		Replies: map[string]Reply{
			"b.done":   {Step: stepB, Status: StepDone, Trigger: trigBDone},
			"b.failed": {Step: stepB, Status: StepFailed, Trigger: trigBFailed},
		},
		Implied: func(d Domain, steps []StepRow, _ time.Time) (Pos, bool) {
			switch d.Status {
			case "PAID":
				for _, s := range steps {
					if s.Step == stepB && s.Action == Execute && s.Status == StepDone {
						return Pos{State: Completed, Step: stepB}, true
					}
				}
				return Pos{State: Running, Step: stepB}, true
			case "CANCELLED":
				return Pos{State: Compensated, Step: stepA}, false
			default:
				return Pos{State: Running, Step: stepA}, false
			}
		},
	}
}

func dom(status string, created time.Time, paid *time.Time) Domain {
	return Domain{Key: "o1", Vertical: "ticketing", Status: status, CreatedAt: created, PaidAt: paid}
}

func row(s State, st Step) *Row {
	return &Row{ID: ID(KindPurchase, "o1"), Kind: KindPurchase, Key: "o1", Vertical: "ticketing",
		State: s, Step: st, CreatedAt: after, UpdatedAt: after}
}

func with(r *Row, f func(*Row)) *Row { f(r); return r }

func done(s Step) StepRow {
	return StepRow{Step: s, Action: Execute, Status: StepDone, StepKey: StepKey(ID(KindPurchase, "o1"), s, Execute)}
}

func TestValidate(t *testing.T) {
	if err := fixture().Validate(); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Definition)
	}{
		{"target state outside States", func(d *Definition) { d.Transitions[1].To.State = "DONE" }},
		{"from state outside States", func(d *Definition) { d.Transitions[1].From[0].State = "PENDING" }},
		{"reply names a step no transition mentions", func(d *Definition) {
			d.Replies["c.done"] = Reply{Step: "C", Status: StepDone, Trigger: trigBDone}
		}},
		{"reply trigger no transition lists", func(d *Definition) {
			d.Replies["b.lost"] = Reply{Step: stepB, Status: StepFailed, Trigger: "b.lost"}
		}},
		{"reply status outside StepStatuses", func(d *Definition) {
			d.Replies["b.done"] = Reply{Step: stepB, Status: "OK", Trigger: trigBDone}
		}},
		{"two transitions with the same from and trigger", func(d *Definition) {
			d.Transitions = append(d.Transitions, Transition{From: []Pos{{State: Running, Step: stepA}}, Trigger: trigPivot, To: Target{State: Stuck}})
		}},
		{"two missing transitions for one trigger", func(d *Definition) {
			d.Transitions = append(d.Transitions, Transition{Missing: true, Trigger: trigCreate, To: Target{State: Running, Step: stepB}})
		}},
		{"kind outside Kinds", func(d *Definition) { d.Kind = "gift" }},
		{"no Implied", func(d *Definition) { d.Implied = nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := fixture()
			c.mut(&d)
			if err := d.Validate(); err == nil {
				t.Fatal("Validate = nil, want an error")
			}
		})
	}
}

func TestInScope(t *testing.T) {
	cases := []struct {
		name string
		d    Domain
		want bool
	}{
		{"created == cutoff", dom("", cutoff, nil), true},
		{"created one microsecond earlier", dom("", cutoff.Add(-time.Microsecond), nil), false},
		{"created earlier but paid == cutoff", dom("", before, ptr(cutoff)), true},
		{"created and paid earlier", dom("", before, ptr(cutoff.Add(-time.Microsecond))), false},
		{"created after", dom("", after, nil), true},
	}
	for _, c := range cases {
		if got := InScope(c.d, cutoff); got != c.want {
			t.Errorf("%s: InScope = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAdvanceRules(t *testing.T) {
	type tc struct {
		name  string
		cur   *Row
		steps []StepRow
		ev    Event
		check func(t *testing.T, d Decision)
	}
	at := func(t *testing.T, d Decision, s State, st Step) {
		t.Helper()
		if d.Next.State != s || d.Next.Step != st {
			t.Fatalf("position = %s/%s, want %s/%s", d.Next.State, d.Next.Step, s, st)
		}
	}
	changed := func(t *testing.T, d Decision, want bool) {
		t.Helper()
		if d.Changed != want {
			t.Fatalf("Changed = %v, want %v (%+v)", d.Changed, want, d)
		}
	}
	silent := func(t *testing.T, d Decision) {
		t.Helper()
		if d.Unexpected || d.Next.LastError != nil {
			t.Fatalf("not silent: Unexpected=%v LastError=%v", d.Unexpected, d.Next.LastError)
		}
	}
	armed := func(t *testing.T, d Decision, s Step) {
		t.Helper()
		if d.Start != s || d.Next.DeadlineAt == nil || !d.Next.DeadlineAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("Start = %q DeadlineAt = %v, want %q at now+5m", d.Start, d.Next.DeadlineAt, s)
		}
	}
	disarmed := func(t *testing.T, d Decision) {
		t.Helper()
		if d.Start != "" || d.Next.DeadlineAt != nil {
			t.Fatalf("Start = %q DeadlineAt = %v, want none", d.Start, d.Next.DeadlineAt)
		}
	}
	paidAfter := ptr(after.Add(time.Second))
	armedRow := func(s State) *Row {
		return with(row(s, stepB), func(r *Row) { r.PastPivot = true; r.DeadlineAt = ptr(after.Add(5 * time.Minute)) })
	}
	cases := []tc{
		{name: "rule 2: listed transition applies its target", cur: row(Running, stepA),
			ev: Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				changed(t, d, true)
				silent(t, d)
				if !d.Next.PastPivot || d.Insert || d.From != "RUNNING/A" {
					t.Fatalf("PastPivot=%v Insert=%v From=%q", d.Next.PastPivot, d.Insert, d.From)
				}
				if !d.Next.UpdatedAt.Equal(now) {
					t.Fatalf("UpdatedAt = %v, want now", d.Next.UpdatedAt)
				}
			}},
		{name: "rule 4: entering the remote step by transition arms it", cur: row(Running, stepA),
			ev:    Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) { armed(t, d, stepB) }},
		{name: "rule 4: remote is per vertical", cur: with(row(Running, stepA), func(r *Row) { r.Vertical = "parking" }),
			ev:    Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) { at(t, d, Running, stepB); disarmed(t, d) }},
		{name: "rule 1: NoOp writes nothing", cur: row(Running, stepA),
			ev: Event{Trigger: trigBDone, Domain: dom("PENDING", after, nil)},
			check: func(t *testing.T, d Decision) {
				changed(t, d, false)
				silent(t, d)
			}},
		{name: "rule 2: unlisted after the cutoff is unexpected at the implied position", cur: row(Running, stepA),
			ev: Event{Trigger: TrigDeadline, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				changed(t, d, true)
				if !d.Unexpected || d.Next.LastError == nil || *d.Next.LastError != "unexpected RUNNING/A on deadline" {
					t.Fatalf("Unexpected=%v LastError=%v", d.Unexpected, d.Next.LastError)
				}
				if !d.Next.PastPivot {
					t.Fatal("PastPivot from Implied not applied")
				}
			}},
		{name: "rule 2: unlisted, domain row created before the cutoff, row present, is silent",
			cur: with(row(Running, stepA), func(r *Row) { r.CreatedAt = before }),
			ev:  Event{Trigger: TrigDeadline, Domain: dom("PAID", before, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				silent(t, d)
			}},
		{name: "rule 2: unlisted keeps an earlier last_error when silent",
			cur: with(row(Running, stepA), func(r *Row) { r.LastError = ptr("earlier") }),
			ev:  Event{Trigger: TrigDeadline, Domain: dom("PAID", before, paidAfter)},
			check: func(t *testing.T, d Decision) {
				if d.Unexpected || d.Next.LastError == nil || *d.Next.LastError != "earlier" {
					t.Fatalf("Unexpected=%v LastError=%v", d.Unexpected, d.Next.LastError)
				}
			}},
		{name: "rule 1: missing row out of scope writes nothing (the gate)",
			ev: Event{Trigger: trigPivot, Domain: dom("PAID", before, ptr(before.Add(time.Minute)))},
			check: func(t *testing.T, d Decision) {
				changed(t, d, false)
				if d.Insert || d.Unexpected || d.Start != "" || len(d.Done) != 0 {
					t.Fatalf("gate leaked: %+v", d)
				}
			}},
		{name: "rule 1: missing row out of scope, created trigger, writes nothing (R14)",
			ev:    Event{Trigger: trigCreate, Domain: dom("PENDING", before, nil)},
			check: func(t *testing.T, d Decision) { changed(t, d, false) }},
		{name: "rule 2: missing row created before, paid at the cutoff, is inserted silently at the implied position",
			ev: Event{Trigger: trigPivot, Domain: dom("PAID", before, ptr(cutoff))},
			check: func(t *testing.T, d Decision) {
				changed(t, d, true)
				silent(t, d)
				at(t, d, Running, stepB)
				if !d.Insert || d.From != "missing" || !d.Next.PastPivot {
					t.Fatalf("Insert=%v From=%q PastPivot=%v", d.Insert, d.From, d.Next.PastPivot)
				}
				if d.Next.ID != ID(KindPurchase, "o1") || d.Next.Kind != KindPurchase || d.Next.Key != "o1" || d.Next.Vertical != "ticketing" || d.Next.ParentID != nil {
					t.Fatalf("new row identity: %+v", d.Next)
				}
			}},
		{name: "rule 4: entering the remote step by insert arms it",
			ev:    Event{Trigger: trigPivot, Domain: dom("PAID", before, ptr(cutoff))},
			check: func(t *testing.T, d Decision) { armed(t, d, stepB) }},
		{name: "rule 0: a reply on a missing row is merged before Implied (reply applied)",
			ev: Event{Trigger: trigBDone, Domain: dom("PAID", before, paidAfter), Reply: &StepWrite{Step: stepB, Status: StepDone}},
			check: func(t *testing.T, d Decision) {
				at(t, d, Completed, stepB)
				silent(t, d)
				if !d.Insert || d.Next.FinishedAt == nil || d.Next.DeadlineAt != nil {
					t.Fatalf("Insert=%v FinishedAt=%v DeadlineAt=%v", d.Insert, d.Next.FinishedAt, d.Next.DeadlineAt)
				}
			}},
		{name: "rule 0: a DONE step row is never moved back to FAILED", cur: row(Running, stepA),
			steps: []StepRow{done(stepB)},
			ev:    Event{Trigger: trigBFailed, Domain: dom("PAID", before, paidAfter), Reply: &StepWrite{Step: stepB, Status: StepFailed}},
			check: func(t *testing.T, d Decision) { at(t, d, Completed, stepB) }},
		{name: "rule 1: missing row out of scope with Ensure is inserted silently",
			ev: Event{Trigger: trigPivot, Ensure: true, Domain: dom("PENDING", before, nil)},
			check: func(t *testing.T, d Decision) {
				changed(t, d, true)
				silent(t, d)
				at(t, d, Running, stepA)
				if !d.Insert {
					t.Fatal("not inserted")
				}
			}},
		{name: "rule 2: missing row created after the cutoff is inserted, unexpected",
			ev: Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				if !d.Insert || !d.Unexpected || d.Next.LastError == nil || *d.Next.LastError != "unexpected missing on pivot" {
					t.Fatalf("Insert=%v Unexpected=%v LastError=%v", d.Insert, d.Unexpected, d.Next.LastError)
				}
			}},
		{name: "rule 2: missing row with a Missing transition is simply inserted",
			ev: Event{Trigger: trigCreate, Domain: dom("PENDING", after, nil)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepA)
				silent(t, d)
				disarmed(t, d)
				if !d.Insert || !d.Next.CreatedAt.Equal(now) {
					t.Fatalf("Insert=%v CreatedAt=%v", d.Insert, d.Next.CreatedAt)
				}
			}},
		{name: "rule 2: a child row names its parent",
			ev: Event{Trigger: trigCreate, Domain: Domain{Key: "r1", ParentKey: "o1", Vertical: "ticketing", Status: "PENDING", CreatedAt: after}},
			check: func(t *testing.T, d Decision) {
				if d.Next.ParentID == nil || *d.Next.ParentID != ID(KindPurchase, "o1") || d.Next.ID != ID(KindRefund, "r1") || d.Next.Kind != KindRefund {
					t.Fatalf("child row: %+v", d.Next)
				}
			}},
		{name: "rule 2: TrigReconcile after the cutoff is silent at the implied position", cur: row(Running, stepA),
			ev: Event{Trigger: TrigReconcile, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				silent(t, d)
			}},
		{name: "rule 1: TrigReconcile passes the gate on a missing out-of-scope row",
			ev: Event{Trigger: TrigReconcile, Domain: dom("PENDING", before, nil)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepA)
				silent(t, d)
				if !d.Insert {
					t.Fatal("not inserted")
				}
			}},
		{name: "rule 4: TrigRetry at a remote step increments attempts and re-arms",
			cur: with(armedRow(Stuck), func(r *Row) { r.Attempts = 1; r.DeadlineAt = nil }),
			ev:  Event{Trigger: TrigRetry, Domain: dom("PAID", after, paidAfter), Actor: "staff-1"},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				armed(t, d, stepB)
				if d.Next.Attempts != 2 {
					t.Fatalf("Attempts = %d, want 2", d.Next.Attempts)
				}
			}},
		{name: "rule 4: TrigRetry at the same running remote step re-arms",
			cur: armedRow(Running),
			ev:  Event{Trigger: TrigRetry, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				armed(t, d, stepB)
				if d.Next.Attempts != 1 {
					t.Fatalf("Attempts = %d, want 1", d.Next.Attempts)
				}
			}},
		{name: "rule 4: TrigRetry at a local step increments attempts, nothing armed",
			cur: row(WaitingHuman, stepA),
			ev:  Event{Trigger: TrigRetry, Domain: dom("PENDING", after, nil)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepA)
				disarmed(t, d)
				if d.Next.Attempts != 1 {
					t.Fatalf("Attempts = %d, want 1", d.Next.Attempts)
				}
			}},
		{name: "rule 4: staying at the running remote step keeps the deadline, nothing started",
			cur: with(armedRow(Running), func(r *Row) { r.CreatedAt = before }),
			ev:  Event{Trigger: trigPivot, Domain: dom("PAID", before, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				changed(t, d, false)
				if d.Start != "" || d.Next.DeadlineAt == nil || !d.Next.DeadlineAt.Equal(after.Add(5*time.Minute)) {
					t.Fatalf("Start=%q DeadlineAt=%v", d.Start, d.Next.DeadlineAt)
				}
			}},
		{name: "rule 4: leaving the remote step disarms it", cur: armedRow(Running),
			ev: Event{Trigger: TrigDeadline, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Stuck, stepB)
				disarmed(t, d)
				if d.Next.FinishedAt != nil {
					t.Fatal("STUCK finished")
				}
			}},
		{name: "rule 5: terminal sets FinishedAt", cur: armedRow(Running),
			ev: Event{Trigger: trigBDone, Domain: dom("PAID", after, paidAfter), Reply: &StepWrite{Step: stepB, Status: StepDone}},
			check: func(t *testing.T, d Decision) {
				at(t, d, Completed, stepB)
				disarmed(t, d)
				if d.Next.FinishedAt == nil || !d.Next.FinishedAt.Equal(now) || d.Compensated {
					t.Fatalf("FinishedAt=%v Compensated=%v", d.Next.FinishedAt, d.Compensated)
				}
			}},
		{name: "rule 5: entering COMPENSATED is reported", cur: row(Running, stepA),
			ev: Event{Trigger: trigCancel, Domain: dom("CANCELLED", after, nil), Reason: "hold_expired"},
			check: func(t *testing.T, d Decision) {
				at(t, d, Compensated, stepA)
				if !d.Compensated || d.Next.FinishedAt == nil || !d.Next.FinishedAt.Equal(now) {
					t.Fatalf("Compensated=%v FinishedAt=%v", d.Compensated, d.Next.FinishedAt)
				}
			}},
		{name: "rule 5: a terminal transition keeps an existing FinishedAt",
			cur: with(row(Completed, stepB), func(r *Row) { r.PastPivot = true; r.FinishedAt = ptr(after) }),
			ev:  Event{Trigger: trigFlag, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				changed(t, d, true)
				if !d.Next.Degraded || d.Next.FinishedAt == nil || !d.Next.FinishedAt.Equal(after) {
					t.Fatalf("Degraded=%v FinishedAt=%v", d.Next.Degraded, d.Next.FinishedAt)
				}
			}},
		{name: "rule 5: leaving terminal clears FinishedAt (the saga reopens)",
			cur: with(row(Compensated, stepA), func(r *Row) { r.FinishedAt = ptr(after) }),
			ev:  Event{Trigger: trigLate, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Running, stepB)
				armed(t, d, stepB)
				if d.Next.FinishedAt != nil || !d.Next.PastPivot || d.Compensated {
					t.Fatalf("FinishedAt=%v PastPivot=%v Compensated=%v", d.Next.FinishedAt, d.Next.PastPivot, d.Compensated)
				}
			}},
		{name: "rule 2: To.Done is reported", cur: with(row(Stuck, stepB), func(r *Row) { r.PastPivot = true }),
			ev: Event{Trigger: TrigResolve, Domain: dom("PAID", after, paidAfter), Actor: "staff-1", Note: "checked"},
			check: func(t *testing.T, d Decision) {
				at(t, d, Completed, stepB)
				if !slices.Equal(d.Done, []Step{stepB}) {
					t.Fatalf("Done = %v", d.Done)
				}
			}},
		{name: "rule 3: a reply DONE for a step not yet reached changes nothing", cur: row(Running, stepA),
			ev: Event{Trigger: trigBDone, Domain: dom("PENDING", after, nil), Reply: &StepWrite{Step: stepB, Status: StepDone}},
			check: func(t *testing.T, d Decision) {
				changed(t, d, false)
				at(t, d, Running, stepA)
			}},
		{name: "rule 3: a later pivot trigger converges to terminal in that call", cur: row(Running, stepA),
			steps: []StepRow{done(stepB)},
			ev:    Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				at(t, d, Completed, stepB)
				changed(t, d, true)
				silent(t, d)
				disarmed(t, d)
				if !d.Next.PastPivot || d.Next.FinishedAt == nil {
					t.Fatalf("PastPivot=%v FinishedAt=%v", d.Next.PastPivot, d.Next.FinishedAt)
				}
			}},
		{name: "rule 3: a STUCK step whose reply is already DONE converges", cur: armedRow(Running),
			steps: []StepRow{done(stepB)},
			ev:    Event{Trigger: TrigDeadline, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) { at(t, d, Completed, stepB) }},
		{name: "rule 6: a repeated reply on a terminal saga changes nothing",
			cur:   with(row(Completed, stepB), func(r *Row) { r.PastPivot = true; r.FinishedAt = ptr(after) }),
			steps: []StepRow{done(stepB)},
			ev:    Event{Trigger: trigBDone, Domain: dom("PAID", after, paidAfter), Reply: &StepWrite{Step: stepB, Status: StepDone}, ReplyEventID: "e2"},
			check: func(t *testing.T, d Decision) {
				changed(t, d, false)
				silent(t, d)
			}},
		{name: "rule 6: an unlisted trigger whose implied position and last_error are unchanged writes nothing",
			cur: with(row(Running, stepB), func(r *Row) {
				r.PastPivot = true
				r.DeadlineAt = ptr(after)
				r.LastError = ptr("unexpected RUNNING/B on pivot")
			}),
			ev: Event{Trigger: trigPivot, Domain: dom("PAID", after, paidAfter)},
			check: func(t *testing.T, d Decision) {
				changed(t, d, false)
				if !d.Unexpected {
					t.Fatal("not reported unexpected")
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			def := fixture()
			if strings.Contains(c.name, "child row") {
				def.Kind, def.Parent = KindRefund, KindPurchase
			}
			var before *Row
			if c.cur != nil {
				cp := *c.cur
				before = &cp
			}
			steps := slices.Clone(c.steps)
			d := advance(def, c.cur, c.steps, c.ev, cutoff, now)
			c.check(t, d)
			if before != nil && !rowEqual(*before, *c.cur) {
				t.Fatal("advance mutated cur")
			}
			if !slices.Equal(steps, c.steps) {
				t.Fatal("advance mutated steps")
			}
			if again := AdvanceForTest(def, c.cur, c.steps, c.ev, cutoff, now); !decisionEqual(again, d) {
				t.Fatalf("not deterministic: %+v vs %+v", again, d)
			}
		})
	}
}

func decisionEqual(a, b Decision) bool {
	return rowEqual(a.Next, b.Next) && a.Next.UpdatedAt.Equal(b.Next.UpdatedAt) && a.Insert == b.Insert &&
		a.Changed == b.Changed && a.Unexpected == b.Unexpected && a.From == b.From && a.Start == b.Start &&
		slices.Equal(a.Done, b.Done) && a.Compensated == b.Compensated
}

// sim plays the engine around advance: it keeps the row and the saga_step rows as Task 5 would write them.
type sim struct {
	cur   *Row
	steps []StepRow
	dom   Domain
}

func (s *sim) apply(t *testing.T, def Definition, trig Trigger, at time.Time) {
	ev := Event{Kind: def.Kind, Trigger: trig, Domain: s.dom}
	if r, ok := def.Replies[string(trig)]; ok {
		ev.Reply = &StepWrite{Step: r.Step, Status: r.Status}
	}
	d := advance(def, s.cur, s.steps, ev, cutoff, at)
	if d.Unexpected {
		t.Errorf("unexpected %s on %s", d.From, trig)
	}
	put := func(step Step, st StepStatus) {
		for i := range s.steps {
			if s.steps[i].Step == step && s.steps[i].Action == Execute {
				if s.steps[i].Status != StepDone {
					s.steps[i].Status = st
				}
				return
			}
		}
		s.steps = append(s.steps, StepRow{Step: step, Action: Execute, Status: st})
	}
	if ev.Reply != nil {
		put(ev.Reply.Step, ev.Reply.Status)
	}
	if d.Changed {
		if d.Start != "" {
			put(d.Start, StepStarted)
		}
		for _, st := range d.Done {
			put(st, StepDone)
		}
		n := d.Next
		s.cur = &n
	}
}

// TestAdvanceConvergesProperty: a domain path of the fixture with the b.done reply duplicated and scattered
// anywhere after the row exists ends where the same path with one reply at the end ends (rule 3, §10.4 "an
// early or repeated reply converges").
func TestAdvanceConvergesProperty(t *testing.T) {
	paths := [][]Trigger{
		{trigCreate},
		{trigCreate, trigPivot},
		{trigCreate, trigPivot, TrigDeadline},
		{trigCreate, trigCancel},
		{trigCreate, trigCancel, trigLate},
		{trigCreate, trigCancel, trigLate, TrigDeadline},
	}
	// where each path followed by one reply ends: the reference run itself is pinned
	ends := []Pos{{Running, stepA}, {Completed, stepB}, {Completed, stepB}, {Compensated, stepA}, {Completed, stepB}, {Completed, stepB}}
	status := map[Trigger]string{trigCreate: "PENDING", trigPivot: "PAID", trigCancel: "CANCELLED", trigLate: "PAID"}
	run := func(t *testing.T, seq []Trigger) Pos {
		def := fixture()
		s := &sim{dom: dom("PENDING", after, nil)}
		clock := now
		for _, trig := range seq {
			if st, ok := status[trig]; ok {
				s.dom.Status = st
				if st == "PAID" && s.dom.PaidAt == nil {
					s.dom.PaidAt = ptr(clock)
				}
			}
			s.apply(t, def, trig, clock)
			clock = clock.Add(time.Second)
		}
		if s.cur == nil {
			return Pos{}
		}
		return Pos{State: s.cur.State, Step: s.cur.Step}
	}
	f := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		pi := rng.Intn(len(paths))
		path := paths[pi]
		seq := slices.Clone(path)
		for n := 1 + rng.Intn(3); n > 0; n-- {
			i := 1 + rng.Intn(len(seq)) // after the row exists
			seq = slices.Insert(seq, i, trigBDone)
		}
		want := run(t, append(slices.Clone(path), trigBDone))
		if want != ends[pi] {
			t.Logf("path %v + reply ends at %v, want %v", path, want, ends[pi])
			return false
		}
		got := run(t, seq)
		if got != want {
			t.Logf("seed %d: %v → %v, want %v (path %v + reply)", seed, seq, got, want, path)
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}
