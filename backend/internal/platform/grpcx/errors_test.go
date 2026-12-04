package grpcx

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// planTable is the plan's "Error mapping" table (gRPC code and HTTP status per reason), copied here so a
// drift of Reasons from the plan fails, plus the codes TestErrorReasonsMapped found in the handlers.
var planTable = map[string]struct {
	code   codes.Code
	status int
}{
	"VALIDATION_FAILED": {codes.InvalidArgument, 400}, "BAD_REQUEST": {codes.InvalidArgument, 400},
	"IDEMPOTENCY_KEY_REQUIRED": {codes.InvalidArgument, 400},
	"NOT_FOUND":                {codes.NotFound, 404}, "EVENT_NOT_FOUND": {codes.NotFound, 404},
	"SHOW_NOT_FOUND": {codes.NotFound, 404}, "ORDER_NOT_FOUND": {codes.NotFound, 404}, "TICKET_NOT_FOUND": {codes.NotFound, 404},
	"SLUG_TAKEN": {codes.AlreadyExists, 409}, "ACTIVE_ORDER_EXISTS": {codes.AlreadyExists, 409},
	"ADMISSION_USED": {codes.AlreadyExists, 409},
	"SALES_CLOSED":   {codes.FailedPrecondition, 409}, "CAPACITY_BELOW_COMMITTED": {codes.FailedPrecondition, 409},
	"BUCKETS_CHANGE_NEEDS_EMPTY": {codes.FailedPrecondition, 409}, "SEATMAP_IN_USE": {codes.FailedPrecondition, 409},
	"EVENT_NOT_DRAFT": {codes.FailedPrecondition, 409}, "EVENT_NOT_EDITABLE": {codes.FailedPrecondition, 409},
	"INVALID_STATE_TRANSITION": {codes.FailedPrecondition, 409}, "ORDER_NOT_PENDING": {codes.FailedPrecondition, 409},
	"ORDER_NOT_PAID": {codes.FailedPrecondition, 409}, "EMAIL_QUEUED": {codes.FailedPrecondition, 409},
	"COVER_REQUIRED": {codes.FailedPrecondition, 409}, "HOLD_ABOUT_TO_EXPIRE": {codes.FailedPrecondition, 409},
	"PAYMENT_ATTEMPT_FAILED":   {codes.FailedPrecondition, 409},
	"IDEMPOTENCY_IN_PROGRESS":  {codes.Aborted, 409},
	"UNAUTHENTICATED":          {codes.Unauthenticated, 401},
	"DEVICE_SIGNATURE_INVALID": {codes.Unauthenticated, 401}, "DEVICE_REVOKED": {codes.Unauthenticated, 401},
	"ACCOUNT_BLOCKED": {codes.PermissionDenied, 403}, "PHONE_NOT_VERIFIED": {codes.PermissionDenied, 403},
	"BOT_CHECK_FAILED": {codes.PermissionDenied, 403}, "ADMISSION_INVALID": {codes.PermissionDenied, 403},
	"RATE_LIMITED":        {codes.ResourceExhausted, 429},
	"SERVICE_UNAVAILABLE": {codes.Unavailable, 503}, "INVENTORY_BUSY": {codes.Unavailable, 503},
	"ADMIN_BUSY_RETRY": {codes.Unavailable, 503}, "MEDIA_UNAVAILABLE": {codes.Unavailable, 503},
	"PAYMENT_PROVIDER_UNAVAILABLE": {codes.Unavailable, 502},
	"INTERNAL":                     {codes.Internal, 500},
	// found by TestErrorReasonsMapped (recorded in the plan's table)
	"IDEMPOTENCY_KEY_REUSED": {codes.InvalidArgument, 422}, "INVALID_SIGNATURE": {codes.InvalidArgument, 400},
	"PAYLOAD_TOO_LARGE": {codes.InvalidArgument, 413}, "UNSUPPORTED_MEDIA_TYPE": {codes.InvalidArgument, 415},
	"CROSS_SITE_REQUEST": {codes.PermissionDenied, 403}, "BOT_CHECK_UNAVAILABLE": {codes.Unavailable, 503}, "EVENTLOG_UNAVAILABLE": {codes.Unavailable, 503},
	"METHOD_NOT_ALLOWED": {codes.Unimplemented, 405},
}

var planRetry = map[string]time.Duration{"INVENTORY_BUSY": time.Second, "ADMIN_BUSY_RETRY": 2 * time.Second,
	"IDEMPOTENCY_IN_PROGRESS": time.Second}

// Each reason of the table → status → HTTPError gives the same HTTP status, code and details, and
// Retry-After from RetryInfo; also over a real gRPC hop (details survive the wire).
func TestErrorRoundTrip(t *testing.T) {
	require.Len(t, Reasons, len(planTable), "Reasons and the plan table have the same rows")
	details := map[string]any{"ticketTypeId": "tt-1", "available": float64(3), "nested": map[string]any{"a": "b"}}
	for reason, want := range planTable {
		t.Run(reason, func(t *testing.T) {
			err := Error(reason, details, 0)
			require.Equal(t, want.code, status.Code(err), "gRPC code")
			st, code, msg, d, retry := HTTPError(err)
			require.Equal(t, want.status, st)
			require.Equal(t, reason, code)
			require.NotEmpty(t, msg)
			require.Equal(t, details, d)
			require.Equal(t, planRetry[reason], retry)
		})
	}

	// the caller's Retry-After wins (RATE_LIMITED: the bucket's own wait)
	_, _, _, _, retry := HTTPError(Error("RATE_LIMITED", nil, 7*time.Second))
	require.Equal(t, 7*time.Second, retry)
	require.Equal(t, "7", RetryAfterSeconds(retry))
	require.Equal(t, "1", RetryAfterSeconds(300*time.Millisecond))

	// a route's own status and message travel as they are (VALIDATION_FAILED is 422 on some routes)
	st, code, msg, d, _ := HTTPError(ErrorStatus(422, "VALIDATION_FAILED", "Quantity too high.", map[string]any{"field": "qty"}, 0))
	require.Equal(t, 422, st)
	require.Equal(t, "VALIDATION_FAILED", code)
	require.Equal(t, "Quantity too high.", msg)
	require.Equal(t, map[string]any{"field": "qty"}, d)

	// no dticket ErrorInfo: the gRPC code decides
	for c, want := range map[codes.Code]int{codes.DeadlineExceeded: 503, codes.Unavailable: 503, codes.Internal: 500,
		codes.Unknown: 500, codes.DataLoss: 500, codes.Unimplemented: 500, codes.PermissionDenied: 500, codes.InvalidArgument: 500} {
		st, code, _, d, retry := HTTPError(status.Error(c, "boom"))
		require.Equal(t, want, st, c.String())
		require.Nil(t, d)
		if want == 503 {
			require.Equal(t, "SERVICE_UNAVAILABLE", code)
			require.Equal(t, time.Second, retry)
		} else {
			require.Equal(t, "INTERNAL", code)
			require.Zero(t, retry)
		}
	}
	st, code, _, _, _ = HTTPError(context.DeadlineExceeded)
	require.Equal(t, http.StatusServiceUnavailable, st)
	require.Equal(t, "SERVICE_UNAVAILABLE", code)
	st, code, _, _, _ = HTTPError(errors.New("plain"))
	require.Equal(t, 500, st)
	require.Equal(t, "INTERNAL", code)

	// over the wire
	impl := &testSrv{answer: func(context.Context) error {
		return Error("ADMIN_BUSY_RETRY", map[string]any{"eventId": "e-1"}, 0)
	}}
	addr := serve(t, NewServer(ServerOptions{Name: "test", Dev: true}), impl)
	cc, err := Dial(context.Background(), addr, ClientOptions{Caller: "catalog"})
	require.NoError(t, err)
	defer cc.Close()
	st, code, _, d, retry = HTTPError(call(withTimeout(t), cc, setThing))
	require.Equal(t, 503, st)
	require.Equal(t, "ADMIN_BUSY_RETRY", code)
	require.Equal(t, map[string]any{"eventId": "e-1"}, d)
	require.Equal(t, 2*time.Second, retry)

	// a handler's plain error never leaks its text across the hop
	impl.answer = func(context.Context) error { return errors.New("pq: secret table detail") }
	err = call(withTimeout(t), cc, setThing)
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, err.Error(), "secret")
	st, code, _, _, _ = HTTPError(err)
	require.Equal(t, 500, st)
	require.Equal(t, "INTERNAL", code)
}

// Every RenderError(w, status, "CODE", ...) literal under internal/ has a row in Reasons.
func TestErrorReasonsMapped(t *testing.T) {
	root, err := filepath.Abs("../..") // backend/internal
	require.NoError(t, err)
	found := map[string][]string{}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || len(ce.Args) < 3 {
				return true
			}
			var name string
			switch fn := ce.Fun.(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			if name != "RenderError" {
				return true
			}
			if lit, ok := ce.Args[2].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				code, err := strconv.Unquote(lit.Value)
				if err == nil {
					rel, _ := filepath.Rel(root, path)
					found[code] = append(found[code], rel+":"+strconv.Itoa(fset.Position(lit.Pos()).Line))
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	require.Greater(t, len(found), 15, "the scan sees the handlers' codes")
	var missing []string
	for code, where := range found {
		if _, ok := Reasons[code]; !ok {
			missing = append(missing, code+" ("+strings.Join(where, ", ")+")")
		}
	}
	sort.Strings(missing)
	require.Empty(t, missing, "RenderError codes without a row in grpcx.Reasons")
}
