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
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 5, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	// email_message.order_id still references orders (public) until notification is extracted
	order := func() string {
		var cat, venue, ev, show, cust, id string
		q := func(dst *string, sql string, args ...any) {
			t.Helper()
			require.NoError(t, pool.QueryRow(bg, sql, args...).Scan(dst), sql)
		}
		q(&cat, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`)
		q(&venue, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát Lớn', '79') RETURNING id::text`)
		q(&ev, `INSERT INTO event (slug, title, category_id, organizer_name, status) VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`,
			"mail-"+uuid.NewString()[:8], cat)
		q(&show, `INSERT INTO show (event_id, venue_id, starts_at, ends_at) VALUES ($1, $2, now() + interval '9 days', now() + interval '10 days')
          RETURNING id::text`, ev, venue)
		q(&cust, `INSERT INTO customer (email) VALUES ($1) RETURNING id::text`, uuid.NewString()+"@test.local")
		q(&id, `INSERT INTO orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot)
          VALUES ($1, $2, $3, $4, 'PAID', 750000, 750000, '{}') RETURNING id::text`, "DT"+uuid.NewString()[:10], cust, ev, show)
		return id
	}
	issued := func(orderID, email string) []byte {
		b, err := protojson.Marshal(&eventsv1.TicketsIssued{OrderId: orderID, BuyerEmail: email, OrderCode: "DT26110042",
			EventTitle: "Đêm nhạc Trịnh", VenueName: "Nhà hát Lớn", VenueAddress: "TP. Hồ Chí Minh", Total: 750000,
			ShowStartsAt: timestamppb.New(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)),
			Tickets: []*eventsv1.IssuedTicket{
				{TicketId: uuid.NewString(), OrderItemId: uuid.NewString(), Code: "ABCDE12345", TicketTypeName: "Ghế ngồi", SeatLabel: "A-1"},
				{TicketId: uuid.NewString(), OrderItemId: uuid.NewString(), Code: "FGHJK67890", TicketTypeName: "Khu đứng", ZoneCode: "VIP-A"},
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

	o := order()
	v := issued(o, "  Buyer@Example.com ")
	id := uuid.Must(uuid.NewV7()).String()
	for _, r := range []kafkax.Record{rec(o, id, v), rec(o, id, v), rec(o, uuid.Must(uuid.NewV7()).String(), v)} {
		require.NoError(t, c.Handle(bg, r))
	}
	require.Equal(t, 1, count(`SELECT count(*) FROM email_message WHERE order_id = $1 AND status = 'QUEUED'`, o))
	var msg, to, subject, html, text string
	require.NoError(t, pool.QueryRow(bg, `SELECT id::text, to_addr, subject, html, text FROM email_message WHERE order_id = $1`, o).
		Scan(&msg, &to, &subject, &html, &text))
	require.Equal(t, "Buyer@Example.com", to)
	require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", subject)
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
