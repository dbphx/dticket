//go:build int

package tickets_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/internal/tickets/qr"
)

// Tickets issued before QR signing (rows with only the columns of migration 00013) get their QR, ticket type
// number (the stored snapshot's, 0 when it lacks it), owner and display columns from tickets.sign_missing; a
// ticket whose order snapshot is gone (retention) is still signed, with what the row knows.
func TestBackfillSignsLegacyTickets(t *testing.T) {
	e := startVoidEnv(t)
	s := snapshot()
	s.Items[0].TicketTypeNo = 4 // seated A-1; the zone and GA items lack the field (an older snapshot)
	e.deliver(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	legacy := func(orderID, itemID, showID string) {
		t.Helper()
		_, err := e.owner.Exec(bg, `INSERT INTO ticketing.ticket (order_id, order_item_id, event_id, show_id, code, created_at)
            VALUES ($1, $2, $3, $4, $5, now() - interval '3 days')`, orderID, itemID, uuid.NewString(), showID,
			fmt.Sprintf("L%09d", time.Now().UnixNano()%1_000_000_000))
		require.NoError(t, err)
		_, err = e.owner.Exec(bg, `UPDATE ticketing.ticket SET issued_at = created_at WHERE order_item_id = $1`, itemID)
		require.NoError(t, err)
	}
	for _, it := range s.Items {
		legacy(s.OrderId, it.OrderItemId, s.ShowId)
	}
	orphanOrder, orphanItem, orphanShow := uuid.NewString(), uuid.NewString(), uuid.NewString()
	legacy(orphanOrder, orphanItem, orphanShow)

	seqBefore := map[string]int64{}
	for _, it := range s.Items {
		seqBefore[it.OrderItemId] = e.ticket(t, it.OrderItemId).ChangeSeq
	}

	unsigned := tickets.NewService(e.stateEnv.svc, nil)
	_, err := unsigned.SignMissing(bg)
	require.Error(t, err, "no signer: nothing signed")

	n, err := e.svc.SignMissing(bg)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	keys := testkit.TicketSigner(t).PublicKeys()
	check := func(itemID, showID, owner, ttID, ttName, seat, zone string, typeNo int) {
		t.Helper()
		var id uuid.UUID
		var gotOwner, gotTT, gotName, gotSeat, gotZone, text, status string
		var gotNo, kid int
		var issuedAt time.Time
		require.NoError(t, e.owner.QueryRow(bg, `SELECT id, coalesce(owner_customer_id::text, ''), coalesce(ticket_type_id::text, ''),
            coalesce(ticket_type_name, ''), coalesce(seat_label, ''), coalesce(zone_code, ''), ticket_type_no, signing_kid, qr_payload,
            issued_at, status FROM ticketing.ticket WHERE order_item_id = $1`, itemID).
			Scan(&id, &gotOwner, &gotTT, &gotName, &gotSeat, &gotZone, &gotNo, &kid, &text, &issuedAt, &status))
		require.Equal(t, []string{owner, ttID, ttName, seat, zone, "VALID"}, []string{gotOwner, gotTT, gotName, gotSeat, gotZone, status})
		require.Equal(t, typeNo, gotNo)
		require.Equal(t, 1, kid)
		p, err := qr.Verify(text, keys)
		require.NoError(t, err)
		require.Equal(t, id, p.TicketID)
		require.Equal(t, showID, p.ShowID.String())
		require.EqualValues(t, typeNo, p.TypeNo)
		require.Equal(t, seat, p.Seat)
		require.EqualValues(t, 1, p.Version)
		require.True(t, issuedAt.Truncate(time.Second).Equal(p.IssuedAt), "the original issue time: %v vs %v", issuedAt, p.IssuedAt)
	}
	for _, it := range s.Items {
		check(it.OrderItemId, s.ShowId, s.CustomerId, it.TicketTypeId, it.TicketTypeName, it.SeatLabel, it.ZoneCode, int(it.TicketTypeNo))
	}
	check(orphanItem, orphanShow, "", "", "", "", "", 0)
	for item, before := range seqBefore {
		require.Greater(t, e.ticket(t, item).ChangeSeq, before, "signing rewrites synced columns: a new change_seq")
	}

	n, err = e.svc.SignMissing(bg)
	require.NoError(t, err)
	require.Zero(t, n, "signed once")
}

// A full batch of tickets that can never be signed (seat label over 24 bytes) at the head of the id order does
// not stop the run: the tickets after them are signed (final review M3).
func TestBackfillMovesPastUnsignable(t *testing.T) {
	e := startVoidEnv(t)
	show := uuid.NewString()
	_, err := e.owner.Exec(bg, `INSERT INTO ticketing.ticket (id, order_id, order_item_id, event_id, show_id, code, seat_label, created_at, issued_at)
        SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(g), 12, '0'))::uuid, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), $1,
               'U' || lpad(g::text, 9, '0'), repeat('X', 30), now(), now()
          FROM generate_series(1, 501) g`, show)
	require.NoError(t, err)
	good := uuid.NewString()
	_, err = e.owner.Exec(bg, `INSERT INTO ticketing.ticket (id, order_id, order_item_id, event_id, show_id, code, created_at, issued_at)
        VALUES ('ffffffff-0000-4000-8000-000000000001', gen_random_uuid(), $2, gen_random_uuid(), $1, 'G000000001', now(), now())`, show, good)
	require.NoError(t, err)
	n, err := e.svc.SignMissing(bg)
	require.NoError(t, err)
	require.Equal(t, 1, n, "the signable ticket after 501 unsignable ones is signed")
	var signed bool
	require.NoError(t, e.owner.QueryRow(bg, `SELECT qr_payload IS NOT NULL FROM ticketing.ticket WHERE order_item_id = $1`, good).Scan(&signed))
	require.True(t, signed)
}
