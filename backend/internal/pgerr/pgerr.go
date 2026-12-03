// Package pgerr classifies PostgreSQL errors and runs retrying transactions.
package pgerr

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxRetries = 2

// Code returns the SQLSTATE of err, or "" when err is not a PostgreSQL error.
func Code(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Constraint returns the violated constraint name, or "".
func Constraint(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.ConstraintName
	}
	return ""
}

// Is reports whether err has SQLSTATE code and, when constraint is not empty, that constraint name.
func Is(err error, code, constraint string) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != code {
		return false
	}
	return constraint == "" || pe.ConstraintName == constraint
}

// Unavailable reports whether err means the database is overloaded or failing over rather than that the
// request is wrong: a deadline hit while waiting (pool acquire, the pooler's queue, a slow statement under the
// caller's timeout), a failed connect, a connection exception (SQLSTATE class 08, which PgBouncer also uses
// for query_wait_timeout), too_many_connections (53300) or a server shutting down (57P01 admin_shutdown,
// 57P02 crash_shutdown, 57P03 cannot_connect_now). Handlers answer these 503 + Retry-After instead of 500:
// the same request (same Idempotency-Key) may simply be sent again.
func Unavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return true
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return true
	}
	switch c := Code(err); {
	case len(c) == 5 && c[:2] == "08":
		return true
	case c == "53300", c == "57P01", c == "57P02", c == "57P03":
		return true
	}
	return false
}

// TxRetry runs fn in a READ COMMITTED transaction and commits. With hot it first sets the inventory
// lock/statement timeouts (SET LOCAL). Deadlock (40P01) and lock_not_available (55P03) are retried up to
// two more times, each in a fresh transaction; any other error rolls back and is returned.
func TxRetry[T any](ctx context.Context, pool *pgxpool.Pool, hot bool, fn func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	for attempt := 0; ; attempt++ {
		v, err := runTx(ctx, pool, hot, fn)
		if err == nil {
			return v, nil
		}
		if c := Code(err); (c != "40P01" && c != "55P03") || attempt >= maxRetries || ctx.Err() != nil {
			return zero, err
		}
	}
}

func runTx[T any](ctx context.Context, pool *pgxpool.Pool, hot bool, fn func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := pool.Begin(ctx)
	if err != nil {
		return zero, err
	}
	// Also runs on panic; a no-op after Commit.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if hot {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			return zero, err
		}
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			return zero, err
		}
	}
	v, err := fn(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, err
	}
	return v, nil
}
