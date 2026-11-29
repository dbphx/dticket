package outbox_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const outboxImport = "github.com/dticket/backend/internal/outbox"

// golden is every outbox.Add / AddID call site in internal/ ("dir/file.go:Func type"; a non-literal type
// is "<expr>"). A new call site fails the test until it is added here, after checking that it follows the
// aggregate's row lock (TestOutboxAddAfterLock checks that mechanically).
var golden = []string{
	"catalogadmin/repo.go:outbox <typ>", // the catalog helper: its callers hold lockEvent
	"inventory/hold.go:createHold inventory.hold.created",
	"inventory/release.go:convertHoldToSold inventory.hold.converted",
	"inventory/release.go:reacquire inventory.sold.reacquired",
	"inventory/release.go:releaseHold inventory.hold.released",
	"inventory/release.go:releaseSold inventory.sold.released",
	"orders/cancel_consumer.go:cancelPending order.cancelled",
	"orders/cancel_consumer.go:refundPaid refund.approved",
	"orders/create.go:Cancel order.cancelled",
	"orders/create.go:insertOrder order.created",
	"orders/expire.go:OnHoldExpiring order.expired",
	"payments/apply.go:autoRefund refund.approved",
	"payments/apply.go:failed order.cancelled",
	"payments/apply.go:failed payment.attempt_failed",
	"payments/apply.go:incident payment.incident_opened",
	"payments/apply.go:late order.late_payment_refunded",
	"payments/apply.go:markPaid order.paid",
	"payments/apply.go:saleCancelled order.cancelled",
	"payments/refund.go:refundManual refund.failed",
	"payments/refund.go:refundOrder <typ>",
	"payments/refund.go:refundSucceeded refund.completed",
	"wr/adapters/order_events.go:InsertOrderEvent <typ>",
}

// unlocked are call sites with no aggregate row to lock (dev / test writers).
var unlocked = map[string]string{
	"wr/adapters/order_events.go:InsertOrderEvent": "dev/test: a synthetic event, no order row",
}

// lockCalls are the functions that take an aggregate's row lock.
var lockCalls = map[string]bool{"LockOrder": true, "lockEvent": true, "lockShow": true}

// rowUpdate is SQL that locks the aggregate's row: UPDATE … SET, SELECT … FOR UPDATE, or the INSERT of a new
// order (invisible to every other transaction until this one commits, so no event of it can come first).
var rowUpdate = regexp.MustCompile(`\bUPDATE\b|\bINSERT INTO orders\b`)

type fn struct {
	decl *ast.FuncDecl
	file string
}

type pkg struct {
	dir   string
	funcs map[string][]fn // by name (methods and functions alike)
	files map[string]*ast.File
}

// TestOutboxAddAfterLock: every outbox.Add (AddID) call site is preceded, in its function, by a row lock
// (LockOrder / lockEvent / lockShow, or SQL with UPDATE); in a helper without one, every caller in the
// package is (recursively). Then two transactions of one key are serialized before they take their seq,
// and seq order is commit order per key (the relay's ordering argument). The call sites match golden.
func TestOutboxAddAfterLock(t *testing.T) {
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	fset := token.NewFileSet()
	pkgs := map[string]*pkg{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		dir := filepath.ToSlash(filepath.Dir(rel))
		p := pkgs[dir]
		if p == nil {
			p = &pkg{dir: dir, funcs: map[string][]fn{}, files: map[string]*ast.File{}}
			pkgs[dir] = p
		}
		p.files[filepath.ToSlash(rel)] = f
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				p.funcs[fd.Name.Name] = append(p.funcs[fd.Name.Name], fn{fd, filepath.ToSlash(rel)})
			}
		}
		return nil
	}))

	var sites []string
	for _, p := range pkgs {
		if p.dir == "outbox" {
			continue
		}
		for file, f := range p.files {
			alias := importName(f)
			if alias == "" {
				continue
			}
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := c.Fun.(*ast.SelectorExpr)
					if !ok || (sel.Sel.Name != "Add" && sel.Sel.Name != "AddID") {
						return true
					}
					if x, ok := sel.X.(*ast.Ident); !ok || x.Name != alias {
						return true
					}
					typ := "<expr>"
					if len(c.Args) >= 5 {
						if lit, ok := c.Args[4].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							typ, _ = strconv.Unquote(lit.Value)
						} else if id, ok := c.Args[4].(*ast.Ident); ok {
							typ = "<" + id.Name + ">"
						}
					}
					site := file + ":" + fd.Name.Name
					sites = append(sites, site+" "+typ)
					if _, ok := unlocked[site]; ok {
						return true
					}
					if why := lockedAt(p, fn{fd, file}, c.Pos(), 0, map[*ast.FuncDecl]bool{}); why != "" {
						t.Errorf("%s (%s, %s): outbox insert not preceded by the aggregate's row lock: %s",
							site, typ, fset.Position(c.Pos()), why)
					}
					return true
				})
			}
		}
	}
	sort.Strings(sites)
	require.Equal(t, golden, sites, "outbox call sites changed: check the lock, then update golden")
}

// importName is the name under which f imports the outbox package ("" when it does not).
func importName(f *ast.File) string {
	for _, im := range f.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == outboxImport {
			if im.Name != nil {
				return im.Name.Name
			}
			return "outbox"
		}
	}
	return ""
}

// lockedAt is "" when f takes a row lock before pos, or when f has callers in its package and each one does
// before its call (recursively); else why not.
func lockedAt(p *pkg, f fn, pos token.Pos, depth int, seen map[*ast.FuncDecl]bool) string {
	if locksBefore(f.decl.Body, pos) {
		return ""
	}
	if depth > 5 || seen[f.decl] {
		return "no lock in " + f.decl.Name.Name + " (call chain too deep or recursive)"
	}
	seen[f.decl] = true
	callers := 0
	for _, fns := range p.funcs {
		for _, g := range fns {
			var why string
			ast.Inspect(g.decl.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok || why != "" || calleeName(c) != f.decl.Name.Name {
					return true
				}
				callers++
				if w := lockedAt(p, g, c.Pos(), depth+1, seen); w != "" {
					why = w
				}
				return true
			})
			if why != "" {
				return f.decl.Name.Name + " ← " + g.decl.Name.Name + ": " + why
			}
		}
	}
	if callers == 0 {
		return "no lock in " + f.decl.Name.Name + " and no caller in the package"
	}
	return ""
}

// locksBefore reports a lock call or a row-locking SQL literal in body before pos.
func locksBefore(body *ast.BlockStmt, pos token.Pos) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found || n == nil || n.Pos() >= pos {
			return !found && n != nil && n.Pos() < pos
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			found = lockCalls[calleeName(x)]
		case *ast.BasicLit:
			found = x.Kind == token.STRING && rowUpdate.MatchString(x.Value)
		}
		return !found
	})
	return found
}

func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}
