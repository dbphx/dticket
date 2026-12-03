package orders

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/inventory"
)

// Overload and failover errors are 503 SERVICE_UNAVAILABLE + Retry-After (the buyer retries with the same
// key); lock / statement timeouts stay INVENTORY_BUSY; anything else stays 500.
func TestRenderErrOverload(t *testing.T) {
	s := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	render := func(ctx context.Context, err error) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/me/orders", nil).WithContext(ctx)
		s.renderErr(rec, r, err)
		return rec
	}
	for name, err := range map[string]error{
		"deadline (pool acquire, pooler queue)": fmt.Errorf("begin: %w", context.DeadlineExceeded),
		"query_wait_timeout":                    &pgconn.PgError{Code: "08P01", Message: "query_wait_timeout"},
		"too many connections":                  &pgconn.PgError{Code: "53300"},
		"admin shutdown (failover)":             &pgconn.PgError{Code: "57P01"},
		"cannot connect now":                    &pgconn.PgError{Code: "57P03"},
	} {
		rec := render(context.Background(), err)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, name)
		require.Equal(t, "1", rec.Header().Get("Retry-After"), name)
		require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`, name)
	}
	for name, err := range map[string]error{
		"busy":         inventory.ErrBusy,
		"lock timeout": &pgconn.PgError{Code: "55P03"},
		"stmt timeout": &pgconn.PgError{Code: "57014"},
	} {
		rec := render(context.Background(), err)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, name)
		require.Contains(t, rec.Body.String(), `"code":"INVENTORY_BUSY"`, name)
	}
	rec := render(context.Background(), errors.New("boom"))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, rec.Header().Get("Retry-After"))

	// the client went away: not an overload signal, the old answer stands
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rec = render(gone, context.DeadlineExceeded)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
}
