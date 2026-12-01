//go:build int

package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

// ticketing/00004 on tickets issued before it: issued_at = created_at, the display columns from the stored
// order snapshot (ticket_type_no only when the snapshot has it), status VALID, a change_seq each; the live
// unique index replaces UNIQUE (order_item_id), so a VOID ticket and a live one of one item coexist. Down
// brings the old shape back.
func TestTicketModelBackfill(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	require.NoError(t, migrations.DownTo(ctx, url, "ticketing", 3, nil))
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)

	order, cust, show := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seatItem, gaItem, tt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err = conn.Exec(ctx, `INSERT INTO ticketing.order_snapshot (order_id, payload) VALUES ($1::uuid, jsonb_build_object(
        'orderId', $1::text, 'customerId', $2::text, 'items', jsonb_build_array(
          jsonb_build_object('orderItemId', $3::text, 'ticketTypeId', $5::text, 'ticketTypeName', 'Ghế', 'seatLabel', 'A-1', 'ticketTypeNo', 2),
          jsonb_build_object('orderItemId', $4::text, 'ticketTypeId', $5::text, 'ticketTypeName', 'Khu', 'zoneCode', 'VIP'))))`,
		order, cust, seatItem, gaItem, tt)
	require.NoError(t, err)
	for i, item := range []string{seatItem, gaItem} {
		_, err = conn.Exec(ctx, `INSERT INTO ticketing.ticket (order_id, order_item_id, event_id, show_id, code, created_at)
            VALUES ($1, $2, gen_random_uuid(), $3, $4, '2026-11-01 10:00:00+00')`, order, item, show, []string{"OLDCODE001", "OLDCODE002"}[i])
		require.NoError(t, err)
	}
	require.NoError(t, migrations.UpAll(ctx, url, "ticketing"))

	type row struct {
		Status, Owner, TT, Name, Seat, Zone string
		No                                  *int16
		Issued                              string
		Seq                                 int64
	}
	get := func(item string) row {
		var r row
		require.NoError(t, conn.QueryRow(ctx, `SELECT status, owner_customer_id::text, ticket_type_id::text, ticket_type_name,
            coalesce(seat_label, ''), coalesce(zone_code, ''), ticket_type_no, to_char(issued_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI'), change_seq
          FROM ticketing.ticket WHERE order_item_id = $1`, item).Scan(&r.Status, &r.Owner, &r.TT, &r.Name, &r.Seat, &r.Zone, &r.No, &r.Issued, &r.Seq))
		return r
	}
	seat, ga := get(seatItem), get(gaItem)
	require.Equal(t, []string{"VALID", cust, tt, "Ghế", "A-1", "", "2026-11-01 10:00"},
		[]string{seat.Status, seat.Owner, seat.TT, seat.Name, seat.Seat, seat.Zone, seat.Issued})
	require.NotNil(t, seat.No)
	require.EqualValues(t, 2, *seat.No)
	require.Equal(t, []string{"VALID", cust, "Khu", "", "VIP"}, []string{ga.Status, ga.Owner, ga.Name, ga.Seat, ga.Zone})
	require.Nil(t, ga.No, "not in the snapshot: tickets.sign_missing sets 0")
	require.NotEqual(t, seat.Seq, ga.Seq)

	// one live ticket per item; a VOID one beside it is history
	_, err = conn.Exec(ctx, `INSERT INTO ticketing.ticket (order_id, order_item_id, event_id, show_id, code) VALUES ($1, $2, gen_random_uuid(), $3, 'NEWCODE001')`,
		order, seatItem, show)
	require.ErrorContains(t, err, "ticket_order_item_live")
	_, err = conn.Exec(ctx, `UPDATE ticketing.ticket SET status = 'VOID', void_reason = 'REFUND' WHERE order_item_id = $1`, gaItem)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO ticketing.ticket (order_id, order_item_id, event_id, show_id, code) VALUES ($1, $2, gen_random_uuid(), $3, 'NEWCODE002')`,
		order, gaItem, show)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `UPDATE ticketing.ticket SET void_reason = 'FRAUD' WHERE order_item_id = $1`, seatItem)
	require.ErrorContains(t, err, "check constraint")

	// Down: refused with two tickets of one item; with one, the old shape is back
	require.Error(t, migrations.DownTo(ctx, url, "ticketing", 3, nil))
	_, err = conn.Exec(ctx, `DELETE FROM ticketing.ticket WHERE code = 'NEWCODE002'`)
	require.NoError(t, err)
	require.NoError(t, migrations.DownTo(ctx, url, "ticketing", 3, nil))
	var cols int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'ticketing' AND table_name = 'ticket'`).Scan(&cols))
	require.Equal(t, 7, cols)
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname = 'ticket_order_item_id_key'`).Scan(&cols))
	require.Equal(t, 1, cols)
	require.NoError(t, migrations.UpAll(ctx, url, "ticketing"), "and up again")
}
