// Package saga is the orchestrated order saga of commerce (spec 2026-12-09-architecture-v2-design §10.3–§10.4):
// one commerce.saga row per order (purchase) or refund, advanced in the transaction that changes its domain row.
// This file holds the stored shapes and the deterministic identities; definition.go what a saga kind declares;
// advance.go the pure decision function.
package saga

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Kind is commerce.saga.kind.
type Kind string

const (
	KindPurchase Kind = "purchase"
	KindRefund   Kind = "refund"
)

// Kinds is every Kind: exactly the CHECK of commerce.saga.kind (TestDDLMatchesConstants).
var Kinds = []Kind{KindPurchase, KindRefund}

// State is commerce.saga.state.
type State string

const (
	Running      State = "RUNNING"
	Stuck        State = "STUCK"
	WaitingHuman State = "WAITING_HUMAN"
	Completed    State = "COMPLETED"
	Compensated  State = "COMPENSATED"
)

// States is every State: exactly the CHECK of commerce.saga.state.
var States = []State{Running, Stuck, WaitingHuman, Completed, Compensated}

// Action is commerce.saga_step.action.
type Action string

const (
	Execute    Action = "execute"
	Compensate Action = "compensate"
)

// Actions is every Action: exactly the CHECK of commerce.saga_step.action.
var Actions = []Action{Execute, Compensate}

// StepStatus is commerce.saga_step.status.
type StepStatus string

const (
	StepStarted StepStatus = "STARTED"
	StepDone    StepStatus = "DONE"
	StepFailed  StepStatus = "FAILED"
)

// StepStatuses is every StepStatus: exactly the CHECK of commerce.saga_step.status.
var StepStatuses = []StepStatus{StepStarted, StepDone, StepFailed}

// Step is a step of a saga kind (commerce.saga.step, commerce.saga_step.step), declared by the definitions.
type Step string

// Trigger names what moves a saga: the definitions declare theirs, the engine's are below.
type Trigger string

const (
	TrigDeadline  Trigger = "deadline"      // the saga.deadline job of a remote step fired
	TrigRetry     Trigger = "staff_retry"   // staff retry (and the deadline policy's re-command)
	TrigResolve   Trigger = "staff_resolve" // staff resolve, audited with a note
	TrigReconcile Trigger = "reconcile"     // backfill / repair: always silent, passes the gate
)

// idNamespace is the UUIDv5 namespace of saga ids (C9: participants echo keys, the consumer derives the id).
var idNamespace = uuid.MustParse("6f1d5b0a-9c1e-5e0b-8a55-64a1c0de5a9a")

// ID is the deterministic id of the saga of kind for domain key (orderId / refund id): UUIDv5 of "kind:key".
func ID(kind Kind, key string) string {
	return uuid.NewSHA1(idNamespace, []byte(string(kind)+":"+key)).String()
}

// StepKey is commerce.saga_step.step_key, the dt-idempotency-key of a step's command and reply:
// "<sagaId>:<step>:<action>".
func StepKey(sagaID string, s Step, a Action) string {
	return sagaID + ":" + string(s) + ":" + string(a)
}

// ParseStepKey splits a StepKey; ok is false unless sagaID is a UUID, the step is non-empty and the action is
// one of Actions.
func ParseStepKey(k string) (sagaID string, s Step, a Action, ok bool) {
	id, rest, found := strings.Cut(k, ":")
	if !found {
		return "", "", "", false
	}
	i := strings.LastIndexByte(rest, ':')
	if i <= 0 {
		return "", "", "", false
	}
	step, act := rest[:i], Action(rest[i+1:])
	if _, err := uuid.Parse(id); err != nil || !isAction(act) {
		return "", "", "", false
	}
	return id, Step(step), act, true
}

func isAction(a Action) bool {
	for _, x := range Actions {
		if x == a {
			return true
		}
	}
	return false
}

// Row is a commerce.saga row.
type Row struct {
	ID         string
	Kind       Kind
	Key        string
	Vertical   string
	ParentID   *string
	State      State
	Step       Step
	PastPivot  bool
	Degraded   bool
	DeadlineAt *time.Time
	Attempts   int
	LastError  *string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	FinishedAt *time.Time
}

// StepRow is a commerce.saga_step row of the saga.
type StepRow struct {
	Step         Step
	Action       Action
	Status       StepStatus
	StepKey      string
	ReplyEventID *string
	Actor        *string
	Note         *string
	Attempts     int
	StartedAt    time.Time
	FinishedAt   *time.Time
}

// Domain is what a definition needs of its domain row, as the caller's transaction has just written it.
type Domain struct {
	Key       string          // orderId (purchase) / refund id (refund)
	ParentKey string          // refund: its orderId; purchase: ""
	Vertical  string          //
	Status    string          // order_status / refund_status AFTER the caller's write
	CreatedAt time.Time       // created_at of the saga's OWN domain row as stored by the database: the order (purchase) / the refund (refund)
	PaidAt    *time.Time      // paid_at of the ORDER as stored by the database; nil = never paid
	Facts     map[string]bool // definition-specific: "hasAttempt", "hasBuyerEmail", "appliesToOrder", "stalled"
}

// StepWrite is a reply's saga_step row.
type StepWrite struct {
	Step   Step
	Status StepStatus
}

// Event is one call of Advance.
type Event struct {
	Kind    Kind
	Trigger Trigger
	Domain  Domain
	Ensure  bool       // set by the engine when it creates a missing parent: bypasses the gate of rule 1
	Reason  string     // compensation reason label, or last_error of STUCK / WAITING_HUMAN
	Reply   *StepWrite // written by Advance after the saga row exists (R8); nil for non-replies
	// Recorded on the saga_step row the event writes.
	ReplyEventID, Actor, Note string
}

// InScope is the Cutoff matrix predicate on values stored by the database: the saga's own domain row was created
// at/after cutoff, or its order was paid at/after cutoff.
func InScope(d Domain, cutoff time.Time) bool {
	return !d.CreatedAt.Before(cutoff) || (d.PaidAt != nil && !d.PaidAt.Before(cutoff))
}

// ErrNoDomain is returned by Definition.Load when the domain row does not exist.
var ErrNoDomain = errors.New("saga: no domain row")
