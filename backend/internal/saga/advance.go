package saga

import (
	"slices"
	"sort"
	"time"
)

// Decision is what advance decided for one event.
type Decision struct {
	Next        Row    // the row to write
	Insert      bool   // there was no row
	Changed     bool   // false: write nothing at all
	Unexpected  bool   // unlisted (state, step, trigger) or missing row — only for an order created at/after the cutoff
	From        string // "<STATE>/<STEP>" or "missing": the metric label
	Start       Step   // remote step entered: its saga_step row goes STARTED and its deadline is armed ("" = none)
	Done        []Step
	Compensated bool // this transition entered COMPENSATED
}

// advance is the pure core of Advance: from the saga row (nil = none), its step rows and the event, the row to
// write. It reads no clock (now is the caller's), touches nothing, and depends on no map order. The rules are
// numbered as in the plan (Task 4):
//
//  0. a reply's step write is merged into steps first (a DONE row never goes back to FAILED);
//  1. the gate: no row, domain out of scope (InScope), not TrigReconcile, not Ensure → write nothing;
//     then the first transition on the trigger from the row's position (or Missing); NoOp → write nothing;
//  2. found → its target; not found → the position def.Implied gives, silent when the domain row was created
//     before the cutoff or the trigger is TrigReconcile, else Unexpected with last_error;
//  3. convergence: RUNNING / STUCK at a step whose execute row is DONE moves on by that step's DONE reply;
//  4. TrigRetry counts an attempt; entering a remote step RUNNING starts it and arms its deadline; leaving
//     it disarms;
//  5. COMPLETED / COMPENSATED set finished_at (kept) and clear the deadline; any other state clears
//     finished_at (reopen);
//  6. nothing stored changed and nothing started or done → Changed = false.
func advance(def Definition, cur *Row, steps []StepRow, ev Event, cutoff, now time.Time) Decision {
	// Rule 0.
	steps = mergeReply(steps, ev.Reply)

	d := Decision{From: "missing"}
	if cur != nil {
		d.From = string(cur.State) + "/" + string(cur.Step)
	}

	// Rule 1: the gate of the Cutoff matrix.
	if cur == nil && !InScope(ev.Domain, cutoff) && ev.Trigger != TrigReconcile && !ev.Ensure {
		return d
	}
	t, found := find(def, cur, ev.Trigger)
	if found && t.NoOp {
		if cur != nil {
			d.Next = *cur
		}
		return d
	}

	// Rule 2.
	var next Row
	if cur != nil {
		next = *cur
	} else {
		d.Insert = true
		next = Row{ID: ID(def.Kind, ev.Domain.Key), Kind: def.Kind, Key: ev.Domain.Key, Vertical: ev.Domain.Vertical,
			CreatedAt: now, UpdatedAt: now}
		if def.Parent != "" {
			p := ID(def.Parent, ev.Domain.ParentKey)
			next.ParentID = &p
		}
	}
	if found {
		d.Done = applyTarget(&next, t.To, d.Done)
	} else {
		p, pastPivot := def.Implied(ev.Domain, steps, cutoff)
		next.State, next.Step, next.PastPivot = p.State, p.Step, pastPivot
		if !ev.Domain.CreatedAt.Before(cutoff) && ev.Trigger != TrigReconcile {
			d.Unexpected = true
			msg := "unexpected " + d.From + " on " + string(ev.Trigger)
			next.LastError = &msg
		}
	}

	// Rule 3: convergence. Each step of the loop moves the position by a listed, non-NoOp transition; a
	// position seen before ends it (a cyclic table cannot loop forever).
	seen := map[Pos]bool{}
	for (next.State == Running || next.State == Stuck) && stepDone(steps, next.Step) {
		here := Pos{State: next.State, Step: next.Step}
		if seen[here] {
			break
		}
		seen[here] = true
		ct, ok := convergeBy(def, next)
		if !ok {
			break
		}
		d.Done = applyTarget(&next, ct.To, d.Done)
	}

	// Rule 4.
	if ev.Trigger == TrigRetry {
		next.Attempts++
	}
	moved := cur == nil || cur.State != next.State || cur.Step != next.Step
	deadline, remote := def.Remote(next.Step, next.Vertical)
	if next.State == Running && remote {
		if moved || ev.Trigger == TrigRetry {
			d.Start = next.Step
			at := now.Add(deadline)
			next.DeadlineAt = &at
		}
	} else {
		next.DeadlineAt = nil
	}

	// Rule 5.
	if next.State == Completed || next.State == Compensated {
		if next.FinishedAt == nil {
			fin := now
			next.FinishedAt = &fin
		}
		next.DeadlineAt = nil
	} else {
		next.FinishedAt = nil
	}
	d.Compensated = next.State == Compensated && (cur == nil || cur.State != Compensated)

	// Rule 6.
	d.Changed = cur == nil || !rowEqual(*cur, next) || len(d.Done) > 0 || d.Start != ""
	if d.Changed && cur != nil {
		next.UpdatedAt = now
	}
	d.Next = next
	return d
}

// find is the first transition on trig from cur's position (or, without a row, the first Missing one).
func find(def Definition, cur *Row, trig Trigger) (Transition, bool) {
	for _, t := range def.Transitions {
		if t.Trigger != trig {
			continue
		}
		if cur == nil {
			if t.Missing {
				return t, true
			}
			continue
		}
		if matches(t.From, cur.State, cur.Step) {
			return t, true
		}
	}
	return Transition{}, false
}

func matches(from []Pos, s State, st Step) bool {
	for _, p := range from {
		if p.State == s && (p.Step == "" || p.Step == st) {
			return true
		}
	}
	return false
}

// convergeBy is the transition the DONE reply of next's step fires from next's position: replies are tried in
// the order of their event type names, the first listed non-NoOp transition wins.
func convergeBy(def Definition, next Row) (Transition, bool) {
	names := make([]string, 0, len(def.Replies))
	for n, r := range def.Replies {
		if r.Step == next.Step && r.Status == StepDone {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if t, ok := find(def, &next, def.Replies[n].Trigger); ok && !t.NoOp {
			return t, true
		}
	}
	return Transition{}, false
}

// applyTarget writes to onto r and returns done with to.Done appended (each step once).
func applyTarget(r *Row, to Target, done []Step) []Step {
	if to.State != "" {
		r.State = to.State
	}
	if to.Step != "" {
		r.Step = to.Step
	}
	if to.Pivot {
		r.PastPivot = true
	}
	if to.Flag != nil {
		r.Degraded = *to.Flag
	}
	for _, s := range to.Done {
		if !slices.Contains(done, s) {
			done = append(done, s)
		}
	}
	return done
}

// mergeReply is steps (copied) with the reply's (step, execute) status applied; a DONE row is never moved back
// to FAILED.
func mergeReply(steps []StepRow, w *StepWrite) []StepRow {
	if w == nil {
		return steps
	}
	out := slices.Clone(steps)
	for i := range out {
		if out[i].Step == w.Step && out[i].Action == Execute {
			if !(out[i].Status == StepDone && w.Status == StepFailed) {
				out[i].Status = w.Status
			}
			return out
		}
	}
	return append(out, StepRow{Step: w.Step, Action: Execute, Status: w.Status})
}

func stepDone(steps []StepRow, s Step) bool {
	for _, r := range steps {
		if r.Step == s && r.Action == Execute && r.Status == StepDone {
			return true
		}
	}
	return false
}

// rowEqual compares every stored field but updated_at (which a write sets).
func rowEqual(a, b Row) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Key == b.Key && a.Vertical == b.Vertical &&
		eqPtr(a.ParentID, b.ParentID) && a.State == b.State && a.Step == b.Step && a.PastPivot == b.PastPivot &&
		a.Degraded == b.Degraded && eqTime(a.DeadlineAt, b.DeadlineAt) && a.Attempts == b.Attempts &&
		eqPtr(a.LastError, b.LastError) && a.CreatedAt.Equal(b.CreatedAt) && eqTime(a.FinishedAt, b.FinishedAt)
}

func eqPtr(a, b *string) bool { return a == b || (a != nil && b != nil && *a == *b) }

func eqTime(a, b *time.Time) bool { return a == b || (a != nil && b != nil && a.Equal(*b)) }
