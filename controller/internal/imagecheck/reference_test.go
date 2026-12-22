package imagecheck_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/controller/internal/imagecheck"
)

var digestA = "sha256:" + strings.Repeat("a", 64)

func TestParseReference_NormalizesAsContainerdDoes(t *testing.T) {
	tests := []struct {
		image                      string
		registry, repository, tag  string
		digest, normalized, pinned string
	}{
		{image: "nginx", registry: "docker.io", repository: "library/nginx", tag: "latest",
			normalized: "docker.io/library/nginx:latest", pinned: "nginx@" + digestA},
		{image: "team/bot:1.2", registry: "docker.io", repository: "team/bot", tag: "1.2",
			normalized: "docker.io/team/bot:1.2", pinned: "team/bot:1.2@" + digestA},
		{image: "registry.example/bot:1", registry: "registry.example", repository: "bot", tag: "1",
			normalized: "registry.example/bot:1", pinned: "registry.example/bot:1@" + digestA},
		{image: "localhost:5000/a/b", registry: "localhost:5000", repository: "a/b", tag: "latest",
			normalized: "localhost:5000/a/b:latest", pinned: "localhost:5000/a/b@" + digestA},
		{image: "registry.example/bot:1@" + digestA, registry: "registry.example", repository: "bot", tag: "1",
			digest: digestA, normalized: "registry.example/bot@" + digestA, pinned: "registry.example/bot:1@" + digestA},
		{image: "registry.example/bot@" + digestA, registry: "registry.example", repository: "bot",
			digest: digestA, normalized: "registry.example/bot@" + digestA, pinned: "registry.example/bot@" + digestA},
	}
	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			ref, err := imagecheck.ParseReference(tt.image)

			require.NoError(t, err)
			assert.Equal(t, tt.registry, ref.Registry)
			assert.Equal(t, tt.repository, ref.Repository)
			assert.Equal(t, tt.tag, ref.Tag)
			assert.Equal(t, tt.digest, ref.Digest)
			assert.Equal(t, tt.normalized, ref.String())
			assert.Equal(t, tt.pinned, ref.Pinned(digestA))
		})
	}
}

func TestParseReference_RefusesWhatIsNoImage(t *testing.T) {
	for _, image := range []string{
		"",
		"Registry.example/Bot:1",
		"registry.example/bot:bad tag",
		"registry.example/bot@sha512:" + strings.Repeat("a", 128),
		"registry.example/bot@sha256:abc",
	} {
		t.Run(image, func(t *testing.T) {
			_, err := imagecheck.ParseReference(image)

			assert.Error(t, err)
		})
	}
}
