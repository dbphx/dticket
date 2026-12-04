package core

type ErrorCode string

const (
	ErrOff            ErrorCode = "WR_OFF"
	ErrClosed         ErrorCode = "WR_CLOSED"
	ErrRecovering     ErrorCode = "WR_RECOVERING"
	ErrPaused         ErrorCode = "WR_PAUSED"
	ErrNotYet         ErrorCode = "WR_NOT_YET"
	ErrTicketStale    ErrorCode = "WR_TICKET_STALE"
	ErrTicketExpired  ErrorCode = "WR_TICKET_EXPIRED"
	ErrTicketInvalid  ErrorCode = "WR_TICKET_INVALID"
	ErrQueueInvalid   ErrorCode = "WR_QUEUE_INVALID"
	ErrRevoked        ErrorCode = "WR_REVOKED"
	ErrBusy           ErrorCode = "WR_BUSY"
	ErrBotCheckFailed ErrorCode = "BOT_CHECK_FAILED"
	// ErrBotCheckUnavailable (GO-API-132): 503 + Retry-After when siteverify cannot answer and the check may not
	// fail open; 403 when the page could not run the widget (sentinel token) while Cloudflare is healthy.
	ErrBotCheckUnavailable ErrorCode = "BOT_CHECK_UNAVAILABLE"
	ErrPhoneNotVerified    ErrorCode = "PHONE_NOT_VERIFIED"
	ErrAccountBlocked      ErrorCode = "ACCOUNT_BLOCKED"
	ErrRateLimited         ErrorCode = "RATE_LIMITED"
	ErrAdmissionRequired   ErrorCode = "ADMISSION_REQUIRED"
	ErrAdmissionInvalid    ErrorCode = "ADMISSION_INVALID"
	ErrAdmissionExpired    ErrorCode = "ADMISSION_EXPIRED"
	ErrHoldBudgetExceeded  ErrorCode = "HOLD_BUDGET_EXCEEDED"
	ErrInventoryBusy       ErrorCode = "INVENTORY_BUSY"
	// ErrSalesClosed: the api's SALES_CLOSED (spec 01 §5.4); the guard answers it with reason
	// QUEUE_NOT_OPEN while the order's event queue is scheduled and not open yet.
	ErrSalesClosed ErrorCode = "SALES_CLOSED"
)

// HTTPStatus: spec 06 §7.8.
var HTTPStatus = map[ErrorCode]int{
	ErrOff: 409, ErrClosed: 409, ErrRecovering: 503, ErrPaused: 503, ErrNotYet: 409,
	ErrTicketStale: 409, ErrTicketExpired: 410, ErrTicketInvalid: 400, ErrQueueInvalid: 400, ErrRevoked: 403,
	ErrBusy: 429, ErrBotCheckFailed: 403, ErrBotCheckUnavailable: 503, ErrPhoneNotVerified: 403, ErrAccountBlocked: 403, ErrRateLimited: 429,
	ErrAdmissionRequired: 403, ErrAdmissionInvalid: 403, ErrAdmissionExpired: 403,
	ErrHoldBudgetExceeded: 429, ErrInventoryBusy: 503, ErrSalesClosed: 409,
}

type WrError struct {
	Code    ErrorCode
	Details map[string]any
}

func NewWrError(code ErrorCode, details map[string]any) *WrError {
	return &WrError{Code: code, Details: details}
}

func (e *WrError) Error() string   { return string(e.Code) }
func (e *WrError) HTTPStatus() int { return HTTPStatus[e.Code] }
