package archtest

import (
	"go/ast"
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

// TestNewPGPoolOnlyInPlatformAndTestHelpers: every pool a service opens verifies its database
// (platform.NewServicePGPool → VerifyDatabase). The unverified platform.NewPGPool is called
// only inside package platform and from tests: _test.go files, and test-helper packages (internal/testkit/…, or a
// directory named *test) that no non-test file imports.
func TestNewPGPoolOnlyInPlatformAndTestHelpers(t *testing.T) {
	root := filepath.Join("..", "..")
	const platformPkg = module + "internal/platform"
	isHelper := func(dir string) bool {
		return dir == "internal/testkit" || strings.HasPrefix(dir, "internal/testkit/") || strings.HasSuffix(dir, "test")
	}
	fset := token.NewFileSet()
	var bad []string
	helpers := map[string]bool{}            // helper directories that call NewPGPool
	importedByProd := map[string][]string{} // import path → non-test files importing it
	scanned := 0
	for _, top := range []string{"internal", "cmd", "migrations"} {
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
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			dir := filepath.ToSlash(filepath.Dir(rel))
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			scanned++
			local := ""
			for _, im := range f.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				importedByProd[p] = append(importedByProd[p], rel)
				if p == platformPkg {
					local = "platform"
					if im.Name != nil {
						local = im.Name.Name
					}
				}
			}
			if dir == "internal/platform" || local == "" {
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "NewPGPool" {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == local {
					if isHelper(dir) {
						helpers[dir] = true
					} else {
						bad = append(bad, fset.Position(sel.Pos()).String())
					}
				}
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
	require.Greater(t, scanned, 100, "the scan walked the backend's packages")
	sort.Strings(bad)
	require.Empty(t, bad, "platform.NewPGPool outside platform: open the pool with platform.NewServicePGPool (VerifyDatabase)")
	for dir := range helpers {
		require.Empty(t, importedByProd[module+dir], "%s calls NewPGPool, so only tests may import it", dir)
	}
}
