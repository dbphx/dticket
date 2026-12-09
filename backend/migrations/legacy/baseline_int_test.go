//go:build int

package legacy_test

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/migrations"
	"github.com/dticket/backend/migrations/legacy"
	"github.com/dticket/backend/migrations/schemadump"
	"github.com/dticket/backend/migrations/schemadump/tcdump"
)

var update = flag.Bool("update", false, "TestGenerateBaselines: rewrite migrations/<svc>/00001_baseline.sql from the legacy chains")

// legacyPins are the final legacy versions the baselines represent (spec §3.2, plan Global Constraints).
var legacyPins = map[string]int64{
	"public": 31, "identity": 3, "catalog": 3, "commerce": 13, "waitingroom": 6, "ticketing": 8, "notification": 3,
}

// The public_acl fact of schemadump.Facts: PG16's default (database owner all, PUBLIC usage) in the legacy
// database, and what a baseline's `REVOKE ALL ON SCHEMA public FROM PUBLIC` leaves.
const (
	legacyPublicACL   = "public_acl {pg_database_owner=UC/pg_database_owner,=U/pg_database_owner}\n"
	baselinePublicACL = "public_acl {pg_database_owner=UC/pg_database_owner}\n"
)

// pgContainer is one postgres:16-alpine testcontainer (owner dticket) and its base URL (database dticket).
type pgContainer struct {
	c    *tcpg.PostgresContainer
	base string
}

func startContainer(t testing.TB) pgContainer {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	return pgContainer{c: c, base: base}
}

// url is the owner's URL of database db.
func (p pgContainer) url(t testing.TB, db string) string {
	t.Helper()
	u, err := url.Parse(p.base)
	require.NoError(t, err)
	u.Path = "/" + db
	return u.String()
}

// createDB creates database db and returns its owner URL.
func (p pgContainer) createDB(t testing.TB, db string) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.base)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{db}.Sanitize())
	require.NoError(t, err)
	return p.url(t, db)
}

func (p pgContainer) connect(t testing.TB, db string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.url(t, db))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

// legacyBuilt is one container whose database "legacy" is built by legacy.UpAll (every chain, at the pins).
// Shared by the read-only tests of this file (UpAll is the slow part), so no single test's cleanup may end it:
// TestMain terminates it when the test binary exits.
var (
	legacyOnce sync.Once
	legacyPG   pgContainer
	legacyErr  error
	legacyStop func()
)

func legacyDB(t *testing.T) pgContainer {
	t.Helper()
	legacyOnce.Do(func() {
		ctx := context.Background()
		c, err := tcpg.Run(ctx, "postgres:16-alpine",
			tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
			tcpg.BasicWaitStrategies())
		if err != nil {
			legacyErr = err
			return
		}
		legacyStop = func() { _ = testcontainers.TerminateContainer(c) }
		base, err := c.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			legacyErr = err
			return
		}
		p := pgContainer{c: c, base: base}
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			legacyErr = err
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "CREATE DATABASE legacy"); err != nil {
			legacyErr = err
			return
		}
		u, _ := url.Parse(base)
		u.Path = "/legacy"
		if err := legacy.UpAll(ctx, u.String()); err != nil {
			legacyErr = fmt.Errorf("legacy.UpAll: %w", err)
			return
		}
		legacyPG = p
	})
	require.NoError(t, legacyErr)
	return legacyPG
}

func TestMain(m *testing.M) {
	flag.Parse()
	code := m.Run()
	if legacyStop != nil {
		legacyStop()
	}
	os.Exit(code)
}

func serviceNames() []string {
	var out []string
	for _, d := range migrations.Services() {
		out = append(out, d.Name)
	}
	return out
}

// requireSameText fails when want != got, printing the first differing line with context and the lines only
// one side has (a multiset difference: enough to read a schema diff without a diff library).
func requireSameText(t *testing.T, want, got, wantName, gotName string) {
	t.Helper()
	if want == got {
		return
	}
	a, b := strings.Split(want, "\n"), strings.Split(got, "\n")
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s and %s differ from line %d:\n", wantName, gotName, i+1)
	for j := max(0, i-3); j < i; j++ {
		fmt.Fprintf(&msg, "    %s\n", a[j])
	}
	for j := i; j < min(len(a), i+5); j++ {
		fmt.Fprintf(&msg, "  - %s\n", a[j])
	}
	for j := i; j < min(len(b), i+5); j++ {
		fmt.Fprintf(&msg, "  + %s\n", b[j])
	}
	count := map[string]int{}
	for _, l := range a {
		count[l]++
	}
	for _, l := range b {
		count[l]--
	}
	keys := make([]string, 0, len(count))
	for l, n := range count {
		if n != 0 {
			keys = append(keys, l)
		}
	}
	sort.Strings(keys)
	fmt.Fprintf(&msg, "lines only in %s (-) / %s (+):\n", wantName, gotName)
	for _, l := range keys {
		sign := "-"
		if count[l] < 0 {
			sign = "+"
		}
		fmt.Fprintf(&msg, "  %s %s\n", sign, l)
	}
	t.Fatal(msg.String())
}

// sqlOpen opens u with search_path pinned to searchPath (a startup parameter).
func sqlOpen(u, searchPath string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(u)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeParams["search_path"] = searchPath
	return stdlib.OpenDB(*cfg), nil
}

// extensionsIn lists the extensions installed in schema (pg_dump -n leaves them out).
func extensionsIn(t *testing.T, conn *pgx.Conn, schema string) []string {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT e.extname FROM pg_extension e
JOIN pg_namespace n ON n.oid = e.extnamespace WHERE n.nspname = $1 ORDER BY 1`, schema)
	require.NoError(t, err)
	exts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return exts
}

func baselinePath(svc string) string { return filepath.Join("..", svc, "00001_baseline.sql") }

var dollarQuote = regexp.MustCompile(`\$[A-Za-z_]*\$`)

// TestGenerateBaselines builds each service's 00001_baseline.sql from the legacy chains (pg_dump inside the
// container, schemadump.Baseline). With -update it writes the files; without, the committed files must equal
// what it would write (a stale or hand-edited baseline fails).
func TestGenerateBaselines(t *testing.T) {
	ctx := context.Background()
	L := legacyDB(t)
	conn := L.connect(t, "legacy")
	for _, d := range migrations.Services() {
		raw, err := tcdump.DumpRaw(ctx, L.c, "legacy", d.Name)
		require.NoError(t, err)
		source := fmt.Sprintf("legacy chains public %d, %s %d", legacyPins["public"], d.Name, legacyPins[d.Name])
		got, err := schemadump.Baseline(raw, d.Name, source, extensionsIn(t, conn, d.Name))
		require.NoError(t, err, d.Name)

		// what the brief asks to review by eye, asserted
		require.NotContains(t, got, "OWNER TO", d.Name)
		require.NotContains(t, got, "dticket", d.Name)
		require.Contains(t, got, "-- +goose Up\n", d.Name)
		require.Contains(t, got, "the baseline is not reversible: drop the database", d.Name)
		inBlock := false
		for i, line := range strings.Split(got, "\n") {
			switch line {
			case "-- +goose StatementBegin":
				inBlock = true
			case "-- +goose StatementEnd":
				inBlock = false
			default:
				if dollarQuote.MatchString(line) {
					require.True(t, inBlock, "%s line %d: dollar-quoted body outside StatementBegin/End: %s", d.Name, i+1, line)
				}
			}
		}

		path := baselinePath(d.Name)
		if *update {
			require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
			continue
		}
		want, err := os.ReadFile(path)
		require.NoError(t, err)
		requireSameText(t, string(want), got, path, "generated "+d.Name)
	}
}

// TestBaselineMatchesLegacy: per service, the baseline alone (version 1, never later migrations) on a fresh
// database of another container builds the same schema as the legacy chains: normalised pg_dump -n <svc>
// equal, and the facts pg_dump -n leaves out (extensions in the schema, svc_<svc>'s settings, the schema's
// default privileges) equal. The fresh container has none of the legacy roles: each baseline creates its own.
func TestBaselineMatchesLegacy(t *testing.T) {
	ctx := context.Background()
	L := legacyDB(t)
	F := startContainer(t)
	legacyConn := L.connect(t, "legacy")
	for _, d := range migrations.Services() {
		t.Run(d.Name, func(t *testing.T) {
			db := "fresh_" + d.Name
			require.NoError(t, migrations.UpServiceTo(ctx, d, F.createDB(t, db), 1))

			want, err := tcdump.Dump(ctx, L.c, "legacy", d.Name)
			require.NoError(t, err)
			got, err := tcdump.Dump(ctx, F.c, db, d.Name)
			require.NoError(t, err)
			require.Contains(t, want, "CREATE TABLE "+d.Name+".outbox")
			requireSameText(t, want, got, "legacy/"+d.Name, db+"/"+d.Name)

			wantF, err := schemadump.Facts(ctx, legacyConn, d.Name)
			require.NoError(t, err)
			gotF, err := schemadump.Facts(ctx, F.connect(t, db), d.Name)
			require.NoError(t, err)
			require.Contains(t, wantF, "role_setting svc_"+d.Name)
			require.Contains(t, wantF, "default_acl ")
			require.Contains(t, wantF, "role svc_"+d.Name+" login=false")
			// the one intended difference (spec §3.2): the legacy database kept PG16's default USAGE for PUBLIC
			// on schema public (its bookkeeping tables lived there); a baseline revokes everything from PUBLIC
			require.Contains(t, wantF, legacyPublicACL)
			wantF = strings.Replace(wantF, legacyPublicACL, baselinePublicACL, 1)
			requireSameText(t, wantF, gotF, "legacy facts "+d.Name, db+" facts")
		})
	}
}

// gooseRows counts each service schema's goose_db_version rows.
func gooseRows(t *testing.T, conn *pgx.Conn) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, s := range serviceNames() {
		var n int
		require.NoError(t, conn.QueryRow(context.Background(),
			fmt.Sprintf("SELECT count(*) FROM %s.goose_db_version", pgx.Identifier{s}.Sanitize())).Scan(&n))
		out[s] = n
	}
	return out
}

// headDB is one database with every service chain applied to its head (UpService), in a container of its own.
func headDB(t *testing.T) (pgContainer, string) {
	t.Helper()
	ctx := context.Background()
	P := startContainer(t)
	u := P.createDB(t, "composed")
	for _, d := range migrations.Services() {
		require.NoError(t, migrations.UpService(ctx, d, u), d.Name)
	}
	return P, u
}

// TestBaselinesComposable: the six chains apply into one database (distinct schemas: the combined test DB of
// spec §3.1), and a repeat run applies nothing.
func TestBaselinesComposable(t *testing.T) {
	ctx := context.Background()
	P, u := headDB(t)
	conn := P.connect(t, "composed")
	before := gooseRows(t, conn)
	for _, s := range serviceNames() {
		require.Greater(t, before[s], 1, s) // version 0 + the baseline at least
	}
	for _, d := range migrations.Services() {
		require.NoError(t, migrations.UpService(ctx, d, u), d.Name)
	}
	require.Equal(t, before, gooseRows(t, conn))
}

// TestNoCrossSchemaDependency: in the legacy-built database, no object of a service schema depends on an object
// of another service schema or of public (foreign keys, and every pg_depend edge: column types, functions,
// sequences owned by, defaults, triggers). Such an edge could not survive the split into databases.
func TestNoCrossSchemaDependency(t *testing.T) {
	ctx := context.Background()
	L := legacyDB(t)
	conn := L.connect(t, "legacy")
	svcs := serviceNames()

	rows, err := conn.Query(ctx, `SELECT c.conname || ': ' || c.conrelid::regclass::text || ' -> ' || c.confrelid::regclass::text
FROM pg_constraint c
JOIN pg_class a ON a.oid = c.conrelid JOIN pg_namespace an ON an.oid = a.relnamespace
JOIN pg_class b ON b.oid = c.confrelid JOIN pg_namespace bn ON bn.oid = b.relnamespace
WHERE c.contype = 'f' AND an.nspname = ANY($1) AND bn.nspname <> an.nspname
ORDER BY 1`, svcs)
	require.NoError(t, err)
	fks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, fks, "foreign keys across schemas")

	rows, err = conn.Query(ctx, `SELECT DISTINCT a.type || ' ' || a.identity || ' -> ' || b.type || ' ' || b.identity
FROM pg_depend d,
  LATERAL pg_identify_object(d.classid, d.objid, d.objsubid) a,
  LATERAL pg_identify_object(d.refclassid, d.refobjid, d.refobjsubid) b
WHERE a.schema = ANY($1) AND b.schema IS DISTINCT FROM a.schema AND (b.schema = ANY($1) OR b.schema = 'public')
ORDER BY 1`, svcs)
	require.NoError(t, err)
	deps, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, deps, "pg_depend edges across schemas")

	// the same query sees the edges inside a schema (FKs, owned sequences, citext columns): an empty result
	// above is not a query that matches nothing
	var inside int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_depend d,
  LATERAL pg_identify_object(d.classid, d.objid, d.objsubid) a,
  LATERAL pg_identify_object(d.refclassid, d.refobjid, d.refobjsubid) b
WHERE a.schema = ANY($1) AND b.schema = a.schema AND a.type <> b.type`, svcs).Scan(&inside))
	require.Greater(t, inside, 100)
}

// TestEveryTableHasReplicaIdentity: at each chain's head, every table of the six schemas has a primary key or
// REPLICA IDENTITY FULL / USING INDEX (logical replication of the live-prod path, spec §6.2).
func TestEveryTableHasReplicaIdentity(t *testing.T) {
	ctx := context.Background()
	P, _ := headDB(t)
	conn := P.connect(t, "composed")
	rows, err := conn.Query(ctx, `SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = ANY($1) AND c.relkind IN ('r', 'p')
  AND NOT (c.relreplident = 'f'
    OR (c.relreplident = 'i' AND EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisreplident))
    OR (c.relreplident = 'd' AND EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'p')))
ORDER BY 1`, serviceNames())
	require.NoError(t, err)
	missing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, missing, "tables without a primary key or replica identity")
}

// TestBaselineDownRefuses: goose down from version 1 fails (the baseline's Down raises) and changes nothing.
func TestBaselineDownRefuses(t *testing.T) {
	ctx := context.Background()
	P := startContainer(t)
	for _, d := range migrations.Services() {
		t.Run(d.Name, func(t *testing.T) {
			db := "down_" + d.Name
			u := P.createDB(t, db)
			require.NoError(t, migrations.UpServiceTo(ctx, d, u, 1))
			before, err := tcdump.Dump(ctx, P.c, db, d.Name)
			require.NoError(t, err)

			sqlDB, err := sqlOpen(u, d.Name)
			require.NoError(t, err)
			defer sqlDB.Close()
			store, err := database.NewStore(database.DialectPostgres, d.Name+".goose_db_version")
			require.NoError(t, err)
			p, err := goose.NewProvider("", sqlDB, d.FS, goose.WithStore(store))
			require.NoError(t, err)
			_, err = p.Down(ctx)
			require.ErrorContains(t, err, "not reversible")

			v, err := p.GetDBVersion(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, v)
			after, err := tcdump.Dump(ctx, P.c, db, d.Name)
			require.NoError(t, err)
			requireSameText(t, before, after, "before down", "after down")
		})
	}
}

// frozenLegacy is every SQL file under migrations/legacy/ (spec §3.2: after the baseline commit nothing is added
// there; new migrations go to migrations/<svc>/00002_* onward).
var frozenLegacy = []string{
	"catalog/00001_init.sql", "catalog/00002_moved_rows.sql", "catalog/00003_job_claim_token.sql",
	"commerce/00001_init.sql", "commerce/00002_moved_rows.sql", "commerce/00003_wr_projection.sql",
	"commerce/00004_wr_revocation_expiry.sql", "commerce/00005_instance_heartbeat.sql",
	"commerce/00006_order_one_live_per_admission.sql", "commerce/00007_order_one_live_per_admission_index.sql",
	"commerce/00008_payment_unconfirmed.sql", "commerce/00009_refund_gateway_errors.sql",
	"commerce/00010_payment_gateway_alerts.sql", "commerce/00011_payment_gateway_health.sql",
	"commerce/00012_sales_report_indexes.sql", "commerce/00013_job_claim_token.sql",
	"identity/00001_init.sql", "identity/00002_customer_state_backfill.sql", "identity/00003_job_claim_token.sql",
	"notification/00001_init.sql", "notification/00002_send_jobs.sql", "notification/00003_job_claim_token.sql",
	"public/00001_waiting_room.sql", "public/00002_admin.sql", "public/00003_identity.sql",
	"public/00004_catalog.sql", "public/00005_checkout.sql", "public/00006_seatmap.sql",
	"public/00007_media_slug.sql", "public/00008_risk.sql", "public/00009_payment_awaiting_result.sql",
	"public/00010_payment_pending_code.sql", "public/00011_wr_session_event.sql", "public/00012_zones.sql",
	"public/00013_stop_sale_email.sql", "public/00014_email_one_per_order.sql", "public/00015_password_login.sql",
	"public/00016_contact_email.sql", "public/00017_outbox_relay.sql", "public/00018_schemas_roles.sql",
	"public/00019_ticketing_schema.sql", "public/00020_notification_schema.sql", "public/00021_customer_state.sql",
	"public/00022_identity_schema.sql", "public/00023_event_state.sql", "public/00024_sale_state_source.sql",
	"public/00025_inventory_split.sql", "public/00026_catalog_commerce_schemas.sql",
	"public/00027_sale_show_venue_address.sql", "public/00028_ticketing_legacy_adopt.sql",
	"public/00029_waitingroom_schema.sql", "public/00030_role_search_path.sql", "public/00031_job_claim_token.sql",
	"ticketing/00001_init.sql", "ticketing/00002_issue_jobs.sql", "ticketing/00003_order_state_src.sql",
	"ticketing/00004_ticket_model.sql", "ticketing/00005_checkin.sql", "ticketing/00006_checkin_scan.sql",
	"ticketing/00007_show_schedule.sql", "ticketing/00008_job_claim_token.sql",
	"waitingroom/00001_init.sql", "waitingroom/00002_projections.sql", "waitingroom/00003_events.sql",
	"waitingroom/00004_revocation_expiry.sql", "waitingroom/00005_hard_pause_auto.sql",
	"waitingroom/00006_job_claim_token.sql",
}

// TestLegacyChainFrozen: the SQL files under migrations/legacy/ are exactly the pinned list, and each chain's
// last version is its pin.
func TestLegacyChainFrozen(t *testing.T) {
	var got []string
	require.NoError(t, filepath.WalkDir(".", func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && strings.HasSuffix(path, ".sql") {
			got = append(got, filepath.ToSlash(path))
		}
		return nil
	}))
	sort.Strings(got)
	want := append([]string(nil), frozenLegacy...)
	sort.Strings(want)
	require.Equal(t, want, got)

	last := map[string]int64{}
	for _, f := range frozenLegacy {
		chain, name, _ := strings.Cut(f, "/")
		var v int64
		_, err := fmt.Sscanf(name, "%05d_", &v)
		require.NoError(t, err, f)
		last[chain] = max(last[chain], v)
	}
	require.Equal(t, legacyPins, last)
}

// TestUpServiceRefusesLegacyDB: the per-service chain never runs on the legacy monolith database.
func TestUpServiceRefusesLegacyDB(t *testing.T) {
	L := legacyDB(t)
	for _, d := range migrations.Services() {
		err := migrations.UpService(context.Background(), d, L.url(t, "legacy"))
		require.True(t, errors.Is(err, migrations.ErrLegacyDatabase), "%s: %v", d.Name, err)
		require.ErrorContains(t, err, "tools/dev/db-split/README.md")
	}
}

// TestUpServiceRefusesExternal: the Ory Kratos databases are migrated by their own tool.
func TestUpServiceRefusesExternal(t *testing.T) {
	var ext []migrations.Database
	for _, d := range migrations.Databases {
		if d.Kind == migrations.KindExternal {
			ext = append(ext, d)
		}
	}
	require.Len(t, ext, 2)
	for _, d := range ext {
		err := migrations.UpService(context.Background(), d, "postgres://unused@127.0.0.1:1/x")
		require.True(t, errors.Is(err, migrations.ErrExternalDatabase), "%s: %v", d.Name, err)
	}
}
