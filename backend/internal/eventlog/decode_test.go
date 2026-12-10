package eventlog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
)

const (
	tOrder    = "11111111-1111-4111-8111-111111111111"
	tCustomer = "22222222-2222-4222-8222-222222222222"
	tShow     = "33333333-3333-4333-8333-333333333333"
	tEvent    = "44444444-4444-4444-8444-444444444444"
	tAttempt  = "55555555-5555-4555-8555-555555555555"
	tTicket   = "66666666-6666-4666-8666-666666666666"
	tSeat     = "77777777-7777-4777-8777-777777777777"
	tQueue    = "88888888-8888-4888-8888-888888888888"
)

// rec is the record the outbox relay would publish for m (type typ): protojson value, the envelope headers.
func rec(t testing.TB, topic, typ string, m proto.Message) kafkax.Record {
	t.Helper()
	b, err := protojson.Marshal(m)
	require.NoError(t, err)
	return kafkax.Record{Topic: topic, Partition: 2, Offset: 41, Key: "k", Value: b, Timestamp: time.UnixMilli(1_800_000_000_000),
		Headers: map[string]string{kafkax.HeaderEventType: typ, kafkax.HeaderSchema: string(m.ProtoReflect().Descriptor().FullName()),
			kafkax.HeaderOccurredAt: "2026-12-04T03:00:00.123Z"}}
}

func TestDecodeKeysPerEventType(t *testing.T) {
	base := func(topic, service, typ string) Row {
		return Row{TS: time.Date(2026, 12, 4, 3, 0, 0, 123_000_000, time.UTC), Source: SourceDomain, Service: service, Type: typ, Topic: topic, Partition: 2, Offset: 41, Key: "k"}
	}
	with := func(r Row, f func(*Row)) Row { f(&r); return r }
	cases := []struct {
		topic, typ string
		msg        proto.Message
		want       Row
	}{
		{outboxrelay.TopicOrder, "order.created", &eventsv1.OrderCreated{OrderId: tOrder, CustomerId: tCustomer, ShowId: tShow, EventId: tEvent, AdmissionJti: "jti-1", Total: 5},
			with(base(outboxrelay.TopicOrder, "commerce", "order.created"), func(r *Row) {
				r.OrderID, r.CustomerID, r.ShowID, r.EventID, r.AdmissionJTI = tOrder, tCustomer, tShow, tEvent, "jti-1"
			})},
		{outboxrelay.TopicOrder, "order.paid", &eventsv1.OrderPaid{OrderId: tOrder, CustomerId: tCustomer, ShowId: tShow, EventId: tEvent, AdmissionJti: "jti-1",
			PaidAttemptId: tAttempt, Snapshot: &eventsv1.OrderSnapshot{OrderId: tOrder, OrderCode: "DT261204TFFZQK", BuyerEmail: "an@example.com",
				Items: []*eventsv1.OrderSnapshotItem{{OrderItemId: "i1", ShowSeatId: tSeat}}}},
			with(base(outboxrelay.TopicOrder, "commerce", "order.paid"), func(r *Row) {
				r.OrderID, r.CustomerID, r.ShowID, r.EventID, r.AdmissionJTI, r.AttemptID, r.OrderCode, r.SeatID = tOrder, tCustomer, tShow, tEvent, "jti-1", tAttempt, "DT261204TFFZQK", tSeat
			})},
		{outboxrelay.TopicOrder, "order.cancelled", &eventsv1.OrderCancelled{OrderId: tOrder, CustomerId: tCustomer, ShowId: tShow, Reason: "x"},
			with(base(outboxrelay.TopicOrder, "commerce", "order.cancelled"), func(r *Row) { r.OrderID, r.CustomerID, r.ShowID = tOrder, tCustomer, tShow })},
		{outboxrelay.TopicOrder, "order.expired", &eventsv1.OrderExpired{OrderId: tOrder, CustomerId: tCustomer, ShowId: tShow},
			with(base(outboxrelay.TopicOrder, "commerce", "order.expired"), func(r *Row) { r.OrderID, r.CustomerID, r.ShowID = tOrder, tCustomer, tShow })},
		{outboxrelay.TopicOrder, "order.refunded", &eventsv1.OrderRefunded{OrderId: tOrder, CustomerId: tCustomer, ShowId: tShow, AttemptId: tAttempt, RefundId: "r1"},
			with(base(outboxrelay.TopicOrder, "commerce", "order.refunded"), func(r *Row) { r.OrderID, r.CustomerID, r.ShowID, r.AttemptID = tOrder, tCustomer, tShow, tAttempt })},
		{outboxrelay.TopicPayment, "refund.failed", &eventsv1.RefundEvent{RefundId: "r1", OrderId: tOrder},
			with(base(outboxrelay.TopicPayment, "commerce", "refund.failed"), func(r *Row) { r.OrderID, r.Status = tOrder, "FAILED" })},
		{outboxrelay.TopicPayment, "refund.completed", &eventsv1.RefundEvent{RefundId: "r1", OrderId: tOrder},
			with(base(outboxrelay.TopicPayment, "commerce", "refund.completed"), func(r *Row) { r.OrderID = tOrder })},
		{outboxrelay.TopicPayment, "payment.attempt_failed", &eventsv1.PaymentEvent{OrderId: tOrder, AttemptId: tAttempt, ResultCode: "24"},
			with(base(outboxrelay.TopicPayment, "commerce", "payment.attempt_failed"), func(r *Row) { r.OrderID, r.AttemptID, r.ErrorCode, r.Status = tOrder, tAttempt, "24", "FAILED" })},
		{outboxrelay.TopicTicket, "tickets.issued", &eventsv1.TicketsIssued{OrderId: tOrder, CustomerId: tCustomer, EventId: tEvent, ShowId: tShow, OrderCode: "DT261204TFFZQK",
			TicketIds: []string{tTicket}, BuyerEmail: "an@example.com"},
			with(base(outboxrelay.TopicTicket, "ticketing", "tickets.issued"), func(r *Row) {
				r.OrderID, r.CustomerID, r.EventID, r.ShowID, r.OrderCode, r.TicketID = tOrder, tCustomer, tEvent, tShow, "DT261204TFFZQK", tTicket
			})},
		{outboxrelay.TopicTicket, "ticket.voided", &eventsv1.TicketVoided{TicketId: tTicket, OrderId: tOrder, ShowId: tShow},
			with(base(outboxrelay.TopicTicket, "ticketing", "ticket.voided"), func(r *Row) { r.TicketID, r.OrderID, r.ShowID = tTicket, tOrder, tShow })},
		{outboxrelay.TopicTicket, "ticket.checked_in", &eventsv1.TicketCheckedIn{TicketId: tTicket, OrderId: tOrder, ShowId: tShow, ScannedAt: timestamppb.Now()},
			with(base(outboxrelay.TopicTicket, "ticketing", "ticket.checked_in"), func(r *Row) { r.TicketID, r.OrderID, r.ShowID = tTicket, tOrder, tShow })},
		{outboxrelay.TopicTicket, "checkin.duplicate_detected", &eventsv1.CheckinDuplicateDetected{TicketId: tTicket, OrderId: tOrder, ShowId: tShow},
			with(base(outboxrelay.TopicTicket, "ticketing", "checkin.duplicate_detected"), func(r *Row) { r.TicketID, r.OrderID, r.ShowID = tTicket, tOrder, tShow })},
		{"dticket.notification.email.v1", "email.sent", &eventsv1.EmailEvent{EmailId: "e1", OrderId: tOrder, Status: "SENT"},
			with(base("dticket.notification.email.v1", "notification", "email.sent"), func(r *Row) { r.OrderID, r.Status = tOrder, "SENT" })},
		{outboxrelay.TopicEventState, "catalog.event.state", &eventsv1.EventState{EventId: tEvent, Status: "ON_SALE", Version: 3},
			with(base(outboxrelay.TopicEventState, "catalog", "catalog.event.state"), func(r *Row) { r.EventID, r.Status = tEvent, "ON_SALE" })},
		{outboxrelay.TopicCatalogEvent, "catalog.show.cancelled", &eventsv1.CatalogFact{EventId: tEvent, ShowId: tShow},
			with(base(outboxrelay.TopicCatalogEvent, "catalog", "catalog.show.cancelled"), func(r *Row) { r.EventID, r.ShowID = tEvent, tShow })},
		{outboxrelay.TopicCustomer, "identity.customer.state", &eventsv1.CustomerState{CustomerId: tCustomer, Status: "ACTIVE", Email: "an@example.com", Phone: "+84912345678"},
			with(base(outboxrelay.TopicCustomer, "identity", "identity.customer.state"), func(r *Row) { r.CustomerID, r.Status = tCustomer, "ACTIVE" })},
		{outboxrelay.TopicSessionState, "waitingroom.session.state", &eventsv1.SessionState{QueueId: tQueue, EventId: tEvent, State: "OPEN"},
			with(base(outboxrelay.TopicSessionState, "waitingroom", "waitingroom.session.state"), func(r *Row) { r.QueueID, r.EventID, r.Status = tQueue, tEvent, "OPEN" })},
		{outboxrelay.TopicRevocation, "waitingroom.admission.revoked", &eventsv1.Revocation{QueueId: tQueue, CustomerId: tCustomer, Jti: "jti-1"},
			with(base(outboxrelay.TopicRevocation, "waitingroom", "waitingroom.admission.revoked"), func(r *Row) { r.QueueID, r.CustomerID, r.AdmissionJTI = tQueue, tCustomer, "jti-1" })},
		{"dticket.commerce.availability.v1", "inventory.availability", &eventsv1.Availability{ShowId: tShow, EventId: tEvent, AsOf: 5},
			with(base("dticket.commerce.availability.v1", "commerce", "inventory.availability"), func(r *Row) { r.ShowID, r.EventID = tShow, tEvent })},
	}
	for _, c := range cases {
		t.Run(c.typ, func(t *testing.T) {
			row, rej, skip := Decode(rec(t, c.topic, c.typ, c.msg))
			require.Nil(t, rej)
			require.False(t, skip)
			require.True(t, json.Valid([]byte(row.Payload)))
			got := *row
			got.Payload = ""
			require.Equal(t, c.want, got)
		})
	}
}

// Every message of the events package that is the value of a record (a schema of outboxrelay.Schemas) is
// handled by keys: a new event type must be given its keys (or listed here as deliberately keyless).
func TestKeysCoverEveryEventMessage(t *testing.T) {
	for typ, schema := range outboxrelay.Schemas {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(schema))
		require.NoError(t, err, typ)
		m := mt.New()
		// set every string field: at least one must land in a key column
		fields := m.Descriptor().Fields()
		for i := 0; i < fields.Len(); i++ {
			if f := fields.Get(i); f.Kind() == protoreflect.StringKind && !f.IsList() {
				m.Set(f, protoreflect.ValueOfString("v-"+string(f.Name())))
			}
		}
		var row Row
		keys(&row, m.Interface())
		require.NotEqual(t, Row{}, row, "%s (%s): no key extracted", typ, schema)
	}
}

func TestDecodeSeveralSeatsOrTicketsLeaveTheSingleColumnsEmpty(t *testing.T) {
	row, _, _ := Decode(rec(t, outboxrelay.TopicTicket, "tickets.issued", &eventsv1.TicketsIssued{OrderId: tOrder, TicketIds: []string{"a", "b"}}))
	require.Equal(t, "", row.TicketID)
	require.Contains(t, row.Payload, `"ticketIds":["a","b"]`)
	row, _, _ = Decode(rec(t, outboxrelay.TopicOrder, "order.paid", &eventsv1.OrderPaid{OrderId: tOrder,
		Snapshot: &eventsv1.OrderSnapshot{Items: []*eventsv1.OrderSnapshotItem{{ShowSeatId: "s1"}, {ShowSeatId: "s2"}}}}))
	require.Equal(t, "", row.SeatID)
}

func TestDecodeMasksThePayload(t *testing.T) {
	row, _, _ := Decode(rec(t, outboxrelay.TopicCustomer, "identity.customer.state",
		&eventsv1.CustomerState{CustomerId: tCustomer, Status: "ACTIVE", Email: "an.nguyen@example.com", Phone: "+84912345678", FullName: "Nguyễn An"}))
	require.NotContains(t, row.Payload, "Nguyễn An")
	require.NotContains(t, row.Payload, "an.nguyen@example.com")
	require.NotContains(t, row.Payload, "912345")
	var p map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.Payload), &p))
	require.Equal(t, "a***@example.com", p["email"])
	require.Equal(t, "***678", p["phone"])
	require.Equal(t, tCustomer, p["customerId"])

	row, _, _ = Decode(rec(t, outboxrelay.TopicOrder, "order.paid", &eventsv1.OrderPaid{OrderId: tOrder,
		Snapshot: &eventsv1.OrderSnapshot{BuyerEmail: "an@example.com", OrderCode: "DT1"}}))
	require.NotContains(t, row.Payload, "an@example.com")
	require.Contains(t, row.Payload, "a***@example.com")
}

func TestDecodeUnknownTypeIsStoredWithoutKeys(t *testing.T) {
	r := kafkax.Record{Topic: "dticket.commerce.order.v1", Partition: 1, Offset: 9, Timestamp: time.UnixMilli(1_800_000_000_123),
		Value:   []byte(`{"orderId":"` + tOrder + `","email":"an@example.com","apiToken":"s3cr3t","n":12345678901234567890}`),
		Headers: map[string]string{kafkax.HeaderEventType: "order.something_new", kafkax.HeaderSchema: "dticket.events.v1.NotThere"}}
	row, rej, skip := Decode(r)
	require.Nil(t, rej)
	require.False(t, skip)
	require.Equal(t, Row{TS: time.UnixMilli(1_800_000_000_123).UTC(), Source: SourceDomain, Service: "commerce", Type: "order.something_new",
		Topic: r.Topic, Partition: 1, Offset: 9, Payload: row.Payload}, *row)
	require.Contains(t, row.Payload, `"orderId":"`+tOrder+`"`)
	require.Contains(t, row.Payload, `"n":12345678901234567890`) // numbers are kept as written
	require.Contains(t, row.Payload, "a***@example.com")
	require.NotContains(t, row.Payload, "s3cr3t")

	// no headers at all (a record not from the outbox): still a row
	row, rej, _ = Decode(kafkax.Record{Topic: "some.topic", Value: []byte(`{"a":1}`), Timestamp: time.UnixMilli(5)})
	require.Nil(t, rej)
	require.Equal(t, "", row.Type)
	require.Equal(t, "", row.Service)
}

func TestDecodeRejects(t *testing.T) {
	h := map[string]string{kafkax.HeaderEventType: "order.paid", kafkax.HeaderSchema: "dticket.events.v1.OrderPaid"}
	for name, c := range map[string]struct{ value, reason string }{
		"not json":         {"\x00\x01 an@example.com binary", "payload is not JSON"},
		"array":            {`[1,2]`, "payload is not one JSON object"},
		"two objects":      {`{"a":1}{"b":2}`, "payload is not one JSON object"},
		"wrong field type": {`{"orderId":{"x":1},"buyerEmail":"an@example.com","token":"t0p"}`, "payload is not a dticket.events.v1.OrderPaid"},
	} {
		t.Run(name, func(t *testing.T) {
			row, rej, skip := Decode(kafkax.Record{Topic: "dticket.commerce.order.v1", Partition: 3, Offset: 7, Key: "k1", Value: []byte(c.value), Headers: h,
				Timestamp: time.UnixMilli(1_800_000_000_000)})
			require.Nil(t, row)
			require.False(t, skip)
			require.Equal(t, c.reason, rej.Reason)
			require.Equal(t, "dticket.commerce.order.v1", rej.Topic)
			require.EqualValues(t, 3, rej.Partition)
			require.EqualValues(t, 7, rej.Offset)
			require.Equal(t, "k1", rej.Key)
			require.Equal(t, "order.paid", rej.Type)
			require.NotContains(t, rej.Payload, "an@example.com")
			require.NotContains(t, rej.Payload, "t0p")
		})
	}
	_, rej, _ := Decode(kafkax.Record{Topic: "t", Value: []byte(strings.Repeat("x", 3*maxRejectedPayload))})
	require.Len(t, rej.Payload, maxRejectedPayload)
}

// A time ClickHouse cannot store would fail every insert of its batch: the record is rejected instead, with a
// time that can be stored.
func TestDecodeRejectsATimeOutsideTheStoreRange(t *testing.T) {
	for _, at := range []string{"1899-12-31T23:59:59Z", "2300-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "9999-12-31T23:59:59Z"} {
		r := rec(t, outboxrelay.TopicOrder, "order.created", &eventsv1.OrderCreated{OrderId: tOrder})
		r.Headers[kafkax.HeaderOccurredAt] = at
		row, rej, skip := Decode(r)
		require.Nil(t, row, at)
		require.False(t, skip)
		require.Equal(t, "event time outside 1900..2299", rej.Reason)
		require.Equal(t, time.UnixMilli(1_800_000_000_000).UTC(), rej.TS, "the record's own timestamp")
	}
	// neither time is usable: the rejected row still has one the store accepts
	r := rec(t, outboxrelay.TopicOrder, "order.created", &eventsv1.OrderCreated{OrderId: tOrder})
	r.Headers[kafkax.HeaderOccurredAt] = "2300-01-01T00:00:00Z"
	r.Timestamp = time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)
	_, rej, _ := Decode(r)
	require.True(t, inRange(rej.TS))
	// the edges are inside
	for _, at := range []string{"1900-01-01T00:00:00Z", "2299-12-30T23:59:59.999Z"} {
		r := rec(t, outboxrelay.TopicOrder, "order.created", &eventsv1.OrderCreated{OrderId: tOrder})
		r.Headers[kafkax.HeaderOccurredAt] = at
		row, rej, _ := Decode(r)
		require.Nil(t, rej, at)
		require.NotNil(t, row)
	}
}

// The ticket code is an entry credential (the check-in app takes it typed by hand): only its last 3 characters
// are stored; the buyer's name is stored as initials. Order codes and catalogue codes are not touched.
func TestDecodeMasksTicketCodesAndNames(t *testing.T) {
	row, _, _ := Decode(rec(t, outboxrelay.TopicTicket, "tickets.issued", &eventsv1.TicketsIssued{OrderId: tOrder, OrderCode: "DT261204TFFZQK",
		BuyerEmail: "an@example.com", TicketIds: []string{tTicket},
		Tickets: []*eventsv1.IssuedTicket{{TicketId: tTicket, Code: "DY31QSN2WT", ZoneCode: "A", SeatLabel: "A-12", TicketTypeName: "Vé thường"}}}))
	require.NotContains(t, row.Payload, "DY31QSN2WT")
	var p map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.Payload), &p))
	tk := p["tickets"].([]any)[0].(map[string]any)
	require.Equal(t, "*******2WT", tk["code"])
	require.Equal(t, "A", tk["zoneCode"])
	require.Equal(t, tTicket, tk["ticketId"])
	require.Equal(t, "Vé thường", tk["ticketTypeName"])
	require.Equal(t, "DT261204TFFZQK", p["orderCode"])
	require.Equal(t, "DT261204TFFZQK", row.OrderCode)

	row, _, _ = Decode(rec(t, outboxrelay.TopicOrder, "order.paid", &eventsv1.OrderPaid{OrderId: tOrder,
		Snapshot: &eventsv1.OrderSnapshot{BuyerName: "Nguyễn Văn An", BuyerEmail: "an@example.com", EventTitle: "Đêm nhạc", VenueName: "Nhà hát Lớn"}}))
	require.NotContains(t, row.Payload, "Nguyễn Văn An")
	require.Contains(t, row.Payload, `"buyerName":"N. V. A."`)
	require.Contains(t, row.Payload, `"eventTitle":"Đêm nhạc"`)
	require.Contains(t, row.Payload, `"venueName":"Nhà hát Lớn"`)

	row, _, _ = Decode(rec(t, outboxrelay.TopicCustomer, "identity.customer.state", &eventsv1.CustomerState{CustomerId: tCustomer, FullName: "Trần Thị B"}))
	require.Contains(t, row.Payload, `"fullName":"T. T. B."`)

	// a ticket type's code in the catalogue state is a label, not a credential
	row, _, _ = Decode(rec(t, outboxrelay.TopicEventState, "catalog.event.state", &eventsv1.EventState{EventId: tEvent,
		Shows: []*eventsv1.ShowState{{ShowId: tShow, TicketTypes: []*eventsv1.TicketTypeState{{Code: "VIP", Name: "Vé VIP"}}}}}))
	require.Contains(t, row.Payload, `"code":"VIP"`)

	// a rejected payload is masked by the same rules
	_, rej, _ := Decode(kafkax.Record{Topic: outboxrelay.TopicTicket, Value: []byte(`{"orderId":{"x":1},"tickets":[{"code":"DY31QSN2WT"}],"buyerName":"Lê Văn C"}`),
		Headers: map[string]string{kafkax.HeaderSchema: "dticket.events.v1.TicketsIssued"}, Timestamp: time.UnixMilli(5)})
	require.NotContains(t, rej.Payload, "DY31QSN2WT")
	require.NotContains(t, rej.Payload, "Lê Văn C")
}

func TestDecodeSkipsTombstones(t *testing.T) {
	row, rej, skip := Decode(kafkax.Record{Topic: outboxrelay.TopicCustomer, Key: tCustomer})
	require.Nil(t, row)
	require.Nil(t, rej)
	require.True(t, skip)
}

func TestDecodeIsDeterministic(t *testing.T) {
	r := rec(t, outboxrelay.TopicOrder, "order.created", &eventsv1.OrderCreated{OrderId: tOrder, CustomerId: tCustomer})
	a, _, _ := Decode(r)
	b, _, _ := Decode(r)
	require.Equal(t, a, b)
	// without the header the record's own timestamp is the time
	delete(r.Headers, kafkax.HeaderOccurredAt)
	c, _, _ := Decode(r)
	require.Equal(t, time.UnixMilli(1_800_000_000_000).UTC(), c.TS)
}

func TestTopicsAreTheDomainTopics(t *testing.T) {
	ts := Topics()
	require.Len(t, ts, 12)
	require.Contains(t, ts, kafkax.AuditTopic)
	for _, n := range ts {
		require.False(t, strings.HasPrefix(n, "dticket.dlq."), n)
	}
	require.Contains(t, ts, "dticket.commerce.order.v1")
	require.Contains(t, ts, "dticket.notification.email.v1")
}

func TestEventlogDecodesFulfilment(t *testing.T) {
	require.Contains(t, Topics(), "dticket.commerce.fulfilment.v1")
	r := rec(t, outboxrelay.TopicFulfilment, "fulfilment.completed", &eventsv1.FulfilmentReply{OrderId: tOrder, LineIds: []string{"l1", "l2"}})
	row, rej, skip := Decode(r)
	require.False(t, skip)
	require.Nil(t, rej)
	require.NotNil(t, row)
	require.Equal(t, "commerce", row.Service)
	require.Equal(t, "fulfilment.completed", row.Type)
	require.Equal(t, tOrder, row.OrderID)
	// without the dt-schema header the type table decides
	delete(r.Headers, kafkax.HeaderSchema)
	row, rej, _ = Decode(r)
	require.Nil(t, rej)
	require.Equal(t, tOrder, row.OrderID)
	// a command on the order topic
	c := rec(t, outboxrelay.TopicOrder, "fulfilment.revert_requested", &eventsv1.FulfilmentCommand{OrderId: tOrder, Attempt: 2, RefundKind: "FULL"})
	row, rej, _ = Decode(c)
	require.Nil(t, rej)
	require.Equal(t, tOrder, row.OrderID)
}
