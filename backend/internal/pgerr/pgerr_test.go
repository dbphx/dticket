package pgerr_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/pgerr"
)

func TestUnavailable(t *testing.T) {
	// connection refused: a *pgconn.ConnectError that is not a timeout
	_, connectErr := pgconn.Connect(context.Background(), "postgres://u:p@127.0.0.1:1/db?connect_timeout=1")
	var ce *pgconn.ConnectError
	require.ErrorAs(t, connectErr, &ce)
	require.False(t, errors.Is(connectErr, context.DeadlineExceeded))

	for name, err := range map[string]error{
		"deadline":             context.DeadlineExceeded,
		"wrapped deadline":     fmt.Errorf("acquire: %w", context.DeadlineExceeded),
		"connect error":        connectErr,
		"query_wait_timeout":   &pgconn.PgError{Code: "08P01", Message: "query_wait_timeout"},
		"connection failure":   fmt.Errorf("tx: %w", &pgconn.PgError{Code: "08006"}),
		"too many connections": &pgconn.PgError{Code: "53300"},
		"admin shutdown":       &pgconn.PgError{Code: "57P01"},
		"crash shutdown":       &pgconn.PgError{Code: "57P02"},
		"cannot connect now":   &pgconn.PgError{Code: "57P03"},
	} {
		require.True(t, pgerr.Unavailable(err), name)
	}
	for name, err := range map[string]error{
		"nil":                nil,
		"canceled":           context.Canceled,
		"no rows":            pgx.ErrNoRows,
		"unique violation":   &pgconn.PgError{Code: "23505"},
		"lock not available": &pgconn.PgError{Code: "55P03"}, // INVENTORY_BUSY, mapped before
		"query canceled":     &pgconn.PgError{Code: "57014"}, // INVENTORY_BUSY, mapped before
		"plain":              errors.New("boom"),
	} {
		require.False(t, pgerr.Unavailable(err), name)
	}
}
