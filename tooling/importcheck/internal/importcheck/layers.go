package importcheck

import (
	"fmt"
	"slices"
	"strings"
)

// apis are the folders of the API modules: the contract one program serves, or, for the route API,
// the table mvm-hostd writes and mvm-proxy reads.
var apis = []string{"lib/runtimeapi", "lib/hostapi", "lib/routeapi", "lib/orchapi", "lib/machineapi", "lib/shimapi", "lib/nodeapi"}

// layers holds the direction the programs call each other in, runtime ← mvm-hostd ← mvm-orchd,
// with mvm-proxy beside them on the route API alone (ADR 0079). Each key is a unit or a module
// folder whose imports of the APIs are bounded, and its value the APIs it may import. A module
// imports its own packages whatever the table says, and a unit or module the table does not name
// may import any API, as e2e/, mvmctl/ and tooling/ do.
//
// The runtime does not know its clients (ADR 0001): daemon/ takes only the runtime API, which
// imports no other API. mvm-hostd serves the host API over the runtime API, writes the route API,
// is the client of orch's enrollment, renewal and report calls, and in single-host mode serves the
// Machine API itself (naru ADR 0146). It also sets the egress gateway's table through sluice's
// egressapi, a module of another repository, which the table does not bound (ADR 0151). mvm-orchd serves orch's API and
// the Machine API and drives hosts through the host API, never the runtime API. The node agent,
// mvm-node in host/, serves the shim API and the node API over the runtime API (ADR 0155).
// The containerd shim takes only the shim API (ADR 0126), which imports no other API, so it
// stays thin and changes rarely with mvmd.
var layers = map[string][]string{
	"daemon":         {"lib/runtimeapi"},
	"host":           {"lib/runtimeapi", "lib/hostapi", "lib/routeapi", "lib/orchapi", "lib/machineapi", "lib/shimapi", "lib/nodeapi"},
	"orch":           {"lib/hostapi", "lib/routeapi", "lib/orchapi", "lib/machineapi"},
	"proxy":          {"lib/routeapi"},
	"shim":           {"lib/shimapi"},
	"lib/runtimeapi": {},
	"lib/routeapi":   {},
	"lib/machineapi": {},
	"lib/shimapi":    {},
	"lib/nodeapi":    {},
	"lib/hostapi":    {"lib/routeapi"},
	"lib/orchapi":    {"lib/machineapi"},
}

// LayerViolation is one import of an API that the importing module's layer may not make.
type LayerViolation struct {
	// File is the importing file, relative to the root.
	File string
	// Import is the import path.
	Import string
	// Layer is the key of layers that bounds the importing module, and API the folder of the
	// imported API module.
	Layer, API string
}

func (v LayerViolation) String() string {
	allowed := "none of them"
	if a := layers[v.Layer]; len(a) > 0 {
		allowed = strings.Join(a, ", ")
	}
	return fmt.Sprintf("%s: %s imports %s, of the API %s; of the APIs it imports only %s (runtime ← mvm-hostd ← mvm-orchd, mvm-proxy on the route API alone)",
		v.File, v.Layer, v.Import, v.API, allowed)
}

// layerOf returns the key of layers that bounds m, its folder before its unit, and false when the
// table names neither.
func layerOf(m *module) (string, bool) {
	if _, ok := layers[m.dir]; ok {
		return m.dir, true
	}
	if _, ok := layers[m.unit]; ok {
		return m.unit, true
	}
	return "", false
}

// crossesLayer reports whether an import of a package of to, from a file of from, goes against
// the direction of layers, and the key that bounds from.
func crossesLayer(from, to *module) (string, bool) {
	if from.dir == to.dir || !slices.Contains(apis, to.dir) {
		return "", false
	}
	layer, ok := layerOf(from)
	if !ok {
		return "", false
	}
	return layer, !slices.Contains(layers[layer], to.dir)
}
