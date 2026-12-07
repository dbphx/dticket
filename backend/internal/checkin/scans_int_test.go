//go:build int

package checkin_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/tickets"
)

// gateDevice is an enrolled device of show on a new gate named gateName.
func (e *env) gateDevice(t *testing.T, show, gateName, label string) (*device, string) {
	t.Helper()
	g := e.gate(t, show, gateName)
	_, code := e.newDevice(t, show, g, label)
	d, r := e.enroll(t, code)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	return d, g
}

func item(typeName, zone, seat string, no int32) *eventsv1.OrderSnapshotItem {
	return &eventsv1.OrderSnapshotItem{OrderItemId: uuid.NewString(), TicketTypeId: uuid.NewString(), TicketTypeName: typeName,
		ZoneCode: zone, SeatLabel: seat, UnitPrice: 375000, TicketTypeNo: no}
}

// ticketsOf are the ticket ids of order, by id.
func (e *env) ticketsOf(t *testing.T, order string) []string {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT id::text FROM ticket WHERE order_id = $1 ORDER BY id`, order)
	require.NoError(t, err)
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func (e *env) void(t *testing.T, order string) {
	t.Helper()
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	_, err = tickets.VoidOrderTickets(bg, tx, uuid.MustParse(order), nil, tickets.VoidRefund)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(bg))
}

func (e *env) get(t *testing.T, d *device, path string) resp {
	t.Helper()
	return e.signed(t, d, d.key, http.MethodGet, path, nil, time.Now())
}

func scan(ticket string, at time.Time) map[string]any {
	return map[string]any{"id": uuid.Must(uuid.NewV7()).String(), "ticketId": ticket, "ticketVersion": 1,
		"rawHash": strings.Repeat("ab", 32), "method": "QR", "direction": "IN", "deviceResult": "OK",
		"scannedAt": at.UTC().Format(time.RFC3339Nano), "clockOffsetMs": -120, "wasOffline": true, "operatorLabel": "Lan"}
}

func (e *env) upload(t *testing.T, d *device, scans ...map[string]any) resp {
	t.Helper()
	b, err := json.Marshal(map[string]any{"scans": scans})
	require.NoError(t, err)
	return e.signed(t, d, d.key, http.MethodPost, "/v1/checkin/scans", b, time.Now())
}

func results(t *testing.T, r resp) map[string]map[string]any {
	t.Helper()
	require.Equal(t, http.StatusOK, r.code, r.raw)
	out := map[string]map[string]any{}
	for _, x := range r.body["results"].([]any) {
		m := x.(map[string]any)
		out[m["id"].(string)] = m
	}
	return out
}

func byID(r resp) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, x := range r.body["tickets"].([]any) {
		m := x.(map[string]any)
		out[m["id"].(string)] = m
	}
	return out
}

func cursor(t *testing.T, r resp) string {
	t.Helper()
	switch v := r.body["syncSeq"].(type) {
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case string:
		return v
	}
	t.Fatalf("no syncSeq in %s", r.raw)
	return ""
}

func (e *env) outboxCount(t *testing.T, typ string) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM outbox WHERE type = $1`, typ).Scan(&n))
	return n
}

func TestBootstrapHasAllTicketsAndKeys(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	starts := time.Now().Add(2 * time.Hour)
	o1 := e.buyItems(t, show, starts, item("Vé VIP", "A", "A-1", 2), item("Vé VIP", "A", "A-2", 2))
	o2 := e.buyItems(t, show, starts, item("Vé thường", "GA", "", 1))
	e.void(t, o2)
	t1 := e.ticketsOf(t, o1)
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	results(t, e.upload(t, d, scan(t1[0], time.Now().Add(-time.Minute))))

	r := e.signedH(t, d, d.key, http.MethodGet, "/v1/checkin/bootstrap", nil, time.Now(), http.Header{"Accept-Encoding": {"gzip"}})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, "gzip", r.hdr.Get("Content-Encoding"))
	require.Equal(t, show, r.body["show"].(map[string]any)["id"])
	require.Equal(t, "Cổng A", r.body["gate"].(map[string]any)["name"])
	require.Len(t, r.body["gates"], 1)
	keys := r.body["keys"].([]any)
	require.NotEmpty(t, keys)
	k := keys[0].(map[string]any)
	require.NotEmpty(t, k["publicKey"])
	require.Equal(t, "ACTIVE", k["status"])
	cursor(t, r)
	require.NotEmpty(t, r.body["serverTime"])

	all := byID(r)
	require.Len(t, all, 3)
	status := map[string]int{}
	for _, tk := range all {
		status[tk["status"].(string)]++
		for _, f := range []string{"id", "code", "status", "version", "ticketTypeId", "ticketTypeNo", "ticketTypeName", "zoneCode",
			"seatLabel", "checkedInAt", "checkedInGateName", "checkedInDeviceLabel"} {
			require.Contains(t, tk, f)
		}
		require.Len(t, tk, 12, "only the listed fields: %v", tk)
	}
	require.Equal(t, map[string]int{"VALID": 1, "CHECKED_IN": 1, "VOID": 1}, status)
	in := all[t1[0]]
	require.Equal(t, "Cổng A", in["checkedInGateName"])
	require.Equal(t, "A-01", in["checkedInDeviceLabel"])
	require.Equal(t, "A-1", in["seatLabel"])
	// no PII offline: no e-mail, name, phone, customer or order data
	low := strings.ToLower(r.raw)
	for _, s := range []string{"buyer@example.com", "email", "phone", "customer", "owner", "order", "buyername"} {
		require.NotContains(t, low, s)
	}
}

func TestSyncReturnsVoidAfterSince(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o1 := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	o2 := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	b := e.get(t, d, "/v1/checkin/bootstrap")
	require.Equal(t, http.StatusOK, b.code, b.raw)
	since := cursor(t, b)

	r := e.get(t, d, "/v1/checkin/sync?since="+since)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Empty(t, r.body["tickets"], "nothing changed since the bootstrap")
	require.Equal(t, false, r.body["deviceRevoked"])
	require.NotNil(t, r.body["gate"])
	require.NotEmpty(t, r.body["keys"])

	e.void(t, o2)
	r = e.get(t, d, "/v1/checkin/sync?since="+cursor(t, r))
	require.Equal(t, http.StatusOK, r.code, r.raw)
	got := byID(r)
	require.Len(t, got, 1, r.raw)
	v := got[e.ticketsOf(t, o2)[0]]
	require.Equal(t, "VOID", v["status"])
	require.NotContains(t, got, e.ticketsOf(t, o1)[0])

	var last int64
	require.NoError(t, e.pool.QueryRow(bg, `SELECT coalesce(last_sync_seq, -1) FROM checkin_device WHERE id = $1`, d.id).Scan(&last))
	require.Equal(t, cursor(t, r), strconv.FormatInt(last, 10))

	// a malformed cursor is a 400
	r = e.get(t, d, "/v1/checkin/sync?since=abc")
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)
}

// Carried item 1: change_seq is taken at UPDATE time, not at commit. Transaction A takes the lower seq and
// commits after B (higher seq) and after a sync: the next sync must still return A's ticket.
func TestSyncDoesNotSkipLateCommit(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o1 := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	o2 := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	ta, tb := e.ticketsOf(t, o1)[0], e.ticketsOf(t, o2)[0]
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	b := e.get(t, d, "/v1/checkin/bootstrap")
	require.Equal(t, http.StatusOK, b.code, b.raw)

	txA, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback(bg) }()
	var seqA, seqB int64
	require.NoError(t, txA.QueryRow(bg, `UPDATE ticket SET status = 'VOID', voided_at = now(), void_reason = 'ADMIN',
	    change_seq = nextval('ticket_change_seq') WHERE id = $1 RETURNING change_seq`, ta).Scan(&seqA))
	txB, err := e.pool.Begin(bg)
	require.NoError(t, err)
	require.NoError(t, txB.QueryRow(bg, `UPDATE ticket SET status = 'VOID', voided_at = now(), void_reason = 'ADMIN',
	    change_seq = nextval('ticket_change_seq') WHERE id = $1 RETURNING change_seq`, tb).Scan(&seqB))
	require.NoError(t, txB.Commit(bg))
	require.Less(t, seqA, seqB)

	r1 := e.get(t, d, "/v1/checkin/sync?since="+cursor(t, b))
	require.Equal(t, http.StatusOK, r1.code, r1.raw)
	got := byID(r1)
	require.Contains(t, got, tb)
	require.NotContains(t, got, ta, "A has not committed")

	require.NoError(t, txA.Commit(bg))
	r2 := e.get(t, d, "/v1/checkin/sync?since="+cursor(t, r1))
	require.Equal(t, http.StatusOK, r2.code, r2.raw)
	got = byID(r2)
	require.Contains(t, got, ta, "the late commit of the lower seq is returned")
	require.Equal(t, "VOID", got[ta]["status"])

	// and once both are seen, a later sync is empty again
	r3 := e.get(t, d, "/v1/checkin/sync?since="+cursor(t, r2))
	require.Equal(t, http.StatusOK, r3.code, r3.raw)
	require.Empty(t, r3.body["tickets"], r3.raw)
}

// Carried item 3: a device moved to another gate gets the new gate on its next sync.
func TestSyncHasGateAfterMove(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	gb := e.gate(t, show, "Cổng B")
	r := e.staffDo(t, http.MethodPatch, "/v1/admin/shows/"+show+"/checkin/gates/"+gb, map[string]any{"allowedZoneCodes": []string{"VIP"}})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	b := e.get(t, d, "/v1/checkin/bootstrap")
	require.Equal(t, "Cổng A", b.body["gate"].(map[string]any)["name"])

	r = e.staffDo(t, http.MethodPatch, "/v1/admin/checkin/devices/"+d.id, map[string]any{"gateId": gb})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	s := e.get(t, d, "/v1/checkin/sync?since="+cursor(t, b))
	require.Equal(t, http.StatusOK, s.code, s.raw)
	g := s.body["gate"].(map[string]any)
	require.Equal(t, gb, g["id"])
	require.Equal(t, "Cổng B", g["name"])
	require.Equal(t, []any{"VIP"}, g["allowedZoneCodes"])
	require.Len(t, s.body["gates"], 2)
}

// Carried item 2: the signed string is the request-target as sent (path + "?" + raw query).
func TestQueryStringRequestsAndLookups(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	tk := e.ticketsOf(t, o)[0]
	var code string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT code FROM ticket WHERE id = $1`, tk).Scan(&code))
	other := e.buyItems(t, uuid.NewString(), time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")

	r := e.get(t, d, "/v1/checkin/sync?since=123")
	require.Equal(t, http.StatusOK, r.code, r.raw)
	r = e.get(t, d, "/v1/checkin/lookup?code=ABC")
	require.Equal(t, http.StatusNotFound, r.code, r.raw)
	// the code typed the Crockford way, percent-encoded as sent: the signature covers the raw query
	typed := strings.ToLower(code[:4]) + "-" + code[4:]
	r = e.get(t, d, "/v1/checkin/lookup?code="+strings.ReplaceAll(typed, "-", "%2D"))
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, tk, r.body["ticket"].(map[string]any)["id"])
	r = e.get(t, d, "/v1/checkin/tickets/"+tk)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.Equal(t, code, r.body["ticket"].(map[string]any)["code"])
	r = e.get(t, d, "/v1/checkin/tickets/"+e.ticketsOf(t, other)[0])
	require.Equal(t, http.StatusNotFound, r.code, "a ticket of another show")
	r = e.get(t, d, "/v1/checkin/tickets/nope")
	require.Equal(t, http.StatusNotFound, r.code, r.raw)
}

func TestScanChecksInOnce(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	tk := e.ticketsOf(t, o)[0]
	d, g := e.gateDevice(t, show, "Cổng A", "A-01")
	b := e.get(t, d, "/v1/checkin/bootstrap")
	at := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
	s := scan(tk, at)
	res := results(t, e.upload(t, d, s))
	require.Equal(t, "OK", res[s["id"].(string)]["serverResult"])
	require.Equal(t, false, res[s["id"].(string)]["conflict"])

	var status, first string
	var checkedAt time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status, first_scan_id::text, checked_in_at FROM ticket WHERE id = $1`, tk).
		Scan(&status, &first, &checkedAt))
	require.Equal(t, "CHECKED_IN", status)
	require.Equal(t, s["id"], first)
	require.True(t, at.Equal(checkedAt), "%v != %v", at, checkedAt)

	var row struct {
		gate, device, method, dr, sr, op string
		offline                          bool
		off                              int
		hash                             []byte
	}
	require.NoError(t, e.pool.QueryRow(bg, `SELECT gate_id::text, device_id::text, method, device_result, server_result,
	    operator_label, was_offline, clock_offset_ms, raw_hash FROM checkin_scan WHERE id = $1`, s["id"]).
		Scan(&row.gate, &row.device, &row.method, &row.dr, &row.sr, &row.op, &row.offline, &row.off, &row.hash))
	require.Equal(t, g, row.gate)
	require.Equal(t, d.id, row.device)
	require.Equal(t, "OK", row.sr)
	require.Equal(t, "Lan", row.op)
	require.True(t, row.offline)
	require.Equal(t, -120, row.off)
	require.Len(t, row.hash, 32)

	require.Equal(t, 1, e.outboxCount(t, "ticket.checked_in"))
	var key string
	var payload []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT key, payload FROM outbox WHERE type = 'ticket.checked_in'`).Scan(&key, &payload))
	require.Equal(t, o, key)
	var ev eventsv1.TicketCheckedIn
	require.NoError(t, protojson.Unmarshal(payload, &ev))
	require.Equal(t, tk, ev.TicketId)
	require.Equal(t, show, ev.ShowId)
	require.Equal(t, g, ev.GateId)
	require.True(t, at.Equal(ev.ScannedAt.AsTime()))

	// a second device scanning online later: DUPLICATE, conflict, no second check-in
	d2, _ := e.gateDevice(t, show, "Cổng B", "B-01")
	s2 := scan(tk, time.Now())
	res = results(t, e.upload(t, d2, s2))
	require.Equal(t, "DUPLICATE", res[s2["id"].(string)]["serverResult"])
	require.Equal(t, true, res[s2["id"].(string)]["conflict"])
	require.Equal(t, 1, e.outboxCount(t, "ticket.checked_in"))
	require.Equal(t, 1, e.outboxCount(t, "checkin.duplicate_detected"))

	// a device-side DUPLICATE (the device knew): recorded, no conflict, no event
	s3 := scan(tk, time.Now())
	s3["deviceResult"] = "DUPLICATE"
	res = results(t, e.upload(t, d2, s3))
	require.Equal(t, "DUPLICATE", res[s3["id"].(string)]["serverResult"])
	require.Equal(t, false, res[s3["id"].(string)]["conflict"])
	require.Equal(t, 1, e.outboxCount(t, "checkin.duplicate_detected"))

	// the check-in reaches the other devices through sync, with gate and device
	sy := e.get(t, d2, "/v1/checkin/sync?since="+cursor(t, b))
	got := byID(sy)[tk]
	require.Equal(t, "CHECKED_IN", got["status"])
	require.Equal(t, "Cổng A", got["checkedInGateName"])
	require.Equal(t, "A-01", got["checkedInDeviceLabel"])
}

func TestUploadIdempotent(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1), item("Vé thường", "GA", "", 1))
	ts := e.ticketsOf(t, o)
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	bad := map[string]any{"id": uuid.Must(uuid.NewV7()).String(), "method": "QR", "deviceResult": "MALFORMED",
		"scannedAt": time.Now().UTC().Format(time.RFC3339Nano), "rawHash": strings.Repeat("cd", 32)}
	batch := []map[string]any{scan(ts[0], time.Now().Add(-time.Minute)), scan(ts[1], time.Now()), bad}
	r1 := results(t, e.upload(t, d, batch...))
	r2 := results(t, e.upload(t, d, batch...))
	require.Equal(t, r1, r2)
	require.Equal(t, "MALFORMED", r1[bad["id"].(string)]["serverResult"])
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan`).Scan(&n))
	require.Equal(t, 3, n)
	require.Equal(t, 2, e.outboxCount(t, "ticket.checked_in"))
	require.Equal(t, 0, e.outboxCount(t, "checkin.duplicate_detected"))

	// a batch over 200 is refused; an invalid scan is quarantined, the rest processed
	var many []map[string]any
	for i := 0; i < 201; i++ {
		many = append(many, scan(ts[0], time.Now()))
	}
	r := e.upload(t, d, many...)
	require.Equal(t, http.StatusBadRequest, r.code, r.raw)
	junk := map[string]any{"id": "not-a-uuid", "method": "QR", "deviceResult": "OK"}
	r3 := results(t, e.upload(t, d, junk))
	require.Equal(t, "REJECTED", r3["not-a-uuid"]["serverResult"])
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan_rejected WHERE device_id = $1`, d.id).Scan(&n))
	require.Equal(t, 1, n)
}

func TestFirstScanWinsOutOfOrder(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1), item("Vé thường", "GA", "", 1))
	ts := e.ticketsOf(t, o)
	da, ga := e.gateDevice(t, show, "Cổng A", "A-01")
	db, gb := e.gateDevice(t, show, "Cổng B", "B-01")

	// both offline; B (later scan) uploads first, A (earlier scan) after
	t0 := time.Now().Add(-10 * time.Minute).Truncate(time.Millisecond)
	sa, sb := scan(ts[0], t0), scan(ts[0], t0.Add(20*time.Second))
	rb := results(t, e.upload(t, db, sb))
	require.Equal(t, "OK", rb[sb["id"].(string)]["serverResult"])
	ra := results(t, e.upload(t, da, sa))
	require.Equal(t, "OK", ra[sa["id"].(string)]["serverResult"])
	require.Equal(t, false, ra[sa["id"].(string)]["conflict"])

	var first string
	var at time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT first_scan_id::text, checked_in_at FROM ticket WHERE id = $1`, ts[0]).Scan(&first, &at))
	require.Equal(t, sa["id"], first)
	require.True(t, t0.Equal(at))
	var sr string
	var conflict bool
	require.NoError(t, e.pool.QueryRow(bg, `SELECT server_result, conflict FROM checkin_scan WHERE id = $1`, sb["id"]).Scan(&sr, &conflict))
	require.Equal(t, "DUPLICATE", sr)
	require.True(t, conflict)
	require.Equal(t, 1, e.outboxCount(t, "ticket.checked_in"))
	require.Equal(t, 1, e.outboxCount(t, "checkin.duplicate_detected"))
	var payload []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM outbox WHERE type = 'checkin.duplicate_detected'`).Scan(&payload))
	var ev eventsv1.CheckinDuplicateDetected
	require.NoError(t, protojson.Unmarshal(payload, &ev))
	require.Equal(t, []string{sa["id"].(string), sb["id"].(string)}, ev.ScanIds)
	require.Equal(t, []string{ga, gb}, ev.GateIds)
	require.Equal(t, ts[0], ev.TicketId)

	// tie on scanned_at: the lower scan id wins, whatever the upload order
	t1 := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	ids := []string{uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()}
	sort.Strings(ids)
	lo, hi := scan(ts[1], t1), scan(ts[1], t1)
	lo["id"], hi["id"] = ids[0], ids[1]
	results(t, e.upload(t, da, hi))
	results(t, e.upload(t, db, lo))
	require.NoError(t, e.pool.QueryRow(bg, `SELECT first_scan_id::text FROM ticket WHERE id = $1`, ts[1]).Scan(&first))
	require.Equal(t, ids[0], first)
	require.NoError(t, e.pool.QueryRow(bg, `SELECT server_result, conflict FROM checkin_scan WHERE id = $1`, ids[1]).Scan(&sr, &conflict))
	require.Equal(t, "DUPLICATE", sr)
	require.True(t, conflict)
	require.Equal(t, 2, e.outboxCount(t, "checkin.duplicate_detected"))

	// the anomalies list both duplicates
	r := e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/anomalies", nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	kinds := map[string]int{}
	for _, a := range r.body["anomalies"].([]any) {
		kinds[a.(map[string]any)["kind"].(string)]++
	}
	require.Equal(t, map[string]int{"DUPLICATE": 2}, kinds)
}

func TestScanOfVoidTicketIsAnomaly(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	tk := e.ticketsOf(t, o)[0]
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	e.void(t, o)
	s := scan(tk, time.Now())
	res := results(t, e.upload(t, d, s))
	require.Equal(t, "VOID", res[s["id"].(string)]["serverResult"])
	var status string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM ticket WHERE id = $1`, tk).Scan(&status))
	require.Equal(t, "VOID", status)
	require.Equal(t, 0, e.outboxCount(t, "ticket.checked_in"))
	unknown := scan(uuid.NewString(), time.Now())
	res = results(t, e.upload(t, d, unknown))
	require.Equal(t, "UNKNOWN_TICKET", res[unknown["id"].(string)]["serverResult"])

	r := e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/anomalies", nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	list := r.body["anomalies"].([]any)
	require.Len(t, list, 2, r.raw)
	a := list[0].(map[string]any)
	kinds := []string{list[0].(map[string]any)["kind"].(string), list[1].(map[string]any)["kind"].(string)}
	sort.Strings(kinds)
	require.Equal(t, []string{"UNKNOWN_TICKET", "VOID"}, kinds)
	require.Contains(t, a, "gateName")
	r = e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/anomalies?kind=VOID", nil)
	require.Len(t, r.body["anomalies"], 1)
	require.Equal(t, tk, r.body["anomalies"].([]any)[0].(map[string]any)["ticketId"])
}

func TestRevokedDeviceScansQuarantined(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	tk := e.ticketsOf(t, o)[0]
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	r := e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+d.id+"/revoke", map[string]any{"reason": "lost"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	r = e.upload(t, d, scan(tk, time.Now()))
	require.Equal(t, http.StatusUnauthorized, r.code)
	require.Equal(t, "DEVICE_REVOKED", r.errCode())
	var n int
	var reason string
	var body []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) OVER (), reason, body FROM checkin_scan_rejected WHERE device_id = $1`, d.id).
		Scan(&n, &reason, &body))
	require.Equal(t, 1, n)
	require.Equal(t, "DEVICE_REVOKED", reason)
	require.Contains(t, string(body), tk)
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan`).Scan(&n))
	require.Zero(t, n)
	var status string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM ticket WHERE id = $1`, tk).Scan(&status))
	require.Equal(t, "VALID", status)

	// a wrong signature is not quarantined (not the device)
	other, _ := newKey(t)
	b, _ := json.Marshal(map[string]any{"scans": []any{scan(tk, time.Now())}})
	r = e.signed(t, d, other, http.MethodPost, "/v1/checkin/scans", b, time.Now())
	require.Equal(t, "DEVICE_SIGNATURE_INVALID", r.errCode())
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan_rejected`).Scan(&n))
	require.Equal(t, 1, n)
}

// A revoked device deletes the scans it sent once it reads 401 DEVICE_REVOKED: that answer means "handed over".
// When the hand-over cannot be stored, the answer must be retryable (503), so the device keeps its scans.
func TestRevokedDeviceQuarantineFailureIsRetryable(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	tk := e.ticketsOf(t, o)[0]
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	r := e.staffDo(t, http.MethodPost, "/v1/admin/checkin/devices/"+d.id+"/revoke", map[string]any{"reason": "lost"})
	require.Equal(t, http.StatusOK, r.code, r.raw)
	// the quarantine write fails (a trigger stands in for a full disk, a lost connection …)
	owner, err := pgx.Connect(bg, e.base)
	require.NoError(t, err)
	defer owner.Close(bg)
	_, err = owner.Exec(bg, `CREATE FUNCTION ticketing.test_reject_fail() RETURNS trigger LANGUAGE plpgsql AS $$
	  BEGIN RAISE EXCEPTION 'quarantine unavailable'; END $$;
	  CREATE TRIGGER test_reject_fail BEFORE INSERT ON ticketing.checkin_scan_rejected FOR EACH ROW
	    EXECUTE FUNCTION ticketing.test_reject_fail()`)
	require.NoError(t, err)

	r = e.upload(t, d, scan(tk, time.Now()))
	require.Equal(t, http.StatusServiceUnavailable, r.code, r.raw)
	require.NotEqual(t, "DEVICE_REVOKED", r.errCode())
	require.Equal(t, "SERVICE_UNAVAILABLE", r.errCode())
	require.NotEmpty(t, r.hdr.Get("Retry-After"))
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan_rejected`).Scan(&n))
	require.Zero(t, n)

	// an upload with no scans has nothing to lose: 401 DEVICE_REVOKED as before
	r = e.upload(t, d)
	require.Equal(t, http.StatusUnauthorized, r.code, r.raw)
	require.Equal(t, "DEVICE_REVOKED", r.errCode())

	// once the store is back, the retry is quarantined and answered 401 DEVICE_REVOKED
	_, err = owner.Exec(bg, `DROP TRIGGER test_reject_fail ON ticketing.checkin_scan_rejected`)
	require.NoError(t, err)
	r = e.upload(t, d, scan(tk, time.Now()))
	require.Equal(t, http.StatusUnauthorized, r.code, r.raw)
	require.Equal(t, "DEVICE_REVOKED", r.errCode())
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM checkin_scan_rejected WHERE device_id = $1`, d.id).Scan(&n))
	require.Equal(t, 1, n)
}

func readCSV(t *testing.T, r resp) [][]string {
	t.Helper()
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.True(t, strings.HasPrefix(r.raw, "\uFEFF"), "UTF-8 BOM")
	require.Contains(t, r.hdr.Get("Content-Disposition"), "attachment")
	require.Contains(t, r.hdr.Get("Content-Type"), "text/csv")
	rows, err := csv.NewReader(bytes.NewReader([]byte(strings.TrimPrefix(r.raw, "\uFEFF")))).ReadAll()
	require.NoError(t, err)
	return rows
}

func TestAttendeesCSV(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	o1 := e.buyItems(t, show, time.Now().Add(time.Hour), item("=HYPERLINK(\"http://x\")", "+A", "@1", 2), item("Vé thường", "-GA", "", 1))
	o2 := e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1))
	e.void(t, o2)
	d, _ := e.gateDevice(t, show, "Cổng A", "A-01")
	results(t, e.upload(t, d, scan(e.ticketsOf(t, o1)[0], time.Now())))

	rows := readCSV(t, e.rawGet(t, "/v1/admin/shows/"+show+"/attendees.csv"))
	require.Equal(t, []string{"ticket_code", "order_code", "ticket_type", "zone", "seat", "status", "checked_in_at", "buyer_email"}, rows[0])
	require.Len(t, rows, 4)
	status := map[string]int{}
	var guarded bool
	for _, row := range rows[1:] {
		status[row[5]]++
		require.Equal(t, "DT26120001", row[1])
		require.Equal(t, "buyer@example.com", row[7])
		if row[5] == "CHECKED_IN" {
			require.Equal(t, `'=HYPERLINK("http://x")`, row[2])
			require.Equal(t, "'+A", row[3])
			require.Equal(t, "'@1", row[4])
			require.NotEmpty(t, row[6])
			guarded = true
		}
		if row[3] == "'-GA" {
			require.Equal(t, "VALID", row[5])
		}
	}
	require.True(t, guarded)
	require.Equal(t, map[string]int{"VALID": 1, "CHECKED_IN": 1, "VOID": 1}, status)

	// staff only
	r := e.do(t, http.MethodGet, "/v1/admin/shows/"+show+"/attendees.csv", nil, nil)
	require.Equal(t, http.StatusUnauthorized, r.code)
}

func (e *env) rawGet(t *testing.T, path string) resp {
	t.Helper()
	return e.do(t, http.MethodGet, path, nil, http.Header{"X-Dev-Staff": {e.staff}})
}

func TestStatsAndScansCSV(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	vip1, vip2, ga1, ga2 := item("Vé VIP", "A", "A-1", 2), item("Vé VIP", "A", "A-2", 2), item("Vé thường", "GA", "", 1),
		item("Vé thường", "GA", "", 1)
	vip2.TicketTypeId, ga2.TicketTypeId = vip1.TicketTypeId, ga1.TicketTypeId
	o := e.buyItems(t, show, time.Now().Add(time.Hour), vip1, vip2, ga1)
	ov := e.buyItems(t, show, time.Now().Add(time.Hour), ga2)
	e.void(t, ov)
	ts := e.ticketsOf(t, o)
	da, ga := e.gateDevice(t, show, "Cổng A", "A-01")
	db, gb := e.gateDevice(t, show, "Cổng B", "B-01")
	hb := e.heartbeat(t, da)
	require.Equal(t, http.StatusOK, hb.code, hb.raw)
	results(t, e.upload(t, da, scan(ts[0], time.Now().Add(-2*time.Minute)), scan(ts[1], time.Now().Add(-time.Minute))))
	results(t, e.upload(t, db, scan(ts[0], time.Now()))) // duplicate
	bad := scan(ts[2], time.Now())
	bad["deviceResult"] = "WRONG_GATE"
	results(t, e.upload(t, db, bad))

	r := e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/stats", nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	require.EqualValues(t, 3, r.body["valid"])
	require.EqualValues(t, 2, r.body["checkedIn"])
	gates := map[string]map[string]any{}
	for _, g := range r.body["byGate"].([]any) {
		m := g.(map[string]any)
		gates[m["gateId"].(string)] = m
	}
	require.EqualValues(t, 2, gates[ga]["checkedIn"])
	require.EqualValues(t, 2, gates[ga]["scans"])
	require.EqualValues(t, 0, gates[gb]["checkedIn"])
	require.EqualValues(t, 2, gates[gb]["scans"])
	types := map[string]map[string]any{}
	for _, x := range r.body["byTicketType"].([]any) {
		m := x.(map[string]any)
		types[m["ticketTypeName"].(string)] = m
	}
	require.EqualValues(t, 2, types["Vé VIP"]["valid"])
	require.EqualValues(t, 2, types["Vé VIP"]["checkedIn"])
	require.EqualValues(t, 1, types["Vé thường"]["valid"])
	require.EqualValues(t, 0, types["Vé thường"]["checkedIn"])
	spm := r.body["scansPerMinute15"].([]any)
	require.Len(t, spm, 15)
	var total float64
	for _, x := range spm {
		total += x.(map[string]any)["count"].(float64)
	}
	require.EqualValues(t, 4, total)
	require.Equal(t, map[string]any{"DUPLICATE": float64(1), "WRONG_GATE": float64(1)}, r.body["errors"])
	devs := map[string]map[string]any{}
	for _, x := range r.body["devices"].([]any) {
		m := x.(map[string]any)
		devs[m["label"].(string)] = m
	}
	require.Equal(t, true, devs["A-01"]["online"])
	require.EqualValues(t, 81, devs["A-01"]["battery"])
	require.EqualValues(t, 2, devs["A-01"]["pendingScans"])
	require.Equal(t, "1.0.1", devs["A-01"]["appVersion"])
	require.Equal(t, "Cổng A", devs["A-01"]["gate"].(map[string]any)["name"])

	rows := readCSV(t, e.rawGet(t, "/v1/admin/shows/"+show+"/checkin/scans.csv"))
	require.Equal(t, "scan_id", rows[0][0])
	require.Len(t, rows, 5)

	r = e.do(t, http.MethodGet, "/v1/admin/shows/"+show+"/checkin/stats", nil, nil)
	require.Equal(t, http.StatusUnauthorized, r.code)
}

// A WRONG_SHOW scan keeps its row in the show's anomalies and scans.csv, but never shows the other show's
// ticket (code, type, zone, seat) to this show's staff.
func TestWrongShowScanHidesOtherShowsTicket(t *testing.T) {
	e := start(t)
	showA, showB := uuid.NewString(), uuid.NewString()
	o := e.buyItems(t, showA, time.Now().Add(time.Hour), item("Vé bí mật", "SECRET", "S-9", 1))
	tk := e.ticketsOf(t, o)[0]
	d, _ := e.gateDevice(t, showB, "Cổng B", "B-01")
	s := scan(tk, time.Now())
	res := results(t, e.upload(t, d, s))
	require.Equal(t, "WRONG_SHOW", res[s["id"].(string)]["serverResult"])

	r := e.staffDo(t, http.MethodGet, "/v1/admin/shows/"+showB+"/checkin/anomalies", nil)
	require.Equal(t, http.StatusOK, r.code, r.raw)
	list := r.body["anomalies"].([]any)
	require.Len(t, list, 1, r.raw)
	require.NotContains(t, r.raw, "Vé bí mật")
	require.NotContains(t, r.raw, "S-9")

	raw := e.rawGet(t, "/v1/admin/shows/"+showB+"/checkin/scans.csv")
	rows := readCSV(t, raw)
	require.Len(t, rows, 2)
	require.Equal(t, "WRONG_SHOW", rows[1][13])
	require.NotContains(t, raw.raw, "Vé bí mật")
	require.NotContains(t, raw.raw, "S-9")
	require.Empty(t, rows[1][6]) // ticket_code
}

// brokenWriter is a client that went away: every Write fails.
type brokenWriter struct {
	hdr    http.Header
	writes int
}

func (b *brokenWriter) Header() http.Header       { return b.hdr }
func (b *brokenWriter) WriteHeader(int)           {}
func (b *brokenWriter) Write([]byte) (int, error) { b.writes++; return 0, errors.New("broken pipe") }

func TestCSVStopsWhenClientIsGone(t *testing.T) {
	e := start(t)
	show := uuid.NewString()
	e.buyItems(t, show, time.Now().Add(time.Hour), item("Vé thường", "GA", "", 1), item("Vé thường", "GA", "", 1))
	for _, path := range []string{"/attendees.csv", "/checkin/scans.csv"} {
		w := &brokenWriter{hdr: http.Header{}}
		req := httptest.NewRequest(http.MethodGet, "/v1/admin/shows/"+show+path, nil)
		req.Header.Set("X-Dev-Staff", e.staff)
		e.h.ServeHTTP(w, req)
		require.Equal(t, 1, w.writes, path) // the BOM failed: nothing else was attempted
	}
	// the request is cancelled after the first write (the BOM): the row loop must see it and stop, so no row is flushed
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	cw := &cancelOnWrite{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/shows/"+show+"/attendees.csv", nil).WithContext(ctx)
	req.Header.Set("X-Dev-Staff", e.staff)
	e.h.ServeHTTP(cw, req)
	require.NotContains(t, cw.Body.String(), "Vé thường")
}

// cancelOnWrite cancels the request context on the first Write: the client left after the BOM.
type cancelOnWrite struct {
	*httptest.ResponseRecorder
	cancel func()
}

func (c *cancelOnWrite) Write(b []byte) (int, error) {
	n, err := c.ResponseRecorder.Write(b)
	c.cancel()
	return n, err
}
