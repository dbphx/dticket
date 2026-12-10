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

	"github.com/dticket/backend/internal/platform/outboxrelay"
)

// addFuncs are the outbox functions that insert a row: AddWith is an Add with headers, same lock rule, same
// argument positions (aggregate, key, type are args 2-4).
var addFuncs = map[string]bool{"Add": true, "AddID": true, "AddWith": true}

const outboxImport = "github.com/dticket/backend/internal/outbox"

// golden is every outbox.Add / AddID / AddWith call site in internal/ ("dir/file.go:Func type"; a non-literal type
// is "<expr>"). A new call site fails the test until it is added here, after checking that it follows the
// aggregate's row lock (TestOutboxAddAfterLock checks that mechanically).
var golden = []string{
	"catalog/state.go:addState catalog.event.state",          // EmitEventState's UPDATE of the event row / the backfill's FOR SHARE
	"catalogadmin/repo.go:outbox <typ>",                      // the catalog helper: its callers hold lockEvent
	"checkin/scans.go:decideScan checkin.duplicate_detected", // ticketing: lockOrderState, then the ticket FOR UPDATE
	"checkin/scans.go:decideScan ticket.checked_in",          // ticketing: lockOrderState, then the ticket FOR UPDATE
	"identity/state.go:addState identity.customer.state",     // EmitState's UPDATE of the row / the backfill's FOR SHARE
	"inventory/hold.go:createHold inventory.hold.created",
	"inventory/release.go:convertHoldToSold inventory.hold.converted",
	"inventory/release.go:reacquire inventory.sold.reacquired",
	"inventory/release.go:releaseHold inventory.hold.released",
	"inventory/release.go:releaseSold inventory.sold.released",
	"orders/cancel_show.go:cancelPending order.cancelled",
	"orders/cancel_show.go:refundPaid refund.approved",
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
	"payments/unconfirmed.go:openUnconfirmed payment.incident_opened", // orders.LockOrder first, same tx
	"tickets/issue.go:issue tickets.issued",                           // ticketing: under the order_state row lock
	"tickets/void.go:voidTickets ticket.voided",                       // ticketing: lockOrderState, then the ticket rows by id
}

// unlocked are call sites with no aggregate row to lock (dev / test writers).
var unlocked = map[string]string{}

// lock is what serializes the transactions of one key: calls of the key's row-lock functions, and (for the
// event that creates the aggregate) the SQL that inserts its row, invisible to every other transaction
// until this one commits. Any other UPDATE (refund, payment_attempt, …) does not count: it locks another row.
type lock struct {
	calls  map[string]bool
	insert *regexp.Regexp // nil: none
}

var (
	orderLock   = lock{calls: map[string]bool{"LockOrder": true}}
	orderCreate = lock{calls: orderLock.calls, insert: regexp.MustCompile(`\bINSERT INTO orders\b`)}
	eventLock   = lock{calls: map[string]bool{"lockEvent": true, "lockShow": true}}
	ticketsLock = lock{calls: map[string]bool{"lockOrderState": true}}
	// customerId keys: the customer row, locked by EmitState's UPDATE (the write's own UPDATE before it holds
	// it already) or by the backfill's SELECT … FOR SHARE of its batch
	customerLock = lock{insert: regexp.MustCompile(`(?s)\bUPDATE customer SET state_version\b|\bFROM customer\b.*\bFOR SHARE\b`)}
	// catalog.event.state (key eventId) in package catalog: EmitEventState's UPDATE of the event row (its
	// callers hold lockEvent already) or the backfill's SELECT … FOR SHARE of its batch
	eventStateLock = lock{insert: regexp.MustCompile(`(?s)\bUPDATE event SET state_version\b|\bFROM event\b.*\bFOR SHARE\b`)}
)

// lockFor is the lock an outbox row needs: by its aggregate (the key's kind: order / payment rows are keyed
// by orderId, event / show rows by eventId; the catalog helper's aggregate is a parameter, catalog keys are
// event ids). ok=false: an unknown kind (the test fails: add it here).
func lockFor(dir, aggregate, typ string) (lock, bool) {
	switch {
	case aggregate == "order" || aggregate == "payment":
		if typ == "order.created" {
			return orderCreate, true
		}
		return orderLock, true
	case dir == "catalog" && aggregate == "event":
		return eventStateLock, true
	case aggregate == "event" || aggregate == "show" || dir == "catalogadmin":
		return eventLock, true
	case aggregate == "tickets": // tickets.issued, ticket.voided, ticket.checked_in, checkin.duplicate_detected: key orderId, in the ticketing schema
		return ticketsLock, true
	case aggregate == "customer": // identity.customer.state, key customerId
		return customerLock, true
	}
	return lock{}, false
}

type fn struct {
	decl *ast.FuncDecl
	file string
}

type pkg struct {
	dir   string
	funcs map[string][]fn // by name (methods and functions alike)
	files map[string]*ast.File
}

// TestOutboxAddAfterLock: every outbox.Add (AddID, AddWith) call site of a published type is preceded, in its
// function, by the row lock of its key (lockFor: LockOrder for orderId keys, lockEvent / lockShow for eventId
// keys, the orders INSERT only for order.created); in a helper without one, every caller in the package is
// (recursively). Then two transactions of one key are serialized before they take their seq,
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
					if !ok || (!addFuncs[sel.Sel.Name]) {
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
					if dropped(typ) {
						return true // dropped by the relay, never published: no order to keep
					}
					aggregate := ""
					if lit, ok := c.Args[2].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						aggregate, _ = strconv.Unquote(lit.Value)
					}
					need, ok := lockFor(p.dir, aggregate, typ)
					if !ok {
						t.Errorf("%s (%s): unknown key kind (aggregate %q): add it to lockFor", site, typ, aggregate)
						return true
					}
					if why := lockedAt(p, fn{fd, file}, c.Pos(), need, 0, map[*ast.FuncDecl]bool{}); why != "" {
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
func lockedAt(p *pkg, f fn, pos token.Pos, need lock, depth int, seen map[*ast.FuncDecl]bool) string {
	if locksBefore(p, f.decl.Body, pos, need) {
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
				if w := lockedAt(p, g, c.Pos(), need, depth+1, seen); w != "" {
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

// locksBefore reports, in body before pos, a call of need's lock functions or its INSERT; or a call that
// encloses pos (pos is in a callback passed to it) of a package function whose body takes the lock
// (catalogadmin's transition(…, func(t, id) {…}) locks the event, then calls back). A lock counts only when
// every block around it also holds pos: a lock taken in one branch (if showID != "" { LockOrder }) does
// not cover an insert after the branch (an else-if's Init is in a branch too). A loop body counts as on the path (a retry loop that returns when
// it never succeeds).
func locksBefore(p *pkg, body *ast.BlockStmt, pos token.Pos, need lock) bool {
	found := false
	var stack []ast.Node
	covers := func() bool {
		for i, a := range stack {
			if elif, ok := a.(*ast.IfStmt); ok && i > 0 {
				// an else-if (its Init included) is a branch of the if above it
				if parent, ok := stack[i-1].(*ast.IfStmt); ok && parent.Else == elif && !(a.Pos() <= pos && pos < a.End()) {
					return false
				}
			}
			switch a.(type) {
			case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
				if i > 0 {
					switch stack[i-1].(type) {
					case *ast.ForStmt, *ast.RangeStmt:
						continue // a retry loop (insertOrder's code salt): its body is the path, not a branch
					}
				}
				if !(a.Pos() <= pos && pos < a.End()) {
					return false
				}
			}
		}
		return true
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if found || n.Pos() >= pos {
			return false
		}
		hit := false
		switch x := n.(type) {
		case *ast.CallExpr:
			name := calleeName(x)
			hit = need.calls[name] || (x.End() > pos && callbackLocks(p, name, need))
		case *ast.BasicLit:
			hit = need.insert != nil && x.Kind == token.STRING && need.insert.MatchString(x.Value)
		}
		if hit && covers() {
			found = true
			return false
		}
		stack = append(stack, n)
		return true
	})
	return found
}

// callbackLocks: a package function named name calls one of need's lock functions.
func callbackLocks(p *pkg, name string, need lock) bool {
	for _, f := range p.funcs[name] {
		hit := false
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && need.calls[calleeName(c)] {
				hit = true
			}
			return !hit
		})
		if hit {
			return true
		}
	}
	return false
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

// dropped reports whether the relay of the type's schema drops it (routed to ""): never published, so no
// per-key order to keep.
func dropped(typ string) bool {
	for _, r := range []map[string]string{outboxrelay.CommerceRoutes, outboxrelay.CatalogRoutes} {
		if topic, routed := r[typ]; routed && topic == "" {
			return true
		}
	}
	return false
}
