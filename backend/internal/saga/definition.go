package saga

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// Engine is a forward declaration so that Definition.After compiles; Task 5 builds the engine (store, Advance in
// a savepoint) and replaces this empty type.
type Engine struct{}

// Pos is a saga position. In a Transition's From, Step "" matches any step.
type Pos struct {
	State State
	Step  Step
}

// Target is what a transition writes.
type Target struct {
	State State
	Step  Step   // "" = keep
	Pivot bool   // sets past_pivot
	Done  []Step // saga_step (step, execute) rows written DONE by this transition
	Flag  *bool  // sets degraded
}

// Transition is one row of a kind's transition table: from any of From (or from no row, Missing) on Trigger
// to To; NoOp lists a (position, trigger) that writes nothing to the saga row.
type Transition struct {
	From    []Pos
	Missing bool
	Trigger Trigger
	To      Target
	NoOp    bool
}

// Reply is what a reply event type means: the saga_step row it writes and the trigger it fires.
type Reply struct {
	Step    Step
	Status  StepStatus
	Trigger Trigger
}

// Definition declares a saga kind.
type Definition struct {
	Kind        Kind
	Parent      Kind // "" = none
	Transitions []Transition
	// Remote reports the steps another service executes, with their deadline (per vertical).
	Remote func(s Step, vertical string) (deadline time.Duration, ok bool)
	// Replies maps a reply event type to what it means.
	Replies map[string]Reply
	// Implied is the position (and past_pivot) the domain row and the step rows imply.
	Implied func(d Domain, steps []StepRow, cutoff time.Time) (p Pos, pastPivot bool)
	// Load takes LockOrder, then reads the domain row; ErrNoDomain when there is none.
	Load func(ctx context.Context, tx pgx.Tx, key string) (Domain, error)
	// Staff hooks: own their transaction (Task 15).
	Retry   func(ctx context.Context, r Row, actor string) error
	Resolve func(ctx context.Context, r Row, actor, note string) error
	// After is optional; called by Advance inside its savepoint after the writes (Task 5 implements the call,
	// Task 13 uses it).
	After func(ctx context.Context, tx pgx.Tx, e *Engine, before *Row, after Row, ev Event) error
}

// Validate checks the table: kinds, every state among States, no two transitions on the same (From, Trigger)
// (or two Missing transitions on one trigger), and every reply naming a status of StepStatuses, a step some
// transition mentions and a trigger some transition lists.
func (d Definition) Validate() error {
	if !slices.Contains(Kinds, d.Kind) {
		return fmt.Errorf("saga: definition kind %q is not one of %v", d.Kind, Kinds)
	}
	if d.Parent != "" && !slices.Contains(Kinds, d.Parent) {
		return fmt.Errorf("saga: %s: parent kind %q is not one of %v", d.Kind, d.Parent, Kinds)
	}
	if d.Implied == nil || d.Remote == nil {
		return fmt.Errorf("saga: %s: Implied and Remote are required", d.Kind)
	}
	type key struct {
		pos     Pos
		missing bool
		trig    Trigger
	}
	seen := map[key]int{}
	steps := map[Step]bool{}
	triggers := map[Trigger]bool{}
	for i, t := range d.Transitions {
		if t.Trigger == "" {
			return fmt.Errorf("saga: %s: transition %d has no trigger", d.Kind, i)
		}
		if len(t.From) == 0 && !t.Missing {
			return fmt.Errorf("saga: %s: transition %d (%s) has no From and is not Missing", d.Kind, i, t.Trigger)
		}
		if !t.NoOp || t.To.State != "" {
			if !slices.Contains(States, t.To.State) {
				return fmt.Errorf("saga: %s: transition %d (%s) targets state %q, not one of %v", d.Kind, i, t.Trigger, t.To.State, States)
			}
		}
		if t.Missing && !t.NoOp && t.To.Step == "" {
			return fmt.Errorf("saga: %s: Missing transition %d (%s) must name its step", d.Kind, i, t.Trigger)
		}
		triggers[t.Trigger] = true
		mark := func(k key) error {
			if j, dup := seen[k]; dup {
				return fmt.Errorf("saga: %s: transitions %d and %d both start at %v on %s", d.Kind, j, i, k.pos, k.trig)
			}
			seen[k] = i
			return nil
		}
		if t.Missing {
			if err := mark(key{missing: true, trig: t.Trigger}); err != nil {
				return err
			}
		}
		for _, p := range t.From {
			if !slices.Contains(States, p.State) {
				return fmt.Errorf("saga: %s: transition %d (%s) starts at state %q, not one of %v", d.Kind, i, t.Trigger, p.State, States)
			}
			if err := mark(key{pos: p, trig: t.Trigger}); err != nil {
				return err
			}
			steps[p.Step] = true
		}
		steps[t.To.Step] = true
		for _, s := range t.To.Done {
			steps[s] = true
		}
	}
	delete(steps, "")
	names := make([]string, 0, len(d.Replies))
	for n := range d.Replies {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := d.Replies[n]
		if !slices.Contains(StepStatuses, r.Status) {
			return fmt.Errorf("saga: %s: reply %s has status %q, not one of %v", d.Kind, n, r.Status, StepStatuses)
		}
		if !steps[r.Step] {
			return fmt.Errorf("saga: %s: reply %s names step %q that no transition mentions", d.Kind, n, r.Step)
		}
		if !triggers[r.Trigger] {
			return fmt.Errorf("saga: %s: reply %s fires trigger %q that no transition lists", d.Kind, n, r.Trigger)
		}
	}
	return nil
}
