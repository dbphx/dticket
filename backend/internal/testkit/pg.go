package testkit

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/migrations"
)

// ServicePassword is the LOGIN password ServiceURL gives the svc_* roles of a test database.
const ServicePassword = "svc-test"

// TestSearchPath is the search_path of StartPG's URL: commerce's tables first (its outbox, job, audit_log and
// its inventory ticket_type win over the same names elsewhere: the shape of commerce's DSN, which most int
// tests exercise), then catalog's (unambiguous fixtures: event, show, venue …; catalog's own ticket_type,
// outbox, job and audit_log need CatalogURL), then waitingroom's (unambiguous fixtures: waiting_room_session …;
// the waiting room's own outbox and audit_log need WaitingRoomURL), then public (empty: the baselines lock it).
const TestSearchPath = "commerce,catalog,waitingroom,public"

// TestDatabase is StartPG's database: the six service baselines composed into one database (spec §3.1).
const TestDatabase = "dticket_test"

// startContainer starts postgres:16-alpine (superuser dticket, database db) and returns the superuser's URL.
func startContainer(t testing.TB, db string) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase(db), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("pg url: %v", err)
	}
	return base
}

// StartPG starts postgres:16-alpine, applies the six service baselines (migrations.UpService, each in its own
// schema) to one database TestDatabase and returns the owner's URL with search_path TestSearchPath.
func StartPG(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	base := startContainer(t, TestDatabase)
	for _, d := range migrations.Services() {
		if err := migrations.UpService(ctx, d, base); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	return withSearchPath(t, base, "", TestSearchPath)
}

// ServiceDBs is one postgres instance holding every database of migrations.Databases, each created by
// migrations.CreateDatabases (database, role svc_<db>, ACL), the service ones migrated to their head, every
// role LOGIN with ServicePassword: the real per-service topology on one instance.
type ServiceDBs struct{ owner map[string]string }

// StartServiceDBs starts postgres:16-alpine and builds ServiceDBs on it.
func StartServiceDBs(t testing.TB) *ServiceDBs {
	t.Helper()
	ctx := context.Background()
	base := startContainer(t, "postgres")
	dsns := migrations.ServiceDSNs{}
	var roles []string
	for _, d := range migrations.Databases {
		dsns[d.Name] = withDatabase(t, base, d.Name)
		roles = append(roles, d.Role())
	}
	if err := migrations.CreateDatabases(ctx, dsns); err != nil {
		t.Fatalf("create databases: %v", err)
	}
	for _, d := range migrations.Services() {
		if err := migrations.UpService(ctx, d, dsns[d.Name]); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	if err := migrations.SeedRoles(ctx, base, ServicePassword, roles...); err != nil {
		t.Fatalf("seed roles: %v", err)
	}
	return &ServiceDBs{owner: dsns}
}

// Owner is the owner URL (the migration owner, no search_path) of database db: its <DB>_OWNER_DATABASE_URL.
func (s *ServiceDBs) Owner(db string) string {
	u, ok := s.owner[db]
	if !ok {
		panic(fmt.Sprintf("testkit.ServiceDBs: unknown database %q", db))
	}
	return u
}

// Service is the URL of service svc's database for role svc_<svc> with search_path=<svc>: the shape of the
// service's own DATABASE_URL.
func (s *ServiceDBs) Service(t testing.TB, svc string) string {
	t.Helper()
	d, ok := migrations.Lookup(svc)
	if !ok || d.Kind != migrations.KindService {
		t.Fatalf("ServiceDBs.Service: %q is not a service database", svc)
	}
	return withSearchPath(t, s.Owner(svc), d.Role(), svc)
}

// withDatabase is raw with its database replaced by db.
func withDatabase(t testing.TB, raw, db string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		t.Fatalf("pg url %q: %v", raw, err)
	}
	u.Path = "/" + db
	return u.String()
}

// CatalogURL is baseURL (the owner) with catalog's tables first (its ticket_type definitions, outbox, job,
// audit_log), then commerce's and public's for fixtures: catalog's code in a test that also runs commerce's on
// StartPG's URL. (cmd/catalog's own test runs on the real svc_catalog DSN, search_path catalog only.)
func CatalogURL(t testing.TB, baseURL string) string {
	t.Helper()
	return withSearchPath(t, baseURL, "", "catalog,commerce,public")
}

// WaitingRoomSearchPath is WaitingRoomURL's search_path: the waiting room's tables first (its outbox, audit_log,
// job …: the shape of the queue's DSN, search_path=waitingroom), then commerce's and catalog's for fixtures.
const WaitingRoomSearchPath = "waitingroom,commerce,catalog,public"

// WaitingRoomURL is baseURL (the owner) with WaitingRoomSearchPath: the queue's code in a test that also seeds
// commerce's or catalog's rows unqualified. (cmd/queue's own tests run on the real svc_waitingroom DSN.)
func WaitingRoomURL(t testing.TB, baseURL string) string {
	t.Helper()
	return withSearchPath(t, baseURL, "", WaitingRoomSearchPath)
}

// ServiceURL returns the URL of baseURL's database for role svc_<schema> with search_path=<schema> (the
// shape of a service's DATABASE_URL). It gives the service roles LOGIN with ServicePassword first.
func ServiceURL(t testing.TB, baseURL, schema string) string {
	t.Helper()
	known := false
	for _, s := range migrations.Schemas {
		known = known || s.Schema == schema
	}
	if !known {
		t.Fatalf("ServiceURL: unknown schema %q", schema)
	}
	if err := migrations.SeedRoles(context.Background(), baseURL, ServicePassword); err != nil {
		t.Fatalf("seed roles: %v", err)
	}
	return withSearchPath(t, baseURL, "svc_"+schema, schema)
}

// withSearchPath sets search_path (and, when user is set, the user with ServicePassword) on a postgres URL.
func withSearchPath(t testing.TB, raw, user, searchPath string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		t.Fatalf("pg url %q: %v", raw, err)
	}
	if user != "" {
		u.User = url.UserPassword(user, ServicePassword)
	}
	q := u.Query()
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String()
}

// OnCatalogPath points tx at catalog's tables first (SET LOCAL search_path, the shape of CatalogURL): a test
// on StartPG's URL (commerce's tables first) that runs catalog's code in tx, e.g. catalog.BuildEventState.
func OnCatalogPath(t testing.TB, tx pgx.Tx) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `SET LOCAL search_path = catalog, commerce, public`); err != nil {
		t.Fatalf("catalog search_path: %v", err)
	}
}

// CatalogPool is a second pool on pool's database with CatalogURL's search_path (catalog's code beside
// commerce's in one test), closed at the end of the test.
func CatalogPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = "catalog,commerce,public"
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("catalog pool: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

// ApplyOps runs the rollback script migrations/ops/<name> as the owner on baseURL's database (as the runbook
// does by hand): a test of a rollback mode (WR_ORDER_EVENTS=outbox, GUARD_QUEUE_SOURCE=wrpg …) gets exactly the
// grants and tables the script gives.
func ApplyOps(t testing.TB, baseURL, name string) {
	t.Helper()
	b, err := migrations.OpsFS.ReadFile("ops/" + name)
	if err != nil {
		t.Fatalf("ops %s: %v", name, err)
	}
	conn, err := pgx.Connect(context.Background(), withSearchPath(t, baseURL, "", "public"))
	if err != nil {
		t.Fatalf("ops %s: %v", name, err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), string(b)); err != nil {
		t.Fatalf("ops %s: %v", name, err)
	}
}
