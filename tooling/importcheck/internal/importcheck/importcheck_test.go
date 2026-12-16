package importcheck_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/tooling/importcheck/internal/importcheck"
)

func check(t *testing.T, fixture string) importcheck.Result {
	t.Helper()
	res, err := importcheck.Check(filepath.Join("testdata", fixture))
	require.NoError(t, err)
	return res
}

// The clean tree holds every import a unit may make: lib/, its own packages, another module of its
// own unit (tooling/qemu imports tooling/disk) and external modules. The cases below differ from it by
// one import, so a failure there is that import's.
func TestCheck_CleanTreePasses(t *testing.T) {
	res := check(t, "clean")
	assert.Empty(t, res.Violations)
	assert.Equal(t, 7, res.Modules)
	assert.Equal(t, 9, res.Files)
}

func TestCheck_UnitImportingAnotherUnitsInternalPackageFails(t *testing.T) {
	res := check(t, "crossunit")
	require.Len(t, res.Violations, 1)
	v := res.Violations[0]
	assert.Equal(t, "mvmctl/mvmctl.go", v.File)
	assert.Equal(t, "fixture.test/crossunit/host/internal/api", v.Import)
	assert.Equal(t, "mvmctl", v.FromUnit)
	assert.Equal(t, "host", v.ToUnit)
	assert.Contains(t, v.String(), "unit mvmctl/ imports fixture.test/crossunit/host/internal/api")
}

func TestCheck_LibImportingAUnitFails(t *testing.T) {
	res := check(t, "libtounit")
	require.Len(t, res.Violations, 1)
	v := res.Violations[0]
	assert.Equal(t, "lib/shared/shared.go", v.File)
	assert.Equal(t, "lib", v.FromUnit)
	assert.Equal(t, "node", v.ToUnit)
	assert.Contains(t, v.String(), "lib/ imports no unit")
}

func TestCheck_ReadsATaggedTestFile(t *testing.T) {
	res := check(t, "testfile")
	require.Len(t, res.Violations, 1)
	assert.Equal(t, "host/host_qemu_test.go", res.Violations[0].File)
}

// A path that begins with another module's path but not at an element boundary is not in that module.
func TestCheck_PathSharingOnlyAPrefixWithAModuleIsExternal(t *testing.T) {
	res := check(t, "prefix")
	assert.Empty(t, res.Violations)
}

func TestCheck_RootWithNoModuleFails(t *testing.T) {
	_, err := importcheck.Check(filepath.Join("testdata", "empty"))
	assert.ErrorContains(t, err, "no go.mod")
}

// A module that go.mod finds and go.work does not use is the one the other checks skip.
func TestCheck_ModuleNotUsedByGoWorkFails(t *testing.T) {
	res := check(t, "unlisted")
	assert.Equal(t, []string{"node"}, res.Unlisted)
	assert.Empty(t, res.Missing)
	assert.Equal(t, 2, res.Modules)
}

// The same tree with node named as outside go.work on purpose: it is not unlisted, and its files
// are still read.
func TestCheck_ModuleNamedOutsideGoWorkIsNotUnlisted(t *testing.T) {
	res, err := importcheck.Check(filepath.Join("testdata", "unlisted"), "node")
	require.NoError(t, err)
	assert.Empty(t, res.Unlisted)
	assert.Empty(t, res.Missing)
	assert.Equal(t, 2, res.Modules)
	assert.Equal(t, 2, res.Files)
}

func TestCheck_OutsideFolderThatGoWorkUsesFails(t *testing.T) {
	_, err := importcheck.Check(filepath.Join("testdata", "unlisted"), "host")
	assert.ErrorContains(t, err, "go.work uses it")
}

func TestCheck_OutsideFolderWithNoModuleFails(t *testing.T) {
	_, err := importcheck.Check(filepath.Join("testdata", "unlisted"), "ghost")
	assert.ErrorContains(t, err, "holds no go.mod")
}

func TestCheck_UsedFolderWithNoGoModFails(t *testing.T) {
	res := check(t, "missing")
	assert.Equal(t, []string{"ghost"}, res.Missing)
	assert.Empty(t, res.Unlisted)
}

// The control of the two cases above: the clean tree lists exactly the modules it holds.
func TestCheck_TreeThatGoWorkListsInFullHasNoUnlistedOrMissing(t *testing.T) {
	res := check(t, "clean")
	assert.Empty(t, res.Unlisted)
	assert.Empty(t, res.Missing)
}

func TestCheck_RootWithNoGoWorkFails(t *testing.T) {
	_, err := importcheck.Check(filepath.Join("testdata", "nowork"))
	assert.Error(t, err)
}

// The layers tree holds every import of an API that the direction runtime ← mvm-hostd ← mvm-orchd
// allows, and mvmctl/, which the direction does not bound, importing four of them.
func TestCheck_ImportsAlongTheProgramsDirectionPass(t *testing.T) {
	res := check(t, "layers")
	assert.Empty(t, res.LayerViolations)
	assert.Empty(t, res.Violations)
	assert.Equal(t, 10, res.Modules)
}

// Each case is the layers tree with one file more, which makes one import against the direction.
func TestCheck_ImportOfAnAPIAgainstTheProgramsDirectionFails(t *testing.T) {
	for _, tc := range []struct {
		name, dir, pkg, api, layer string
	}{
		{"the runtime imports a client's API", "daemon", "daemon", "lib/hostapi", "daemon"},
		{"orchd skips hostd for the runtime API", "orch", "orch", "lib/runtimeapi", "orch"},
		{"the proxy imports the host API", "proxy", "proxy", "lib/hostapi", "proxy"},
		{"the proxy imports the Machine API", "proxy", "proxy", "lib/machineapi", "proxy"},
		{"the runtime API imports another API", "lib/runtimeapi", "runtimeapi", "lib/hostapi", "lib/runtimeapi"},
		{"the host API imports orch's", "lib/hostapi", "hostapi", "lib/orchapi", "lib/hostapi"},
		{"the route API imports the host API", "lib/routeapi", "routeapi", "lib/hostapi", "lib/routeapi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("testdata", "layers"))))
			file := filepath.Join(tc.dir, "extra.go")
			imp := "fixture.test/layers/" + tc.api + "/sub"
			src := "package " + tc.pkg + "\n\nimport _ \"" + imp + "\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(src), 0o644))

			res, err := importcheck.Check(root)
			require.NoError(t, err)
			assert.Empty(t, res.Violations, "an import of lib/ crosses no unit")
			require.Len(t, res.LayerViolations, 1)
			v := res.LayerViolations[0]
			assert.Equal(t, filepath.ToSlash(file), v.File)
			assert.Equal(t, imp, v.Import)
			assert.Equal(t, tc.layer, v.Layer)
			assert.Equal(t, tc.api, v.API)
			assert.Contains(t, v.String(), tc.layer+" imports "+imp)
		})
	}
}
