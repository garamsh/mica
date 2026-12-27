package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mica/daemon/internal/vmmconfig"
)

// What a section restores reaches the Driver built from it (ADR 0234).
func TestVMMConfig_GivesEachDriverTheVMMsItRestores(t *testing.T) {
	c := VMMConfig{Restores: []RestoredVMMConfig{{Version: "1.2.3", Binary: "/vmm/earlier", BinarySHA256: "digest"}}}
	want := []vmmconfig.Executable{{Version: "1.2.3", Binary: "/vmm/earlier", SHA256: "digest"}}
	assert.Equal(t, want, c.firecracker(nil).Restores)
	assert.Equal(t, want, c.cloudHypervisor(nil).Restores)
}
