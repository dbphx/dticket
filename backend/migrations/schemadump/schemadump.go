// Package schemadump compares database schemas: a normalised `pg_dump --schema-only` of one schema (Normalize;
// the dump itself runs inside a postgres container, so the client matches the server: package tcdump for tests,
// tools/dev/db-split/split.sh for the cutover) plus the facts pg_dump -n leaves out (extensions in the schema, the
// service role's settings, the schema's default privileges). Tests use it to prove that a per-service baseline
// builds the same schema as the legacy chains; the cutover preflight (migrations.VerifySchema) uses it on the live
// legacy database. No testcontainers import here: cmd/migrate links this package.
package schemadump

import (
	"bufio"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Normalize drops what differs between two dumps of the same schema without being schema: `--` comment
// lines, blank lines, `SET …;` and `SELECT pg_catalog.set_config(…)` session settings, the `\restrict` /
// `\unrestrict` meta-commands (random key per run); and rewrites `ALTER DEFAULT PRIVILEGES FOR ROLE dticket IN
// SCHEMA` to `ALTER DEFAULT PRIVILEGES IN SCHEMA` (the owner's name is not part of the schema); and prints the
// boolean chains of `CREATE TRIGGER` lines flat (flattenBoolChains: a nested ((a OR b) OR c) and a flat
// (a OR b OR c) are the same condition, and a pg_dump/restore round trip turns the first into the second).
// Every kept line ends with a newline.
func Normalize(dump string) string {
	var b strings.Builder
	sc := bufio.NewScanner(strings.NewReader(dump))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t\r")
		switch {
		case line == "",
			strings.HasPrefix(line, "--"),
			strings.HasPrefix(line, "SET ") && strings.HasSuffix(line, ";"),
			strings.HasPrefix(line, "SELECT pg_catalog.set_config("),
			strings.HasPrefix(line, `\restrict`),
			strings.HasPrefix(line, `\unrestrict`):
			continue
		}
		line = strings.Replace(line, "ALTER DEFAULT PRIVILEGES FOR ROLE dticket IN SCHEMA",
			"ALTER DEFAULT PRIVILEGES IN SCHEMA", 1)
		if strings.HasPrefix(line, "CREATE TRIGGER ") {
			line = flattenBoolChains(line)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// Facts returns, as sorted lines, what `pg_dump -n <schema>` does not show but the schema depends on: the
// extensions installed in schema, the role svc_<schema> (its LOGIN and INHERIT attributes, and its settings from
// pg_db_role_setting: "*" = every database, "." = conn's database), the default privileges defined for schema
// (pg_default_acl), and the ACL of schema public of conn's database (the baselines lock it). Every line ends with
// a newline, as in Normalize.
func Facts(ctx context.Context, conn *pgx.Conn, schema string) (string, error) {
	queries := []struct{ name, sql string }{
		{"role", `SELECT rolname || ' login=' || rolcanlogin::text || ' inherit=' || rolinherit::text
FROM pg_roles WHERE rolname = 'svc_' || $1`},
		{"public_acl", `SELECT coalesce(nspacl::text, 'NULL') FROM pg_namespace WHERE nspname = 'public' AND $1::text IS NOT NULL`},
		{"extension", `SELECT e.extname || ' ' || e.extversion
FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
WHERE n.nspname = $1`},
		{"role_setting", `SELECT r.rolname || ' ' ||
  CASE WHEN s.setdatabase = 0 THEN '*'
       WHEN s.setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database()) THEN '.'
       ELSE coalesce((SELECT datname FROM pg_database WHERE oid = s.setdatabase), '?') END
  || ' ' || array_to_string(s.setconfig, ',')
FROM pg_db_role_setting s JOIN pg_roles r ON r.oid = s.setrole
WHERE r.rolname = 'svc_' || $1`},
		{"default_acl", `SELECT pg_get_userbyid(d.defaclrole) || ' ' || d.defaclobjtype::text || ' ' || d.defaclacl::text
FROM pg_default_acl d JOIN pg_namespace n ON n.oid = d.defaclnamespace
WHERE n.nspname = $1`},
	}
	var lines []string
	for _, q := range queries {
		rows, err := conn.Query(ctx, q.sql, schema)
		if err != nil {
			return "", fmt.Errorf("%s: %w", q.name, err)
		}
		vals, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return "", fmt.Errorf("%s: %w", q.name, err)
		}
		for _, v := range vals {
			lines = append(lines, q.name+" "+v)
		}
	}
	sort.Strings(lines)
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String(), nil
}
