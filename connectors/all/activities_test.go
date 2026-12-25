// SPDX-License-Identifier: AGPL-3.0-only

package all_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// activityMaps are the package-level maps whose string values are activity types.
var activityMaps = map[string]bool{
	"workoutActivityTypes": true, "exerciseTypes": true, "sportTypes": true, "textSports": true,
	"workoutAliases": true,
}

// activityLiterals is every activity type a connector writes in its source: the value of a field
// `activity:` or `ActivityType:`, and the values of the maps above.
func activityLiterals(t *testing.T) map[string][]string {
	t.Helper()
	found := map[string][]string{}
	add := func(fset *token.FileSet, e ast.Expr) {
		lit, ok := e.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return
		}
		v, err := strconv.Unquote(lit.Value)
		require.NoError(t, err)
		found[v] = append(found[v], fset.Position(lit.Pos()).String())
	}
	require.NoError(t, filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok && (id.Name == "activity" || id.Name == "ActivityType") {
					add(fset, n.Value)
				}
			case *ast.ValueSpec:
				for i, name := range n.Names {
					if !activityMaps[name.Name] || i >= len(n.Values) {
						continue
					}
					if cl, ok := n.Values[i].(*ast.CompositeLit); ok {
						for _, el := range cl.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								add(fset, kv.Value)
							}
						}
					}
				}
			}
			return true
		})
		return nil
	}))
	return found
}

// A connector that writes an activity type the list does not hold, or one the list renames, drifts
// from the one name per sport.
func TestConnectorActivitiesAreListed(t *testing.T) {
	list := model.Activities()
	found := activityLiterals(t)
	require.NotEmpty(t, found)
	for v, where := range found {
		assert.Equal(t, v, model.CanonicalActivity("", v), "%s is renamed by the list (%v)", v, where)
		assert.True(t, slices.Contains(list, v), "%s is not in model.Activities (%v)", v, where)
	}
}
