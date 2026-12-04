package eventlog

// GET /v1/admin/trace: the events of one identifier, in time order (spec "Reading it (staff)").
//
//	orderId | orderCode | txn | customerId | requestId | jti | deviceHash | ip   at least one; several are ANDed
//	id         a UUID whose kind is not known: events where it is the order, the customer, the ticket or the
//	           payment attempt (one query); `matched` says which of them it was
//	from, to   RFC 3339; default the last 30 days; from is required with ip / deviceHash
//	limit      1..1000 (default 200)
//
// An order lookup follows one hop: orderCode finds the order ids of the events that carry the code
// (order.paid, tickets.issued) and returns every event of those orders. Nothing fans out further (a
// customer's other orders are not included); `links` lists the ids the returned events carry, to search next.
// Backoffice listener only, staff auth like the other admin routes. ClickHouse unreachable or slower than
// TraceTimeout → 503 EVENTLOG_UNAVAILABLE; any other failure of the query → 500 INTERNAL (the cause is logged,
// never sent). Every lookup writes one log line with the staff id and the parameters (who looked at whom),
// until phase 2's audit topic carries it.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/wr/adapters"
)

const (
	// TraceDefaultWindow is the window of a query without from.
	TraceDefaultWindow = 30 * 24 * time.Hour
	TraceDefaultLimit  = 200
	TraceMaxLimit      = 1000
	// TraceTimeout bounds one query: staff get 503 instead of a hanging page.
	TraceTimeout = 3 * time.Second
)

var (
	uuidRe      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	orderCodeRe = regexp.MustCompile(`^[A-Z0-9]{6,32}$`)
	tokenRe     = regexp.MustCompile(`^[A-Za-z0-9._:\-]{1,128}$`)
	// a request id is chi's "host/random-000001" (or the client's X-Request-Id, reduced to these characters by
	// the producer)
	requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._:/\-]{1,128}$`)
)

// Query is a validated trace query.
type Query struct {
	// AnyID is a UUID looked up as order_id, customer_id, ticket_id or attempt_id.
	AnyID      string
	OrderID    string
	OrderCode  string
	Txn        string
	CustomerID string
	RequestID  string
	JTI        string
	DeviceHash string
	IP         string
	From, To   time.Time
	Limit      int
}

var traceParams = map[string]bool{"id": true, "orderId": true, "orderCode": true, "txn": true, "customerId": true, "requestId": true, "jti": true,
	"deviceHash": true, "ip": true, "from": true, "to": true, "limit": true}

// ParseQuery validates the query string; issues is empty when q is usable.
func ParseQuery(v url.Values, now time.Time) (q Query, issues []string) {
	for k, vals := range v {
		if !traceParams[k] {
			issues = append(issues, k+": unknown parameter")
		} else if len(vals) > 1 {
			issues = append(issues, k+": given more than once")
		}
	}
	get := func(k string) string { return strings.TrimSpace(v.Get(k)) }
	if s := get("orderId"); s != "" {
		if !uuidRe.MatchString(s) {
			issues = append(issues, "orderId: must be a UUID")
		}
		q.OrderID = strings.ToLower(s)
	}
	if s := get("id"); s != "" {
		if !uuidRe.MatchString(s) {
			issues = append(issues, "id: must be a UUID")
		}
		q.AnyID = strings.ToLower(s)
	}
	if s := get("customerId"); s != "" {
		if !uuidRe.MatchString(s) {
			issues = append(issues, "customerId: must be a UUID")
		}
		q.CustomerID = strings.ToLower(s)
	}
	if s := strings.ToUpper(get("orderCode")); s != "" {
		if !orderCodeRe.MatchString(s) {
			issues = append(issues, "orderCode: must be 6 to 32 letters and digits")
		}
		q.OrderCode = s
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"txn", &q.Txn}, {"jti", &q.JTI}, {"deviceHash", &q.DeviceHash}} {
		if s := get(f.name); s != "" {
			if !tokenRe.MatchString(s) {
				issues = append(issues, f.name+": must be 1 to 128 characters of letters, digits, '.', '_', ':' and '-'")
			}
			*f.dst = s
		}
	}
	if s := get("requestId"); s != "" {
		if !requestIDRe.MatchString(s) {
			issues = append(issues, "requestId: must be 1 to 128 characters of letters, digits, '.', '_', ':', '/' and '-'")
		}
		q.RequestID = s
	}
	if s := get("ip"); s != "" {
		a, err := netip.ParseAddr(s)
		if err != nil {
			issues = append(issues, "ip: must be an IPv4 or IPv6 address")
		} else {
			q.IP = a.Unmap().String()
		}
	}
	if q.AnyID == "" && q.OrderID == "" && q.OrderCode == "" && q.Txn == "" && q.CustomerID == "" && q.RequestID == "" && q.JTI == "" && q.DeviceHash == "" && get("ip") == "" {
		issues = append(issues, "one of id, orderId, orderCode, txn, customerId, requestId, jti, deviceHash, ip is required")
	}
	q.To = now
	if s := get("to"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			issues = append(issues, "to: must be an RFC 3339 time")
		} else {
			q.To = t
		}
	}
	q.From = q.To.Add(-TraceDefaultWindow)
	if s := get("from"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			issues = append(issues, "from: must be an RFC 3339 time")
		} else {
			q.From = t
			if !t.Before(q.To) {
				issues = append(issues, "from: must be before to")
			}
		}
	} else if get("ip") != "" || q.DeviceHash != "" {
		issues = append(issues, "from: required with ip or deviceHash")
	}
	q.Limit = TraceDefaultLimit
	if s := get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > TraceMaxLimit {
			issues = append(issues, "limit: must be 1 to "+strconv.Itoa(TraceMaxLimit))
		} else {
			q.Limit = n
		}
	}
	sort.Strings(issues)
	return q, issues
}

// where is the WHERE clause of q over the events table and its named parameters. Values never enter the SQL
// text: they are bound server side ({name:Type}).
func (q Query) where(events string) (string, []any) {
	conds := []string{"ts >= fromUnixTimestamp64Milli({from:Int64}, 'UTC')", "ts <= fromUnixTimestamp64Milli({to:Int64}, 'UTC')"}
	args := []any{clickhouse.Named("from", strconv.FormatInt(q.From.UnixMilli(), 10)), clickhouse.Named("to", strconv.FormatInt(q.To.UnixMilli(), 10))}
	add := func(cond, name, val string) {
		if val != "" {
			conds = append(conds, cond)
			args = append(args, clickhouse.Named(name, val))
		}
	}
	add("(order_id = {id:String} OR customer_id = {id:String} OR ticket_id = {id:String} OR attempt_id = {id:String})", "id", q.AnyID)
	add("order_id = {orderId:String}", "orderId", q.OrderID)
	// one hop: the orders whose events carry the code (looked up over all time: a code names one order)
	add("(order_code = {orderCode:String} OR order_id IN (SELECT order_id FROM "+events+
		" WHERE order_code = {orderCode:String} AND order_id != ''))", "orderCode", q.OrderCode)
	add("(provider_txn_id = {txn:String} OR provider_ref = {txn:String})", "txn", q.Txn)
	add("customer_id = {customerId:String}", "customerId", q.CustomerID)
	add("request_id = {requestId:String}", "requestId", q.RequestID)
	add("admission_jti = {jti:String}", "jti", q.JTI)
	add("device_hash = {deviceHash:String}", "deviceHash", q.DeviceHash)
	add("ip = {ip:String}", "ip", q.IP)
	return strings.Join(conds, " AND "), args
}

// Tracer is the read side of the store (Store; a fake in tests).
type Tracer interface {
	Trace(ctx context.Context, q Query) ([]Row, error)
}

// Module is the trace route.
type Module struct {
	store Tracer
	staff adapters.StaffAuth
	log   *slog.Logger
	now   func() time.Time
}

var _ api.Module = (*Module)(nil)

// NewModule builds the module.
func NewModule(store Tracer, staff adapters.StaffAuth, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{store: store, staff: staff, log: log, now: time.Now}
}

// Mount registers the route.
func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/admin/trace", m.trace)
}

// TraceItem is one event of the answer. The id fields are "" when the event does not carry them.
type TraceItem struct {
	TS            time.Time       `json:"ts"`
	Source        string          `json:"source"`
	Service       string          `json:"service"`
	Type          string          `json:"type"`
	Topic         string          `json:"topic"`
	Partition     int32           `json:"partition"`
	Offset        int64           `json:"offset"`
	Status        string          `json:"status"`
	ErrorCode     string          `json:"errorCode"`
	DurationMS    uint32          `json:"durationMs"`
	RequestID     string          `json:"requestId"`
	OrderID       string          `json:"orderId"`
	OrderCode     string          `json:"orderCode"`
	CustomerID    string          `json:"customerId"`
	AttemptID     string          `json:"attemptId"`
	Provider      string          `json:"provider"`
	ProviderTxnID string          `json:"providerTxnId"`
	ProviderRef   string          `json:"providerRef"`
	AdmissionJTI  string          `json:"admissionJti"`
	QueueID       string          `json:"queueId"`
	EventID       string          `json:"eventId"`
	ShowID        string          `json:"showId"`
	SeatID        string          `json:"seatId"`
	TicketID      string          `json:"ticketId"`
	IP            string          `json:"ip"`
	DeviceHash    string          `json:"deviceHash"`
	Payload       json.RawMessage `json:"payload"`
}

// TraceLinks are the distinct ids the returned events carry (sorted): what to search next.
type TraceLinks struct {
	OrderIDs    []string `json:"orderIds"`
	OrderCodes  []string `json:"orderCodes"`
	CustomerIDs []string `json:"customerIds"`
	AttemptIDs  []string `json:"attemptIds"`
	TicketIDs   []string `json:"ticketIds"`
}

// TraceResponse is the answer of GET /v1/admin/trace.
type TraceResponse struct {
	Items []TraceItem `json:"items"`
	// Truncated: there are more events in the window than limit.
	Truncated bool       `json:"truncated"`
	From      time.Time  `json:"from"`
	To        time.Time  `json:"to"`
	Links     TraceLinks `json:"links"`
	// Matched: for a lookup by `id`, what the id is in the returned events: any of "orderId", "customerId",
	// "ticketId", "attemptId" (in that order); empty for the other lookups.
	Matched []string `json:"matched"`
}

func (m *Module) trace(w http.ResponseWriter, r *http.Request) {
	staff, err := m.staff.Verify(r.Context(), r.Header)
	if err != nil {
		api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
		return
	}
	q, issues := ParseQuery(r.URL.Query(), m.now())
	if len(issues) > 0 {
		api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": issues})
		return
	}
	// who looked up what: one line per lookup (the values are ids and codes, as validated above)
	start := time.Now()
	audit := []any{"staff", staff, "from", q.From.UTC().Format(time.RFC3339), "to", q.To.UTC().Format(time.RFC3339), "limit", q.Limit}
	for _, f := range [][2]string{{"id", q.AnyID}, {"order_id", q.OrderID}, {"order_code", q.OrderCode}, {"txn", q.Txn}, {"customer_id", q.CustomerID},
		{"request_id", q.RequestID}, {"jti", q.JTI}, {"device_hash", q.DeviceHash}, {"ip", q.IP}} {
		if f[1] != "" {
			audit = append(audit, f[0], f[1])
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), TraceTimeout)
	defer cancel()
	rows, err := m.store.Trace(ctx, q)
	if err != nil {
		if r.Context().Err() != nil { // the client went away
			return
		}
		if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
			m.log.Warn("trace lookup", append(audit, "result", "unavailable", "ms", time.Since(start).Milliseconds(), "err", err.Error())...)
			w.Header().Set("Retry-After", "5")
			api.RenderError(w, http.StatusServiceUnavailable, "EVENTLOG_UNAVAILABLE", "The event log store is not reachable, try again shortly.", nil)
			return
		}
		m.log.Error("trace lookup", append(audit, "result", "error", "ms", time.Since(start).Milliseconds(), "err", err.Error())...)
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
		return
	}
	m.log.Info("trace lookup", append(audit, "result", "ok", "events", min(len(rows), q.Limit), "ms", time.Since(start).Milliseconds())...)
	resp := TraceResponse{Items: make([]TraceItem, 0, len(rows)), From: q.From.UTC(), To: q.To.UTC(), Matched: []string{}}
	if len(rows) > q.Limit {
		rows, resp.Truncated = rows[:q.Limit], true
	}
	sets := [5]map[string]bool{{}, {}, {}, {}, {}}
	for _, x := range rows {
		payload := json.RawMessage(x.Payload)
		if !json.Valid(payload) {
			payload, _ = json.Marshal(x.Payload)
		}
		resp.Items = append(resp.Items, TraceItem{TS: x.TS.UTC(), Source: x.Source, Service: x.Service, Type: x.Type, Topic: x.Topic,
			Partition: x.Partition, Offset: x.Offset, Status: x.Status, ErrorCode: x.ErrorCode, DurationMS: x.DurationMS,
			RequestID: x.RequestID, OrderID: x.OrderID, OrderCode: x.OrderCode, CustomerID: x.CustomerID, AttemptID: x.AttemptID,
			Provider: x.Provider, ProviderTxnID: x.ProviderTxnID, ProviderRef: x.ProviderRef, AdmissionJTI: x.AdmissionJTI,
			QueueID: x.QueueID, EventID: x.EventID, ShowID: x.ShowID, SeatID: x.SeatID, TicketID: x.TicketID, IP: x.IP,
			DeviceHash: x.DeviceHash, Payload: payload})
		for i, id := range [5]string{x.OrderID, x.OrderCode, x.CustomerID, x.AttemptID, x.TicketID} {
			if id != "" {
				sets[i][id] = true
			}
		}
	}
	if q.AnyID != "" {
		for _, c := range []struct {
			name string
			set  map[string]bool
		}{{"orderId", sets[0]}, {"customerId", sets[2]}, {"ticketId", sets[4]}, {"attemptId", sets[3]}} {
			if c.set[q.AnyID] {
				resp.Matched = append(resp.Matched, c.name)
			}
		}
	}
	list := func(s map[string]bool) []string {
		out := make([]string, 0, len(s))
		for k := range s {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	resp.Links = TraceLinks{OrderIDs: list(sets[0]), OrderCodes: list(sets[1]), CustomerIDs: list(sets[2]), AttemptIDs: list(sets[3]), TicketIDs: list(sets[4])}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}
