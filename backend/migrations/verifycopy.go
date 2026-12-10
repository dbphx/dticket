package migrations

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/migrations/schemadump"
)

// Mismatch is one difference the cutover checks found (spec 2026-12-09-db-per-service §6.3): in service Service,
// object Object (a table, a sequence or, for VerifySchema, the schema), check Check differs between the legacy
// monolith (Legacy) and the service's new database (New).
type Mismatch struct {
	Service string `json:"service"`
	Object  string `json:"object"`
	Check   string `json:"check"`
	Legacy  string `json:"legacy"`
	New     string `json:"new"`
}

// Report is what VerifyCopy (and VerifySchema) found: no Mismatches means the copy (the schema) is good. Tables
// and Sequences count what was compared, so an empty comparison is visible.
type Report struct {
	Mismatches []Mismatch `json:"mismatches"`
	Tables     int        `json:"tables"`
	Sequences  int        `json:"sequences"`
}

// notCopied are the relations of a service schema the cutover never copies: goose's bookkeeping of each side.
var notCopied = []string{"goose_db_version", "goose_db_version_id_seq"}

// openCompare connects to u for a comparison: fixed output settings (both sides print a row the same way, so a
// row's text is comparable across instances) and, for the legacy side, read-only sessions.
func openCompare(ctx context.Context, u string, readOnly bool) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(u)
	if err != nil {
		return nil, err
	}
	for k, v := range map[string]string{
		"TimeZone": "UTC", "DateStyle": "ISO, YMD", "IntervalStyle": "postgres", "extra_float_digits": "3",
		"bytea_output": "hex", "search_path": "pg_catalog",
	} {
		cfg.RuntimeParams[k] = v
	}
	if readOnly {
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// snapshot is a read-only repeatable-read transaction: every check of one side sees one snapshot.
func snapshot(ctx context.Context, conn *pgx.Conn) (pgx.Tx, error) {
	return conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
}

// isLegacy: the database has the legacy chain's table public.goose_db_version.
func isLegacy(ctx context.Context, q pgx.Tx) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT to_regclass('public.goose_db_version') IS NOT NULL`).Scan(&ok)
	return ok, err
}

// selectedServices checks services against the registry (service databases only) and dsns, and returns them in
// registry order.
func selectedServices(dsns ServiceDSNs, services []string) ([]Database, error) {
	want := map[string]bool{}
	for _, s := range services {
		d, ok := Lookup(s)
		if !ok || d.Kind != KindService {
			return nil, fmt.Errorf("%q is not a service database", s)
		}
		if dsns[s] == "" {
			return nil, fmt.Errorf("%s: %s is not set", s, d.OwnerEnv())
		}
		want[s] = true
	}
	var out []Database
	for _, d := range Services() {
		if want[d.Name] {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no service selected")
	}
	return out, nil
}

// newColumns are the columns a forward migration added after the baseline to a table the legacy monolith has
// too: the copy leaves them NULL (pg_dump names its columns), so the checksum leaves them out. Without it every
// row of the table would differ in its text.
var newColumns = map[string][]string{
	"outbox": {"headers"},     // 00002_outbox_headers (00004 for commerce)
	"refund": {"call_budget"}, // commerce 00005_saga: the copy gives it its default 5
}

// newTables are the tables a forward migration created after the baseline, which the legacy monolith never
// had: present on the new side only, they are not compared.
var newTables = map[string]map[string]bool{
	"commerce": {"saga": true, "saga_step": true}, // 00005_saga
}

// rowText is the SQL expression of the row text the checksum hashes: the row itself (alias t), or, for a
// table with newColumns, its JSON without them (both sides run the same query, so both sides agree).
func rowText(table string) string {
	cols := newColumns[table]
	if len(cols) == 0 {
		return "t::text"
	}
	e := "to_jsonb(t)"
	for _, c := range cols {
		e += " - '" + c + "'"
	}
	return "(" + e + ")::text"
}

// VerifyCopy compares each of services between the legacy monolith (legacyURL, database dticket, schema <svc>;
// read-only sessions) and its new database (dsns[svc], the owner URL), each side in one read-only snapshot
// (spec §6.3):
//   - every table but goose's: count(*) ("rows") and an order-independent checksum of the rows' text
//     ("checksum": catches an update that keeps the counts, and is how commerce.payment_method_config's rows,
//     replaced by the copy, are compared); a table on one side only ("exists");
//   - every sequence but goose's: the new last_value must not be behind the legacy one ("last_value");
//   - the domain invariants: waitingroom.waiting_room_session by state (ENDED included); every integer column's
//     sum of commerce.ticket_type and commerce.ticket_type_bucket; commerce.show_seat and commerce.orders by
//     status; unpublished <svc>.outbox rows; identity.customer by status.
//
// It reads only. An error is a failure to compare (connection, a wrong URL), not a mismatch.
func VerifyCopy(ctx context.Context, legacyURL string, dsns ServiceDSNs, services []string) (Report, error) {
	rep := Report{Mismatches: []Mismatch{}}
	sel, err := selectedServices(dsns, services)
	if err != nil {
		return rep, err
	}
	lconn, err := openCompare(ctx, legacyURL, true)
	if err != nil {
		return rep, fmt.Errorf("legacy: %w", err)
	}
	defer lconn.Close(ctx)
	ltx, err := snapshot(ctx, lconn)
	if err != nil {
		return rep, fmt.Errorf("legacy: %w", err)
	}
	defer ltx.Rollback(ctx) //nolint:errcheck // read-only
	if ok, err := isLegacy(ctx, ltx); err != nil || !ok {
		return rep, fmt.Errorf("legacy: not the legacy monolith (no public.goose_db_version): %v", err)
	}
	for _, d := range sel {
		if err := verifyService(ctx, ltx, d, dsns[d.Name], &rep); err != nil {
			return rep, fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	return rep, nil
}

func verifyService(ctx context.Context, ltx pgx.Tx, d Database, newURL string, rep *Report) error {
	nconn, err := openCompare(ctx, newURL, false)
	if err != nil {
		return err
	}
	defer nconn.Close(ctx)
	ntx, err := snapshot(ctx, nconn)
	if err != nil {
		return err
	}
	defer ntx.Rollback(ctx) //nolint:errcheck // read-only
	var db string
	if err := ntx.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		return err
	}
	if legacy, err := isLegacy(ctx, ntx); err != nil || legacy || db != d.Name {
		return fmt.Errorf("the new side is database %q (legacy %t, %v), want the service database %s", db, legacy, err, d.Name)
	}
	svc := d.Name
	add := func(object, check, l, n string) {
		rep.Mismatches = append(rep.Mismatches, Mismatch{Service: svc, Object: object, Check: check, Legacy: l, New: n})
	}

	// tables
	lt, err := relations(ctx, ltx, svc, "r", "p")
	if err != nil {
		return err
	}
	nt, err := relations(ctx, ntx, svc, "r", "p")
	if err != nil {
		return err
	}
	for _, name := range union(lt, nt) {
		obj := svc + "." + name
		if !lt[name] && nt[name] && newTables[svc][name] {
			continue
		}
		if !lt[name] || !nt[name] {
			add(obj, "exists", fmt.Sprint(lt[name]), fmt.Sprint(nt[name]))
			continue
		}
		rep.Tables++
		q := `SELECT count(*)::text, coalesce(sum(('x' || substr(md5(` + rowText(name) + `), 1, 15))::bit(60)::bigint::numeric), 0)::text FROM ` +
			pgx.Identifier{svc, name}.Sanitize() + ` t`
		var lc, lsum, nc, nsum string
		if err := ltx.QueryRow(ctx, q).Scan(&lc, &lsum); err != nil {
			return fmt.Errorf("legacy %s: %w", obj, err)
		}
		if err := ntx.QueryRow(ctx, q).Scan(&nc, &nsum); err != nil {
			return fmt.Errorf("new %s: %w", obj, err)
		}
		if lc != nc {
			add(obj, "rows", lc, nc)
		}
		if lsum != nsum {
			add(obj, "checksum", lsum, nsum)
		}
	}

	// sequences: the new one may be ahead (never behind) of the legacy one
	ls, err := relations(ctx, ltx, svc, "S")
	if err != nil {
		return err
	}
	ns, err := relations(ctx, ntx, svc, "S")
	if err != nil {
		return err
	}
	for _, name := range union(ls, ns) {
		obj := svc + "." + name
		if !ls[name] || !ns[name] {
			add(obj, "exists", fmt.Sprint(ls[name]), fmt.Sprint(ns[name]))
			continue
		}
		rep.Sequences++
		q := `SELECT last_value, is_called FROM ` + pgx.Identifier{svc, name}.Sanitize()
		var lv, nv int64
		var lcalled, ncalled bool
		if err := ltx.QueryRow(ctx, q).Scan(&lv, &lcalled); err != nil {
			return fmt.Errorf("legacy %s: %w", obj, err)
		}
		if err := ntx.QueryRow(ctx, q).Scan(&nv, &ncalled); err != nil {
			return fmt.Errorf("new %s: %w", obj, err)
		}
		// next value handed out: last_value+1 once called, last_value before
		if next(nv, ncalled) < next(lv, lcalled) {
			add(obj, "last_value", seqText(lv, lcalled), seqText(nv, ncalled))
		}
	}

	// domain invariants (spec §6.3)
	for _, dc := range domainChecks(svc) {
		if !lt[dc.table] || !nt[dc.table] {
			continue // reported as "exists" above
		}
		obj := svc + "." + dc.table
		q, err := dc.query(ctx, ltx, svc)
		if err != nil {
			return fmt.Errorf("%s: %w", obj, err)
		}
		lm, err := keyed(ctx, ltx, q)
		if err != nil {
			return fmt.Errorf("legacy %s: %w", obj, err)
		}
		nm, err := keyed(ctx, ntx, q)
		if err != nil {
			return fmt.Errorf("new %s: %w", obj, err)
		}
		for _, k := range union(keysOf(lm), keysOf(nm)) {
			l, n := orZero(lm, k), orZero(nm, k)
			if l != n {
				add(obj, k, l, n)
			}
		}
	}
	return nil
}

func next(v int64, called bool) int64 {
	if called {
		return v + 1
	}
	return v
}

func seqText(v int64, called bool) string {
	if called {
		return fmt.Sprintf("%d (called)", v)
	}
	return fmt.Sprintf("%d (not called)", v)
}

// relations lists schema's relations of the given relkinds (no partitions, nothing of notCopied).
func relations(ctx context.Context, q pgx.Tx, schema string, kinds ...string) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relkind::text = ANY($2) AND NOT c.relispartition AND c.relname::text <> ALL($3)`,
		schema, kinds, notCopied)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

// domainCheck is one invariant query: rows of (check name, value) on table of the service schema.
type domainCheck struct {
	table string
	query func(ctx context.Context, legacy pgx.Tx, schema string) (string, error)
}

// groupCount is "<col>=<value> → count" of schema.table.
func groupCount(table, col string) domainCheck {
	return domainCheck{table, func(_ context.Context, _ pgx.Tx, schema string) (string, error) {
		c := pgx.Identifier{col}.Sanitize()
		return fmt.Sprintf(`SELECT %s || '=' || coalesce(%s::text, 'NULL'), count(*)::text FROM %s GROUP BY 1`,
			quoteLiteral(col), c, pgx.Identifier{schema, table}.Sanitize()), nil
	}}
}

// integerSums is "sum(<col>) → value" for every integer column of schema.table (the columns read on the legacy
// side; the schema preflight made both sides equal).
func integerSums(table string) domainCheck {
	return domainCheck{table, func(ctx context.Context, legacy pgx.Tx, schema string) (string, error) {
		rows, err := legacy.Query(ctx, `SELECT column_name::text FROM information_schema.columns
WHERE table_schema = $1 AND table_name = $2 AND data_type IN ('smallint', 'integer', 'bigint') ORDER BY ordinal_position`,
			schema, table)
		if err != nil {
			return "", err
		}
		cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return "", err
		}
		if len(cols) == 0 {
			return "", fmt.Errorf("no integer column")
		}
		var keys, sums []string
		for _, c := range cols {
			keys = append(keys, quoteLiteral("sum("+c+")"))
			sums = append(sums, "coalesce(sum("+pgx.Identifier{c}.Sanitize()+"), 0)::text")
		}
		return fmt.Sprintf(`SELECT unnest(ARRAY[%s]), unnest(ARRAY[%s]) FROM %s`,
			strings.Join(keys, ", "), strings.Join(sums, ", "), pgx.Identifier{schema, table}.Sanitize()), nil
	}}
}

// domainChecks are spec §6.3's invariants of service svc.
func domainChecks(svc string) []domainCheck {
	out := []domainCheck{{"outbox", func(_ context.Context, _ pgx.Tx, schema string) (string, error) {
		return `SELECT 'unpublished', count(*)::text FROM ` + pgx.Identifier{schema, "outbox"}.Sanitize() +
			` WHERE published_at IS NULL`, nil
	}}}
	switch svc {
	case "waitingroom":
		out = append(out, groupCount("waiting_room_session", "state"))
	case "commerce":
		out = append(out, integerSums("ticket_type"), integerSums("ticket_type_bucket"),
			groupCount("show_seat", "status"), groupCount("orders", "status"))
	case "identity":
		out = append(out, groupCount("customer", "status"))
	}
	return out
}

func keyed(ctx context.Context, q pgx.Tx, sql string) (map[string]string, error) {
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var k, v string
	_, err = pgx.ForEachRow(rows, []any{&k, &v}, func() error { out[k] = v; return nil })
	return out, err
}

func orZero(m map[string]string, k string) string {
	if v, ok := m[k]; ok {
		return v
	}
	return "0"
}

func keysOf(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

func union(a, b map[string]bool) []string {
	var out []string
	for k := range a {
		out = append(out, k)
	}
	for k := range b {
		if !a[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ---- schema preflight (spec §6.1 step 1) ----

// ScratchPrefix names the scratch databases of the schema preflight: split_check_<svc>, on the service's own
// instance. Only databases with this prefix are ever dropped.
const ScratchPrefix = "split_check_"

// scratch is the scratch database of service d: its name and its URL (d's owner URL on database name).
func scratch(dsns ServiceDSNs, d Database) (string, string, error) {
	name := ScratchPrefix + d.Name
	u, err := url.Parse(dsns[d.Name])
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		return "", "", fmt.Errorf("%s: the owner URL is not a postgres URL", d.Name)
	}
	u.Path = "/" + name
	return name, u.String(), nil
}

// onMaintenance runs fn on database postgres of d's instance, as d's owner URL's user.
func onMaintenance(ctx context.Context, dsns ServiceDSNs, d Database, fn func(*pgx.Conn) error) error {
	cfg, err := pgx.ParseConfig(dsns[d.Name])
	if err != nil {
		return err
	}
	cfg.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer conn.Close(ctx)
	return fn(conn)
}

func dropScratch(ctx context.Context, conn *pgx.Conn, name string) error {
	if !strings.HasPrefix(name, ScratchPrefix) {
		return fmt.Errorf("refusing to drop %q: not a scratch database", name)
	}
	_, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
	return err
}

// BuildSchemaScratch (re)creates, on each service's own instance (its owner URL), the scratch database
// split_check_<svc> holding that service's baseline only (UpServiceTo version 1, never a later migration): the
// schema the copy expects the legacy one to equal. A scratch database left by an earlier run is dropped first.
func BuildSchemaScratch(ctx context.Context, dsns ServiceDSNs, services []string) error {
	sel, err := selectedServices(dsns, services)
	if err != nil {
		return err
	}
	for _, d := range sel {
		name, u, err := scratch(dsns, d)
		if err != nil {
			return err
		}
		if err := onMaintenance(ctx, dsns, d, func(conn *pgx.Conn) error {
			if err := dropScratch(ctx, conn, name); err != nil {
				return err
			}
			_, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
			return err
		}); err != nil {
			return fmt.Errorf("%s: scratch database %s: %w", d.Name, name, err)
		}
		if err := UpServiceTo(ctx, d, u, 1); err != nil {
			return fmt.Errorf("%s: baseline into %s: %w", d.Name, name, err)
		}
	}
	return nil
}

// DropSchemaScratch drops the scratch databases of BuildSchemaScratch (absent ones are fine).
func DropSchemaScratch(ctx context.Context, dsns ServiceDSNs, services []string) error {
	sel, err := selectedServices(dsns, services)
	if err != nil {
		return err
	}
	for _, d := range sel {
		name, _, err := scratch(dsns, d)
		if err != nil {
			return err
		}
		if err := onMaintenance(ctx, dsns, d, func(conn *pgx.Conn) error { return dropScratch(ctx, conn, name) }); err != nil {
			return fmt.Errorf("%s: drop %s: %w", d.Name, name, err)
		}
	}
	return nil
}

// DumpFunc returns the raw `pg_dump --schema-only --no-owner -n <svc>` of the legacy database and of the
// service's scratch database, both run by the same pg_dump (split.sh: inside the service's instance).
type DumpFunc func(svc string) (legacy, baseline string, err error)

// VerifySchema is the schema preflight: per service, the legacy schema (legacyURL, read-only) equals the
// baseline in its scratch database (BuildSchemaScratch): the two dumps equal after schemadump.Normalize
// ("schema"), and schemadump.Facts equal ("facts") but for the two expected differences: the legacy svc_<svc>
// role has LOGIN (the dev seed gave it a password; a new database's role gets it from migrate -seed later), and
// the legacy database's schema public keeps PG16's default ACL (public_acl). Legacy / New of a mismatch hold
// the lines only that side has. Report.Tables counts the CREATE TABLE lines compared.
func VerifySchema(ctx context.Context, legacyURL string, dsns ServiceDSNs, services []string, dump DumpFunc) (Report, error) {
	rep := Report{Mismatches: []Mismatch{}}
	sel, err := selectedServices(dsns, services)
	if err != nil {
		return rep, err
	}
	lconn, err := openCompare(ctx, legacyURL, true)
	if err != nil {
		return rep, fmt.Errorf("legacy: %w", err)
	}
	defer lconn.Close(ctx)
	for _, d := range sel {
		svc := d.Name
		raw, base, err := dump(svc)
		if err != nil {
			return rep, fmt.Errorf("%s: dump: %w", svc, err)
		}
		l, b := schemadump.Normalize(raw), schemadump.Normalize(base)
		for side, s := range map[string]string{"legacy": l, "baseline": b} {
			if !strings.Contains(s, "CREATE TABLE "+svc+".") {
				return rep, fmt.Errorf("%s: the %s dump has no table of schema %s (a failed dump?)", svc, side, svc)
			}
		}
		rep.Tables += strings.Count(l, "\nCREATE TABLE ")
		if l != b {
			onlyL, onlyB := lineDiff(l, b)
			rep.Mismatches = append(rep.Mismatches, Mismatch{Service: svc, Object: svc, Check: "schema", Legacy: onlyL, New: onlyB})
		}

		_, su, err := scratch(dsns, d)
		if err != nil {
			return rep, err
		}
		lf, err := schemadump.Facts(ctx, lconn, svc)
		if err != nil {
			return rep, fmt.Errorf("%s: legacy facts: %w", svc, err)
		}
		sconn, err := pgx.Connect(ctx, su)
		if err != nil {
			return rep, fmt.Errorf("%s: scratch: %w", svc, err)
		}
		bf, err := schemadump.Facts(ctx, sconn, svc)
		sconn.Close(ctx)
		if err != nil {
			return rep, fmt.Errorf("%s: scratch facts: %w", svc, err)
		}
		if lf, bf = expectedFacts(lf, svc), expectedFacts(bf, svc); lf != bf {
			onlyL, onlyB := lineDiff(lf, bf)
			rep.Mismatches = append(rep.Mismatches, Mismatch{Service: svc, Object: svc, Check: "facts", Legacy: onlyL, New: onlyB})
		}
	}
	return rep, nil
}

// expectedFacts drops what VerifySchema allows to differ: the role's LOGIN attribute and public's ACL.
func expectedFacts(facts, svc string) string {
	var b strings.Builder
	for _, l := range strings.SplitAfter(facts, "\n") {
		if l == "" || strings.HasPrefix(l, "public_acl ") {
			continue
		}
		l = strings.Replace(l, "role svc_"+svc+" login=true ", "role svc_"+svc+" login=* ", 1)
		l = strings.Replace(l, "role svc_"+svc+" login=false ", "role svc_"+svc+" login=* ", 1)
		b.WriteString(l)
	}
	return b.String()
}

// lineDiff returns the lines only a has and only b has (multiset difference), each joined by newlines, at most
// 40 lines each.
func lineDiff(a, b string) (string, string) {
	count := map[string]int{}
	for _, l := range strings.Split(a, "\n") {
		count[l]++
	}
	for _, l := range strings.Split(b, "\n") {
		count[l]--
	}
	var onlyA, onlyB []string
	for l, n := range count {
		for ; n > 0; n-- {
			onlyA = append(onlyA, l)
		}
		for ; n < 0; n++ {
			onlyB = append(onlyB, l)
		}
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	cut := func(s []string) string {
		if len(s) > 40 {
			s = append(s[:40], fmt.Sprintf("… %d more", len(s)-40))
		}
		return strings.Join(s, "\n")
	}
	return cut(onlyA), cut(onlyB)
}
