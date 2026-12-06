// Package pg is the PostgreSQL repository of the waiting room and its batched ticket writer.
// Timestamps are time.Time in UTC; bigint columns are int64; TS null is a pointer.
package pg

import (
	"time"

	"github.com/dticket/backend/internal/wr/core"
)

// SessionRow is waiting_room_session 1:1 with the DDL.
type SessionRow struct {
	ID            string
	QueueID       string
	Epoch         int
	State         core.SessionState
	PrequeueAt    time.Time
	OpensAt       time.Time
	ClosesAt      *time.Time
	Rate          int
	Burst         *int
	MaxActive     *int
	HoldRate      int
	HoldBudget    int
	AdmissionTtlS int
	RedeemWindowS int
	AutoBrake     bool
	HardPause     bool
	// HardPauseClearedAt is set by an admin resume; the sync clears an automatic hard-pause only when this is newer.
	HardPauseClearedAt *time.Time
	// HardPauseAuto: the controller set this hard pause (PG unwritable / writer lag) and clears it once the cause
	// has been healthy long enough (WR_AUTO_RESUME); false = manual (admin `hard-pause`) or not paused.
	HardPauseAuto bool
	// HardPauseReason is PG_UNWRITABLE | WRITER_LAG (auto) or MANUAL; nil when not paused.
	HardPauseReason *string
	// HardPauseAt is when the pause began (nil when not paused or unknown).
	HardPauseAt          *time.Time
	RequirePhoneVerified bool
	TurnstileMode        string // "managed" | "strict"
	MessageVi            *string
	MessageEn            *string
	IssuedCeiling        int64
	CreatedBy            string
	CreatedAt            time.Time
	UpdatedAt            time.Time
	EventID              *string // the event this session sells (backoffice), nil = not tied to one
}

// TicketRow is waiting_room_ticket without the session id.
type TicketRow struct {
	CustomerID      string
	Seq             *int64
	Status          core.EntryStatus
	FirstTryAtClock *int64
	JoinedAt        time.Time
	UpdatedAt       time.Time
	ClientIP        *string
	DeviceHash      *string
}

// AdmissionRow is waiting_room_admission.
type AdmissionRow struct {
	JTI        string
	SessionID  string
	CustomerID string
	Seq        int64
	KID        string
	Token      string
	RedeemedAt time.Time
	ExpiresAt  time.Time
	HoldsUsed  int
	ReleasedAt *time.Time
	RevokedAt  *time.Time
}

// OpenBatchRow is waiting_room_open_batch.
type OpenBatchRow struct {
	SessionID string
	BatchNo   int
	BaseSeq   int64
	Size      int
	Seed      []byte
	Status    string // "RESERVED" | "ASSIGNED"
}

// NewSession holds the optional fields of a new session; nil/zero ones take the column default
// (NULL burst/maxActive = derived).
type NewSession struct {
	PrequeueAt           time.Time
	OpensAt              time.Time
	ClosesAt             *time.Time
	Rate                 int
	CreatedBy            string
	QueueID              string // "" = "main"
	Burst                *int
	MaxActive            *int
	HoldRate             *int
	HoldBudget           *int
	AdmissionTtlS        *int
	RedeemWindowS        *int
	AutoBrake            *bool
	RequirePhoneVerified *bool
	TurnstileMode        *string
	MessageVi            *string
	MessageEn            *string
	EventID              *string
}

// RevokedAdmission is one revoked admission (rv:{jti} lives until ExpiresAt).
type RevokedAdmission struct {
	JTI        string
	CustomerID string
	ExpiresAt  time.Time
}

// OutboxCursor.CreatedAt is PG text (microseconds kept; a time.Time round trip could lose them and replay the row).
type OutboxCursor struct {
	ID        string
	CreatedAt string
}

// Audit is the optional audit_log row Revoke writes in its transaction.
type Audit struct {
	Action  string
	Details any
}

// SeqAssign is one (customer, seq) of an opening lot.
type SeqAssign struct {
	CID string
	Seq int64
}

// TicketRevert is the Redis-side status/seq to restore for one customer.
type TicketRevert struct {
	CID    string
	Status string
	Seq    *int64
}

// HoldsUsed is one admission's holds_used for the 5 s sync.
type HoldsUsed struct {
	JTI       string
	HoldsUsed int
}

// AdmissionHold is the column subset the controller's holdsUsed sync needs (never the JWT).
type AdmissionHold struct {
	CustomerID string
	JTI        string
	HoldsUsed  int
}

// SeqTicket is a (customer, seq) pair read back by SeqsInRange.
type SeqTicket struct {
	CustomerID string
	Seq        int64
}

// ServingLogRow is one waiting_room_serving_log row to append.
type ServingLogRow struct {
	SessionID     string
	ActiveClockMs int64
	Serving       int64
	Issued        int64
}

// ServingPoint is one (clock, serving) point of the log.
type ServingPoint struct {
	ActiveClockMs int64
	Serving       int64
}

// LatestServing is the newest serving-log row of a session.
type LatestServing struct {
	Serving       int64
	Issued        int64
	ActiveClockMs int64
}
