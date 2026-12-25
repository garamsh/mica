package modcheck_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/tooling/importcheck/internal/modcheck"
)

func check(t *testing.T, fixture string) modcheck.Result {
	t.Helper()
	res, err := modcheck.Check(filepath.Join("testdata", fixture))
	require.NoError(t, err)
	return res
}

// Both modules of the clean tree require x/sys at one version, and the module a requires b, a
// module of the workspace, which is not compared.
func TestCheck_ModulesAtOneVersionOfEachDependencyPass(t *testing.T) {
	res := check(t, "clean")
	assert.Empty(t, res.Skews)
	assert.Empty(t, res.WrongGo)
	assert.Equal(t, 2, res.Modules)
	assert.Equal(t, 1, res.Dependencies)
}

func TestCheck_ADependencyAtTwoVersionsFails(t *testing.T) {
	res := check(t, "skew")
	require.Len(t, res.Skews, 1)
	assert.Equal(t, "golang.org/x/sys", res.Skews[0].Path)
	assert.Equal(t, map[string][]string{"v0.49.0": {"a"}, "v0.48.0": {"b"}}, res.Skews[0].Modules)
	assert.Contains(t, res.Skews[0].String(), "golang.org/x/sys is required at v0.48.0 by [b]; v0.49.0 by [a];")
}

func TestCheck_AGoDirectiveOtherThanGoWorksFails(t *testing.T) {
	res := check(t, "wronggo")
	assert.Equal(t, []string{"b"}, res.WrongGo)
	assert.Empty(t, res.Skews)
}

func TestCheck_RootWithNoGoWorkFails(t *testing.T) {
	_, err := modcheck.Check(filepath.Join("testdata", "none"))
	assert.Error(t, err)
}

// pub and fixed are published; pub requires seal, a module of the workspace, at the placeholder,
// fixed at a pseudo-version, and inner, which is not published, at the placeholder.
func TestCheck_APublishedModuleRequiringAWorkspaceModuleAtThePlaceholderFails(t *testing.T) {
	res, err := modcheck.Check(filepath.Join("testdata", "published"), "pub", "fixed")
	require.NoError(t, err)
	assert.Equal(t, []modcheck.Unresolvable{{Module: "pub", Path: "fixture.test/published/seal"}}, res.Unresolvable,
		"control: fixed, at a pseudo-version, and inner, not published, pass")
	assert.Contains(t, res.Unresolvable[0].String(), "pub requires fixture.test/published/seal at v0.0.0-00010101000000-000000000000")
	assert.Empty(t, res.Skews, "the workspace module is still no dependency compared across modules")

	res, err = modcheck.Check(filepath.Join("testdata", "published"))
	require.NoError(t, err)
	assert.Empty(t, res.Unresolvable, "control: with nothing published, the placeholder passes")
}

// b requires x/sys below a, so b alone is raised, to a's version. v0.10.0 is above v0.9.0, which
// comparing the strings would order the other way.
func TestUpgrades_RaisesTheLowerModulesToTheHighestVersion(t *testing.T) {
	assert.Equal(t, map[string][]string{"b": {"golang.org/x/sys@v0.49.0"}},
		modcheck.Upgrades(check(t, "skew").Skews))
	assert.Equal(t, map[string][]string{"a": {"example.test/m@v0.10.0"}},
		modcheck.Upgrades([]modcheck.Skew{{Path: "example.test/m", Modules: map[string][]string{"v0.9.0": {"a"}, "v0.10.0": {"b"}}}}))
}
