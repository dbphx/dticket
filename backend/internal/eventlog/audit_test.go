package eventlog

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// auditRecord is r as the producer writes it to the audit topic and the consumer reads it.
func auditRecord(t *testing.T, r auditlog.Record) kafkax.Record {
	t.Helper()
	cap := auditlogtest.Capture(t, "commerce")
	auditlog.Emit(context.Background(), r)
	cap.Wait(t, "", 1)
	return asConsumed(cap.Raw()[0])
}

func asConsumed(k *kgo.Record) kafkax.Record {
	h := map[string]string{}
	for _, x := range k.Headers {
		h[x.Key] = string(x.Value)
	}
	return kafkax.Record{Topic: kafkax.AuditTopic, Partition: 3, Offset: 7, Key: string(k.Key), Value: k.Value, Headers: h, Timestamp: k.Timestamp}
}

func TestDecodeAuditHTTP(t *testing.T) {
	at := time.Date(2026, 12, 4, 3, 0, 0, 123_000_000, time.UTC)
	row, rej, skip := Decode(auditRecord(t, auditlog.Record{Kind: auditlog.KindHTTP, At: at, Method: "POST", Route: "/v1/me/orders/{id}/payments",
		Status: "502", ErrorCode: "PAYMENT_PROVIDER_UNAVAILABLE", Duration: 1234 * time.Millisecond, RequestID: "pod-1/AbCdEf-000042",
		CustomerID: tCustomer, OrderID: tOrder, AttemptID: tAttempt, AdmissionJTI: "jti-1", QueueID: tQueue, EventID: tEvent, ShowID: tShow,
		IP: "::ffff:203.0.113.9", DeviceHash: "dev-1", UserAgent: "UA/1", IdempotencyKey: "raw-key"}))
	require.Nil(t, rej)
	require.False(t, skip)
	require.Equal(t, SourceHTTP, row.Source)
	require.Equal(t, "commerce", row.Service, "the producing service, not the topic's segment")
	require.Equal(t, "POST /v1/me/orders/{id}/payments", row.Type)
	require.Equal(t, at, row.TS)
	require.Equal(t, kafkax.AuditTopic, row.Topic)
	require.EqualValues(t, 3, row.Partition)
	require.EqualValues(t, 7, row.Offset)
	require.Equal(t, "502", row.Status)
	require.Equal(t, "PAYMENT_PROVIDER_UNAVAILABLE", row.ErrorCode)
	require.EqualValues(t, 1234, row.DurationMS)
	require.Equal(t, "pod-1/AbCdEf-000042", row.RequestID)
	require.Equal(t, []string{tCustomer, tOrder, tAttempt, "jti-1", tQueue, tEvent, tShow},
		[]string{row.CustomerID, row.OrderID, row.AttemptID, row.AdmissionJTI, row.QueueID, row.EventID, row.ShowID})
	require.Equal(t, "203.0.113.9", row.IP, "written as a lookup by ip writes it")
	require.Equal(t, "dev-1", row.DeviceHash)
	require.Equal(t, tOrder, row.Key)
	require.NotContains(t, row.Payload, "raw-key")
	var p map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.Payload), &p))
	require.Equal(t, "UA/1", p["userAgent"])
	require.Len(t, p["idempotencyKeyHash"], 32)
	// the lookups a trace uses find it
	q, issues := ParseQuery(url.Values{"requestId": {"pod-1/AbCdEf-000042"}}, at.Add(time.Hour))
	require.Empty(t, issues)
	require.Equal(t, row.RequestID, q.RequestID)
	q, issues = ParseQuery(url.Values{"ip": {"203.0.113.9"}, "from": {"2026-12-01T00:00:00Z"}}, at.Add(time.Hour))
	require.Empty(t, issues)
	require.Equal(t, row.IP, q.IP)
}

func TestDecodeAuditGatewayAndLimit(t *testing.T) {
	yes := true
	row, rej, _ := Decode(auditRecord(t, auditlog.Record{Kind: auditlog.KindGateway, Provider: "VNPAY", Operation: "ipn", ProviderRef: "DT1-1",
		ProviderTxnID: "14012345", ResultCode: "00", Status: "APPLIED", SignatureValid: &yes, OrderID: tOrder, AttemptID: tAttempt,
		Duration: 40 * time.Millisecond, Request: map[string]string{"vnp_TxnRef": "DT1-1", "vnp_SecureHash": "deadbeef", "vnp_ResponseCode": "00"}}))
	require.Nil(t, rej)
	require.Equal(t, SourceGateway, row.Source)
	require.Equal(t, "vnpay.ipn", row.Type)
	require.Equal(t, "VNPAY", row.Provider)
	require.Equal(t, "DT1-1", row.ProviderRef)
	require.Equal(t, "14012345", row.ProviderTxnID)
	require.Equal(t, "APPLIED", row.Status)
	require.Equal(t, "00", row.ErrorCode, "the gateway's result code")
	require.Equal(t, tOrder, row.OrderID)
	require.Equal(t, tAttempt, row.AttemptID)
	require.EqualValues(t, 40, row.DurationMS)
	require.NotContains(t, row.Payload, "deadbeef")
	require.Contains(t, row.Payload, `"signatureValid":true`, "kept through the consumer's masking too")
	require.Contains(t, row.Payload, `"vnp_TxnRef":"DT1-1"`)

	row, rej, _ = Decode(auditRecord(t, auditlog.Record{Kind: auditlog.KindLimit, Rule: "wr.account_limit", Status: "REFUSED",
		ErrorCode: "RATE_LIMITED", CustomerID: tCustomer, IP: "198.51.100.7", DeviceHash: "dev-2", QueueID: "main", RequestID: "rq-1",
		Attrs: map[string]string{"route": "redeem", "limit": "300"}}))
	require.Nil(t, rej)
	require.Equal(t, SourceLimit, row.Source)
	require.Equal(t, "wr.account_limit", row.Type)
	require.Equal(t, "REFUSED", row.Status)
	require.Equal(t, "RATE_LIMITED", row.ErrorCode)
	require.Equal(t, tCustomer, row.CustomerID)
	require.Equal(t, "198.51.100.7", row.IP)
	require.Equal(t, "main", row.QueueID)
	require.Contains(t, row.Payload, `"route":"redeem"`)
}

func TestDecodeRejectsWhatIsNotAnAuditRecordOfAKnownKind(t *testing.T) {
	good := auditRecord(t, auditlog.Record{Kind: auditlog.KindHTTP, Method: "POST", Route: "/v1/me/orders", Status: "201"})
	// an unknown kind: rejected, not stored under a source the TTL does not know
	bad := good
	bad.Value = []byte(`{"kind":"debug","service":"commerce"}`)
	row, rej, _ := Decode(bad)
	require.Nil(t, row)
	require.Equal(t, "schema_mismatch", rej.Class)
	require.Contains(t, rej.Reason, "unknown kind")
	// the audit topic carries audit records only, whatever the headers claim
	forged := good
	forged.Headers = map[string]string{kafkax.HeaderSchema: "dticket.events.v1.OrderPaid", kafkax.HeaderEventType: "order.paid"}
	row, rej, _ = Decode(forged)
	require.Nil(t, rej)
	require.Equal(t, SourceHTTP, row.Source)
	// and an audit record on a domain topic is refused: it cannot pose as a domain event
	posed := good
	posed.Topic = "dticket.commerce.order.v1"
	row, rej, _ = Decode(posed)
	require.Nil(t, row)
	require.Equal(t, "schema_mismatch", rej.Class)
	// an address that is not one is left out, the row is kept
	odd := auditRecord(t, auditlog.Record{Kind: auditlog.KindHTTP, Method: "GET", Route: "/wr/v1/me", Status: "200", IP: "not-an-ip"})
	row, rej, _ = Decode(odd)
	require.Nil(t, rej)
	require.Equal(t, "", row.IP)
}

// A row of the audit topic that the store refuses is rejected with the type a decoding rejection has
// (audit.<kind>): the TTL of rejected keeps gateway records the long time by that type.
func TestRefusedAuditRowKeepsItsKindAsType(t *testing.T) {
	gw := refused(&Row{TS: time.Now().UTC(), Source: SourceGateway, Type: "vnpay.ipn", Topic: kafkax.AuditTopic, Partition: 1, Offset: 5, Payload: "{}"}, "ch-53", "Type mismatch")
	require.Equal(t, "audit.gateway", gw.Type)
	require.Contains(t, gw.Reason, "store refused the row (ch-53): Type mismatch")
	require.Contains(t, gw.Reason, "[type vnpay.ipn]")
	h := refused(&Row{TS: time.Now().UTC(), Source: SourceHTTP, Type: "POST /v1/me/orders", Topic: kafkax.AuditTopic, Payload: "{}"}, "ch-53", "x")
	require.Equal(t, "audit.http", h.Type)
	d := refused(&Row{TS: time.Now().UTC(), Source: SourceDomain, Type: "order.paid", Topic: "dticket.commerce.order.v1", Payload: "{}"}, "ch-53", "x")
	require.Equal(t, "order.paid", d.Type, "a domain row keeps its event type")
	require.NotContains(t, d.Reason, "[type")
}

func TestParseQueryRequestID(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for _, ok := range []string{"dMac.local/jE3l68cRbL-000001", "commerce-7d9f/AbC-000123", "req_1:2.3"} {
		_, issues := ParseQuery(url.Values{"requestId": {ok}}, now)
		require.Empty(t, issues, ok)
	}
	for _, bad := range []string{"a b", "x';DROP", "ü", string(make([]byte, 129))} {
		_, issues := ParseQuery(url.Values{"requestId": {bad}}, now)
		require.NotEmpty(t, issues, bad)
	}
	_, issues := ParseQuery(url.Values{"txn": {"a/b"}}, now)
	require.NotEmpty(t, issues, "only a request id may hold a slash")
}

// The consumer masks audit payloads as HTTP material whatever the producer did (a producer of an older build,
// or another writer on the topic): a bare code, a sessionId and a signed URL do not reach the store, in events
// or in rejected. Domain payloads keep their code and sessionId.
func TestDecodeMasksAuditPayloadsAsHTTPMaterial(t *testing.T) {
	raw := `{"kind":"gateway","service":"commerce","provider":"VNPAY","operation":"return","attrs":{"code":"OAUTH-CODE","sessionId":"LOGIN-SESSION","note":"kept"},` +
		`"request":{"vnp_TxnRef":"R1","returnUrl":"https://shop.example/r?vnp_TxnRef=R1&vnp_SecureHash=SIGNED"}}`
	r := kafkax.Record{Topic: kafkax.AuditTopic, Partition: 1, Offset: 9, Value: []byte(raw), Timestamp: time.UnixMilli(1_800_000_000_000), Headers: map[string]string{}}
	row, rej, _ := Decode(r)
	require.Nil(t, rej)
	for _, s := range []string{"OAUTH-CODE", "LOGIN-SESSION", "SIGNED"} {
		require.NotContains(t, row.Payload, s)
	}
	require.Contains(t, row.Payload, `"note":"kept"`)
	require.Contains(t, row.Payload, `"returnUrl":"https://shop.example/r?vnp_TxnRef=R1"`)
	// rejected (an unknown kind): the same masking
	bad := r
	bad.Value = []byte(strings.Replace(raw, `"kind":"gateway"`, `"kind":"debug"`, 1))
	_, rej, _ = Decode(bad)
	require.NotNil(t, rej)
	for _, s := range []string{"OAUTH-CODE", "LOGIN-SESSION", "SIGNED"} {
		require.NotContains(t, rej.Payload, s)
	}
	require.Contains(t, rej.Payload, `"note":"kept"`)
	// a domain record is masked as before: its code and sessionId are fields, not credentials
	dom := kafkax.Record{Topic: "dticket.catalog.event.v1", Value: []byte(`{"code":"GA","sessionId":"wr-session-1"}`), Timestamp: time.UnixMilli(1_800_000_000_000),
		Headers: map[string]string{kafkax.HeaderEventType: "catalog.something"}}
	row, rej, _ = Decode(dom)
	require.Nil(t, rej)
	require.Contains(t, row.Payload, `"code":"GA"`)
	require.Contains(t, row.Payload, `"sessionId":"wr-session-1"`)
}
