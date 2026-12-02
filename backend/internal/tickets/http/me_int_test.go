//go:build int

package tickethttp_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
	tickethttp "github.com/dticket/backend/internal/tickets/http"
	"github.com/dticket/backend/internal/tickets/qr"
	"github.com/dticket/backend/internal/wr/adapters"
)

var bg = context.Background()

type env struct {
	pool  *pgxpool.Pool
	c     *tickets.Consumer
	svc   *tickets.Service
	h     http.Handler
	priv  ed25519.PrivateKey
	keys  map[uint16]ed25519.PublicKey
	seqNo int64
}

func start(t *testing.T) *env {
	t.Helper()
	base := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, testkit.ServiceURL(t, base, tickets.Schema), 5, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: "dticket-identity", Audience: "web",
		Keys: func(kid string) (ed25519.PublicKey, error) {
			if kid == "k1" {
				return pub, nil
			}
			return nil, nil
		}})
	signer := testkit.TicketSigner(t)
	svc := tickets.NewService(pool, nil)
	svc.Signer = signer
	return &env{pool: pool, c: tickets.NewConsumer(pool, nil), svc: svc, h: tickethttp.NewRouter(pool, auth, adapters.MockStaffAuth{}, nil), priv: priv,
		keys: signer.PublicKeys()}
}

func (e *env) token(t *testing.T, customerID string) string {
	t.Helper()
	now := time.Now().Unix()
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": "dticket-identity", "aud": "web", "sub": customerID,
		"iat": now, "exp": now + 900})
	tk.Header["kid"] = "k1"
	s, err := tk.SignedString(e.priv)
	require.NoError(t, err)
	return s
}

func (e *env) deliver(t *testing.T, typ, orderID string, value []byte) {
	t.Helper()
	e.seqNo++
	h := map[string]string{kafkax.HeaderEventID: uuid.Must(uuid.NewV7()).String(), kafkax.HeaderEventType: typ,
		"dt-seq": strconv.FormatInt(e.seqNo, 10), "dt-seq-src": "public"}
	require.NoError(t, e.c.Handle(bg, kafkax.Record{Topic: tickets.TopicOrder, Key: orderID, Value: value, Headers: h}))
}

// buy delivers order.paid of a two-item order (seated A-1, GA) of customer for a show starting at startsAt and
// issues its tickets.
func (e *env) buy(t *testing.T, customer string, startsAt time.Time, showName string) *eventsv1.OrderSnapshot {
	t.Helper()
	item := func(name, seat, zone string, no int32) *eventsv1.OrderSnapshotItem {
		return &eventsv1.OrderSnapshotItem{OrderItemId: uuid.NewString(), TicketTypeId: uuid.NewString(), TicketTypeName: name,
			SeatLabel: seat, ZoneCode: zone, UnitPrice: 375000, TicketTypeNo: no}
	}
	s := &eventsv1.OrderSnapshot{OrderId: uuid.NewString(), OrderCode: "DT26120001", CustomerId: customer, EventId: uuid.NewString(),
		ShowId: uuid.NewString(), BuyerEmail: "buyer@example.com", EventTitle: "Đêm nhạc " + showName, ShowName: showName,
		VenueName: "Nhà hát Lớn", VenueAddress: "TP. Hồ Chí Minh", ShowStartsAt: timestamppb.New(startsAt), Total: 750000,
		Items: []*eventsv1.OrderSnapshotItem{item("Ghế ngồi", "A-1", "", 1), item("Vé thường", "", "GA", 2)}}
	b, err := protojson.Marshal(&eventsv1.OrderPaid{OrderId: s.OrderId, CustomerId: customer, ShowId: s.ShowId, EventId: s.EventId,
		Total: s.Total, PaidAttemptId: uuid.NewString(), Snapshot: s})
	require.NoError(t, err)
	e.deliver(t, "order.paid", s.OrderId, b)
	require.NoError(t, e.svc.HandleIssue(bg, json.RawMessage(`{"orderId":"`+s.OrderId+`"}`)))
	return s
}

func (e *env) get(t *testing.T, path, token string, out any) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if out != nil {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), out), rec.Body.String())
	}
	if rec.Code == http.StatusOK {
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "the QR is as good as the ticket: never cached")
	}
	return rec.Code
}

type ticketJSON struct {
	ID             string  `json:"id"`
	Code           string  `json:"code"`
	Status         string  `json:"status"`
	TicketTypeName string  `json:"ticketTypeName"`
	SeatLabel      *string `json:"seatLabel"`
	ZoneCode       *string `json:"zoneCode"`
	QR             *string `json:"qr"`
	CheckedInAt    *string `json:"checkedInAt"`
	VoidReason     *string `json:"voidReason"`
}

type showJSON struct {
	ShowID       string       `json:"showId"`
	EventID      string       `json:"eventId"`
	EventTitle   string       `json:"eventTitle"`
	ShowName     string       `json:"showName"`
	StartsAt     time.Time    `json:"startsAt"`
	VenueName    string       `json:"venueName"`
	VenueAddress string       `json:"venueAddress"`
	Tickets      []ticketJSON `json:"tickets"`
}

type listJSON struct {
	Shows []showJSON `json:"shows"`
}

type errJSON struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func showIDs(l listJSON) []string {
	out := []string{}
	for _, s := range l.Shows {
		out = append(out, s.ShowID)
	}
	return out
}

func TestMyTickets(t *testing.T) {
	t.Parallel()
	e := start(t)
	me, other := uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	later := e.buy(t, me, now.Add(72*time.Hour), "Suất tối")
	soon := e.buy(t, me, now.Add(24*time.Hour), "")
	started := e.buy(t, me, now.Add(-3*time.Hour), "Đang diễn") // within the 6 h window: still upcoming
	past := e.buy(t, me, now.Add(-48*time.Hour), "Đã qua")
	older := e.buy(t, me, now.Add(-30*24*time.Hour), "Lâu rồi")
	theirs := e.buy(t, other, now.Add(24*time.Hour), "")
	tok := e.token(t, me)

	t.Run("upcoming by default: grouped by show, soonest first, each QR verifies", func(t *testing.T) {
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
		require.Equal(t, []string{started.ShowId, soon.ShowId, later.ShowId}, showIDs(l))
		var l2 listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets?upcoming=true", tok, &l2))
		require.Equal(t, l, l2)

		s := l.Shows[2]
		require.Equal(t, later.EventId, s.EventID)
		require.Equal(t, "Đêm nhạc Suất tối", s.EventTitle)
		require.Equal(t, "Suất tối", s.ShowName)
		require.True(t, s.StartsAt.Equal(now.Add(72*time.Hour)), s.StartsAt)
		require.Equal(t, []string{"Nhà hát Lớn", "TP. Hồ Chí Minh"}, []string{s.VenueName, s.VenueAddress})
		require.Len(t, s.Tickets, 2)
		bySeat := map[string]ticketJSON{}
		for _, tk := range s.Tickets {
			require.Equal(t, "VALID", tk.Status)
			require.NotEmpty(t, tk.Code)
			require.Nil(t, tk.CheckedInAt)
			require.Nil(t, tk.VoidReason)
			require.NotNil(t, tk.QR)
			p, err := qr.Verify(*tk.QR, e.keys)
			require.NoError(t, err)
			require.Equal(t, tk.ID, p.TicketID.String())
			require.Equal(t, later.ShowId, p.ShowID.String())
			seat := ""
			if tk.SeatLabel != nil {
				seat = *tk.SeatLabel
			}
			bySeat[seat] = tk
		}
		require.Equal(t, "Ghế ngồi", bySeat["A-1"].TicketTypeName)
		require.Nil(t, bySeat["A-1"].ZoneCode)
		require.Equal(t, "Vé thường", bySeat[""].TicketTypeName)
		require.Equal(t, "GA", *bySeat[""].ZoneCode)
		require.Equal(t, "", l.Shows[1].ShowName)
	})

	t.Run("upcoming=false: the past shows, latest first", func(t *testing.T) {
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets?upcoming=false", tok, &l))
		require.Equal(t, []string{past.ShowId, older.ShowId}, showIDs(l))
		var bad errJSON
		require.Equal(t, http.StatusBadRequest, e.get(t, "/v1/me/tickets?upcoming=maybe", tok, &bad))
		require.Equal(t, "VALIDATION_FAILED", bad.Error.Code)
	})

	t.Run("another customer sees only their own", func(t *testing.T) {
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", e.token(t, other), &l))
		require.Equal(t, []string{theirs.ShowId}, showIDs(l))
		var none listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", e.token(t, uuid.NewString()), &none))
		require.NotNil(t, none.Shows, "an empty list, never null")
		require.Empty(t, none.Shows)
	})

	t.Run("one ticket: its show fields; another customer's id is 404", func(t *testing.T) {
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
		id := l.Shows[0].Tickets[0].ID
		var one struct {
			ticketJSON
			ShowID     string    `json:"showId"`
			EventID    string    `json:"eventId"`
			EventTitle string    `json:"eventTitle"`
			ShowName   string    `json:"showName"`
			StartsAt   time.Time `json:"startsAt"`
			VenueName  string    `json:"venueName"`
		}
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets/"+id, tok, &one))
		require.Equal(t, l.Shows[0].Tickets[0], one.ticketJSON)
		require.Equal(t, started.ShowId, one.ShowID)
		require.Equal(t, "Đang diễn", one.ShowName)
		require.Equal(t, "Nhà hát Lớn", one.VenueName)

		for _, path := range []string{"/v1/me/tickets/" + id, "/v1/me/tickets/" + uuid.NewString(), "/v1/me/tickets/not-a-uuid"} {
			var er errJSON
			require.Equal(t, http.StatusNotFound, e.get(t, path, e.token(t, other), &er), path)
			require.Equal(t, "TICKET_NOT_FOUND", er.Error.Code, path)
		}
	})

	t.Run("a VOID ticket is listed without its QR", func(t *testing.T) {
		item := soon.Items[1].OrderItemId
		b, err := json.Marshal(map[string]any{"orderId": soon.OrderId, "customerId": me, "showId": soon.ShowId,
			"refundId": uuid.NewString(), "amount": "1", "refundedAmount": "1", "orderItemIds": []string{item}, "refundKind": "CUSTOMER"})
		require.NoError(t, err)
		e.deliver(t, "order.partially_refunded", soon.OrderId, b)
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
		require.Equal(t, soon.ShowId, l.Shows[1].ShowID)
		statuses := map[string]ticketJSON{}
		for _, tk := range l.Shows[1].Tickets {
			statuses[tk.Status] = tk
		}
		require.Len(t, statuses, 2)
		require.Nil(t, statuses["VOID"].QR)
		require.Equal(t, "REFUND", *statuses["VOID"].VoidReason)
		require.NotNil(t, statuses["VALID"].QR)
		var one ticketJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets/"+statuses["VOID"].ID, tok, &one))
		require.Nil(t, one.QR)
	})

	t.Run("a checked-in ticket carries its time", func(t *testing.T) {
		at := now.Add(-2 * time.Hour)
		_, err := e.pool.Exec(bg, `UPDATE ticket SET status = 'CHECKED_IN', checked_in_at = $2,
            change_seq = nextval('ticketing.ticket_change_seq') WHERE order_item_id = $1`, started.Items[0].OrderItemId, at)
		require.NoError(t, err)
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
		var got *ticketJSON
		for i, tk := range l.Shows[0].Tickets {
			if tk.Status == "CHECKED_IN" {
				got = &l.Shows[0].Tickets[i]
			}
		}
		require.NotNil(t, got)
		ts, err := time.Parse(time.RFC3339, *got.CheckedInAt)
		require.NoError(t, err)
		require.True(t, ts.Equal(at))
		require.NotNil(t, got.QR, "a checked-in ticket keeps its QR (the gate shows ĐÃ QUÉT)")
	})

	t.Run("past the snapshot retention the display fields stay, the buyer's e-mail goes", func(t *testing.T) {
		_, err := e.pool.Exec(bg, `UPDATE order_snapshot SET received_at = now() - interval '31 days' WHERE order_id = $1`, later.OrderId)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE order_state SET updated_at = now() - interval '31 days' WHERE order_id = $1`, later.OrderId)
		require.NoError(t, err)
		n, err := tickets.CleanupOrders(bg, e.pool)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		var hasEmail bool
		require.NoError(t, e.pool.QueryRow(bg, `SELECT payload ? 'buyerEmail' FROM order_snapshot WHERE order_id = $1`, later.OrderId).Scan(&hasEmail))
		require.False(t, hasEmail, "PII scrubbed")
		var l listJSON
		require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
		require.Equal(t, later.ShowId, l.Shows[2].ShowID)
		require.Equal(t, "Đêm nhạc Suất tối", l.Shows[2].EventTitle)
		require.True(t, l.Shows[2].StartsAt.Equal(now.Add(72*time.Hour)))
		n, err = tickets.CleanupOrders(bg, e.pool)
		require.NoError(t, err)
		require.Zero(t, n, "scrubbed once")
	})

	t.Run("no token: 401", func(t *testing.T) {
		for _, p := range []string{"/v1/me/tickets", "/v1/me/tickets/" + uuid.NewString()} {
			var er errJSON
			require.Equal(t, http.StatusUnauthorized, e.get(t, p, "", &er), p)
			require.Equal(t, "UNAUTHENTICATED", er.Error.Code)
		}
	})
}

// state is catalog.event.state of event with one show starting at startsAt, as a Kafka record.
func stateRecord(t *testing.T, eventID, showID string, version int64, startsAt time.Time) kafkax.Record {
	t.Helper()
	b, err := protojson.Marshal(&eventsv1.EventState{EventId: eventID, Version: version, Status: "ON_SALE",
		Shows: []*eventsv1.ShowState{{ShowId: showID, Status: "SCHEDULED", StartsAt: timestamppb.New(startsAt),
			EndsAt: timestamppb.New(startsAt.Add(3 * time.Hour))}}})
	require.NoError(t, err)
	return kafkax.Record{Topic: tickets.TopicEventState, Key: eventID, Value: b,
		Headers: map[string]string{kafkax.HeaderEventID: uuid.Must(uuid.NewV7()).String(), kafkax.HeaderEventType: tickets.EventStateType}}
}

// a show catalog reschedules is listed at its new time and in the tab of its new time (final review I3); an
// older snapshot of the event never undoes it; a malformed snapshot start never fails the list (M2).
func TestMyTicketsFollowShowSchedule(t *testing.T) {
	t.Parallel()
	e := start(t)
	proj := &tickets.ScheduleProjection{Pool: e.pool}
	me := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	postponed := e.buy(t, me, now.Add(-48*time.Hour), "Hoãn")
	tok := e.token(t, me)

	var l listJSON
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets?upcoming=false", tok, &l))
	require.Equal(t, []string{postponed.ShowId}, showIDs(l), "before the schedule: the snapshot's start, past")

	newStart := now.Add(24 * time.Hour)
	require.NoError(t, proj.Handle(bg, stateRecord(t, postponed.EventId, postponed.ShowId, 5, newStart)))
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
	require.Equal(t, []string{postponed.ShowId}, showIDs(l), "rescheduled: upcoming")
	require.True(t, l.Shows[0].StartsAt.Equal(newStart), l.Shows[0].StartsAt)
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets?upcoming=false", tok, &l))
	require.Empty(t, l.Shows)
	var one showJSON
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets/"+func() string {
		var u listJSON
		e.get(t, "/v1/me/tickets", tok, &u)
		return u.Shows[0].Tickets[0].ID
	}(), tok, &one))
	require.True(t, one.StartsAt.Equal(newStart), "one ticket: the scheduled start too")

	// an older (or replayed) state changes nothing; a newer one moves it again
	require.NoError(t, proj.Handle(bg, stateRecord(t, postponed.EventId, postponed.ShowId, 4, now.Add(-48*time.Hour))))
	require.NoError(t, proj.Handle(bg, stateRecord(t, postponed.EventId, postponed.ShowId, 5, now.Add(-48*time.Hour))))
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
	require.True(t, l.Shows[0].StartsAt.Equal(newStart), "older version ignored")
	require.NoError(t, proj.Handle(bg, stateRecord(t, postponed.EventId, postponed.ShowId, 6, newStart.Add(time.Hour))))
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &l))
	require.True(t, l.Shows[0].StartsAt.Equal(newStart.Add(time.Hour)))

	// malformed records: a state of another key / undecodable is permanent; other event types are ignored
	bad := stateRecord(t, postponed.EventId, postponed.ShowId, 7, now)
	bad.Key = uuid.NewString()
	require.ErrorIs(t, proj.Handle(bg, bad), kafkax.ErrPermanent)
	bad = stateRecord(t, postponed.EventId, postponed.ShowId, 7, now)
	bad.Value = []byte("{")
	require.ErrorIs(t, proj.Handle(bg, bad), kafkax.ErrPermanent)
	bad.Headers[kafkax.HeaderEventType] = "catalog.event.cancelled"
	require.NoError(t, proj.Handle(bg, bad))

	// M2: one snapshot with a malformed showStartsAt (no schedule row) is listed with an unknown start
	broken := e.buy(t, me, now.Add(48*time.Hour), "Hỏng")
	_, err := e.pool.Exec(bg, `UPDATE order_snapshot SET payload = jsonb_set(payload, '{showStartsAt}', '"not-a-time"') WHERE order_id = $1`,
		broken.OrderId)
	require.NoError(t, err)
	var raw struct {
		Shows []struct {
			ShowID   string  `json:"showId"`
			StartsAt *string `json:"startsAt"`
		} `json:"shows"`
	}
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets", tok, &raw))
	require.Len(t, raw.Shows, 2)
	require.Equal(t, postponed.ShowId, raw.Shows[0].ShowID, "known start first")
	require.Equal(t, broken.ShowId, raw.Shows[1].ShowID, "unknown start: upcoming, last")
	require.Nil(t, raw.Shows[1].StartsAt)
	require.Equal(t, http.StatusOK, e.get(t, "/v1/me/tickets?upcoming=false", tok, &l))
	require.Empty(t, l.Shows)
}
