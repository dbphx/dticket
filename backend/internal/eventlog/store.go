package eventlog

import (
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dticket/backend/internal/platform/kafkax"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// StoreConfig is the ClickHouse connection and the retention of the log.
type StoreConfig struct {
	Addr     string // host:port of the native protocol (9000; 9440 with TLS)
	Database string // default eventlog
	Username string
	Password string
	TLS      bool
	// TTLShortDays is how long http and limit rows are kept (and the rejected records of the audit topic that
	// are not gateway records), TTLLongDays every other row and every other rejected record. Applied to the tables at every start.
	TTLShortDays int
	TTLLongDays  int
}

var identRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Store is the log store: the tables of one ClickHouse database.
type Store struct {
	conn driver.Conn
	cfg  StoreConfig
}

// OpenStore validates cfg and returns the store. Nothing connects before the first call: ClickHouse may be
// down when the service starts.
func OpenStore(cfg StoreConfig) (*Store, error) {
	if cfg.Database == "" {
		cfg.Database = "eventlog"
	}
	switch {
	case cfg.Addr == "":
		return nil, errors.New("eventlog: ClickHouse address is required")
	case !identRe.MatchString(cfg.Database):
		return nil, fmt.Errorf("eventlog: database name %q: want [a-z][a-z0-9_]*", cfg.Database)
	case cfg.TTLShortDays < 1 || cfg.TTLLongDays < 1:
		return nil, errors.New("eventlog: the TTLs are at least 1 day")
	}
	o := &clickhouse.Options{
		Addr: []string{cfg.Addr},
		// the session database is default: the service creates its own database in Migrate
		Auth:             clickhouse.Auth{Database: "default", Username: cfg.Username, Password: cfg.Password},
		DialTimeout:      3 * time.Second,
		ReadTimeout:      30 * time.Second,
		MaxOpenConns:     8,
		MaxIdleConns:     4,
		ConnMaxLifetime:  10 * time.Minute,
		Compression:      &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
		ClientInfo:       clickhouse.ClientInfo{Products: []struct{ Name, Version string }{{Name: "dticket-eventlog"}}},
		ConnOpenStrategy: clickhouse.ConnOpenInOrder,
	}
	if cfg.TLS {
		o.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	conn, err := clickhouse.Open(o)
	if err != nil {
		return nil, fmt.Errorf("eventlog: clickhouse: %w", err)
	}
	return &Store{conn: conn, cfg: cfg}, nil
}

// Close closes the connections.
func (s *Store) Close() error { return s.conn.Close() }

// Ping checks that ClickHouse answers.
func (s *Store) Ping(ctx context.Context) error { return s.conn.Ping(ctx) }

func (s *Store) table(name string) string { return s.cfg.Database + "." + name }

// Migrate creates the database and applies the schema files that schema_version does not list yet, in name
// order, then sets the tables' TTLs to the configured days when they differ. Running it again, or from
// several replicas at once, changes nothing: every statement is IF NOT EXISTS and schema_version collapses a
// version written twice. changed lists what this call did ("0001_init", "ttl events 90/400").
func (s *Store) Migrate(ctx context.Context) (changed []string, err error) {
	db := s.cfg.Database
	if err := s.conn.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+db); err != nil {
		return nil, fmt.Errorf("create database: %w", err)
	}
	if err := s.conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+s.table("schema_version")+
		" (version UInt32, name String, applied_at DateTime DEFAULT now()) ENGINE = ReplacingMergeTree ORDER BY version"); err != nil {
		return nil, fmt.Errorf("create schema_version: %w", err)
	}
	applied := map[uint32]bool{}
	rows, err := s.conn.Query(ctx, "SELECT DISTINCT version FROM "+s.table("schema_version"))
	if err != nil {
		return nil, fmt.Errorf("read schema_version: %w", err)
	}
	for rows.Next() {
		var v uint32
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return nil, err
		}
		applied[v] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	files, err := schemaFiles()
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if applied[f.version] {
			continue
		}
		for _, stmt := range f.statements(db) {
			if err := s.conn.Exec(ctx, stmt); err != nil {
				return changed, fmt.Errorf("schema %s: %w", f.name, err)
			}
		}
		if err := s.conn.Exec(ctx, "INSERT INTO "+s.table("schema_version")+" (version, name) VALUES ({v:UInt32}, {n:String})",
			clickhouse.Named("v", strconv.FormatUint(uint64(f.version), 10)), clickhouse.Named("n", f.name)); err != nil {
			return changed, fmt.Errorf("schema %s: record version: %w", f.name, err)
		}
		changed = append(changed, f.name)
	}
	short, long := s.cfg.TTLShortDays, s.cfg.TTLLongDays
	for _, t := range []struct {
		table string
		want  []int
		ttl   string
	}{
		{"events", []int{short, long}, fmt.Sprintf("toDateTime(ts) + INTERVAL %d DAY DELETE WHERE source IN ('http', 'limit'), "+
			"toDateTime(ts) + INTERVAL %d DAY DELETE WHERE source NOT IN ('http', 'limit')", short, long)},
		// rejected audit records are kept like the rows they would have been: http and limit records (and a
		// record of the audit topic whose kind cannot be told) the short time, gateway records and every
		// domain record the long one. The type of a rejected audit record is its dt-event-type: audit.<kind>.
		{"rejected", []int{short, long}, fmt.Sprintf("toDateTime(ts) + INTERVAL %d DAY DELETE WHERE topic = '%s' AND type != 'audit.gateway', "+
			"toDateTime(ts) + INTERVAL %d DAY DELETE WHERE NOT (topic = '%s' AND type != 'audit.gateway')", short, kafkax.AuditTopic, long, kafkax.AuditTopic)},
	} {
		have, err := s.ttlDays(ctx, t.table)
		if err != nil {
			return changed, err
		}
		if equalInts(have, t.want) {
			continue
		}
		// materialize_ttl_after_modify = 0: only the table's metadata changes. The default (1) starts a
		// MATERIALIZE TTL mutation that rewrites every part, once per replica that starts; rows written before
		// follow the new TTL when their part is next merged.
		if err := s.conn.Exec(ctx, "ALTER TABLE "+s.table(t.table)+" MODIFY TTL "+t.ttl+" SETTINGS materialize_ttl_after_modify = 0"); err != nil {
			// another replica starting at the same moment may have made the same change: equal now is fine
			if now, rerr := s.ttlDays(ctx, t.table); rerr == nil && equalInts(now, t.want) {
				continue
			}
			return changed, fmt.Errorf("ttl %s: %w", t.table, err)
		}
		parts := make([]string, len(t.want))
		for i, d := range t.want {
			parts[i] = strconv.Itoa(d)
		}
		changed = append(changed, "ttl "+t.table+" "+strings.Join(parts, "/"))
	}
	return changed, nil
}

var ttlDayRe = regexp.MustCompile(`toIntervalDay\((\d+)\)`)

// ttlDays is the day counts of the table's TTL clause, in order (nil without a TTL).
func (s *Store) ttlDays(ctx context.Context, table string) ([]int, error) {
	var q string
	if err := s.conn.QueryRow(ctx, "SELECT create_table_query FROM system.tables WHERE database = {db:String} AND name = {t:String}",
		clickhouse.Named("db", s.cfg.Database), clickhouse.Named("t", table)).Scan(&q); err != nil {
		return nil, fmt.Errorf("read ttl of %s: %w", table, err)
	}
	i := strings.Index(q, " TTL ")
	if i < 0 {
		return nil, nil
	}
	var out []int
	for _, m := range ttlDayRe.FindAllStringSubmatch(q[i:], -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, n)
	}
	return out, nil
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type schemaFile struct {
	version uint32
	name    string
	sql     string
}

var schemaNameRe = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.sql$`)

// schemaFiles are the embedded schema/NNNN_name.sql files in version order.
func schemaFiles() ([]schemaFile, error) {
	entries, err := schemaFS.ReadDir("schema")
	if err != nil {
		return nil, err
	}
	var out []schemaFile
	seen := map[uint32]string{}
	for _, e := range entries {
		m := schemaNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("eventlog: schema file %q: want NNNN_name.sql", e.Name())
		}
		v, _ := strconv.ParseUint(m[1], 10, 32)
		if prev, dup := seen[uint32(v)]; dup {
			return nil, fmt.Errorf("eventlog: schema version %d twice: %s, %s", v, prev, e.Name())
		}
		seen[uint32(v)] = e.Name()
		b, err := schemaFS.ReadFile("schema/" + e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, schemaFile{version: uint32(v), name: strings.TrimSuffix(e.Name(), ".sql"), sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// statements are the file's statements with {db} replaced: comment lines dropped, split at a ";" that ends a line.
// (A ";" inside a statement must not end a line.)
func (f schemaFile) statements(db string) []string {
	var out []string
	var cur []string
	flush := func() {
		if s := strings.TrimSpace(strings.Join(cur, "\n")); s != "" {
			out = append(out, s)
		}
		cur = nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(f.sql, "{db}", db), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "--") {
			continue
		}
		if strings.HasSuffix(t, ";") {
			cur = append(cur, strings.TrimSuffix(strings.TrimRight(line, " \t\r"), ";"))
			flush()
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return out
}

const eventColumns = "ts, source, service, type, topic, `partition`, `offset`, request_id, order_id, order_code, customer_id, attempt_id, " +
	"provider, provider_txn_id, provider_ref, admission_jti, queue_id, event_id, show_id, seat_id, ticket_id, ip, device_hash, " +
	"status, error_code, duration_ms, payload"

// Insert stores rows and rejected, one batch per table. nil means ClickHouse acknowledged both: only then may
// the caller commit the offsets. A failure may have stored a part: sending the same records again is safe
// (the tables collapse a row with the same topic / partition / offset).
func (s *Store) Insert(ctx context.Context, rows []Row, rejected []Rejected) error {
	if len(rows) > 0 {
		b, err := s.conn.PrepareBatch(ctx, "INSERT INTO "+s.table("events")+" ("+eventColumns+")")
		if err != nil {
			return &InsertError{Table: "events", Err: fmt.Errorf("prepare: %w", err)}
		}
		for i := range rows {
			r := &rows[i]
			if err := b.Append(r.TS, r.Source, r.Service, r.Type, r.Topic, r.Partition, r.Offset, r.RequestID, r.OrderID, r.OrderCode,
				r.CustomerID, r.AttemptID, r.Provider, r.ProviderTxnID, r.ProviderRef, r.AdmissionJTI, r.QueueID, r.EventID, r.ShowID,
				r.SeatID, r.TicketID, r.IP, r.DeviceHash, r.Status, r.ErrorCode, r.DurationMS, r.Payload); err != nil {
				_ = b.Abort()
				return &InsertError{Table: "events", Err: &AppendError{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Err: err}}
			}
		}
		if err := b.Send(); err != nil {
			return &InsertError{Table: "events", Err: err}
		}
	}
	if len(rejected) > 0 {
		b, err := s.conn.PrepareBatch(ctx, "INSERT INTO "+s.table("rejected")+" (ts, topic, `partition`, `offset`, key, type, reason, payload)")
		if err != nil {
			return &InsertError{Table: "rejected", Err: fmt.Errorf("prepare: %w", err)}
		}
		for i := range rejected {
			r := &rejected[i]
			if err := b.Append(r.TS, r.Topic, r.Partition, r.Offset, r.Key, r.Type, r.Reason, r.Payload); err != nil {
				_ = b.Abort()
				return &InsertError{Table: "rejected", Err: &AppendError{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Err: err}}
			}
		}
		if err := b.Send(); err != nil {
			return &InsertError{Table: "rejected", Err: err}
		}
	}
	return nil
}

// ErrUnavailable marks an error of the store that is about reaching it or its capacity (no connection, a
// timeout, the server over its limits), not about the query: the caller answers 503 and the same request may
// be sent again.
var ErrUnavailable = errors.New("eventlog: store unavailable")

// overloadCodes are the ClickHouse exception codes that mean "not now": TIMEOUT_EXCEEDED, MEMORY_LIMIT_EXCEEDED,
// TOO_MANY_SIMULTANEOUS_QUERIES, SOCKET_TIMEOUT, NETWORK_ERROR, ALL_CONNECTION_TRIES_FAILED, TOO_SLOW.
var overloadCodes = map[int32]bool{159: true, 241: true, 202: true, 209: true, 210: true, 279: true, 160: true}

// classify wraps err with ErrUnavailable unless the server answered with an error about the query itself.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) && !overloadCodes[ex.Code] {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// traceMaxExecution is the server-side limit of the trace query, below TraceTimeout so that a slow query ends
// with the server's own TIMEOUT_EXCEEDED before the request's context does.
const traceMaxExecution = 2 // seconds

// Trace returns the events of q in time order (then topic, partition, offset), at most q.Limit+1 (the extra
// one tells the caller there are more). FINAL: a replayed record is one row.
func (s *Store) Trace(ctx context.Context, q Query) ([]Row, error) {
	where, args := q.where(s.table("events"))
	sql := "SELECT " + eventColumns + " FROM " + s.table("events") + " FINAL WHERE " + where +
		" ORDER BY ts, topic, `partition`, `offset` LIMIT {lim:UInt32}"
	args = append(args, clickhouse.Named("lim", strconv.Itoa(q.Limit+1)))
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_execution_time": traceMaxExecution,
		// a replay lands in the partition of its first copy (same ts): FINAL need not merge across partitions
		"do_not_merge_across_partitions_select_final": 1,
	}))
	rs, err := s.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, classify(err)
	}
	defer rs.Close()
	var out []Row
	for rs.Next() {
		var r Row
		if err := rs.Scan(&r.TS, &r.Source, &r.Service, &r.Type, &r.Topic, &r.Partition, &r.Offset, &r.RequestID, &r.OrderID, &r.OrderCode,
			&r.CustomerID, &r.AttemptID, &r.Provider, &r.ProviderTxnID, &r.ProviderRef, &r.AdmissionJTI, &r.QueueID, &r.EventID, &r.ShowID,
			&r.SeatID, &r.TicketID, &r.IP, &r.DeviceHash, &r.Status, &r.ErrorCode, &r.DurationMS, &r.Payload); err != nil {
			return nil, classify(err)
		}
		out = append(out, r)
	}
	return out, classify(rs.Err())
}
