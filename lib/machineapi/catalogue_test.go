package machineapi_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var firstCell = regexp.MustCompile("^\\s*\\| `([^`]+)` \\|")

// observability returns the first backticked cell of each table row in machines.md's
// "### Observability" subsection, in the order of its tables.
func observability(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "architecture", "naru", "machines.md"))
	require.NoError(t, err)
	var out []string
	in := false
	for l := range strings.SplitSeq(string(b), "\n") {
		switch {
		case l == "### Observability":
			in = true
		case in && strings.HasPrefix(l, "#"):
			in = false
		case in:
			if m := firstCell.FindStringSubmatch(l); m != nil {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// constants returns the values of the constants of type typ in errors.go and machine.go.
func constants(t *testing.T, typ string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	fset := token.NewFileSet()
	for _, file := range []string{"errors.go", "machine.go"} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := vs.Type.(*ast.Ident); ok && id.Name == typ {
				for _, v := range vs.Values {
					if l, ok := v.(*ast.BasicLit); ok {
						s, err := strconv.Unquote(l.Value)
						require.NoError(t, err)
						out[s] = true
					}
				}
			}
			return true
		})
	}
	return out
}

func TestCatalogue_ListsTheCodesAndEventTypes(t *testing.T) {
	codes, types := constants(t, "Code"), constants(t, "EventType")
	require.Contains(t, codes, "not-running", "the scan found the codes")
	require.Contains(t, types, "deleted", "the scan found the event types")
	got := map[string]bool{}
	for _, name := range observability(t) {
		if !strings.HasPrefix(name, "machine.") || types[name] {
			got[name] = true
		}
	}
	want := map[string]bool{}
	for c := range codes {
		want[c] = true
	}
	for e := range types {
		want[e] = true
	}
	require.Equal(t, want, got, "machines.md §Observability lists the codes and event types the package names, and no other")
}
