package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/migrations/catalog"
	"github.com/dticket/backend/migrations/commerce"
	"github.com/dticket/backend/migrations/identity"
	"github.com/dticket/backend/migrations/notification"
	"github.com/dticket/backend/migrations/ticketing"
	"github.com/dticket/backend/migrations/waitingroom"
)

func vocab(t *testing.T) map[string]string {
	t.Helper()
	v := Vocabulary(identity.FS, catalog.FS, commerce.FS, waitingroom.FS, ticketing.FS, notification.FS)
	for _, rel := range []string{"commerce.orders", "commerce.customer_proj", "catalog.event", "catalog.show",
		"identity.customer", "waitingroom.waiting_room_session", "ticketing.ticket", "notification.email_message",
		"commerce.job", "ticketing.job"} {
		require.Contains(t, v, rel, "the vocabulary is built from the baselines")
	}
	require.NotContains(t, v, "commerce.v1")
	return v
}

// TestNoForeignSchemaSQL: no non-test Go file under internal/ or cmd/ names another service's relation in a
// string literal (spec db-per-service §7 "Static"). Shared packages name none at all (unqualified SQL only).
func TestNoForeignSchemaSQL(t *testing.T) {
	v := vocab(t)
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var findings, unowned []string
	scanned := 0
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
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
			owner, ok := OwnerOf(rel)
			if !ok {
				unowned = append(unowned, rel)
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			scanned++
			for _, x := range Scan(fset, f, owner, v) {
				findings = append(findings, x.String())
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.Greater(t, scanned, 100, "the scan walked the backend's packages")
	sort.Strings(unowned)
	require.Empty(t, compact(unowned), "packages with no archtest.Owner entry: classify them (a service, or Shared)")
	sort.Strings(findings)
	require.Empty(t, findings, "another service's relation named in Go code: read it through a projection or the "+
		"owning service's API (each service has its own database since GO-API-147)")
}

// The scan's word rule: topic names, gRPC methods, consumer groups and event types are not relations; a real
// relation of another schema in a commerce-owned package is.
func TestNoForeignSchemaSQL_IgnoresNonRelations(t *testing.T) {
	v := vocab(t)
	const src = `package fixture

const (
	topic  = "dticket.commerce.order.v1"
	method = "/dticket.commerce.v1.SaleStateService/Get"
	group  = "commerce.catalog-projection"
	state  = "catalog.event.state"   // internal/tickets/schedule.go
	cust   = "identity.customer.state" // internal/platform/outboxrelay/routes.go
	index  = "commerce.orders_customer_created"
	own    = ` + "`SELECT 1 FROM commerce.orders o JOIN commerce.customer_proj p ON true`" + `
	bad    = "SELECT 1 FROM catalog.event"
	bad2   = ` + "`UPDATE identity.customer SET status = 'locked'`" + `
)
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	require.NoError(t, err)
	var rels []string
	for _, x := range Scan(fset, f, "commerce", v) {
		rels = append(rels, x.Relation)
		require.Contains(t, x.String(), "fixture.go:")
	}
	sort.Strings(rels)
	require.Equal(t, []string{"catalog.event", "identity.customer"}, rels)

	// a shared package may name no schema-qualified relation at all, its own service's neither
	f, err = parser.ParseFile(fset, "shared.go", `package shared; const q = "SELECT * FROM commerce.outbox"`, 0)
	require.NoError(t, err)
	require.Len(t, Scan(fset, f, Shared, v), 1)
}

func TestOwnerOf(t *testing.T) {
	for dir, want := range map[string]string{"internal/orders/saleproj": "commerce", "internal/catalogadmin": "catalog",
		"internal/catalog": "catalog", "internal/wr/pg": "waitingroom", "internal/platform/outboxrelay": Shared,
		"cmd/queue": "waitingroom"} {
		got, ok := OwnerOf(dir)
		require.True(t, ok, dir)
		require.Equal(t, want, got, dir)
	}
	_, ok := OwnerOf("internal/brandnew")
	require.False(t, ok)
	_, ok = OwnerOf("internal/catalogx")
	require.False(t, ok, "whole segments only")
}

func compact(s []string) []string {
	var out []string
	for i, x := range s {
		if i == 0 || x != s[i-1] {
			out = append(out, x)
		}
	}
	return out
}
