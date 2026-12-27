package machine_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mica/daemon/internal/machine"
)

func TestProcessDescriptionFor_BindsTheSharedDirectoryOnlyWhereTheNodeHasOne(t *testing.T) {
	kernel := machine.File{Host: "/k", In: machine.InKernel, ReadOnly: true}
	p := machine.ProcessDescription{BootFiles: []machine.File{kernel}}

	assert.Equal(t, []machine.File{kernel}, p.For(machine.BootSpec{}).BootFiles)
	assert.Equal(t, []machine.File{kernel, {Host: "/run/shared/m1", In: "/shared", FixedSize: true}},
		p.For(machine.BootSpec{SharedDir: "/run/shared/m1"}).BootFiles)
}
