package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const module = "github.com/dticket/backend/"

// sqlImports mark a package that runs SQL (pgx, the pool or the shared pool helpers).
var sqlImports = []string{"github.com/jackc/pgx/v5"}

// adaptersOnly is the reason of every importer of wr/adapters below.
const adaptersOnly = "wr/adapters' process adapters only (StaffAuth / Turnstile / environment); its waiting-room SQL is wired by cmd/queue alone"

// importAllowed lists the cross-service imports of SQL-running packages that are allowed, each with the reason
// it never executes the other service's SQL on the importer's pool. Keep it short: a new entry needs a reason a
// reviewer can check.
var importAllowed = map[string]string{
	// catalog.SaleSource locks commerce's own sale_event / sale_show (unqualified, on commerce's tx: the sale
	// lock is defined beside the sale state catalog snapshots); ErrSalesClosed / SaleState are values. No
	// catalog table is read since SALE_STATE_SOURCE=catalog was removed.
	"internal/orders -> internal/catalog":   "the sale lock on commerce's own sale projection, and its error / state values",
	"internal/payments -> internal/catalog": "the sale lock on commerce's own sale projection, and its error / state values",
	// wr/adapters mixes SQL-free process adapters (StaffAuth, Turnstile verifiers, IsProduction, metrics) with the
	// waiting room's availability projection; these importers use only the former
	"cmd/catalog -> internal/wr/adapters":                    adaptersOnly,
	"cmd/notification -> internal/wr/adapters":               adaptersOnly,
	"cmd/ticketing -> internal/wr/adapters":                  adaptersOnly,
	"internal/catalogadmin -> internal/wr/adapters":          adaptersOnly,
	"internal/checkin -> internal/wr/adapters":               adaptersOnly,
	"internal/commerce/app -> internal/wr/adapters":          adaptersOnly,
	"internal/commerce/commercehttp -> internal/wr/adapters": adaptersOnly,
	"internal/notification/admin -> internal/wr/adapters":    adaptersOnly,
	"internal/orders -> internal/wr/adapters":                adaptersOnly,
	"internal/tickets/http -> internal/wr/adapters":          adaptersOnly,
	// mail.ProvinceName: a static province table for the venue address in catalog's event-state snapshot
	"internal/catalog -> internal/mail": "mail.ProvinceName, a static lookup (no SQL)",
	// notifadmin.NewUnavailable: the 503 stand-in of /v1/admin/emails* on commerce (the gateway's backup server)
	"internal/commerce/app -> internal/notification/admin": "the 503 stand-in only (no SQL); the real routes are cmd/notification's",
}

type pkgInfo struct {
	owner   string
	imports map[string]bool
	sql     bool
}

// packages reads the non-test files under internal/ and cmd/: per directory its owner, its module imports and
// whether it runs SQL.
func packages(t *testing.T) map[string]*pkgInfo {
	t.Helper()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	out := map[string]*pkgInfo{}
	for _, top := range []string{"internal", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			p := out[rel]
			if p == nil {
				owner, _ := OwnerOf(rel) // unowned directories fail TestNoForeignSchemaSQL
				p = &pkgInfo{owner: owner, imports: map[string]bool{}}
				out[rel] = p
			}
			for _, im := range f.Imports {
				ip, _ := strconv.Unquote(im.Path.Value)
				for _, s := range sqlImports {
					if ip == s || strings.HasPrefix(ip, s+"/") {
						p.sql = true
					}
				}
				if strings.HasPrefix(ip, module) {
					p.imports[strings.TrimPrefix(ip, module)] = true
				}
			}
			return nil
		}))
	}
	return out
}

// TestNoForeignSQLPackageImport: a service's non-test code does not import another service's SQL-running
// package (GO-API-147 review M2). TestNoForeignSchemaSQL attributes a literal to the package that defines it,
// not to the pool it runs on: payments → tickets.AcceptInProcess wrote ticketing's tables from commerce's
// transaction without a foreign literal in payments. Shared packages (archtest.Shared) may be imported by
// anyone; their SQL is unqualified.
func TestNoForeignSQLPackageImport(t *testing.T) {
	pkgs := packages(t)
	var bad []string
	used := map[string]bool{}
	for dir, p := range pkgs {
		if p.owner == Shared {
			continue
		}
		for ip := range p.imports {
			q, ok := pkgs[ip]
			if !ok || !q.sql || q.owner == Shared || q.owner == p.owner {
				continue
			}
			edge := dir + " -> " + ip
			if _, ok := importAllowed[edge]; ok {
				used[edge] = true
				continue
			}
			bad = append(bad, edge+" ("+p.owner+" imports "+q.owner+"'s SQL)")
		}
	}
	sort.Strings(bad)
	require.Empty(t, bad, "a service runs another service's SQL package: go through its gRPC or a projection, "+
		"or move a generic helper to a shared package")
	for edge := range importAllowed {
		require.True(t, used[edge], "stale importAllowed entry: %s", edge)
	}
}

// The rule itself: a commerce package importing ticketing's SQL package is a finding; a shared one is not.
func TestNoForeignSQLPackageImport_Rule(t *testing.T) {
	pkgs := packages(t)
	require.True(t, pkgs["internal/tickets"].sql, "ticketing runs SQL")
	require.Equal(t, "ticketing", pkgs["internal/tickets"].owner)
	require.Equal(t, "commerce", pkgs["internal/payments"].owner)
	require.False(t, pkgs["internal/payments"].imports["internal/tickets"], "payments no longer reaches ticketing's tables")
	require.False(t, pkgs["internal/risk"].imports["internal/wr/pg"], "risk keeps its audit and transactions on commerce's own code")
}
