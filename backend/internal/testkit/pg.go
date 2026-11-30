package testkit

import (
	"context"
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
// the waiting room's own outbox and audit_log need WaitingRoomURL), then public (legacy history only).
const TestSearchPath = "commerce,catalog,waitingroom,public"

// StartPG starts postgres:16-alpine, applies every migration chain (legacy, then each service schema) and
// returns the owner's URL with search_path TestSearchPath.
func StartPG(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("pg url: %v", err)
	}
	if err := migrations.UpAll(ctx, base); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return withSearchPath(t, base, "", TestSearchPath)
}

// CatalogURL is baseURL (the owner) with catalog's tables first (its ticket_type definitions, outbox, job,
// audit_log), then commerce's and public's for fixtures: catalog's code in a test that also runs commerce's on
// StartPG's URL. (cmd/catalog's own test runs on the real svc_catalog DSN, search_path catalog only.)
func CatalogURL(t testing.TB, baseURL string) string {
	t.Helper()
	return withSearchPath(t, baseURL, "", "catalog,commerce,public")
}

// LegacyURL is baseURL (the owner) with search_path=public: the legacy goose chain's bookkeeping
// (public.goose_db_version).
func LegacyURL(t testing.TB, baseURL string) string {
	t.Helper()
	return withSearchPath(t, baseURL, "", "public")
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
