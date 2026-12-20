package release_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildkitName(t *testing.T, ref string) string {
	t.Helper()
	out, err := exec.Command(filepath.Join(repoRoot(t), "image", "builder", "buildkit-name.sh"), ref).CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func TestBuildkitName_TwoReferencesThatDifferPastTheOldCutGetDifferentNames(t *testing.T) {
	a := buildkitName(t, "moby/buildkit:v0.30.0-rootless-with-a-long-suffix-a")
	b := buildkitName(t, "moby/buildkit:v0.30.0-rootless-with-a-long-suffix-b")

	assert.NotEqual(t, a, b)
	assert.Equal(t, a, buildkitName(t, "moby/buildkit:v0.30.0-rootless-with-a-long-suffix-a"), "the same reference names the same builder")
	assert.Regexp(t, `^naru-buildkit-[0-9a-f]{16}$`, a)
}
