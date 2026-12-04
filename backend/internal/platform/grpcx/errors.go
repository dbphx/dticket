package grpcx

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// ErrorDomain is the google.rpc.ErrorInfo domain of dticket errors.
const ErrorDomain = "dticket"

// ErrorInfo metadata keys.
const (
	mdDetails    = "details"
	mdHTTPStatus = "http_status"
)

// Reason is one row of the error mapping table: the public HTTP error code (the ErrorInfo reason), its
// gRPC code, its HTTP status, and the Retry-After used when the caller passes none.
type Reason struct {
	Code       codes.Code
	HTTPStatus int
	RetryAfter time.Duration
	Message    string
}

const (
	msgInternal    = "Internal error."
	msgUnavailable = "Temporarily unavailable, try again shortly."
)

// Reasons is the error mapping table (plan "Error mapping (gRPC status ↔ HTTP code used today)"). The
// HTTP status is the one the public API answers today; a route that answers another status for the same
// code (VALIDATION_FAILED 400 vs 422) passes it with ErrorStatus, and it travels in ErrorInfo metadata.
// Rows marked "found by TestErrorReasonsMapped" are codes the HTTP handlers use that the plan's table
// did not list. Every RenderError literal under internal/ must have a row (TestErrorReasonsMapped).
var Reasons = map[string]Reason{
	// INVALID_ARGUMENT
	"VALIDATION_FAILED":        {codes.InvalidArgument, http.StatusBadRequest, 0, "Invalid request."},
	"BAD_REQUEST":              {codes.InvalidArgument, http.StatusBadRequest, 0, "Bad request."},
	"IDEMPOTENCY_KEY_REQUIRED": {codes.InvalidArgument, http.StatusBadRequest, 0, "An Idempotency-Key header is required."},
	// found by TestErrorReasonsMapped
	"IDEMPOTENCY_KEY_REUSED": {codes.InvalidArgument, http.StatusUnprocessableEntity, 0, "This Idempotency-Key was used with another request."},
	"INVALID_SIGNATURE":      {codes.InvalidArgument, http.StatusBadRequest, 0, "The payment result could not be verified."},
	"PAYLOAD_TOO_LARGE":      {codes.InvalidArgument, http.StatusRequestEntityTooLarge, 0, "The request body is too large."},
	"UNSUPPORTED_MEDIA_TYPE": {codes.InvalidArgument, http.StatusUnsupportedMediaType, 0, "Content-Type must be application/json."},

	// NOT_FOUND
	"NOT_FOUND":        {codes.NotFound, http.StatusNotFound, 0, "Not found."},
	"EVENT_NOT_FOUND":  {codes.NotFound, http.StatusNotFound, 0, "Event not found."},
	"SHOW_NOT_FOUND":   {codes.NotFound, http.StatusNotFound, 0, "Show not found."},
	"ORDER_NOT_FOUND":  {codes.NotFound, http.StatusNotFound, 0, "Order not found."},
	"TICKET_NOT_FOUND": {codes.NotFound, http.StatusNotFound, 0, "Ticket not found."},

	// ALREADY_EXISTS
	"SLUG_TAKEN":          {codes.AlreadyExists, http.StatusConflict, 0, "This slug is already taken."},
	"ACTIVE_ORDER_EXISTS": {codes.AlreadyExists, http.StatusConflict, 0, "An active order already exists."},
	// GO-API-124 F4: this waiting-room admission already has a live order
	"ADMISSION_USED": {codes.AlreadyExists, http.StatusConflict, 0, "This waiting-room turn already has an order."},

	// FAILED_PRECONDITION (409)
	"SALES_CLOSED":               {codes.FailedPrecondition, http.StatusConflict, 0, "Sales are closed."},
	"CAPACITY_BELOW_COMMITTED":   {codes.FailedPrecondition, http.StatusConflict, 0, "Capacity is below the tickets already held or sold."},
	"BUCKETS_CHANGE_NEEDS_EMPTY": {codes.FailedPrecondition, http.StatusConflict, 0, "Inventory buckets can only change while nothing is held or sold."},
	"SEATMAP_IN_USE":             {codes.FailedPrecondition, http.StatusConflict, 0, "The seat map is in use."},
	"EVENT_NOT_DRAFT":            {codes.FailedPrecondition, http.StatusConflict, 0, "The event is not a draft."},
	"EVENT_NOT_EDITABLE":         {codes.FailedPrecondition, http.StatusConflict, 0, "The event can no longer be edited."},
	"INVALID_STATE_TRANSITION":   {codes.FailedPrecondition, http.StatusConflict, 0, "Invalid state transition."},
	"ORDER_NOT_PENDING":          {codes.FailedPrecondition, http.StatusConflict, 0, "The order is not pending."},
	"ORDER_NOT_PAID":             {codes.FailedPrecondition, http.StatusConflict, 0, "The order is not paid."},
	"EMAIL_QUEUED":               {codes.FailedPrecondition, http.StatusConflict, 0, "The e-mail is already queued."},
	"COVER_REQUIRED":             {codes.FailedPrecondition, http.StatusConflict, 0, "A cover image is required."},
	"HOLD_ABOUT_TO_EXPIRE":       {codes.FailedPrecondition, http.StatusConflict, 0, "The hold is about to expire."},
	"PAYMENT_ATTEMPT_FAILED":     {codes.FailedPrecondition, http.StatusConflict, 0, "The payment attempt failed."},

	// ABORTED
	"IDEMPOTENCY_IN_PROGRESS": {codes.Aborted, http.StatusConflict, time.Second, "A request with this Idempotency-Key is in progress."},

	// UNAUTHENTICATED
	"UNAUTHENTICATED":          {codes.Unauthenticated, http.StatusUnauthorized, 0, "Authentication required."},
	"DEVICE_SIGNATURE_INVALID": {codes.Unauthenticated, http.StatusUnauthorized, 0, "The device signature is invalid."},
	"DEVICE_REVOKED":           {codes.Unauthenticated, http.StatusUnauthorized, 0, "This device is revoked or expired."},

	// PERMISSION_DENIED
	"ACCOUNT_BLOCKED":    {codes.PermissionDenied, http.StatusForbidden, 0, "This account is blocked."},
	"PHONE_NOT_VERIFIED": {codes.PermissionDenied, http.StatusForbidden, 0, "The phone number is not verified."},
	"BOT_CHECK_FAILED":   {codes.PermissionDenied, http.StatusForbidden, 0, "The bot check failed."},
	"ADMISSION_INVALID":  {codes.PermissionDenied, http.StatusForbidden, 0, "The admission is not valid."},
	// found by TestErrorReasonsMapped
	"CROSS_SITE_REQUEST": {codes.PermissionDenied, http.StatusForbidden, 0, "Cross-site request refused."},

	// RESOURCE_EXHAUSTED (+ Retry-After from the caller)
	"RATE_LIMITED": {codes.ResourceExhausted, http.StatusTooManyRequests, 0, "Too many requests, slow down."},

	// UNAVAILABLE (503 unless noted)
	"SERVICE_UNAVAILABLE":          {codes.Unavailable, http.StatusServiceUnavailable, 0, msgUnavailable},
	"INVENTORY_BUSY":               {codes.Unavailable, http.StatusServiceUnavailable, time.Second, "Too many buyers right now, try again shortly."},
	"ADMIN_BUSY_RETRY":             {codes.Unavailable, http.StatusServiceUnavailable, 2 * time.Second, "The event is busy with buyers, try again in a few seconds."},
	"MEDIA_UNAVAILABLE":            {codes.Unavailable, http.StatusServiceUnavailable, 0, "Image upload is not configured on this server."},
	"PAYMENT_PROVIDER_UNAVAILABLE": {codes.Unavailable, http.StatusBadGateway, 0, "The payment provider is unavailable."},
	// found by TestErrorReasonsMapped
	"BOT_CHECK_UNAVAILABLE": {codes.Unavailable, http.StatusServiceUnavailable, 0, "The bot check is unavailable, try again shortly."},
	// the event log's trace route (eventlog/trace.go): ClickHouse unreachable or slower than its timeout
	"EVENTLOG_UNAVAILABLE": {codes.Unavailable, http.StatusServiceUnavailable, 0, "The event log store is not reachable, try again shortly."},

	// INTERNAL
	"INTERNAL": {codes.Internal, http.StatusInternalServerError, 0, msgInternal},
	// found by TestErrorReasonsMapped (the router's 405; never sent over gRPC, mapped for completeness)
	"METHOD_NOT_ALLOWED": {codes.Unimplemented, http.StatusMethodNotAllowed, 0, "Method not allowed."},
}

// Error is the gRPC error of a public HTTP error code (the mapping table's reason): the table's code and
// HTTP status, its default message, httpDetails as the error body's details, and retryAfter (0 = the
// table's default) as google.rpc.RetryInfo. An unknown reason becomes INTERNAL.
func Error(reason string, httpDetails map[string]any, retryAfter time.Duration) error {
	r, ok := Reasons[reason]
	if !ok {
		return ErrorStatus(http.StatusInternalServerError, reason, msgInternal, httpDetails, retryAfter)
	}
	return ErrorStatus(r.HTTPStatus, reason, r.Message, httpDetails, retryAfter)
}

// ErrorStatus is Error with the exact HTTP status and message the route answers today (a handler's
// apiError carried over a hop as it is). The gRPC code comes from the table, or from httpStatus for a
// reason the table does not have.
func ErrorStatus(httpStatus int, reason, message string, httpDetails map[string]any, retryAfter time.Duration) error {
	r, ok := Reasons[reason]
	code := codeForHTTP(httpStatus)
	if ok {
		code = r.Code
		if retryAfter == 0 {
			retryAfter = r.RetryAfter
		}
	}
	md := map[string]string{mdHTTPStatus: strconv.Itoa(httpStatus)}
	if len(httpDetails) > 0 {
		if b, err := json.Marshal(httpDetails); err == nil {
			md[mdDetails] = string(b)
		}
	}
	st := status.New(code, message)
	info := &errdetails.ErrorInfo{Reason: reason, Domain: ErrorDomain, Metadata: md}
	var withDetails *status.Status
	var err error
	if retryAfter > 0 {
		withDetails, err = st.WithDetails(info, &errdetails.RetryInfo{RetryDelay: durationpb.New(retryAfter)})
	} else {
		withDetails, err = st.WithDetails(info)
	}
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// HTTPError maps an error of a gRPC call to the public HTTP answer: status, code, message, details and
// Retry-After. A dticket ErrorInfo wins (reason first, its http_status, else the table's status). Without
// one, the gRPC code decides: UNAVAILABLE / DEADLINE_EXCEEDED / CANCELED → 503 SERVICE_UNAVAILABLE with
// Retry-After 1 s, anything else (an INTERNAL, an UNIMPLEMENTED, the allowlist's PERMISSION_DENIED, a
// missing deadline's INVALID_ARGUMENT: all faults between services, not the buyer's) → 500 INTERNAL.
// nil → 200 and zero values.
func HTTPError(err error) (int, string, string, map[string]any, time.Duration) {
	if err == nil {
		return http.StatusOK, "", "", nil, 0
	}
	st := toStatus(err)
	var info *errdetails.ErrorInfo
	var retry time.Duration
	for _, d := range st.Details() {
		switch v := d.(type) {
		case *errdetails.ErrorInfo:
			if v.GetDomain() == ErrorDomain && info == nil {
				info = v
			}
		case *errdetails.RetryInfo:
			if v.GetRetryDelay() != nil {
				retry = v.GetRetryDelay().AsDuration()
			}
		}
	}
	if info != nil && info.GetReason() != "" {
		reason := info.GetReason()
		httpStatus := 0
		if s, err := strconv.Atoi(info.GetMetadata()[mdHTTPStatus]); err == nil && s >= 400 && s <= 599 {
			httpStatus = s
		}
		r, known := Reasons[reason]
		if httpStatus == 0 {
			if known {
				httpStatus = r.HTTPStatus
			} else {
				httpStatus = http.StatusInternalServerError
			}
		}
		var details map[string]any
		if raw := info.GetMetadata()[mdDetails]; raw != "" {
			_ = json.Unmarshal([]byte(raw), &details)
		}
		msg := st.Message()
		if msg == "" && known {
			msg = r.Message
		}
		return httpStatus, reason, msg, details, retry
	}
	switch st.Code() {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		if retry == 0 {
			retry = time.Second
		}
		return http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", msgUnavailable, nil, retry
	default:
		return http.StatusInternalServerError, "INTERNAL", msgInternal, nil, 0
	}
}

// RetryAfterSeconds is the Retry-After header value of d: whole seconds, rounded up, at least 1.
func RetryAfterSeconds(d time.Duration) string {
	s := int64(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return strconv.FormatInt(s, 10)
}

func toStatus(err error) *status.Status {
	if st, ok := status.FromError(err); ok {
		return st
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return status.FromContextError(err)
	}
	return status.New(codes.Unknown, err.Error())
}

// codeForHTTP is the gRPC code of an HTTP status the table does not name.
func codeForHTTP(s int) codes.Code {
	switch {
	case s == http.StatusUnauthorized:
		return codes.Unauthenticated
	case s == http.StatusForbidden:
		return codes.PermissionDenied
	case s == http.StatusNotFound:
		return codes.NotFound
	case s == http.StatusConflict:
		return codes.FailedPrecondition
	case s == http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case s >= 400 && s < 500:
		return codes.InvalidArgument
	case s == http.StatusBadGateway || s == http.StatusServiceUnavailable || s == http.StatusGatewayTimeout:
		return codes.Unavailable
	default:
		return codes.Internal
	}
}
