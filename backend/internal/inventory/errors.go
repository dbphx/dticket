package inventory

import (
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/dticket/backend/internal/pgerr"
)

// Error is a business refusal with the HTTP status and code of spec 01 §5.4; orders renders it as is.
type Error struct {
	Status  int
	Code    string
	Details map[string]any
}

func (e *Error) Error() string { return fmt.Sprintf("inventory: %s %v", e.Code, e.Details) }

// AsError unwraps an *Error.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

func newErr(status int, code string, details map[string]any) *Error {
	return &Error{Status: status, Code: code, Details: details}
}

func soldOut() *Error { return newErr(409, "SOLD_OUT", nil) }

func salesClosed(reason string, extra map[string]any) *Error {
	d := map[string]any{"reason": reason}
	for k, v := range extra {
		d[k] = v
	}
	return newErr(409, "SALES_CLOSED", d)
}

func ticketTypeNotFound(id string) *Error {
	return newErr(404, "TICKET_TYPE_NOT_FOUND", map[string]any{"ticketTypeId": id})
}

func invalidSeatSelection(reason string) *Error {
	return newErr(422, "INVALID_SEAT_SELECTION", map[string]any{"reason": reason})
}

// seatUnavailable: 409 SEAT_UNAVAILABLE {unavailableSeatIds} (01 §3.4 step 4a).
func seatUnavailable(ids []string) *Error {
	return newErr(409, "SEAT_UNAVAILABLE", map[string]any{"unavailableSeatIds": ids})
}

func quantityLimit(scope string, limit int, used *int) *Error {
	d := map[string]any{"scope": scope, "limit": limit}
	if used != nil {
		d["used"] = *used
	}
	return newErr(422, "QUANTITY_LIMIT_EXCEEDED", d)
}

// ErrBusy: lock_timeout (55P03) or statement_timeout (57014) on the hot path → 503 INVENTORY_BUSY with
// Retry-After: 1 (01 §3.3). The returned error still unwraps to the *pgconn.PgError, so pgerr.TxRetry keeps
// retrying 55P03.
var ErrBusy = errors.New("inventory busy")

type busyError struct{ err error }

func (b *busyError) Error() string        { return "inventory busy: " + b.err.Error() }
func (b *busyError) Unwrap() error        { return b.err }
func (b *busyError) Is(target error) bool { return target == ErrBusy }

// CheckViolations counts 23514 on an inventory CHECK seen on the hot path: the metric
// inventory_check_violation_total (07 §1). The repo has no metrics package yet; export this counter to one
// when it lands. It should never be > 0: it means a conditional UPDATE lost its guard.
var CheckViolations atomic.Int64

// mapErr turns PostgreSQL errors of the inventory statements into the API's terms: lock/statement timeout →
// ErrBusy; on the selling paths (hot: CreateHold, Reacquire) a CHECK violation on ticket_type /
// ticket_type_bucket (layer 1 caught a layer-2 bug) → SOLD_OUT, logged at ERROR and counted. On release /
// convert / releaseSold the same CHECK means a bookkeeping bug, not an oversell: the raw error is returned.
// Anything else is returned unchanged.
func mapErr(err error, hot bool) error {
	if err == nil {
		return nil
	}
	switch pgerr.Code(err) {
	case "23514":
		if c := pgerr.Constraint(err); hot && (c == "ticket_type_no_oversell" || c == "ticket_type_bucket_no_oversell") {
			CheckViolations.Add(1)
			slog.Error("inventory check violation: a conditional update lost its guard", "constraint", c, "err", err)
			return soldOut()
		}
	case "55P03", "57014":
		return &busyError{err: err}
	}
	return err
}
