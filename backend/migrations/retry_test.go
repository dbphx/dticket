package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/migrations"
)

func TestRetryLockTimeout(t *testing.T) {
	ctx := context.Background()
	noWait := func(int) time.Duration { return 0 }
	lock := fmt.Errorf("partial migration error (type:sql,version:19): %w", &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"})

	calls := 0
	require.NoError(t, migrations.RetryLockTimeout(ctx, noWait, nil, func() error {
		calls++
		if calls < 3 {
			return lock
		}
		return nil
	}))
	require.Equal(t, 3, calls, "retried until the step got its lock")

	calls = 0
	err := migrations.RetryLockTimeout(ctx, noWait, nil, func() error { calls++; return lock })
	require.Equal(t, migrations.LockTries, calls)
	require.True(t, migrations.IsLockTimeout(err))

	calls = 0
	other := errors.New("syntax error")
	require.ErrorIs(t, migrations.RetryLockTimeout(ctx, noWait, nil, func() error { calls++; return other }), other)
	require.Equal(t, 1, calls, "other errors are not retried")

	require.True(t, migrations.IsLockTimeout(errors.New("ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)")))
}
