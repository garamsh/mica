package workspaceapi_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// specCRDs holds copies of the CRDs of sandbox capabilities at the tag its name carries,
// specs/sandbox-capabilities of garamsh/garam.
const specCRDs = "testdata/sandbox-capabilities-v1.0.0-rc.10"

// Comments aside, a CRD of the specification is the specification's: a field, a bound or a
// pattern that differs would accept what another implementation refuses.
func TestCRDs_AreTheSpecifications(t *testing.T) {
	read := func(path string) map[string]any {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, yaml.UnmarshalStrict(b, &out))
		return out
	}
	copies, err := filepath.Glob(filepath.Join(specCRDs, "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, copies, "no copy of a specification's CRD")
	for _, c := range copies {
		assert.Equal(t, read(c), read(filepath.Base(c)), filepath.Base(c))
	}
}
