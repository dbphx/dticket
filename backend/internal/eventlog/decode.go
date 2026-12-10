package eventlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/platform/pii"
)

// maxRejectedPayload caps the payload kept with a rejected record.
const maxRejectedPayload = 4 << 10

var unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// maskRules are the values masked by where they are, on top of the masking by key name (platform/pii). Audit
// of backend/gen/dticket/events/v1 (2026-12-04): the only credential in a domain event is the ticket code
// (TicketsIssued.tickets[].code: the check-in app accepts it typed by hand); it keeps its last 3 characters.
// Not credentials, kept: order_code (shown to staff, a lookup key), ticket type code and zone_code (catalogue
// labels), admission jti (the id of a token, not the token), scan / gate / device / session ids. No event
// carries a QR payload, a token, a device secret, an enroll code or an OTP.
var maskRules = []pii.Rule{{Path: "tickets[].code", Mask: pii.Tail(3)}}

// ClickHouse DateTime64(3) holds 1900-01-01 .. 2299-12-31: a time outside it cannot be inserted.
var (
	minTS = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTS = time.Date(2299, 12, 31, 0, 0, 0, 0, time.UTC)
)

func inRange(t time.Time) bool { return !t.Before(minTS) && t.Before(maxTS) }

// Topics are the source topics: every domain topic of the topic table and the audit topic (phase 2). The DLQ
// topics are not read: their records are copies of records of these topics.
func Topics() []string {
	var out []string
	for _, t := range kafkax.Topics {
		if !strings.HasPrefix(t.Name, "dticket.dlq.") {
			out = append(out, t.Name)
		}
	}
	return out
}

// Decode turns a record into what is stored for it: a Row, a Rejected (the value is not a JSON object, or does
// not parse as the proto message its headers name), or nothing (skip: a tombstone of a compacted topic).
// An event type without a known schema is still a Row: payload, topic, partition, offset and time, no keys.
// Decode is deterministic: a replayed record gives the same row (the storage collapses it).
func Decode(r kafkax.Record) (row *Row, rej *Rejected, skip bool) {
	if len(r.Value) == 0 {
		return nil, nil, true
	}
	ts := occurredAt(r)
	typ := r.EventType()
	reject := func(class, reason string) (*Row, *Rejected, bool) {
		rej := NewRejected(r.Topic, r.Partition, r.Offset, r.Key, typ, ts, reason, r.Value)
		rej.Class = class
		return nil, rej, false
	}
	if !inRange(ts) { // a time ClickHouse cannot store would fail the whole batch, for ever
		ts = r.Timestamp.UTC().Truncate(time.Millisecond)
		return reject("time_out_of_range", "event time outside 1900..2299")
	}
	dec := json.NewDecoder(bytes.NewReader(r.Value))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return reject("not_json", "payload is not JSON")
	}
	obj, ok := generic.(map[string]any)
	if !ok || dec.More() {
		return reject("not_json", "payload is not one JSON object")
	}
	row = &Row{TS: ts, Source: SourceDomain, Service: serviceOf(r.Topic), Type: typ, Topic: r.Topic, Partition: r.Partition, Offset: r.Offset,
		Key: strings.ToValidUTF8(r.Key, "?")}
	msg := messageFor(r)
	if r.Topic == kafkax.AuditTopic {
		msg = &eventsv1.AuditRecord{} // the audit topic carries nothing else, whatever the headers say
	} else if _, audit := msg.(*eventsv1.AuditRecord); audit {
		return reject("schema_mismatch", "an audit record outside the audit topic")
	}
	if msg != nil {
		if err := unmarshal.Unmarshal(r.Value, msg); err != nil {
			return reject("schema_mismatch", fmt.Sprintf("payload is not a %s", msg.ProtoReflect().Descriptor().FullName()))
		}
		keys(row, msg)
		if row.Source == "" {
			return reject("schema_mismatch", "audit record of an unknown kind")
		}
	}
	b, err := json.Marshal(maskFor(r.Topic)(obj, maskRules...))
	if err != nil {
		return reject("not_json", "payload cannot be re-encoded")
	}
	row.Payload = string(b)
	return row, nil, false
}

// messageFor is a new message of the record's schema: the dt-schema header, else the schema of its
// dt-event-type (outboxrelay.Schemas); nil when neither names a generated type.
func messageFor(r kafkax.Record) proto.Message {
	name := r.Headers[kafkax.HeaderSchema]
	if name == "" {
		name = outboxrelay.Schemas[r.EventType()]
	}
	if name == "" {
		return nil
	}
	mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
	if err != nil {
		return nil
	}
	return mt.New().Interface()
}

// keys fills the id columns of row from the event. One switch case per generated event type; a type added
// to the protos and not here is stored without keys (TestKeysCoverEveryEventMessage fails until it is listed).
func keys(row *Row, m proto.Message) {
	switch e := m.(type) {
	case *eventsv1.OrderCreated:
		row.OrderID, row.CustomerID, row.ShowID, row.EventID, row.AdmissionJTI = e.GetOrderId(), e.GetCustomerId(), e.GetShowId(), e.GetEventId(), e.GetAdmissionJti()
	case *eventsv1.OrderPaid:
		row.OrderID, row.CustomerID, row.ShowID, row.EventID, row.AdmissionJTI = e.GetOrderId(), e.GetCustomerId(), e.GetShowId(), e.GetEventId(), e.GetAdmissionJti()
		row.AttemptID = e.GetPaidAttemptId()
		if s := e.GetSnapshot(); s != nil {
			row.OrderCode = s.GetOrderCode()
			if row.EventID == "" {
				row.EventID = s.GetEventId()
			}
			var seats []string
			for _, it := range s.GetItems() {
				if it.GetShowSeatId() != "" {
					seats = append(seats, it.GetShowSeatId())
				}
			}
			row.SeatID = only(seats)
		}
	case *eventsv1.OrderCancelled:
		row.OrderID, row.CustomerID, row.ShowID = e.GetOrderId(), e.GetCustomerId(), e.GetShowId()
	case *eventsv1.OrderExpired:
		row.OrderID, row.CustomerID, row.ShowID = e.GetOrderId(), e.GetCustomerId(), e.GetShowId()
	case *eventsv1.OrderRefunded:
		row.OrderID, row.CustomerID, row.ShowID, row.AttemptID = e.GetOrderId(), e.GetCustomerId(), e.GetShowId(), e.GetAttemptId()
	case *eventsv1.RefundEvent:
		row.OrderID = e.GetOrderId()
		if row.Type == "refund.failed" {
			row.Status = "FAILED"
		}
	case *eventsv1.PaymentEvent:
		row.OrderID, row.AttemptID, row.ErrorCode = e.GetOrderId(), e.GetAttemptId(), e.GetResultCode()
		if row.Type == "payment.attempt_failed" {
			row.Status = "FAILED"
		}
	case *eventsv1.TicketsIssued:
		row.OrderID, row.CustomerID, row.EventID, row.ShowID, row.OrderCode = e.GetOrderId(), e.GetCustomerId(), e.GetEventId(), e.GetShowId(), e.GetOrderCode()
		row.TicketID = only(e.GetTicketIds())
	case *eventsv1.TicketVoided:
		row.TicketID, row.OrderID, row.ShowID = e.GetTicketId(), e.GetOrderId(), e.GetShowId()
	case *eventsv1.TicketCheckedIn:
		row.TicketID, row.OrderID, row.ShowID = e.GetTicketId(), e.GetOrderId(), e.GetShowId()
	case *eventsv1.CheckinDuplicateDetected:
		row.TicketID, row.OrderID, row.ShowID = e.GetTicketId(), e.GetOrderId(), e.GetShowId()
	case *eventsv1.FulfilmentReply:
		row.OrderID = e.GetOrderId()
	case *eventsv1.FulfilmentCommand:
		row.OrderID = e.GetOrderId()
	case *eventsv1.EmailEvent:
		row.OrderID, row.Status = e.GetOrderId(), e.GetStatus()
	case *eventsv1.EventState:
		row.EventID, row.Status = e.GetEventId(), e.GetStatus()
	case *eventsv1.CatalogFact:
		row.EventID, row.ShowID = e.GetEventId(), e.GetShowId()
	case *eventsv1.CustomerState:
		row.CustomerID, row.Status = e.GetCustomerId(), e.GetStatus()
	case *eventsv1.SessionState:
		row.QueueID, row.EventID, row.Status = e.GetQueueId(), e.GetEventId(), e.GetState()
	case *eventsv1.Revocation:
		row.QueueID, row.CustomerID, row.AdmissionJTI = e.GetQueueId(), e.GetCustomerId(), e.GetJti()
	case *eventsv1.Availability:
		row.ShowID, row.EventID = e.GetShowId(), e.GetEventId()
	case *eventsv1.AuditRecord:
		auditKeys(row, e)
	}
}

// auditSources are the kinds of an audit record: the source of its row (the TTL of events is keyed on it).
var auditSources = map[string]bool{SourceHTTP: true, SourceGateway: true, SourceLimit: true}

// auditKeys fills row from an audit record (platform/auditlog, topic dticket.log.audit.v1): source = its kind
// ("" when the kind is unknown: the record is rejected), service = the producing service, and
//
//	http     type "POST /v1/me/orders"   status = the HTTP status     error_code = the envelope's code
//	gateway  type "vnpay.ipn"            status = outcome             error_code = the gateway's result code
//	limit    type = the rule             status = REFUSED | FLAGGED | PASS | FAIL   error_code = the code answered
func auditKeys(row *Row, e *eventsv1.AuditRecord) {
	row.Source = ""
	if auditSources[e.GetKind()] {
		row.Source = e.GetKind()
	}
	row.Service = e.GetService()
	row.RequestID, row.OrderID, row.CustomerID, row.AttemptID = e.GetRequestId(), e.GetOrderId(), e.GetCustomerId(), e.GetAttemptId()
	row.AdmissionJTI, row.QueueID, row.EventID, row.ShowID = e.GetAdmissionJti(), e.GetQueueId(), e.GetEventId(), e.GetShowId()
	row.Provider, row.ProviderTxnID, row.ProviderRef = e.GetProvider(), e.GetProviderTxnId(), e.GetProviderRef()
	row.DeviceHash, row.Status, row.ErrorCode, row.DurationMS = e.GetDeviceHash(), e.GetStatus(), e.GetErrorCode(), e.GetDurationMs()
	if a, err := netip.ParseAddr(e.GetIp()); err == nil {
		row.IP = a.Unmap().String() // as a trace lookup by ip writes it
	}
	switch e.GetKind() {
	case SourceHTTP:
		row.Type = e.GetMethod() + " " + e.GetRoute()
	case SourceGateway:
		row.Type = strings.ToLower(e.GetProvider()) + "." + e.GetOperation()
		if row.ErrorCode == "" {
			row.ErrorCode = e.GetResultCode()
		}
	case SourceLimit:
		row.Type = e.GetRule()
	}
}

// only is the single distinct value of ids, "" when there are none or several (seat_id and ticket_id name one
// seat / ticket; an event about several keeps them in its payload).
func only(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, id := range ids[1:] {
		if id != ids[0] {
			return ""
		}
	}
	return ids[0]
}

// occurredAt is the event's time: the dt-occurred-at header (the outbox row's created_at), else the record's
// timestamp; milliseconds, UTC.
func occurredAt(r kafkax.Record) time.Time {
	if v := r.Headers[kafkax.HeaderOccurredAt]; v != "" {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t.UTC().Truncate(time.Millisecond)
		}
	}
	return r.Timestamp.UTC().Truncate(time.Millisecond)
}

// serviceOf is the service segment of a topic name: dticket.commerce.order.v1 → commerce.
func serviceOf(topic string) string {
	p := strings.Split(topic, ".")
	if len(p) >= 3 && p[0] == "dticket" {
		return p[1]
	}
	return ""
}

// maskFor is the masking of a topic's payloads: HTTP material (pii.MaskHTTP: a bare code, sessionId and denied
// URL parameters go too) for the audit topic, whatever its producer already did; pii.Mask for the domain
// topics, where code and sessionId are ordinary fields.
func maskFor(topic string) func(any, ...pii.Rule) any {
	if topic == kafkax.AuditTopic {
		return pii.MaskHTTP
	}
	return pii.Mask
}

func rejectedPayload(topic string, v []byte) string {
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err == nil && !dec.More() {
		if b, err := json.Marshal(maskFor(topic)(generic, maskRules...)); err == nil {
			return capText(string(b)) // cut JSON is still the masked one
		}
	}
	return capText(pii.Text(strings.ToValidUTF8(string(v[:min(len(v), 2*maxRejectedPayload)]), string(utf8.RuneError))))
}

// capText cuts s to maxRejectedPayload bytes on a rune boundary.
func capText(s string) string {
	if len(s) <= maxRejectedPayload {
		return s
	}
	s = s[:maxRejectedPayload]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// NewRejected is the rejected row of a record: its time clamped into what ClickHouse stores (a rejected row
// must always be insertable), its payload masked and capped.
func NewRejected(topic string, partition int32, offset int64, key, typ string, ts time.Time, reason string, value []byte) *Rejected {
	if !inRange(ts) {
		ts = time.Unix(0, 0).UTC()
	}
	return &Rejected{TS: ts, Topic: topic, Partition: partition, Offset: offset, Key: strings.ToValidUTF8(key, "?"), Type: typ,
		Reason: reason, Payload: rejectedPayload(topic, value)}
}
