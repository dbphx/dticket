package checkin

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/tickets"
)

// Device data (spec 03 §4.3, §4.4): bootstrap (every ticket of the show, any status), delta sync, and the
// online lookups. No PII leaves here: a ticket is its code, status, version, ticket type, zone, seat and its
// check-in (time, gate name, device label) — never the owner, the buyer's e-mail / name / phone or the order.
//
// The sync cursor (syncSeq, the `since` of /v1/checkin/sync) is opaque to the device: it is the xmin of the
// snapshot the server read with (a transaction id), not a change_seq. change_seq is taken at UPDATE time, not
// at commit, so `change_seq > since` could skip a transaction that took a lower seq and committed after a
// sync. Instead each ticket row carries change_xid, the id of the transaction that last changed its
// change_seq (trigger ticket_change_xid, migration ticketing/00006), and a sync returns the rows with
// change_xid >= since. A transaction below the previous cursor had ended when the previous sync read, so its
// rows were in that sync (or the bootstrap) already; any other is returned now. A row may come twice (its
// transaction was running at the previous read but visible to it, or a long transaction holds the xmin
// back): the ticket is its current state, so the device just overwrites it.

// TicketView is a ticket as a gate device holds it.
type TicketView struct {
	ID                   string     `json:"id"`
	Code                 string     `json:"code"`
	Status               string     `json:"status"`
	Version              int16      `json:"version"`
	TicketTypeID         *string    `json:"ticketTypeId"`
	TicketTypeNo         *int16     `json:"ticketTypeNo"`
	TicketTypeName       *string    `json:"ticketTypeName"`
	ZoneCode             *string    `json:"zoneCode"`
	SeatLabel            *string    `json:"seatLabel"`
	CheckedInAt          *time.Time `json:"checkedInAt"`
	CheckedInGateName    *string    `json:"checkedInGateName"`
	CheckedInDeviceLabel *string    `json:"checkedInDeviceLabel"`
}

const selectTicketView = `SELECT t.id::text, t.code, t.status, t.version, t.ticket_type_id::text, t.ticket_type_no, t.ticket_type_name,
       t.zone_code, t.seat_label, t.checked_in_at, g.name, d.label
  FROM ticket t LEFT JOIN checkin_scan s ON s.id = t.first_scan_id
       LEFT JOIN checkin_gate g ON g.id = s.gate_id LEFT JOIN checkin_device d ON d.id = s.device_id`

func scanTicketView(row pgx.Row) (TicketView, error) {
	var v TicketView
	err := row.Scan(&v.ID, &v.Code, &v.Status, &v.Version, &v.TicketTypeID, &v.TicketTypeNo, &v.TicketTypeName, &v.ZoneCode,
		&v.SeatLabel, &v.CheckedInAt, &v.CheckedInGateName, &v.CheckedInDeviceLabel)
	v.CheckedInAt = utc(v.CheckedInAt)
	return v, err
}

// KeyView is a ticket signing public key: publicKey is the raw 32-byte Ed25519 key, unpadded base64url.
type KeyView struct {
	Kid       int16  `json:"kid"`
	PublicKey string `json:"publicKey"`
	Status    string `json:"status"`
}

// deviceState is what bootstrap (since nil) and sync answer.
type deviceState struct {
	Show          *map[string]string `json:"show,omitempty"`
	Gate          *Gate              `json:"gate"`
	Gates         []Gate             `json:"gates"`
	Keys          []KeyView          `json:"keys"`
	Tickets       []TicketView       `json:"tickets"`
	DeviceRevoked *bool              `json:"deviceRevoked,omitempty"`
	SyncSeq       int64              `json:"syncSeq"`
	ServerTime    time.Time          `json:"serverTime"`
}

// state reads, in one REPEATABLE READ snapshot, the device's gate, the show's gates, the keys and the tickets
// (all of them, or those changed by a transaction >= *since), and the snapshot's xmin as the next cursor.
func (m *Module) state(ctx context.Context, d Device, since *int64) (deviceState, error) {
	var st deviceState
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return st, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// the first statement takes the transaction's snapshot: its xmin is the cursor
	if err := tx.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint`).Scan(&st.SyncSeq); err != nil {
		return st, err
	}
	gates, err := tx.Query(ctx, selectGate+` WHERE show_id = $1 ORDER BY lower(name)`, d.ShowID)
	if err != nil {
		return st, err
	}
	if st.Gates, err = pgx.CollectRows(gates, func(r pgx.CollectableRow) (Gate, error) { return scanGate(r) }); err != nil {
		return st, err
	}
	for i := range st.Gates {
		if st.Gates[i].ID == d.GateID.String() {
			g := st.Gates[i]
			st.Gate = &g
		}
	}
	if st.Gates == nil {
		st.Gates = []Gate{}
	}
	keys, err := tx.Query(ctx, `SELECT kid, public_key, status FROM ticket_signing_key ORDER BY kid`)
	if err != nil {
		return st, err
	}
	if st.Keys, err = pgx.CollectRows(keys, func(r pgx.CollectableRow) (KeyView, error) {
		var k KeyView
		var pub []byte
		err := r.Scan(&k.Kid, &pub, &k.Status)
		k.PublicKey = base64.RawURLEncoding.EncodeToString(pub)
		return k, err
	}); err != nil {
		return st, err
	}
	if st.Keys == nil {
		st.Keys = []KeyView{}
	}
	var rows pgx.Rows
	if since == nil {
		rows, err = tx.Query(ctx, selectTicketView+` WHERE t.show_id = $1 ORDER BY t.id`, d.ShowID)
	} else {
		rows, err = tx.Query(ctx, selectTicketView+` WHERE t.show_id = $1 AND t.change_xid >= $2::text::xid8 ORDER BY t.change_seq`,
			d.ShowID, strconv.FormatInt(*since, 10))
	}
	if err != nil {
		return st, err
	}
	if st.Tickets, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (TicketView, error) { return scanTicketView(r) }); err != nil {
		return st, err
	}
	if st.Tickets == nil {
		st.Tickets = []TicketView{}
	}
	if err := tx.Commit(ctx); err != nil {
		return st, err
	}
	st.ServerTime = time.Now().UTC()
	if _, err := m.pool.Exec(ctx, `UPDATE checkin_device SET last_sync_seq = $2 WHERE id = $1`, d.ID, st.SyncSeq); err != nil {
		m.log.Warn("checkin: last_sync_seq not updated", "device", d.ID.String(), "err", err.Error())
	}
	return st, nil
}

// bootstrap: GET /v1/checkin/bootstrap (gzip when accepted).
func (m *Module) bootstrap(w http.ResponseWriter, r *http.Request) {
	d, _ := DeviceFrom(r.Context())
	st, err := m.state(r.Context(), d, nil)
	if err != nil {
		m.render(w, r, err)
		return
	}
	st.Show = &map[string]string{"id": d.ShowID.String()}
	writeJSONGzip(w, r, st)
}

// sync: GET /v1/checkin/sync?since=<syncSeq of the last bootstrap / sync>. deviceRevoked is always false
// here: a revoked or expired device gets 401 DEVICE_REVOKED from DeviceAuth instead.
func (m *Module) sync(w http.ResponseWriter, r *http.Request) {
	d, _ := DeviceFrom(r.Context())
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil || since < 0 {
		m.render(w, r, invalid(map[string]any{"since": "the syncSeq of the last bootstrap or sync"}))
		return
	}
	st, err := m.state(r.Context(), d, &since)
	if err != nil {
		m.render(w, r, err)
		return
	}
	no := false
	st.DeviceRevoked = &no
	writeJSONGzip(w, r, st)
}

// ticketByID: GET /v1/checkin/tickets/{ticketId} — the quick online lookup of spec 03 §4.5 step 4 (a ticket
// of the device's show only; 404 otherwise).
func (m *Module) ticketByID(w http.ResponseWriter, r *http.Request) {
	d, _ := DeviceFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "ticketId"))
	if err != nil {
		m.render(w, r, errNotFound)
		return
	}
	m.oneTicket(w, r, selectTicketView+` WHERE t.id = $1 AND t.show_id = $2`, id, d.ShowID)
}

// lookup: GET /v1/checkin/lookup?code= — a short ticket code typed by staff (Crockford: case-insensitive,
// spaces and hyphens ignored, O → 0, I / L → 1), in the device's show.
func (m *Module) lookup(w http.ResponseWriter, r *http.Request) {
	d, _ := DeviceFrom(r.Context())
	q := r.URL.Query().Get("code")
	if strings.TrimSpace(q) == "" {
		m.render(w, r, invalid(map[string]any{"code": "required"}))
		return
	}
	code, ok := normalizeCode(q, tickets.CodeLen)
	if !ok {
		m.render(w, r, errNotFound)
		return
	}
	m.oneTicket(w, r, selectTicketView+` WHERE t.code = $1 AND t.show_id = $2`, code, d.ShowID)
}

func (m *Module) oneTicket(w http.ResponseWriter, r *http.Request, q string, args ...any) {
	v, err := scanTicketView(m.pool.QueryRow(r.Context(), q, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		m.render(w, r, errNotFound)
		return
	}
	if err != nil {
		m.render(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": v})
}

// normalizeCode reads a typed code the Crockford way; ok only when it is then n chars of tickets.Alphabet.
func normalizeCode(s string, n int) (string, bool) {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		switch c {
		case ' ', '-':
			continue
		case 'O':
			c = '0'
		case 'I', 'L':
			c = '1'
		}
		if !strings.ContainsRune(tickets.Alphabet, c) {
			return "", false
		}
		b.WriteRune(c)
	}
	if b.Len() != n {
		return "", false
	}
	return b.String(), true
}

// writeJSONGzip is writeJSON, gzip-compressed when the client accepts it (a bootstrap of 50 000 tickets is
// ~1 MB compressed).
func writeJSONGzip(w http.ResponseWriter, r *http.Request, v any) {
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptsGzip(r.Header.Get("Accept-Encoding")) {
		writeJSON(w, http.StatusOK, v)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(http.StatusOK)
	zw := gzip.NewWriter(w)
	_ = json.NewEncoder(zw).Encode(v)
	_ = zw.Close()
}

func acceptsGzip(h string) bool {
	for _, part := range strings.Split(h, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(params), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return err == nil && q > 0
		}
		return true
	}
	return false
}
