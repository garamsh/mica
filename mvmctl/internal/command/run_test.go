package command_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/garamsh/mvmd/mvmctl/internal/command"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := command.Run(args, &out, &errOut)
	if err != nil {
		errOut.WriteString(err.Error())
	}
	return out.String() + errOut.String(), err
}

func TestRun_AnUnknownCommandIsRefused(t *testing.T) {
	_, err := run(t, "gen", "moon")
	assert.ErrorContains(t, err, `"moon" is not mvmd-config`)
	_, err = run(t)
	assert.Error(t, err)
}
