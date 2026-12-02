package checkin

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Live check-in dashboard (spec 03 §5), polled by the backoffice every 5 s (SSE and Redis counters are
// deferred): counted from ticket and checkin_scan, so it covers uploaded scans only — an offline device shows
// its pendingScans instead.

// onlineWithin: a device seen (any signed request, heartbeat every 30 s) within this is online.
const onlineWithin = 60 * time.Second

type gateStat struct {
	GateID    string `json:"gateId"`
	Name      string `json:"name"`
	CheckedIn int    `json:"checkedIn"` // tickets whose winning scan is at this gate
	Scans     int    `json:"scans"`     // uploaded scans at this gate, any result
}

type typeStat struct {
	TicketTypeID   *string `json:"ticketTypeId"`
	TicketTypeName *string `json:"ticketTypeName"`
	Valid          int     `json:"valid"`
	CheckedIn      int     `json:"checkedIn"`
}

type minuteStat struct {
	Minute time.Time      `json:"minute"`
	Count  int            `json:"count"`
	ByGate map[string]int `json:"byGate"`
}

type deviceStat struct {
	ID           string          `json:"id"`
	Label        string          `json:"label"`
	Status       string          `json:"status"`
	Gate         *map[string]any `json:"gate"`
	LastSeenAt   *time.Time      `json:"lastSeenAt"`
	PendingScans *int32          `json:"pendingScans"`
	Battery      *int16          `json:"battery"`
	AppVersion   *string         `json:"appVersion"`
	Online       bool            `json:"online"`
}

type stats struct {
	Valid            int            `json:"valid"`     // VALID + CHECKED_IN tickets
	CheckedIn        int            `json:"checkedIn"` // CHECKED_IN tickets
	ByGate           []gateStat     `json:"byGate"`
	ByTicketType     []typeStat     `json:"byTicketType"`
	ScansPerMinute15 []minuteStat   `json:"scansPerMinute15"` // the last 15 minutes by scannedAt, oldest first
	Errors           map[string]int `json:"errors"`           // uploaded scans by server result other than OK
	Devices          []deviceStat   `json:"devices"`          // ACTIVE devices (not expired)
	ServerTime       time.Time      `json:"serverTime"`
}

func collect[T any](rows pgx.Rows, err error, f func(pgx.CollectableRow) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, f)
	if out == nil {
		out = []T{}
	}
	return out, err
}

func (m *Module) stats(ctx context.Context, show uuid.UUID) (stats, error) {
	st := stats{Errors: map[string]int{}, ServerTime: time.Now().UTC()}
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return st, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('VALID', 'CHECKED_IN')), count(*) FILTER (WHERE status = 'CHECKED_IN')
	  FROM ticket WHERE show_id = $1`, show).Scan(&st.Valid, &st.CheckedIn); err != nil {
		return st, err
	}
	rows, err := tx.Query(ctx, `SELECT g.id::text, g.name,
	    (SELECT count(*) FROM ticket t JOIN checkin_scan s ON s.id = t.first_scan_id
	      WHERE t.show_id = $1 AND t.status = 'CHECKED_IN' AND s.gate_id = g.id),
	    (SELECT count(*) FROM checkin_scan s WHERE s.show_id = $1 AND s.gate_id = g.id)
	  FROM checkin_gate g WHERE g.show_id = $1 ORDER BY lower(g.name)`, show)
	if st.ByGate, err = collect(rows, err, func(r pgx.CollectableRow) (gateStat, error) {
		var g gateStat
		return g, r.Scan(&g.GateID, &g.Name, &g.CheckedIn, &g.Scans)
	}); err != nil {
		return st, err
	}
	rows, err = tx.Query(ctx, `SELECT ticket_type_id::text, max(ticket_type_name),
	    count(*) FILTER (WHERE status IN ('VALID', 'CHECKED_IN')), count(*) FILTER (WHERE status = 'CHECKED_IN')
	  FROM ticket WHERE show_id = $1 GROUP BY ticket_type_id ORDER BY 2, 1`, show)
	if st.ByTicketType, err = collect(rows, err, func(r pgx.CollectableRow) (typeStat, error) {
		var x typeStat
		return x, r.Scan(&x.TicketTypeID, &x.TicketTypeName, &x.Valid, &x.CheckedIn)
	}); err != nil {
		return st, err
	}
	end := st.ServerTime.Truncate(time.Minute)
	from := end.Add(-14 * time.Minute)
	st.ScansPerMinute15 = make([]minuteStat, 15)
	for i := range st.ScansPerMinute15 {
		st.ScansPerMinute15[i] = minuteStat{Minute: from.Add(time.Duration(i) * time.Minute), ByGate: map[string]int{}}
	}
	type bucket struct {
		minute time.Time
		gate   *string
		n      int
	}
	rows, err = tx.Query(ctx, `SELECT date_trunc('minute', scanned_at), gate_id::text, count(*) FROM checkin_scan
	  WHERE show_id = $1 AND scanned_at >= $2 AND scanned_at < $3 GROUP BY 1, 2`, show, from, end.Add(time.Minute))
	buckets, err := collect(rows, err, func(r pgx.CollectableRow) (bucket, error) {
		var b bucket
		return b, r.Scan(&b.minute, &b.gate, &b.n)
	})
	if err != nil {
		return st, err
	}
	for _, b := range buckets {
		i := int(b.minute.Sub(from) / time.Minute)
		if i < 0 || i >= 15 {
			continue
		}
		st.ScansPerMinute15[i].Count += b.n
		if b.gate != nil {
			st.ScansPerMinute15[i].ByGate[*b.gate] += b.n
		}
	}
	type errCount struct {
		result string
		n      int
	}
	rows, err = tx.Query(ctx, `SELECT server_result, count(*) FROM checkin_scan WHERE show_id = $1 AND server_result <> 'OK'
	  GROUP BY 1`, show)
	errs, err := collect(rows, err, func(r pgx.CollectableRow) (errCount, error) {
		var e errCount
		return e, r.Scan(&e.result, &e.n)
	})
	if err != nil {
		return st, err
	}
	for _, e := range errs {
		st.Errors[e.result] = e.n
	}
	rows, err = tx.Query(ctx, `SELECT d.id::text, d.label, d.status, d.gate_id::text, g.name, d.last_seen_at, d.pending_scan_count,
	    d.battery_level, d.app_version
	  FROM checkin_device d LEFT JOIN checkin_gate g ON g.id = d.gate_id
	  WHERE d.show_id = $1 AND d.status = 'ACTIVE' AND d.expires_at > now() ORDER BY d.label, d.id`, show)
	if st.Devices, err = collect(rows, err, func(r pgx.CollectableRow) (deviceStat, error) {
		var (
			d        deviceStat
			gid, gnm *string
		)
		err := r.Scan(&d.ID, &d.Label, &d.Status, &gid, &gnm, &d.LastSeenAt, &d.PendingScans, &d.Battery, &d.AppVersion)
		if gid != nil {
			d.Gate = &map[string]any{"id": *gid, "name": gnm}
		}
		d.LastSeenAt = utc(d.LastSeenAt)
		d.Online = d.LastSeenAt != nil && st.ServerTime.Sub(*d.LastSeenAt) < onlineWithin
		return d, err
	}); err != nil {
		return st, err
	}
	return st, tx.Commit(ctx)
}

// Anomaly kinds: DUPLICATE (a scan the device let in that lost first-scan-wins), and a scan the device let in
// for a VOID, unknown, other-show or superseded ticket.
type anomaly struct {
	Kind              string     `json:"kind"`
	ScanID            string     `json:"scanId"`
	TicketID          *string    `json:"ticketId"`
	TicketCode        *string    `json:"ticketCode"`
	TicketTypeName    *string    `json:"ticketTypeName"`
	ZoneCode          *string    `json:"zoneCode"`
	SeatLabel         *string    `json:"seatLabel"`
	GateName          *string    `json:"gateName"`
	DeviceLabel       *string    `json:"deviceLabel"`
	OperatorLabel     *string    `json:"operatorLabel"`
	ScannedAt         time.Time  `json:"scannedAt"`
	ReceivedAt        time.Time  `json:"receivedAt"`
	WasOffline        bool       `json:"wasOffline"`
	DeviceResult      string     `json:"deviceResult"`
	ServerResult      string     `json:"serverResult"`
	CheckedInAt       *time.Time `json:"checkedInAt"`
	CheckedInGateName *string    `json:"checkedInGateName"`
}

var anomalyKinds = map[string]bool{"DUPLICATE": true, "VOID": true, "UNKNOWN_TICKET": true, "WRONG_SHOW": true, "STALE_VERSION": true}

const maxAnomalies = 1000

// anomalies lists the latest maxAnomalies anomalies of show (kind "" = all), newest first.
func (m *Module) anomalies(ctx context.Context, show uuid.UUID, kind string) ([]anomaly, error) {
	rows, err := m.pool.Query(ctx, `SELECT k.kind, s.id::text, s.ticket_id::text, t.code, t.ticket_type_name, t.zone_code, t.seat_label,
	    g.name, d.label, s.operator_label, s.scanned_at, s.received_at, s.was_offline, s.device_result, s.server_result,
	    t.checked_in_at, fg.name
	  FROM checkin_scan s
	  CROSS JOIN LATERAL (SELECT CASE WHEN s.conflict THEN 'DUPLICATE' ELSE s.server_result END AS kind) k
	  LEFT JOIN ticket t ON t.id = s.ticket_id AND t.show_id = s.show_id
	  LEFT JOIN checkin_gate g ON g.id = s.gate_id
	  LEFT JOIN checkin_device d ON d.id = s.device_id
	  LEFT JOIN checkin_scan fs ON fs.id = t.first_scan_id
	  LEFT JOIN checkin_gate fg ON fg.id = fs.gate_id
	  WHERE s.show_id = $1
	    AND (s.conflict OR (s.device_result = 'OK' AND s.server_result IN ('VOID', 'UNKNOWN_TICKET', 'WRONG_SHOW', 'STALE_VERSION')))
	    AND ($2 = '' OR k.kind = $2)
	  ORDER BY s.scanned_at DESC, s.id DESC LIMIT $3`, show, kind, maxAnomalies)
	return collect(rows, err, func(r pgx.CollectableRow) (anomaly, error) {
		var a anomaly
		err := r.Scan(&a.Kind, &a.ScanID, &a.TicketID, &a.TicketCode, &a.TicketTypeName, &a.ZoneCode, &a.SeatLabel, &a.GateName,
			&a.DeviceLabel, &a.OperatorLabel, &a.ScannedAt, &a.ReceivedAt, &a.WasOffline, &a.DeviceResult, &a.ServerResult,
			&a.CheckedInAt, &a.CheckedInGateName)
		a.ScannedAt, a.ReceivedAt, a.CheckedInAt = a.ScannedAt.UTC(), a.ReceivedAt.UTC(), utc(a.CheckedInAt)
		return a, err
	})
}
