package controller

import (
	"context"

	"github.com/dticket/backend/internal/wr/pg"
)

// JobCtx is what the controller hands to every background job (jobs.ts JobCtx; the TS AbortSignal is the
// ctx passed next to it).
//
// Contract for implementations (Task 8):
//   - Every Redis write a job makes must be leader-gated: pass LeaderID to the store method, so the Lua
//     compares it with `wr:{qid}:leader` in the same script (spec 06 §9.2, two leaders).
//   - A job must stop as soon as its ctx is done: check it between batches and before each write. The
//     controller cancels it when it loses leadership and on Stop. The job is re-run (idempotently) by
//     whichever instance leads next.
type JobCtx struct {
	LeaderID string
}

// OpeningJob is spec 06 §6.2: holds `openLock`, seals the pre-queue, moves the state to ACTIVE. Safe to
// re-run. The controller runs it in its own goroutine.
type OpeningJob interface {
	Run(ctx context.Context, jc JobCtx) error
}

type RecoveryReason string

const (
	RecoveryBootMissing     RecoveryReason = "BOOT_MISSING"
	RecoveryIssuedRegressed RecoveryReason = "ISSUED_REGRESSED"
	RecoveryFailoverEvent   RecoveryReason = "FAILOVER_EVENT"
)

// RecoveryJob is spec 06 §9.1.
type RecoveryJob interface {
	// Needed: session is the live session the tick already read (nil = none). The TS `needed()` without an
	// argument (the job reads the session itself) is the implementation's own concern.
	Needed(ctx context.Context, session *pg.SessionRow) (bool, error)
	Run(ctx context.Context, reason RecoveryReason, jc JobCtx) error
}
