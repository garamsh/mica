package orchd_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// section returns the lines of the "### Observability" subsection of a responsibility document.
func section(t *testing.T, doc string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "naru", doc))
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
			out = append(out, l)
		}
	}
	require.NotEmpty(t, out, "%s has no ### Observability section", doc)
	return out
}

var firstCell = regexp.MustCompile("^\\s*\\| `([^`]+)` \\|")

// listed returns the first cell of each table row of lines that is one backticked name.
func listed(lines []string) map[string]bool {
	out := map[string]bool{}
	for _, l := range lines {
		if m := firstCell.FindStringSubmatch(l); m != nil {
			out[m[1]] = true
		}
	}
	return out
}

// named returns the metric names and the event types the code under orch/ gives: the value of a
// Name field that starts with mvm_, and of each string constant whose name starts with Event or is
// holdEvent, with the engine's kinds under the type's prefix.
func named(t *testing.T) (metrics, events map[string]bool) {
	t.Helper()
	metrics, events = map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join("..", ".."), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && k.Name == "Name" {
					if s, ok := unquote(n.Value); ok && strings.HasPrefix(s, "mvm_") {
						metrics[s] = true
					}
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if !strings.HasPrefix(id.Name, "Event") && id.Name != "holdEvent" || i >= len(n.Values) {
						continue
					}
					s, ok := unquote(n.Values[i])
					if !ok || strings.HasSuffix(s, ".") || strings.HasPrefix(s, "/") {
						continue
					}
					if tp, ok := n.Type.(*ast.Ident); ok && tp.Name == "EventKind" && !strings.HasPrefix(s, "bootset.") {
						s = "group." + s
					}
					events[s] = true
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	return metrics, events
}

func unquote(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(l.Value)
	return s, err == nil
}

func TestCatalogue_ListsWhatTheCodeNames(t *testing.T) {
	metrics, events := named(t)
	require.NotEmpty(t, metrics, "the scan found the metrics")
	require.Contains(t, events, "machine.moved", "the scan found the events")
	require.Contains(t, events, "group.create", "the scan found the engine's kinds under their prefix")

	orchDoc, machinesDoc := listed(section(t, "orch.md")), listed(section(t, "machines.md"))
	wantOrch, wantMachines := map[string]bool{}, map[string]bool{}
	for m := range metrics {
		wantOrch[m] = true
	}
	for e := range events {
		if strings.HasPrefix(e, "machine.") {
			wantMachines[e] = true
		} else {
			wantOrch[e] = true
		}
	}
	// The Machine API's codes and event types are the machines.md rows that are not fleet events of
	// Machines, which are machine.* but for the use events of release 13; the lib/machineapi test
	// holds them.
	use := map[string]bool{}
	for _, typ := range []machineapi.EventType{machineapi.EventSecretUse, machineapi.EventSealFailure, machineapi.EventLLMUsage, machineapi.EventLLMLimit} {
		use[string(typ)] = true
	}
	for name := range machinesDoc {
		if !strings.HasPrefix(name, "machine.") || use[name] {
			delete(machinesDoc, name)
		}
	}
	require.Equal(t, wantOrch, orchDoc, "orch.md §Observability lists the metrics and events the code names, and no other")
	require.Equal(t, wantMachines, machinesDoc, "machines.md §Observability lists the events of Machines the code names, and no other")
}
