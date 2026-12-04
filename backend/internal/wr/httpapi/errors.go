package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/core"
)

// Response codes outside spec 06 §7.8 (ExtraCode in api-error.ts).
const (
	CodeUnauthenticated = "UNAUTHENTICATED"
	CodeBadRequest      = "BAD_REQUEST"
	CodeNotFound        = "NOT_FOUND"
	CodeConflict        = "CONFLICT"
	CodeInternal        = "INTERNAL"
)

var messages = map[string]string{
	"WR_OFF":                 "The waiting room is not open.",
	"WR_CLOSED":              "The waiting room no longer accepts new customers.",
	"WR_RECOVERING":          "The waiting room is temporarily unavailable; retry shortly.",
	"EVENT_STATE_PENDING":    "The event was just changed and the waiting room has not seen it yet; retry in a few seconds.",
	"WR_PAUSED":              "Admissions are paused.",
	"WR_NOT_YET":             "Your number has not been called yet.",
	"WR_TICKET_STALE":        "This ticket is out of date; use the ticket in details.",
	"WR_TICKET_EXPIRED":      "This ticket is no longer valid; join the queue again.",
	"WR_TICKET_INVALID":      "The queue ticket is invalid.",
	"WR_QUEUE_INVALID":       "The queue id is invalid.",
	"WR_REVOKED":             "Access to this sale has been revoked.",
	"WR_BUSY":                "Checkout is busy; retry after the given delay.",
	"BOT_CHECK_FAILED":       "The bot check failed.",
	"BOT_CHECK_UNAVAILABLE":  "The bot check is unavailable right now; retry shortly.",
	"PHONE_NOT_VERIFIED":     "A verified phone number is required.",
	"ACCOUNT_BLOCKED":        "This account is blocked.",
	"RATE_LIMITED":           "Too many requests.",
	CodeUnauthenticated:      "Authentication required.",
	CodeBadRequest:           "Bad request.",
	CodeNotFound:             "Not found.",
	CodeConflict:             "The request conflicts with the current state.",
	CodeInternal:             "Internal error.",
	"UNSUPPORTED_MEDIA_TYPE": "Admin writes take application/json.",
}

// MessageFor is messageFor: the fixed English message of a code (the code itself when unknown).
func MessageFor(code string) string {
	if m, ok := messages[code]; ok {
		return m
	}
	return code
}

// ApiError is an error with its full HTTP rendering: `{error:{code,message,details}}`.
type ApiError struct {
	Code   string
	Status int
	// Message overrides MessageFor(Code) (framework errors: "Cannot GET /x", body parser messages).
	Message string
	// Details: nil = the key is absent.
	Details     any
	RetryAfterS *int
	SetCookie   string
}

func (e *ApiError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return MessageFor(e.Code)
}

type errOpt func(*ApiError)

func withStatus(s int) errOpt       { return func(e *ApiError) { e.Status = s } }
func withRetryAfter(s int) errOpt   { return func(e *ApiError) { e.RetryAfterS = &s } }
func withSetCookie(c string) errOpt { return func(e *ApiError) { e.SetCookie = c } }

// wrError: §7.8 status; 503s carry Retry-After: 5 unless told otherwise.
func wrError(code core.ErrorCode, details any, opts ...errOpt) *ApiError {
	e := &ApiError{Code: string(code), Status: core.HTTPStatus[code], Details: details}
	for _, o := range opts {
		o(e)
	}
	if e.RetryAfterS == nil && e.Status == http.StatusServiceUnavailable {
		five := 5
		e.RetryAfterS = &five
	}
	return e
}

func recovering() *ApiError { return wrError(core.ErrRecovering, nil) }

// ---------- outage classification ----------

var (
	// B1 (chaos CH-13): OOM (maxmemory + noeviction), EXECABORT (a MULTI whose command got OOM), BUSY (a
	// script past lua-time-limit) and MISCONF (writes refused after a failed save) also mean "Redis cannot
	// serve right now".
	redisReplyOutage = regexp.MustCompile(`^(READONLY|LOADING|MASTERDOWN|CLUSTERDOWN|TRYAGAIN|OOM|EXECABORT|BUSY|MISCONF)\b`)
	pgMsgOutage      = regexp.MustCompile(`^(timeout exceeded when trying to connect|Connection terminated|Query read timeout|Client has encountered a connection error)`)
)

// isRedisOutage: connection loss / failover — the queue cannot tell its state → 503, never 500 (§7 preamble).
// The TS ioredis codes map to syscall errnos and net errors; reply prefixes and the ioredis messages are
// kept as written.
func isRedisOutage(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ETIMEDOUT, syscall.EPIPE,
		syscall.EHOSTUNREACH, io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, redis.ErrClosed, redis.ErrPoolTimeout,
		redis.ErrPoolExhausted} {
		if errors.Is(err, target) {
			return true
		}
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	if errors.As(err, &opErr) || errors.As(err, &dnsErr) {
		return true
	}
	// G1: a command that outlives go-redis's 3 s read timeout can surface as a bare "i/o timeout"
	// (os.ErrDeadlineExceeded, no *net.OpError around it). ioredis has no command timeout, so in TS a slow
	// Redis never produced a 500; here it is the same outage → 503.
	var netErr net.Error
	if errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return true
	}
	msg := err.Error()
	// a Redis error reply wrapped by the store ("wrRedeem: OOM …"): match the reply itself
	var reply redis.Error
	if errors.As(err, &reply) && redisReplyOutage.MatchString(reply.Error()) {
		return true
	}
	return redisReplyOutage.MatchString(msg) || strings.HasPrefix(msg, "Connection is closed") ||
		strings.HasPrefix(msg, "Stream isn't writeable")
}

// PG SQLSTATEs meaning "PG cannot serve right now" (shutdown, too many connections, starting up).
var pgUnavailable = map[string]bool{
	"57P01": true, "57P02": true, "57P03": true, "53300": true, "53400": true,
	"08000": true, "08001": true, "08003": true, "08004": true, "08006": true,
}

// isPgOutage (S4): pool / connection failures, and the http role's query deadline (TS query_timeout) → 503.
func isPgOutage(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgUnavailable[pgErr.Code]
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) || pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	return pgMsgOutage.MatchString(msg) || strings.Contains(msg, "closed pool") || strings.Contains(msg, "conn closed")
}

// ---------- rendering (error-filter.ts) ----------

type rendered struct {
	status      int
	code        string
	message     string
	details     any
	retryAfterS *int
	setCookie   string
}

func fiveSeconds() *int { five := 5; return &five }

func render(err error, log *slog.Logger) rendered {
	var ae *ApiError
	if errors.As(err, &ae) {
		return rendered{ae.Status, ae.Code, ae.Error(), ae.Details, ae.RetryAfterS, ae.SetCookie}
	}
	var adm *admin.Error
	if errors.As(err, &adm) {
		return rendered{status: adm.Status, code: adm.Code, message: MessageFor(adm.Code), details: adm.Details, retryAfterS: adm.RetryAfterS}
	}
	var we *core.WrError
	if errors.As(err, &we) {
		status := core.HTTPStatus[we.Code]
		r := rendered{status: status, code: string(we.Code), message: MessageFor(string(we.Code))}
		if we.Details != nil {
			r.details = we.Details
		}
		if status == http.StatusServiceUnavailable {
			r.retryAfterS = fiveSeconds()
		}
		return r
	}
	if isRedisOutage(err) {
		log.Warn("redis unavailable", "err", err.Error())
		return rendered{503, string(core.ErrRecovering), MessageFor(string(core.ErrRecovering)), nil, fiveSeconds(), ""}
	}
	if isPgOutage(err) {
		log.Warn("postgres unavailable", "err", err.Error())
		return rendered{503, string(core.ErrRecovering), MessageFor(string(core.ErrRecovering)), nil, fiveSeconds(), ""}
	}
	if errors.Is(err, context.Canceled) {
		// Not in TS (Node never cancels a request): only pre-reservation reads see the client's ctx.
		log.Warn("request cancelled", "err", err.Error())
		return rendered{503, string(core.ErrRecovering), MessageFor(string(core.ErrRecovering)), nil, fiveSeconds(), ""}
	}
	var auth *adapters.AuthError
	if errors.As(err, &auth) {
		return rendered{status: 401, code: CodeUnauthenticated, message: MessageFor(CodeUnauthenticated)}
	}
	log.Error("unhandled error", "err", err.Error())
	return rendered{status: 500, code: CodeInternal, message: MessageFor(CodeInternal)}
}

type errorBody struct {
	Error      errorObj `json:"error"`
	ServerTime int64    `json:"serverTime"`
}

type errorObj struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"` // absent ⇔ TS details undefined; never a nil-but-present value
}

// writeError renders every failure as `{error:{code,message,details}, serverTime}` (spec 06 §7.8, base spec
// §6) with Cache-Control: no-store.
func writeError(w http.ResponseWriter, err error, log *slog.Logger) {
	r := render(err, log)
	h := w.Header()
	if r.retryAfterS != nil {
		h.Set("Retry-After", strconv.Itoa(*r.retryAfterS))
	}
	if r.setCookie != "" {
		h.Add("Set-Cookie", r.setCookie)
	}
	h.Set("Cache-Control", "no-store")
	// serverTime: the waiting page's clock source (Task 12 fix); error bodies are never cached (no-store)
	writeJSON(w, r.status, errorBody{Error: errorObj{Code: r.code, Message: r.message, Details: r.details}, ServerTime: nowMs()})
}

func nowMs() int64 { return time.Now().UnixMilli() }
