package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/blocklist"
)

// Customer administration (plan services-split Task 8, cross-module row #14): the block and unblock of a
// customer account are identity's writes. The waiting room's admin block and commerce's risk-flag action call
// them over gRPC (CustomerAdminService); identity's dev route POST /dev/customers/{id}/status uses them too.

// ErrCustomerNotFound: no such customer, or a deleted one (it cannot be blocked or unblocked).
var ErrCustomerNotFound = errors.New("customer not found")

// ErrInvalidStatus: an unblock to a status other than active or deletion_pending.
var ErrInvalidStatus = errors.New("restore status must be active or deletion_pending")

// SystemActor is the audit actor of a write without a staff member (the dev route).
const SystemActor = "00000000-0000-0000-0000-000000000000"

// Admin performs the customer administration writes on identity's own tables (a pool whose search_path is
// identity) and the blocklist marker in Redis (nil = none: the locked set of every verifier, refreshed every
// 2 s, still applies the block).
type Admin struct {
	Pool  *pgxpool.Pool
	Redis redis.Cmdable
	Log   *slog.Logger
}

func (a *Admin) log() *slog.Logger {
	if a.Log == nil {
		return slog.Default()
	}
	return a.Log
}

func actorOf(staffID string) string {
	if _, err := uuid.Parse(staffID); err != nil {
		return SystemActor
	}
	return staffID
}

// Block locks the customer in one transaction: customer.status = 'locked' (from active or
// deletion_pending; a deleted or unknown customer is ErrCustomerNotFound), its live sessions revoked (no
// refresh), the new state emitted (identity.customer.state, after the row lock), audited CUSTOMER_BLOCK
// {reason, previousStatus} in identity.audit_log. After the commit it sets the marker id:blocked:{cid}; a
// marker failure is logged only (the verifiers' locked set holds the block within 2 s). Idempotent: an
// already locked customer is written again (one more state version) and answers prev "locked".
func (a *Admin) Block(ctx context.Context, customerID, reason, staffID string) (prev string, err error) {
	cid, err := normalizeID(customerID)
	if err != nil {
		return "", err
	}
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1 FOR UPDATE`, cid).Scan(&prev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCustomerNotFound
			}
			return err
		}
		if prev == "deleted" {
			return ErrCustomerNotFound
		}
		if _, err := tx.Exec(ctx, `UPDATE customer SET status = 'locked', updated_at = now() WHERE id = $1`, cid); err != nil {
			return err
		}
		if _, err := EmitState(ctx, tx, cid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE session SET revoked_at = now(), revoke_reason = 'admin', updated_at = now()
       WHERE subject_type = 'customer' AND subject_id = $1 AND revoked_at IS NULL`, cid); err != nil {
			return err
		}
		return audit(ctx, tx, actorOf(staffID), "CUSTOMER_BLOCK", cid, map[string]any{"reason": reason, "previousStatus": prev})
	})
	if err != nil {
		return "", err
	}
	if a.Redis != nil {
		if err := a.markBlocked(ctx, cid); err != nil {
			a.log().Warn("identity: blocklist marker not written; the locked set applies the block within 2 s", "customerId", cid, "err", err.Error())
		}
	}
	a.log().Warn("customer blocked", "customerId", cid, "staffId", staffID, "previousStatus", prev)
	return prev, nil
}

// markBlocked sets the marker after the block's commit, then reads the status again: an unblock that committed
// and cleared the marker (another replica, or a concurrent request) between the commit and the SET would
// otherwise leave the marker (no TTL) on an active customer, refused until the next unblock. The unblock
// clears it after its own commit, so every interleaving ends without the marker when the customer is not
// locked. The other way round (the unblock's DEL after a later block's SET) leaves a locked customer without
// the marker; the locked set of every verifier still refuses them within 2 s.
func (a *Admin) markBlocked(ctx context.Context, cid string) error {
	if err := blocklist.Mark(ctx, a.Redis, cid); err != nil {
		return err
	}
	var status string
	if err := a.Pool.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&status); err != nil {
		return fmt.Errorf("re-read status: %w", err) // the marker stays: a refusal too many, never a block missed
	}
	if status == "locked" {
		return nil
	}
	return blocklist.Unmark(ctx, a.Redis, cid)
}

// Unblock gives a locked customer back restore ("" = the status before its block: the latest CUSTOMER_BLOCK
// audit with a non-locked previousStatus, else active), emits the state and audits CUSTOMER_UNBLOCK; a
// customer that is not locked is left as it is. Then it clears the marker: a failure there is an error (the
// customer would stay refused), and a retry is idempotent. Revoked sessions stay revoked.
func (a *Admin) Unblock(ctx context.Context, customerID, restore, reason, staffID string) (status string, err error) {
	cid, err := normalizeID(customerID)
	if err != nil {
		return "", err
	}
	switch restore {
	case "", "active", "deletion_pending":
	default:
		return "", ErrInvalidStatus
	}
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1 FOR UPDATE`, cid).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCustomerNotFound
			}
			return err
		}
		if status == "deleted" {
			return ErrCustomerNotFound
		}
		if status != "locked" {
			return nil
		}
		if restore == "" {
			restore = "active"
			err := tx.QueryRow(ctx, `SELECT details->>'previousStatus' FROM audit_log
         WHERE action = 'CUSTOMER_BLOCK' AND target = $1 AND details->>'previousStatus' IN ('active', 'deletion_pending')
         ORDER BY created_at DESC LIMIT 1`, cid).Scan(&restore)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE customer SET status = $2, updated_at = now() WHERE id = $1`, cid, restore); err != nil {
			return err
		}
		if _, err := EmitState(ctx, tx, cid); err != nil {
			return err
		}
		status = restore
		return audit(ctx, tx, actorOf(staffID), "CUSTOMER_UNBLOCK", cid, map[string]any{"reason": reason, "status": restore})
	})
	if err != nil {
		return "", err
	}
	if a.Redis != nil {
		if err := blocklist.Unmark(ctx, a.Redis, cid); err != nil {
			return "", fmt.Errorf("blocklist marker: %w", err)
		}
	}
	a.log().Warn("customer unblocked", "customerId", cid, "staffId", staffID, "status", status)
	return status, nil
}

// MaxLockedPage is ListLocked's largest page.
const MaxLockedPage = 5000

// ListLocked is one page of the locked customers, by id after pageToken ("" = from the start); next is ""
// on the last page. One index range scan (customer_locked_idx).
func (a *Admin) ListLocked(ctx context.Context, pageToken string, size int) (ids []string, next string, err error) {
	if size <= 0 || size > MaxLockedPage {
		size = MaxLockedPage
	}
	after := "00000000-0000-0000-0000-000000000000"
	if pageToken != "" {
		u, err := uuid.Parse(pageToken)
		if err != nil {
			return nil, "", fmt.Errorf("%w: page token", errBadRequest)
		}
		after = u.String()
	}
	rows, err := a.Pool.Query(ctx, `SELECT id::text FROM customer WHERE status = 'locked' AND id > $1 ORDER BY id LIMIT $2`, after, size)
	if err != nil {
		return nil, "", err
	}
	ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, "", err
	}
	if len(ids) == size {
		next = ids[len(ids)-1]
	}
	return ids, next, nil
}

// SetStatus is the dev route's write (POST /dev/customers/{id}/status): locked = Block, active or
// deletion_pending = Unblock to it when locked, else a plain status change with its state event. Never in
// production (the route exists only with IDENTITY_DEV=1).
func (a *Admin) SetStatus(ctx context.Context, customerID, status string) (string, error) {
	switch status {
	case "locked":
		if _, err := a.Block(ctx, customerID, "dev route", SystemActor); err != nil {
			return "", err
		}
		return "locked", nil
	case "active", "deletion_pending":
	default:
		return "", ErrInvalidStatus
	}
	cid, err := normalizeID(customerID)
	if err != nil {
		return "", err
	}
	var cur string
	if err := a.Pool.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrCustomerNotFound
		}
		return "", err
	}
	if cur == "locked" {
		return a.Unblock(ctx, cid, status, "dev route", SystemActor)
	}
	err = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE customer SET status = $2, updated_at = now() WHERE id = $1 AND status <> 'deleted'`, cid, status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrCustomerNotFound
		}
		_, err = EmitState(ctx, tx, cid)
		return err
	})
	return status, err
}

var errBadRequest = errors.New("bad request")

func normalizeID(id string) (string, error) {
	u, err := uuid.Parse(strings.TrimSpace(id))
	if err != nil {
		return "", ErrCustomerNotFound
	}
	return u.String(), nil
}

func audit(ctx context.Context, tx pgx.Tx, actor, action, target string, details any) error {
	b, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1, $2, $3, $4, $5)`,
		uuid.NewString(), actor, action, target, string(b))
	return err
}
