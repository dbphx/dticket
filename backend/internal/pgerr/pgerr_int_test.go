//go:build int

package pgerr_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/testkit"
)

func TestTxRetry(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer pool.Close()

	t.Run("deadlock twice then success", func(t *testing.T) {
		calls := 0
		v, err := pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) {
			calls++
			if calls <= 2 {
				return 0, &pgconn.PgError{Code: "40P01"}
			}
			return 42, nil
		})
		require.NoError(t, err)
		require.Equal(t, 42, v)
		require.Equal(t, 3, calls)
	})
	t.Run("third deadlock gives up", func(t *testing.T) {
		calls := 0
		_, err := pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) {
			calls++
			return 0, &pgconn.PgError{Code: "40P01"}
		})
		require.Error(t, err)
		require.Equal(t, "40P01", pgerr.Code(err))
		require.Equal(t, 3, calls)
	})
	t.Run("lock not available retried", func(t *testing.T) {
		calls := 0
		_, err := pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) {
			calls++
			if calls == 1 {
				return 0, &pgconn.PgError{Code: "55P03"}
			}
			return 1, nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
	})
	t.Run("unique violation not retried", func(t *testing.T) {
		calls := 0
		_, err := pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) {
			calls++
			return 0, &pgconn.PgError{Code: "23505", ConstraintName: "x_uq"}
		})
		require.True(t, pgerr.Is(err, "23505", "x_uq"))
		require.True(t, pgerr.Is(err, "23505", ""))
		require.False(t, pgerr.Is(err, "23505", "other"))
		require.Equal(t, 1, calls)
	})
	t.Run("hot sets timeouts", func(t *testing.T) {
		var lock, stmt string
		_, err := pgerr.TxRetry(ctx, pool, true, func(tx pgx.Tx) (struct{}, error) {
			if err := tx.QueryRow(ctx, `SHOW lock_timeout`).Scan(&lock); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, tx.QueryRow(ctx, `SHOW statement_timeout`).Scan(&stmt)
		})
		require.NoError(t, err)
		require.Equal(t, "2s", lock)
		require.Equal(t, "5s", stmt)
	})
	t.Run("not hot leaves defaults", func(t *testing.T) {
		var lock string
		_, err := pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (struct{}, error) {
			return struct{}{}, tx.QueryRow(ctx, `SHOW lock_timeout`).Scan(&lock)
		})
		require.NoError(t, err)
		require.Equal(t, "0", lock)
	})
	t.Run("nil, wrapped and non-pg errors", func(t *testing.T) {
		require.Equal(t, "", pgerr.Code(nil))
		require.Equal(t, "", pgerr.Constraint(context.Canceled))
		require.False(t, pgerr.Is(context.Canceled, "23505", ""))
		w := fmt.Errorf("x: %w", &pgconn.PgError{Code: "23505", ConstraintName: "c1"})
		require.Equal(t, "23505", pgerr.Code(w))
		require.Equal(t, "c1", pgerr.Constraint(w))
		require.True(t, pgerr.Is(w, "23505", "c1"))
		require.False(t, pgerr.Is(w, "23503", ""))
	})
	t.Run("panic propagates and releases the connection", func(t *testing.T) {
		func() {
			defer func() { require.Equal(t, "boom", recover()) }()
			_, _ = pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) { panic("boom") })
		}()
		require.EqualValues(t, 0, pool.Stat().AcquiredConns())
	})
	t.Run("retry runs in a fresh tx", func(t *testing.T) {
		_, err := pool.Exec(ctx, `CREATE TABLE retry_probe (n int)`)
		require.NoError(t, err)
		calls, seen := 0, -1
		_, err = pgerr.TxRetry(ctx, pool, false, func(tx pgx.Tx) (int, error) {
			calls++
			if calls == 1 {
				if _, err := tx.Exec(ctx, `INSERT INTO retry_probe VALUES (1)`); err != nil {
					return 0, err
				}
				return 0, &pgconn.PgError{Code: "40P01"}
			}
			return 0, tx.QueryRow(ctx, `SELECT count(*) FROM retry_probe`).Scan(&seen)
		})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, 0, seen)
	})
}
