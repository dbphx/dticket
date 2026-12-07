package checkin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/outbox"
)

// Scan upload (spec 03 §4.4, §4.6): POST /v1/checkin/scans {scans:[…]} (1 to MaxBatch), idempotent by the
// device-generated scan id (UUIDv7). Each scan is processed in its own transaction, in the batch's order.
//
// A scan the device accepted (deviceResult OK) of a known ticket of the device's show is decided under the
// lock order of ticketing: the order_state row (FOR UPDATE), then the ticket (FOR UPDATE), then checkin_scan:
//   - VALID → CHECKED_IN, checked_in_at = scannedAt, first_scan_id = the scan, new change_seq; ticket.checked_in.
//   - CHECKED_IN → first-scan-wins by (scannedAt, scan id): the earlier scan takes checked_in_at / first_scan_id
//     (new change_seq), the other is DUPLICATE with conflict = true; one checkin.duplicate_detected.
//   - VOID → VOID (listed as an anomaly); QR version below the ticket's → STALE_VERSION.
//
// Unknown ticket → UNKNOWN_TICKET; a ticket of another show → WRONG_SHOW. Any other device result is recorded
// as the server result (the device showed an error; nothing to decide). A scan the server cannot read goes to
// checkin_scan_rejected with serverResult REJECTED; so does the whole body of an upload from a revoked or
// expired device that signs correctly, answered 401 DEVICE_REVOKED.

// MaxBatch is the most scans one upload carries.
const MaxBatch = 200

// Outbox types written by a scan (topic dticket.ticketing.ticket.v1, key orderId).
const (
	TypeCheckedIn         = "ticket.checked_in"
	TypeDuplicateDetected = "checkin.duplicate_detected"
)

// Scan results (checkin_scan.device_result / server_result). REJECTED is only an upload answer.
var deviceResults = map[string]bool{
	"OK": true, "DUPLICATE": true, "INVALID_SIGNATURE": true, "MALFORMED": true, "UNKNOWN_TICKET": true, "VOID": true,
	"TRANSFERRED": true, "STALE_VERSION": true, "KEY_REVOKED": true, "WRONG_SHOW": true, "WRONG_GATE": true,
}

const (
	maxOperatorLabel = 40
	// accepted scannedAt: up to scanFuture ahead of the server, up to scanPast behind
	scanFuture = 10 * time.Minute
	scanPast   = 7 * 24 * time.Hour
)

// scanIn is one scan of an upload.
type scanIn struct {
	ID            string  `json:"id"`
	TicketID      *string `json:"ticketId"`
	TicketVersion *int    `json:"ticketVersion"`
	RawHash       *string `json:"rawHash"` // hex SHA-256 of the scanned text
	Method        string  `json:"method"`  // QR | MANUAL_CODE
	Direction     string  `json:"direction"`
	DeviceResult  string  `json:"deviceResult"`
	ScannedAt     string  `json:"scannedAt"` // RFC 3339, the device clock corrected by its server offset
	ClockOffsetMs *int64  `json:"clockOffsetMs"`
	WasOffline    bool    `json:"wasOffline"`
	OperatorLabel *string `json:"operatorLabel"`
	GateID        *string `json:"gateId"` // the gate at scan time; default the device's gate now
}

// scan is a checked scanIn.
type scan struct {
	id            uuid.UUID
	ticket        *uuid.UUID
	ticketVersion *int16
	rawHash       []byte
	method        string
	deviceResult  string
	scannedAt     time.Time
	clockOffset   *int32
	wasOffline    bool
	operator      *string
	gate          *uuid.UUID
}

// ScanResult is the answer for one scan.
type ScanResult struct {
	ID           string `json:"id"`
	ServerResult string `json:"serverResult"`
	Conflict     bool   `json:"conflict"`
	Reason       string `json:"reason,omitempty"`
}

// check validates in; the error is the quarantine reason.
func (in scanIn) check(now time.Time) (scan, string) {
	var s scan
	id, err := uuid.Parse(in.ID)
	if err != nil || id.Version() != 7 {
		return s, "id must be a UUIDv7"
	}
	s.id = id
	if !deviceResults[in.DeviceResult] {
		return s, "deviceResult unknown"
	}
	s.deviceResult = in.DeviceResult
	if in.Method != "QR" && in.Method != "MANUAL_CODE" {
		return s, "method must be QR or MANUAL_CODE"
	}
	s.method = in.Method
	if in.Direction != "" && in.Direction != "IN" {
		return s, "direction must be IN"
	}
	at, err := time.Parse(time.RFC3339Nano, in.ScannedAt)
	if err != nil || at.After(now.Add(scanFuture)) || at.Before(now.Add(-scanPast)) {
		return s, "scannedAt must be RFC 3339 within the accepted window"
	}
	s.scannedAt = at.UTC().Truncate(time.Microsecond)
	if in.TicketID != nil && *in.TicketID != "" {
		t, err := uuid.Parse(*in.TicketID)
		if err != nil {
			return s, "ticketId must be a uuid"
		}
		s.ticket = &t
	}
	if s.deviceResult == "OK" && s.ticket == nil {
		return s, "an OK scan needs its ticketId"
	}
	if in.TicketVersion != nil {
		if *in.TicketVersion < 0 || *in.TicketVersion > 255 {
			return s, "ticketVersion 0 to 255"
		}
		v := int16(*in.TicketVersion)
		s.ticketVersion = &v
	}
	if in.RawHash != nil && *in.RawHash != "" {
		h, err := hex.DecodeString(*in.RawHash)
		if err != nil || len(h) != 32 {
			return s, "rawHash must be a hex SHA-256"
		}
		s.rawHash = h
	}
	if in.ClockOffsetMs != nil {
		if *in.ClockOffsetMs < -1<<31 || *in.ClockOffsetMs > 1<<31-1 {
			return s, "clockOffsetMs out of range"
		}
		o := int32(*in.ClockOffsetMs)
		s.clockOffset = &o
	}
	s.wasOffline = in.WasOffline
	if in.OperatorLabel != nil {
		op := strings.TrimSpace(*in.OperatorLabel)
		if utf8.RuneCountInString(op) > maxOperatorLabel {
			return s, "operatorLabel at most 40 characters"
		}
		if op != "" {
			s.operator = &op
		}
	}
	if in.GateID != nil && *in.GateID != "" {
		g, err := uuid.Parse(*in.GateID)
		if err != nil {
			return s, "gateId must be a uuid"
		}
		s.gate = &g
	}
	return s, ""
}

// scans: POST /v1/checkin/scans. Authenticated here rather than by Middleware, so that the upload of a
// revoked / expired device (that still signs correctly) is quarantined before its 401.
//
// The device deletes the scans it sent when it reads 401 DEVICE_REVOKED (they are handed over), so that answer
// is given only once the quarantine row is stored. When it cannot be, and the upload carries scans, the answer is
// 503 SERVICE_UNAVAILABLE + Retry-After: the device keeps its scans and sends them again. An upload with no scans
// has nothing to lose: it gets 401 DEVICE_REVOKED either way.
func (m *Module) scans(w http.ResponseWriter, r *http.Request) {
	d, err := m.auth.Authenticate(r)
	if errors.Is(err, ErrRevoked) {
		body, _ := io.ReadAll(r.Body) // restored by Authenticate, ≤ maxSignedBody
		if qerr := m.quarantine(r.Context(), &d.ID, body, "DEVICE_REVOKED"); qerr != nil {
			m.log.Error("checkin: revoked device upload not quarantined", "device", d.ID.String(), "err", qerr.Error())
			if carriesScans(body) {
				w.Header().Set("Retry-After", "5")
				api.RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
				return
			}
		}
	}
	if err != nil {
		renderAuthErr(w, m.log, err)
		return
	}
	var in struct {
		Scans []json.RawMessage `json:"scans"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &in); err != nil {
		m.render(w, r, invalid(map[string]any{"body": "not valid JSON for this request"}))
		return
	}
	if len(in.Scans) == 0 || len(in.Scans) > MaxBatch {
		m.render(w, r, invalid(map[string]any{"scans": "1 to 200 scans"}))
		return
	}
	now := time.Now()
	out := make([]ScanResult, 0, len(in.Scans))
	for _, raw := range in.Scans {
		var si scanIn
		reason := ""
		if err := json.Unmarshal(raw, &si); err != nil {
			reason = "not a scan object"
		}
		var s scan
		if reason == "" {
			s, reason = si.check(now)
		}
		if reason != "" {
			if err := m.quarantine(r.Context(), &d.ID, raw, "INVALID: "+reason); err != nil {
				m.render(w, r, err)
				return
			}
			out = append(out, ScanResult{ID: si.ID, ServerResult: "REJECTED", Reason: reason})
			continue
		}
		res, err := m.processScan(r.Context(), d, s)
		if err != nil {
			m.render(w, r, err)
			return
		}
		out = append(out, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

// carriesScans: body may hold scans (anything but an empty body or a JSON object whose scans list is empty or
// absent). What cannot be read counts as scans: losing it is the worse mistake.
func carriesScans(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	var in struct {
		Scans []json.RawMessage `json:"scans"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return true
	}
	return len(in.Scans) > 0
}

// quarantine keeps body in checkin_scan_rejected (as JSON when it is, else as {"base64": …}).
func (m *Module) quarantine(ctx context.Context, device *uuid.UUID, body []byte, reason string) error {
	if !json.Valid(body) {
		b, _ := json.Marshal(map[string]string{"base64": base64.StdEncoding.EncodeToString(body)})
		body = b
	}
	_, err := m.pool.Exec(ctx, `INSERT INTO checkin_scan_rejected (id, device_id, body, reason) VALUES ($1, $2, $3, $4)`,
		uuid.Must(uuid.NewV7()), device, json.RawMessage(body), reason)
	return err
}

// lockOrderState takes the order_state row of order FOR UPDATE: the first lock of ticketing's order
// (order_state → ticket ↑ id → checkin_scan), so a scan serializes with the issue and void of its order and
// its outbox rows (key orderId) are in commit order with theirs.
func lockOrderState(ctx context.Context, tx pgx.Tx, order uuid.UUID) error {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM order_state WHERE order_id = $1 FOR UPDATE`, order).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // an issued ticket always has its order state; nothing to serialize with otherwise
	}
	return err
}

// stored is the answer for a scan id already recorded (an upload retried): its current server result.
func stored(ctx context.Context, tx pgx.Tx, s scan, d Device) (ScanResult, bool, error) {
	var dev uuid.UUID
	res := ScanResult{ID: s.id.String()}
	err := tx.QueryRow(ctx, `SELECT device_id, server_result, conflict FROM checkin_scan WHERE id = $1`, s.id).
		Scan(&dev, &res.ServerResult, &res.Conflict)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, false, nil
	}
	if err != nil {
		return res, false, err
	}
	if dev != d.ID { // a UUIDv7 another device used: not this scan
		return ScanResult{ID: s.id.String(), ServerResult: "REJECTED", Reason: "scan id taken"}, true, nil
	}
	return res, true, nil
}

func insertScan(ctx context.Context, tx pgx.Tx, s scan, d Device, gate *uuid.UUID, server string, conflict bool) error {
	_, err := tx.Exec(ctx, `INSERT INTO checkin_scan (id, show_id, gate_id, device_id, operator_label, ticket_id, ticket_version,
	    raw_hash, method, direction, device_result, server_result, scanned_at, clock_offset_ms, was_offline, conflict)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'IN', $10, $11, $12, $13, $14, $15)`,
		s.id, d.ShowID, gate, d.ID, s.operator, s.ticket, s.ticketVersion, s.rawHash, s.method, s.deviceResult, server,
		s.scannedAt, s.clockOffset, s.wasOffline, conflict)
	return err
}

type checkedInPayload struct {
	TicketID  string `json:"ticketId"`
	OrderID   string `json:"orderId"`
	ShowID    string `json:"showId"`
	GateID    string `json:"gateId,omitempty"`
	ScannedAt string `json:"scannedAt"`
	ScanID    string `json:"scanId"`
	DeviceID  string `json:"deviceId"`
}

type duplicatePayload struct {
	TicketID string   `json:"ticketId"`
	OrderID  string   `json:"orderId"`
	ShowID   string   `json:"showId"`
	ScanIDs  []string `json:"scanIds"`
	GateIDs  []string `json:"gateIds"`
}

func idString(u *uuid.UUID) string {
	if u == nil {
		return ""
	}
	return u.String()
}

// processScan records s and decides its server result, in one transaction.
func (m *Module) processScan(ctx context.Context, d Device, s scan) (ScanResult, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, err := m.decideScan(ctx, tx, d, s)
	if err != nil {
		return res, err
	}
	return res, tx.Commit(ctx)
}

func (m *Module) decideScan(ctx context.Context, tx pgx.Tx, d Device, s scan) (ScanResult, error) {
	if res, ok, err := stored(ctx, tx, s, d); err != nil || ok {
		return res, err
	}
	gate := s.gate
	if gate != nil {
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM checkin_gate WHERE id = $1 AND show_id = $2`, *gate, d.ShowID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			gate = nil
		} else if err != nil {
			return ScanResult{}, err
		}
	}
	if gate == nil && d.GateID != uuid.Nil {
		g := d.GateID
		gate = &g
	}
	res := ScanResult{ID: s.id.String(), ServerResult: s.deviceResult}
	if s.deviceResult != "OK" {
		return res, insertScan(ctx, tx, s, d, gate, res.ServerResult, false)
	}
	var order, show uuid.UUID
	err := tx.QueryRow(ctx, `SELECT order_id, show_id FROM ticket WHERE id = $1`, *s.ticket).Scan(&order, &show)
	if errors.Is(err, pgx.ErrNoRows) {
		res.ServerResult = "UNKNOWN_TICKET"
		return res, insertScan(ctx, tx, s, d, gate, res.ServerResult, false)
	}
	if err != nil {
		return res, err
	}
	if show != d.ShowID {
		res.ServerResult = "WRONG_SHOW"
		return res, insertScan(ctx, tx, s, d, gate, res.ServerResult, false)
	}
	if err := lockOrderState(ctx, tx, order); err != nil {
		return res, err
	}
	var (
		status      string
		version     int16
		checkedInAt *time.Time
		firstScan   *uuid.UUID
	)
	if err := tx.QueryRow(ctx, `SELECT status, version, checked_in_at, first_scan_id FROM ticket WHERE id = $1 FOR UPDATE`, *s.ticket).
		Scan(&status, &version, &checkedInAt, &firstScan); err != nil {
		return res, err
	}
	// the same scan uploaded concurrently: the other upload held the ticket and has committed
	if prev, ok, err := stored(ctx, tx, s, d); err != nil || ok {
		return prev, err
	}
	switch {
	case status == "VOID":
		res.ServerResult = "VOID"
		return res, insertScan(ctx, tx, s, d, gate, res.ServerResult, false)
	case s.ticketVersion != nil && *s.ticketVersion < version:
		res.ServerResult = "STALE_VERSION"
		return res, insertScan(ctx, tx, s, d, gate, res.ServerResult, false)
	case status == "VALID":
		if _, err := tx.Exec(ctx, `UPDATE ticket SET status = 'CHECKED_IN', checked_in_at = $2, first_scan_id = $3,
		    change_seq = nextval('ticket_change_seq') WHERE id = $1`, *s.ticket, s.scannedAt, s.id); err != nil {
			return res, err
		}
		if err := insertScan(ctx, tx, s, d, gate, "OK", false); err != nil {
			return res, err
		}
		return res, outbox.Add(ctx, tx, "tickets", order.String(), "ticket.checked_in", checkedInPayload{TicketID: s.ticket.String(),
			OrderID: order.String(), ShowID: show.String(), GateID: idString(gate), ScannedAt: s.scannedAt.Format(time.RFC3339Nano),
			ScanID: s.id.String(), DeviceID: d.ID.String()})
	}
	// CHECKED_IN: first-scan-wins by (scanned_at, scan id)
	var (
		firstGate *uuid.UUID
		firstAt   time.Time
	)
	if firstScan != nil {
		err := tx.QueryRow(ctx, `SELECT gate_id, scanned_at FROM checkin_scan WHERE id = $1 FOR UPDATE`, *firstScan).Scan(&firstGate, &firstAt)
		if errors.Is(err, pgx.ErrNoRows) {
			firstScan = nil
		} else if err != nil {
			return res, err
		}
	}
	dup := duplicatePayload{TicketID: s.ticket.String(), OrderID: order.String(), ShowID: show.String()}
	earlier := firstScan != nil && (s.scannedAt.Before(firstAt) || (s.scannedAt.Equal(firstAt) && s.id.String() < firstScan.String()))
	if earlier {
		if _, err := tx.Exec(ctx, `UPDATE ticket SET checked_in_at = $2, first_scan_id = $3, change_seq = nextval('ticket_change_seq')
		    WHERE id = $1`, *s.ticket, s.scannedAt, s.id); err != nil {
			return res, err
		}
		if _, err := tx.Exec(ctx, `UPDATE checkin_scan SET server_result = 'DUPLICATE', conflict = (device_result = 'OK') WHERE id = $1`,
			*firstScan); err != nil {
			return res, err
		}
		if err := insertScan(ctx, tx, s, d, gate, "OK", false); err != nil {
			return res, err
		}
		dup.ScanIDs, dup.GateIDs = []string{s.id.String(), firstScan.String()}, []string{idString(gate), idString(firstGate)}
	} else {
		res.ServerResult, res.Conflict = "DUPLICATE", true
		if err := insertScan(ctx, tx, s, d, gate, res.ServerResult, true); err != nil {
			return res, err
		}
		if firstScan == nil {
			return res, nil // checked in with no recorded scan: nothing to pair it with
		}
		dup.ScanIDs, dup.GateIDs = []string{firstScan.String(), s.id.String()}, []string{idString(firstGate), idString(gate)}
	}
	m.log.Warn("checkin: duplicate entry", "ticketId", s.ticket.String(), "scanIds", dup.ScanIDs, "gateIds", dup.GateIDs)
	return res, outbox.Add(ctx, tx, "tickets", order.String(), "checkin.duplicate_detected", dup)
}
