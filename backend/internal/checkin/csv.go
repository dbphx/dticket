package checkin

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CSV exports (spec 03 §5 "xuất CSV"): UTF-8 with a BOM (Excel reads Vietnamese right), served as an
// attachment, streamed row by row. Every text cell goes through csvCell (CSV / formula injection guard).
//
// attendees.csv: every ticket of the show, VOID ones included with their status. buyer_email comes from
// ticketing.order_snapshot, whose buyerEmail is stripped 30 days after issue (tickets.CleanupOrders): the
// column is then empty.

// vnTime is the time zone of the exported times (the operators' local time, offset written).
var vnTime = time.FixedZone("ICT", 7*3600)

// csvCell guards a text cell: one starting with = + - @ (or a tab / CR, which some spreadsheets strip first)
// is prefixed by ' so it is never read as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return csvCell(*p)
}

func csvTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.In(vnTime).Format(time.RFC3339)
}

// streamCSV writes header, then each row of rows (scan turns it into cells), as an attachment named name.
func (m *Module) streamCSV(w http.ResponseWriter, r *http.Request, name string, header []string, rows pgx.Rows, err error,
	scan func(pgx.Rows) ([]string, error)) error {
	if err != nil {
		return err
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	// a gone client (closed connection, cancelled request) ends the export: no more rows are read for nobody
	if _, err := w.Write([]byte("\uFEFF")); err != nil {
		return nil
	}
	cw := csv.NewWriter(w)
	_ = cw.Write(header)
	for rows.Next() {
		if r.Context().Err() != nil || cw.Error() != nil {
			m.log.Info("checkin: csv export stopped, client gone", "file", name)
			return nil
		}
		rec, err := scan(rows)
		if err != nil {
			m.log.Error("checkin: csv export cut short", "file", name, "err", err.Error())
			break
		}
		_ = cw.Write(rec)
	}
	if err := rows.Err(); err != nil && r.Context().Err() == nil {
		m.log.Error("checkin: csv export cut short", "file", name, "err", err.Error())
	}
	cw.Flush()
	return nil
}

var attendeesHeader = []string{"ticket_code", "order_code", "ticket_type", "zone", "seat", "status", "checked_in_at", "buyer_email"}

func (m *Module) attendeesCSV(w http.ResponseWriter, r *http.Request, show uuid.UUID) error {
	rows, err := m.pool.Query(r.Context(), `SELECT t.code, p.payload->>'orderCode', t.ticket_type_name, t.zone_code, t.seat_label,
	    t.status, t.checked_in_at, p.payload->>'buyerEmail'
	  FROM ticket t LEFT JOIN order_snapshot p ON p.order_id = t.order_id
	  WHERE t.show_id = $1 ORDER BY t.ticket_type_name, t.zone_code, t.seat_label, t.code`, show)
	return m.streamCSV(w, r, "attendees-"+show.String()+".csv", attendeesHeader, rows, err, func(rows pgx.Rows) ([]string, error) {
		var (
			code, status                  string
			order, typ, zone, seat, email *string
			at                            *time.Time
		)
		if err := rows.Scan(&code, &order, &typ, &zone, &seat, &status, &at, &email); err != nil {
			return nil, err
		}
		return []string{csvCell(code), str(order), str(typ), str(zone), str(seat), status, csvTime(at), str(email)}, nil
	})
}

var scansHeader = []string{"scan_id", "scanned_at", "received_at", "gate", "device", "operator", "ticket_code", "ticket_type", "zone",
	"seat", "method", "direction", "device_result", "server_result", "conflict", "was_offline", "clock_offset_ms"}

func (m *Module) scansCSV(w http.ResponseWriter, r *http.Request, show uuid.UUID) error {
	rows, err := m.pool.Query(r.Context(), `SELECT s.id::text, s.scanned_at, s.received_at, g.name, d.label, s.operator_label, t.code,
	    t.ticket_type_name, t.zone_code, t.seat_label, s.method, s.direction, s.device_result, s.server_result, s.conflict,
	    s.was_offline, s.clock_offset_ms
	  FROM checkin_scan s LEFT JOIN checkin_gate g ON g.id = s.gate_id LEFT JOIN checkin_device d ON d.id = s.device_id
	       LEFT JOIN ticket t ON t.id = s.ticket_id AND t.show_id = s.show_id
	  WHERE s.show_id = $1 ORDER BY s.scanned_at, s.id`, show)
	return m.streamCSV(w, r, "scans-"+show.String()+".csv", scansHeader, rows, err, func(rows pgx.Rows) ([]string, error) {
		var (
			id, method, dir, dr, sr              string
			at, recv                             time.Time
			gate, dev, op, code, typ, zone, seat *string
			conflict, offline                    bool
			offset                               *int32
		)
		if err := rows.Scan(&id, &at, &recv, &gate, &dev, &op, &code, &typ, &zone, &seat, &method, &dir, &dr, &sr, &conflict,
			&offline, &offset); err != nil {
			return nil, err
		}
		off := ""
		if offset != nil {
			off = strconv.Itoa(int(*offset)) // a number, not text: not guarded
		}
		return []string{id, csvTime(&at), csvTime(&recv), str(gate), str(dev), str(op), str(code), str(typ), str(zone), str(seat),
			method, dir, dr, sr, strconv.FormatBool(conflict), strconv.FormatBool(offline), off}, nil
	})
}
