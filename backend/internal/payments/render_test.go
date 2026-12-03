package payments

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// The payment attempt answers overload / failover 503 SERVICE_UNAVAILABLE + Retry-After, not 500.
func TestRenderErrOverload(t *testing.T) {
	s := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	render := func(err error) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.renderErr(rec, httptest.NewRequest(http.MethodPost, "/v1/me/orders/x/payments", nil), err)
		return rec
	}
	for _, err := range []error{context.DeadlineExceeded, &pgconn.PgError{Code: "08006"}, &pgconn.PgError{Code: "57P01"}} {
		rec := render(err)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	}
	rec := render(&pgconn.PgError{Code: "55P03"})
	require.Contains(t, rec.Body.String(), `"code":"INVENTORY_BUSY"`)
	rec = render(errors.New("boom"))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
}
