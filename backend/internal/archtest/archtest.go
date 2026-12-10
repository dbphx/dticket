// Package archtest holds the static architecture checks of the backend (spec 2026-12-09-db-per-service §7
// "Static"): no service's Go code names another service's relations. Every service owns its own database
// since GO-API-147, so a schema-qualified name of another service (catalog.event in commerce's code) is a
// `relation does not exist` in production, which the combined test database (StartPG: the six schemas in one
// database) would hide.
package archtest

import (
	"go/ast"
	"go/token"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
)

// Services are the six service schemas (one database each, the schema name kept inside it).
var Services = []string{"identity", "catalog", "commerce", "waitingroom", "ticketing", "notification"}

// createRe matches a schema-qualified object a migration creates: CREATE (TABLE|VIEW|MATERIALIZED VIEW|SEQUENCE|
// TYPE|FUNCTION|INDEX) <schema>.<name> (pg_dump's spelling in the baselines, and the hand-written forms of the
// later chain files: OR REPLACE, UNLOGGED, UNIQUE, IF NOT EXISTS).
var createRe = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:UNLOGGED\s+)?(?:UNIQUE\s+)?` +
	`(?:TABLE|VIEW|MATERIALIZED\s+VIEW|SEQUENCE|TYPE|FUNCTION|INDEX)\s+(?:IF\s+NOT\s+EXISTS\s+)?` +
	`"?([a-z_][a-z0-9_]*)"?\."?([a-z_][a-z0-9_]*)"?`)

// Vocabulary is the set of real relations (tables, views, sequences, types, functions, indexes) of the service
// schemas, "<schema>.<object>" → schema, extracted from the .sql files of fsys (the six chains: the
// 00001_baseline.sql files and every later migration). These are the only names the scan knows: a schema name
// alone (a topic dticket.commerce.order.v1, a gRPC method, a consumer group) is never a finding.
func Vocabulary(fsys ...fs.FS) map[string]string {
	known := map[string]bool{}
	for _, s := range Services {
		known[s] = true
	}
	out := map[string]string{}
	for _, f := range fsys {
		_ = fs.WalkDir(f, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sql") {
				return err
			}
			b, err := fs.ReadFile(f, path)
			if err != nil {
				return err
			}
			for _, m := range createRe.FindAllStringSubmatch(string(b), -1) {
				schema, name := strings.ToLower(m[1]), strings.ToLower(m[2])
				if known[schema] {
					out[schema+"."+name] = schema
				}
			}
			return nil
		})
	}
	return out
}

// Shared marks a package no service owns: it must use unqualified names only (the caller's search_path decides
// the schema).
const Shared = ""

// Owner maps a package directory (relative to backend/, a prefix on whole path segments; the longest wins) to
// the service whose database its SQL runs on. Projections belong to the reader (commerce.customer_proj is
// commerce's). A directory under internal/ or cmd/ with no entry fails the scan: every new package is
// classified on purpose.
var Owner = map[string]string{
	// commerce: orders, payments, holds, the inventory, the admission guard, risk
	"internal/orders":      "commerce",
	"internal/guard":       "commerce",
	"internal/payments":    "commerce",
	"internal/inventory":   "commerce",
	"internal/commerce":    "commerce",
	"internal/risk":        "commerce",
	"internal/idempotency": "commerce",
	"internal/ratelimit":   "commerce",
	"cmd/commerce":         "commerce",
	"cmd/api":              "commerce", // the deprecated alias of cmd/commerce
	// waiting room
	"internal/wr": "waitingroom",
	"cmd/queue":   "waitingroom",
	// catalog: the public catalog, the backoffice catalog API, cover images
	"internal/catalog":      "catalog",
	"internal/catalogadmin": "catalog",
	"internal/media":        "catalog",
	"cmd/catalog":           "catalog",
	// identity
	"internal/identity": "identity",
	"cmd/identity":      "identity",
	// ticketing: tickets, check-in
	"internal/tickets": "ticketing",
	"internal/checkin": "ticketing",
	"cmd/ticketing":    "ticketing",
	// notification: the ticket e-mail
	"internal/notification": "notification",
	"internal/mail":         "notification",
	"cmd/notification":      "notification",
	// shared: unqualified names only
	"internal/api":       Shared,
	"internal/archtest":  Shared,
	"internal/blocklist": Shared,
	"internal/contracts": Shared,
	"internal/eventlog":  Shared,
	"internal/htmlsafe":  Shared,
	"internal/jobs":      Shared,
	"internal/outbox":    Shared,
	"internal/pgerr":     Shared,
	"internal/platform":  Shared,
	"internal/saga":      Shared,
	"internal/testkit":   Shared,
	"cmd/devtls":         Shared,
	"cmd/eventlog":       Shared,
	"cmd/kafkatopics":    Shared,
	"cmd/keys":           Shared,
	"cmd/migrate":        Shared,
	"cmd/routes":         Shared,
}

// OwnerOf returns the owner of the package directory dir (Owner's longest prefix on whole segments); ok is
// false when no entry covers it.
func OwnerOf(dir string) (owner string, ok bool) {
	best := -1
	for prefix, o := range Owner {
		if (dir == prefix || strings.HasPrefix(dir, prefix+"/")) && len(prefix) > best {
			best, owner, ok = len(prefix), o, true
		}
	}
	return owner, ok
}

// Finding is a string literal of a package owned by Service that names Relation of another schema.
type Finding struct {
	Pos      token.Position
	Relation string
	Service  string
}

func (f Finding) String() string {
	owner := f.Service
	if owner == Shared {
		owner = "a shared package"
	}
	return f.Pos.String() + ": " + owner + " names " + f.Relation + " (another service's database)"
}

// Scan reports the string literals of file (owned by service, Shared for none) that name a relation of vocab
// whose schema is not service's.
func Scan(fset *token.FileSet, file *ast.File, service string, vocab map[string]string) []Finding {
	var out []Finding
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		for _, rel := range Relations(s, vocab) {
			if vocab[rel] != service {
				out = append(out, Finding{Pos: fset.Position(lit.Pos()), Relation: rel, Service: service})
			}
		}
		return true
	})
	return out
}

// Relations returns the relations of vocab that s names: an occurrence preceded by neither a letter, a digit
// nor "." and followed by none of a letter, a digit, "_", "." or "-" (so "dticket.commerce.order.v1",
// "catalog.event.state" or "commerce.orders_customer_created" name none).
func Relations(s string, vocab map[string]string) []string {
	var out []string
	lower := strings.ToLower(s)
	for rel := range vocab {
		for from := 0; ; {
			i := strings.Index(lower[from:], rel)
			if i < 0 {
				break
			}
			i += from
			end := i + len(rel)
			from = i + 1
			if i > 0 && (isAlnum(lower[i-1]) || lower[i-1] == '.') {
				continue
			}
			if end < len(lower) && (isAlnum(lower[end]) || strings.IndexByte("_.-", lower[end]) >= 0) {
				continue
			}
			out = append(out, rel)
			break
		}
	}
	return out
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
