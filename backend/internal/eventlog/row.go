// Package eventlog is the event log service (docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md,
// phases 1 and 2): it copies every record of the domain topics and of the audit topic (the http, gateway and
// limit records of platform/auditlog) into ClickHouse (database eventlog) with the ids a trace is looked up
// by, and serves GET /v1/admin/trace. It is never on the buy path and never a source of
// truth: Postgres decides, this is the append-only copy for investigations.
//
//	decode.go    a Kafka record → a Row (keys per event type or audit record, masked payload) or a Rejected
//	consumer.go  group eventlog: per-partition batches, offsets committed only after the insert
//	store.go     ClickHouse: schema (schema/*.sql), batch insert, the trace query
//	trace.go     GET /v1/admin/trace
package eventlog

import "time"

// The sources of a row: an event of a domain topic, or an audit record of dticket.log.audit.v1 by its kind
// (phase 2: one HTTP request, one payment-gateway call or callback, one refusal or flag). Phase 3 adds
// inventory. The TTL of events is keyed on it: http and limit rows are kept TTLShortDays, the others
// TTLLongDays.
const (
	SourceDomain  = "domain"
	SourceHTTP    = "http"
	SourceGateway = "gateway"
	SourceLimit   = "limit"
)

// Row is one row of eventlog.events: a Kafka record with the keys extracted from it. An id the event does not
// carry is "".
type Row struct {
	TS        time.Time
	Source    string
	Service   string
	Type      string
	Topic     string
	Partition int32
	Offset    int64

	RequestID     string
	OrderID       string
	OrderCode     string
	CustomerID    string
	AttemptID     string
	Provider      string
	ProviderTxnID string
	ProviderRef   string
	AdmissionJTI  string
	QueueID       string
	EventID       string
	ShowID        string
	SeatID        string
	TicketID      string
	IP            string
	DeviceHash    string
	Status        string
	ErrorCode     string
	DurationMS    uint32
	// Payload is the record's value as JSON, masked (platform/pii).
	Payload string
	// Key is the Kafka record key. Not a column of events: it is kept so that a row the store refuses can be
	// written to rejected with everything needed to replay it by hand.
	Key string
}

// Rejected is one row of eventlog.rejected: a record that could not be decoded, with the reason.
type Rejected struct {
	TS        time.Time
	Topic     string
	Partition int32
	Offset    int64
	Key       string
	Type      string
	Reason    string
	// Payload is the value, masked when it is JSON, else its first bytes with e-mail addresses masked.
	Payload string
	// Class is why, as a metric label (not stored): not_json, schema_mismatch, time_out_of_range,
	// store_refused, payload_omitted.
	Class string
}
