package migrations

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// LockTries is how many times RetryLockTimeout runs a migration run that failed on a lock timeout.
const LockTries = 5

// IsLockTimeout: err is (or wraps, or reports) SQLSTATE 55P03 lock_not_available, what a migration step
// under SET LOCAL lock_timeout returns behind a long transaction.
func IsLockTimeout(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "55P03"
	}
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 55P03") // goose's error may not unwrap
}

// RetryLockTimeout runs fn (a whole migration run) up to LockTries times while it fails on a lock timeout,
// waiting wait(try) between tries (nil: 2 s × try, ±50 % jitter). The migrations that take locks on hot
// tables are idempotent per step (00017, 00019: NO TRANSACTION, IF [NOT] EXISTS), so a re-run continues
// where the timed-out step stopped. Any other error, and the last lock timeout, is returned.
func RetryLockTimeout(ctx context.Context, wait func(try int) time.Duration, log func(string, ...any), fn func() error) error {
	if wait == nil {
		wait = func(try int) time.Duration {
			return time.Duration(float64(2*time.Second*time.Duration(try)) * (0.5 + rand.Float64()))
		}
	}
	var err error
	for try := 1; try <= LockTries; try++ {
		if err = fn(); err == nil || !IsLockTimeout(err) {
			return err
		}
		if try == LockTries {
			break
		}
		d := wait(try)
		if log != nil {
			log("migrate: lock timeout (try %d of %d), retrying in %s: %v", try, LockTries, d.Round(time.Millisecond), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return fmt.Errorf("lock timeout after %d tries: %w", LockTries, err)
}
