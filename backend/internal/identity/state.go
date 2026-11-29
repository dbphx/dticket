package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/outbox"
)

// Schema is identity's PG schema (role svc_identity): its pools set search_path to it, so the module's
// unqualified SQL reads identity's customer, session, otp_challenge, outbox and audit_log.
const Schema = "identity"

// StateEventType is the outbox type of the customer state snapshot (topic dticket.identity.customer-state.v1,
// key customerId, compacted; consumer group commerce.customer-projection).
const StateEventType = "identity.customer.state"

// stateCols is the snapshot commerce keeps of a buyer (customer_proj, BuyerProfile): absent values are "".
// email is the address of the ticket e-mail (the profile's contact e-mail, else the login e-mail), as the
// order's buyer snapshot has always taken it.
const stateCols = `id::text, status::text, phone_verified_at IS NOT NULL, COALESCE(full_name, ''),
	COALESCE(COALESCE(contact_email, email)::text, ''), COALESCE(phone, ''), state_version`

func scanState(row pgx.Row) (*eventsv1.CustomerState, error) {
	s := &eventsv1.CustomerState{}
	err := row.Scan(&s.CustomerId, &s.Status, &s.PhoneVerified, &s.FullName, &s.Email, &s.Phone, &s.Version)
	return s, err
}

// EmitState is the end of every customer write: in the write's transaction it bumps customer.state_version
// and writes the new snapshot to the outbox as identity.customer.state (one row per write). The UPDATE takes
// (or already holds) the customer's row lock before the outbox insert, so two writes of one customer take
// their outbox seq in commit order (the relay's per-key order; TestOutboxAddAfterLock). It returns the new
// version: the cv claim of a token minted after the write. A missing customer is pgx.ErrNoRows.
//
// The version rule (commerce's projection, orders.ProjectionSource): a buyer's token says which version it
// was minted at; a projection row below it is older than something the buyer has seen (a phone verified, a
// profile completed) and is read from identity instead (ProfileService.GetBuyerProfile).
func EmitState(ctx context.Context, tx pgx.Tx, customerID string) (int64, error) {
	st, err := scanState(tx.QueryRow(ctx, `UPDATE customer SET state_version = state_version + 1 WHERE id = $1 RETURNING `+stateCols, customerID))
	if err != nil {
		return 0, fmt.Errorf("customer state: %w", err)
	}
	if err := addState(ctx, tx, st); err != nil {
		return 0, err
	}
	return st.GetVersion(), nil
}

func addState(ctx context.Context, tx pgx.Tx, st *eventsv1.CustomerState) error {
	b, err := protojson.Marshal(st)
	if err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "customer", st.GetCustomerId(), "identity.customer.state", json.RawMessage(b)) // = StateEventType
}

// Querier is a pool, a connection or a transaction.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// LoadState reads the current snapshot of a customer (ProfileService.GetBuyerProfile). A missing customer is
// pgx.ErrNoRows.
func LoadState(ctx context.Context, q Querier, customerID string) (*eventsv1.CustomerState, error) {
	return scanState(q.QueryRow(ctx, `SELECT `+stateCols+` FROM customer WHERE id = $1`, customerID))
}

// BackfillBatch is the batch size of BackfillState.
const BackfillBatch = 1000

// BackfillState writes the current snapshot of every customer to the outbox (cmd/identity
// -backfill-customer-state: seeds the compacted topic and so commerce's projection with the customers that
// existed before the state events). Batches of batch customers by id, one transaction each; the batch's rows
// are locked FOR SHARE before their outbox rows (a concurrent write of one of them waits, and its own event
// gets the next seq and a higher version). The version is not bumped: a row already applied is skipped by the
// projection's version guard. It returns the number of rows written.
func BackfillState(ctx context.Context, pool *pgxpool.Pool, batch int, log *slog.Logger) (int, error) {
	if batch <= 0 {
		batch = BackfillBatch
	}
	if log == nil {
		log = slog.Default()
	}
	after := "00000000-0000-0000-0000-000000000000"
	total := 0
	for {
		n, last, err := backfillBatch(ctx, pool, after, batch)
		if err != nil {
			return total, err
		}
		total += n
		if n > 0 {
			log.Info("customer state backfill", "written", total, "last", last)
		}
		if n < batch {
			return total, nil
		}
		after = last
	}
}

func backfillBatch(ctx context.Context, pool *pgxpool.Pool, after string, batch int) (int, string, error) {
	n, last := 0, after
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+stateCols+` FROM customer WHERE id > $1 ORDER BY id LIMIT $2 FOR SHARE`, after, batch)
		if err != nil {
			return err
		}
		var states []*eventsv1.CustomerState
		for rows.Next() {
			st, err := scanState(rows)
			if err != nil {
				rows.Close()
				return err
			}
			states = append(states, st)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, st := range states {
			if err := addState(ctx, tx, st); err != nil {
				return err
			}
			last = st.GetCustomerId()
		}
		n = len(states)
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return n, last, err
}
