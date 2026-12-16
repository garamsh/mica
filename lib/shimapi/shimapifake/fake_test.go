package shimapifake_test

import (
	"testing"

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/shimapitest"
)

func TestFake_Conformance(t *testing.T) {
	shimapitest.Run(t, shimapitest.Config{
		Socket:         shimapifake.Serve(t, shimapifake.New()),
		Bundle:         func(t *testing.T) string { return t.TempDir() },
		RuntimeHandler: "mvmd-light",
		Spec:           []byte(`{"ociVersion":"1.2.0","process":{"args":["sleep","infinity"]}}`),
		Process:        []byte(`{"args":["sleep","infinity"]}`),
	})
}
