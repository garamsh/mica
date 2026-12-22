package system_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/system"
)

func TestExec_ReturnsTheProgramsStandardOutput(t *testing.T) {
	out, err := system.Exec{}.Run(context.Background(), "sh", "-c", "echo out; echo err >&2")
	require.NoError(t, err)
	assert.Equal(t, "out\n", out)
}

func TestExec_NamesAFailedProgramWithWhatItWroteToStandardError(t *testing.T) {
	_, err := system.Exec{}.Run(context.Background(), "sh", "-c", "echo the reason >&2; exit 3")
	require.Error(t, err)
	assert.Equal(t, "sh -c echo the reason >&2; exit 3: exit status 3: the reason", err.Error())
}
