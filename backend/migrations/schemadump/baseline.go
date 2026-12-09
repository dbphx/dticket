package schemadump

import (
	"fmt"
	"regexp"
	"strings"
)

// tocHeader is the comment pg_dump's plain format writes before each TOC entry.
var tocHeader = regexp.MustCompile(`^-- Name: (.*); Type: (.*); Schema: (.*); Owner: (.*)$`)

// dollarQuote matches a dollar-quote delimiter ($$, $_$, $body$): such a body has inner semicolons, so goose
// must send the statement whole.
var dollarQuote = regexp.MustCompile(`\$[A-Za-z_]*\$`)

type tocEntry struct {
	name, typ string
	lines     []string
}

// Baseline turns raw (DumpRaw of schema in a database built by the legacy chains) into the goose migration
// migrations/<schema>/00001_baseline.sql. source names the legacy versions it represents (header comment);
// extensions are the extensions installed in schema (pg_dump -n leaves them out).
//
// Up = a header, then pg_dump's entries in pg_dump's order:
//   - header: role svc_<schema> NOLOGIN if absent, its search_path, CREATE SCHEMA IF NOT EXISTS (UpService
//     creates it before goose, for goose's table; the header keeps the file self-contained), the schema's
//     grants, REVOKE ALL ON SCHEMA public FROM PUBLIC, `SET LOCAL check_function_bodies = false` (pg_dump's own
//     preamble setting: a LANGUAGE sql body may name a table pg_dump creates later; goose runs the file in one
//     transaction, so LOCAL scopes it to the baseline), then CREATE EXTENSION … WITH SCHEMA per extension (no IF NOT EXISTS);
//   - dropped: the preamble and trailer (session SET lines, set_config, \restrict / \unrestrict, comments),
//     the SCHEMA entry (in the header), and every non-ACL entry of <schema>.goose_db_version (goose creates
//     that table before it runs version 1; its grants stay, so they match the legacy table's);
//   - DEFAULT ACL entries lose `FOR ROLE dticket` (the owner of the target database runs them);
//   - an entry with a dollar-quoted body is wrapped in StatementBegin / StatementEnd.
//
// Down always refuses: an empty database is dropped as a whole, a non-empty one never by a migration.
func Baseline(raw, schema, source string, extensions []string) (string, error) {
	lines := strings.Split(raw, "\n")
	var entries []tocEntry
	cur := -1 // index into entries; -1 = outside any entry (preamble, trailer)
	for i := 0; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], " \t\r")
		if l == "--" && i+2 < len(lines) && strings.TrimRight(lines[i+2], " \t\r") == "--" &&
			strings.HasPrefix(lines[i+1], "-- ") && (i == 0 || strings.TrimSpace(lines[i-1]) == "") {
			if m := tocHeader.FindStringSubmatch(strings.TrimRight(lines[i+1], " \t\r")); m != nil {
				entries = append(entries, tocEntry{name: m[1], typ: m[2]})
				cur = len(entries) - 1
			} else {
				cur = -1 // "PostgreSQL database dump", "… dump complete"
			}
			i += 2
			continue
		}
		if cur < 0 ||
			strings.HasPrefix(l, "SET ") && strings.HasSuffix(l, ";") ||
			strings.HasPrefix(l, "SELECT pg_catalog.set_config(") ||
			strings.HasPrefix(l, `\restrict`) || strings.HasPrefix(l, `\unrestrict`) {
			continue
		}
		entries[cur].lines = append(entries[cur].lines, l)
	}

	var body []string
	for _, e := range entries {
		text := strings.Trim(strings.Join(e.lines, "\n"), "\n")
		first, _, _ := strings.Cut(e.name, " ")
		switch {
		case e.typ == "SCHEMA":
			if e.name != schema || text != "CREATE SCHEMA "+schema+";" {
				return "", fmt.Errorf("unexpected SCHEMA entry %q: %q", e.name, text)
			}
			continue
		case e.typ != "ACL" && strings.HasPrefix(first, "goose_db_version"):
			continue
		case e.typ == "DEFAULT ACL":
			text = strings.ReplaceAll(text, "ALTER DEFAULT PRIVILEGES FOR ROLE dticket IN SCHEMA",
				"ALTER DEFAULT PRIVILEGES IN SCHEMA")
		}
		if text == "" {
			continue
		}
		if dollarQuote.MatchString(text) {
			text = "-- +goose StatementBegin\n" + text + "\n-- +goose StatementEnd"
		}
		body = append(body, text)
	}
	if len(body) == 0 {
		return "", fmt.Errorf("no entries for schema %s in the dump", schema)
	}

	role := "svc_" + schema
	var b strings.Builder
	fmt.Fprintf(&b, `-- +goose Up
-- Generated from the %s by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n %s, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN
    CREATE ROLE %s NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE %s SET search_path = %s;
CREATE SCHEMA IF NOT EXISTS %s;
REVOKE ALL ON SCHEMA %s FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA %s TO %s;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;
`, source, schema, role, role, role, schema, schema, schema, schema, role)
	for _, ext := range extensions {
		// no IF NOT EXISTS: an extension already installed in another schema must fail here, not later on a
		// column type <schema>.<ext> that does not exist
		fmt.Fprintf(&b, "CREATE EXTENSION %s WITH SCHEMA %s;\n", ext, schema)
	}
	for _, s := range body {
		b.WriteString("\n")
		b.WriteString(s)
		b.WriteString("\n")
	}
	b.WriteString(`
-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
`)
	return b.String(), nil
}
