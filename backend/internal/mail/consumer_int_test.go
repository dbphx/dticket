//go:build int

package mail_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
)

// tickets.issued delivered three times (the same record twice, a duplicate publish with another event id)
// → one email_message rendered from the event alone, one email.send job; an event without a buyer e-mail
// queues nothing.
func TestTicketsIssuedCreatesOneEmail(t *testing.T) {
	bg := context.Background()
	// the service's own role and schema: no read of orders, catalog or ticketing (no order rows needed)
	pool, err := platform.NewPGPool(bg, testkit.ServiceURL(t, testkit.StartPG(t), "notification"), 5, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	order := uuid.NewString
	eventID := uuid.NewString()
	issued := func(orderID, email string) []byte {
		b, err := protojson.Marshal(&eventsv1.TicketsIssued{OrderId: orderID, EventId: eventID, BuyerEmail: email, OrderCode: "DT26110042",
			EventTitle: "Đêm nhạc Trịnh", VenueName: "Nhà hát Lớn", VenueAddress: "TP. Hồ Chí Minh", Total: 750000,
			ShowStartsAt: timestamppb.New(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)),
			Tickets: []*eventsv1.IssuedTicket{
				{TicketId: uuid.NewString(), OrderItemId: uuid.NewString(), Code: "FGHJK67890", TicketTypeName: "Khu đứng", ZoneCode: "VIP-A"},
				{TicketId: uuid.NewString(), OrderItemId: uuid.NewString(), Code: "ABCDE12345", TicketTypeName: "Ghế ngồi", SeatLabel: "A-1"},
			}})
		require.NoError(t, err)
		return b
	}
	rec := func(orderID, eventID string, v []byte) kafkax.Record {
		return kafkax.Record{Topic: mail.TopicTicket, Key: orderID, Value: v,
			Headers: map[string]string{kafkax.HeaderEventID: eventID, kafkax.HeaderEventType: "tickets.issued"}}
	}
	count := func(sql string, args ...any) int {
		var n int
		require.NoError(t, pool.QueryRow(bg, sql, args...).Scan(&n))
		return n
	}
	c := mail.NewConsumer(pool, nil)
	c.WebBaseURL = "http://localhost:8080"

	o := order()
	v := issued(o, "  Buyer@Example.com ")
	id := uuid.Must(uuid.NewV7()).String()
	for _, r := range []kafkax.Record{rec(o, id, v), rec(o, id, v), rec(o, uuid.Must(uuid.NewV7()).String(), v)} {
		require.NoError(t, c.Handle(bg, r))
	}
	require.Equal(t, 1, count(`SELECT count(*) FROM email_message WHERE order_id = $1 AND status = 'QUEUED'`, o))
	var msg, to, subject, html, text, ev string
	var codes []string
	require.NoError(t, pool.QueryRow(bg, `SELECT id::text, to_addr, subject, html, text, event_id::text, ticket_codes FROM email_message
	  WHERE order_id = $1`, o).Scan(&msg, &to, &subject, &html, &text, &ev, &codes))
	require.Equal(t, eventID, ev)
	require.Equal(t, []string{"ABCDE12345", "FGHJK67890"}, codes, "sorted")
	require.Equal(t, "Buyer@Example.com", to)
	require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", subject)
	require.Contains(t, html, `href="http://localhost:8080/tickets"`, "the link to Vé của tôi (WEB_BASE_URL)")
	require.Contains(t, text, "Xem vé và mã QR: http://localhost:8080/tickets")
	for _, want := range []string{"Đêm nhạc Trịnh", "20:00, 28/12/2026", "Nhà hát Lớn", "TP. Hồ Chí Minh", "Ghế A-1", "Khu VIP-A",
		"750.000 ₫", "DT26110042", "ABCDE12345", "FGHJK67890"} {
		require.Contains(t, html, want)
		require.Contains(t, text, want)
	}
	require.Equal(t, 1, count(`SELECT count(*) FROM job WHERE queue = 'email.send' AND payload->>'messageId' = $1`, msg))
	require.Equal(t, 2, count(`SELECT count(*) FROM inbox WHERE consumer = 'notification'`))

	// no buyer e-mail: tickets only, nothing queued
	o2 := order()
	require.NoError(t, c.Handle(bg, rec(o2, uuid.Must(uuid.NewV7()).String(), issued(o2, ""))))
	require.Equal(t, 0, count(`SELECT count(*) FROM email_message WHERE order_id = $1`, o2))

	// undecodable: permanent (straight to the DLQ)
	err = c.Handle(bg, rec(o2, uuid.Must(uuid.NewV7()).String(), []byte(`{"orderId": 7}`)))
	require.ErrorIs(t, err, kafkax.ErrPermanent, fmt.Sprint(err))
}
