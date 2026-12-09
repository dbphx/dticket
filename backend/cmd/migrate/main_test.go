package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/migrations"
)

// T1-M3 / review Minor 8: -seed runs only with APP_ENV=development or test (the api's explicit dev env),
// and never when NODE_ENV=production.
func TestSeedOnlyInDevEnv(t *testing.T) {
	for _, env := range []map[string]string{
		{"APP_ENV": "production"}, {"APP_ENV": "staging"}, {}, {"NODE_ENV": "development"},
		{"APP_ENV": "development", "NODE_ENV": "production"},
	} {
		require.Error(t, seedAllowed(env), env)
	}
	for _, env := range []map[string]string{{"APP_ENV": "development"}, {"APP_ENV": " test "}} {
		require.NoError(t, seedAllowed(env), env)
	}
}

// -down-to given explicitly must be ≥ 0 and alone; a negative value used to fall through to UpAll (final review M6).
func TestCheckDownTo(t *testing.T) {
	require.NoError(t, checkDownTo(false, 0, true), "not given: nothing to check")
	require.NoError(t, checkDownTo(true, 0, false))
	require.NoError(t, checkDownTo(true, 25, false))
	require.ErrorContains(t, checkDownTo(true, -1, false), "0 or more")
	require.ErrorContains(t, checkDownTo(true, 3, true), "cannot be combined")
}

// ownerEnv is an env with the owner URL of every registry database (one instance, database = its name).
func ownerEnv(except ...string) map[string]string {
	env := map[string]string{}
	skip := map[string]bool{}
	for _, e := range except {
		skip[e] = true
	}
	for _, d := range migrations.Databases {
		if !skip[d.Name] {
			env[d.OwnerEnv()] = "postgres://dticket:dticket@localhost:5443/" + d.Name
		}
	}
	return env
}

// runCode runs the command (never reaching a database in these cases) and returns its exit code and stderr.
func runCode(t *testing.T, env map[string]string, args ...string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, env, &out, &errb)
	return code, errb.String()
}

// spec §5: per-service mode when any <SVC>_OWNER_DATABASE_URL is set, legacy with DATABASE_URL only (or nothing:
// today's default URL), both → refused.
func TestPickMode(t *testing.T) {
	mode, err := pickMode(map[string]string{})
	require.NoError(t, err)
	require.Equal(t, "legacy", mode)
	require.Equal(t, "postgres://dticket:dticket@localhost:5432/dticket", legacyURL(map[string]string{}), "today's default")
	require.Equal(t, "postgres://x/y", legacyURL(map[string]string{"DATABASE_URL": "postgres://x/y"}))

	mode, err = pickMode(map[string]string{"DATABASE_URL": "postgres://x/dticket"})
	require.NoError(t, err)
	require.Equal(t, "legacy", mode)

	mode, err = pickMode(map[string]string{"COMMERCE_OWNER_DATABASE_URL": "postgres://x/commerce"})
	require.NoError(t, err)
	require.Equal(t, "services", mode)
	mode, err = pickMode(map[string]string{"KRATOS_STAFF_OWNER_DATABASE_URL": "postgres://x/kratos_staff"})
	require.NoError(t, err)
	require.Equal(t, "services", mode, "an external owner URL counts too")

	_, err = pickMode(map[string]string{"DATABASE_URL": "postgres://x/dticket", "CATALOG_OWNER_DATABASE_URL": "postgres://x/catalog"})
	require.ErrorContains(t, err, "DATABASE_URL")
	code, stderr := runCode(t, map[string]string{"DATABASE_URL": "postgres://x/dticket", "CATALOG_OWNER_DATABASE_URL": "postgres://x/catalog"})
	require.Equal(t, 2, code, stderr)
}

// A selected service without its owner URL is refused before any database is touched, naming the env var.
func TestServiceDSNsFromEnv_MissingSelected(t *testing.T) {
	dsns, err := migrations.ServiceDSNsFromEnv(ownerEnv("commerce"))
	require.NoError(t, err)
	require.NotContains(t, dsns, "commerce")
	require.Len(t, dsns, 7)

	_, err = selectServices("commerce", dsns)
	require.ErrorContains(t, err, "COMMERCE_OWNER_DATABASE_URL")
	_, err = selectServices("all", dsns)
	require.ErrorContains(t, err, "COMMERCE_OWNER_DATABASE_URL")
	code, stderr := runCode(t, ownerEnv("commerce"), "-service=commerce")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "COMMERCE_OWNER_DATABASE_URL")

	// the external ones are optional for all (prod adds them in the Ory phase)
	sel, err := selectServices("all", mustDSNs(t, ownerEnv("kratos_customer", "kratos_staff")))
	require.NoError(t, err)
	require.Equal(t, []string{"identity", "catalog", "commerce", "waitingroom", "ticketing", "notification"}, names(sel))
	sel, err = selectServices("commerce,catalog", dsns2(t))
	require.NoError(t, err)
	require.Equal(t, []string{"catalog", "commerce"}, names(sel), "registry order")

	_, err = selectServices("payments", dsns2(t))
	require.ErrorContains(t, err, "payments")

	// an owner URL must name its own database: a mixed-up DSN would migrate the wrong one
	env := ownerEnv()
	env["COMMERCE_OWNER_DATABASE_URL"] = "postgres://dticket:dticket@localhost:5441/catalog"
	_, err = migrations.ServiceDSNsFromEnv(env)
	require.ErrorContains(t, err, "COMMERCE_OWNER_DATABASE_URL")
	env["COMMERCE_OWNER_DATABASE_URL"] = "::not a url"
	_, err = migrations.ServiceDSNsFromEnv(env)
	require.ErrorContains(t, err, "COMMERCE_OWNER_DATABASE_URL")
}

// -service names an external database → exit 2 "external database: migrated by its own tool".
func TestServiceFlagRefusesExternal(t *testing.T) {
	_, err := selectServices("kratos_staff", dsns2(t))
	require.ErrorIs(t, err, migrations.ErrExternalDatabase)
	code, stderr := runCode(t, ownerEnv(), "-service=kratos_staff")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "external database: migrated by its own tool")
}

// Per-service mode refuses what only the legacy chains had, before touching a database.
func TestServicesModeRefusals(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-down-service=commerce"}, "-down-service"},
		{[]string{"-down-to=1"}, "-service=<svc>"},
		{[]string{"-down-to=1", "-service=all"}, "-service=<svc>"},
		{[]string{"-down-to=1", "-service=commerce,catalog"}, "one"},
		{[]string{"-down-to=0", "-service=commerce"}, "baseline"},
		{[]string{"-down-to=1", "-service=commerce", "-create-databases"}, "cannot be combined"},
	} {
		code, stderr := runCode(t, ownerEnv(), tc.args...)
		require.Equal(t, 2, code, tc.args)
		require.Contains(t, stderr, tc.want, tc.args)
	}
	// -backfill-event-state needs both pools' owner URLs
	code, stderr := runCode(t, ownerEnv("catalog"), "-service=commerce", "-backfill-event-state")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "CATALOG_OWNER_DATABASE_URL")
	// -create-databases is per-service only
	code, stderr = runCode(t, map[string]string{"DATABASE_URL": "postgres://x/dticket"}, "-create-databases")
	require.Equal(t, 2, code)
	require.Contains(t, stderr, "_OWNER_DATABASE_URL")
}

// The databases are grouped by instance (host:port) in registry order: -create-databases and the dev role seed
// run once per instance.
func TestInstances(t *testing.T) {
	dsns := migrations.ServiceDSNs{
		"commerce":     "postgres://dticket:dticket@pg-commerce:5432/commerce",
		"catalog":      "postgres://dticket:dticket@pg-wrcat:5432/catalog",
		"waitingroom":  "postgres://dticket:dticket@pg-wrcat/waitingroom",
		"identity":     "postgres://dticket:dticket@pg-core:5432/identity",
		"kratos_staff": "postgres://dticket:dticket@pg-core:5432/kratos_staff",
	}
	got, err := dsns.Instances()
	require.NoError(t, err)
	require.Equal(t, []migrations.Instance{
		{Addr: "pg-core:5432", Databases: []string{"identity", "kratos_staff"}},
		{Addr: "pg-wrcat:5432", Databases: []string{"catalog", "waitingroom"}},
		{Addr: "pg-commerce:5432", Databases: []string{"commerce"}},
	}, got)
}

func mustDSNs(t *testing.T, env map[string]string) migrations.ServiceDSNs {
	t.Helper()
	d, err := migrations.ServiceDSNsFromEnv(env)
	require.NoError(t, err)
	return d
}

func dsns2(t *testing.T) migrations.ServiceDSNs { return mustDSNs(t, ownerEnv()) }

func names(ds []migrations.Database) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Name)
	}
	return out
}

// The dev cutover modes (tools/dev/db-split/split.sh) run alone, in per-service mode, with LEGACY_DATABASE_URL
// when they read the legacy database: every other shape is refused (exit 2) before any database is touched.
func TestCutoverModesRefused(t *testing.T) {
	withLegacy := ownerEnv()
	withLegacy["LEGACY_DATABASE_URL"] = "postgres://dticket:dticket@localhost:5432/dticket"
	for _, c := range []struct {
		env  map[string]string
		args []string
		want string
	}{
		{ownerEnv(), []string{"-verify-copy"}, "LEGACY_DATABASE_URL"},
		{ownerEnv(), []string{"-verify-schema=/tmp/x"}, "LEGACY_DATABASE_URL"},
		{map[string]string{"LEGACY_DATABASE_URL": "postgres://x/dticket"}, []string{"-verify-copy"}, "owner URLs"},
		{map[string]string{"DATABASE_URL": "postgres://x/dticket"}, []string{"-schema-scratch"}, "owner URLs"},
		{withLegacy, []string{"-verify-copy", "-seed"}, "cannot be combined"},
		{withLegacy, []string{"-verify-copy", "-create-databases"}, "cannot be combined"},
		{withLegacy, []string{"-verify-copy", "-down-to=1", "-service=commerce"}, "cannot be combined"},
		{withLegacy, []string{"-verify-copy", "-schema-scratch"}, "one at a time"},
		{withLegacy, []string{"-verify-copy", "-service=kratos_staff"}, "external database"},
		{withLegacy, []string{"-verify-copy", "-service=nope"}, "unknown database"},
		{ownerEnv("commerce"), []string{"-schema-scratch", "-service=commerce"}, "COMMERCE_OWNER_DATABASE_URL is not set"},
	} {
		code, stderr := runCode(t, c.env, c.args...)
		require.Equal(t, 2, code, "%v: %s", c.args, stderr)
		require.Contains(t, stderr, c.want, c.args)
	}
}
