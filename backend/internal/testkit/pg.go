package testkit

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/migrations"
)

// ServicePassword is the LOGIN password ServiceURL gives the svc_* roles of a test database.
const ServicePassword = "svc-test"

// StartPG starts postgres:16-alpine, applies every migration chain (legacy, then each service schema) and
// returns the owner's URL with search_path=public: the DSN of the processes that still use the legacy tables
// (the owner role's own default lists the service schemas first).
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
	return withSearchPath(t, base, "", "public")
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
