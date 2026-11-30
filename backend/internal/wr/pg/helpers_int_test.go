//go:build int

package pg

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

var ctx = context.Background()

func i64(v int64) *int64   { return &v }
func str(v string) *string { return &v }

type pgCtx struct {
	url  string
	pool *pgxpool.Pool
}

// startPgCtx starts one migrated Postgres per test function (testcontainers) and a pool on it.
func startPgCtx(t *testing.T) *pgCtx {
	t.Helper()
	// the queue's search_path (its tables first); the outbox rollback's cursor table (WR_ORDER_EVENTS=outbox
	// tests) comes from its ops script, as in a rollback
	base := testkit.StartPG(t)
	testkit.ApplyOps(t, base, "grant-commerce-outbox-to-wr.sql")
	url := testkit.WaitingRoomURL(t, base)
	pool, err := platform.NewPGPool(ctx, url, 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &pgCtx{url: url, pool: pool}
}

func (c *pgCtx) truncateAll(t *testing.T) {
	t.Helper()
	_, err := c.pool.Exec(ctx, `TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
      waiting_room_serving_log, waiting_room_open_batch, waiting_room_flag, audit_log,
      outbox, commerce.outbox, waiting_room_outbox_cursor, waiting_room_session CASCADE`)
	require.NoError(t, err)
}

var epochSeq int32

func (c *pgCtx) seedSession(t *testing.T, state, queueID string) string {
	t.Helper()
	if state == "" {
		state = "ACTIVE"
	}
	if queueID == "" {
		queueID = "main"
	}
	epochSeq++
	id := uuid.NewString()
	_, err := c.pool.Exec(ctx,
		`INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by)
     VALUES ($1, $2, $3, $4, now(), now(), 70, $5)`,
		id, queueID, epochSeq, state, uuid.NewString())
	require.NoError(t, err)
	return id
}

func ticket(mod func(*TicketRow)) TicketRow {
	t := time.Now().UTC()
	seq := int64(1)
	r := TicketRow{CustomerID: uuid.NewString(), Seq: &seq, Status: "WAITING", JoinedAt: t, UpdatedAt: t}
	if mod != nil {
		mod(&r)
	}
	return r
}
