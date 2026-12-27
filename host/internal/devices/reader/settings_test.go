package reader

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContained_APanicOfTheValidatorIsAnError(t *testing.T) {
	assert.EqualError(t, contained(func() error { panic("a fault") }), "the settings cannot be checked: a fault")
	assert.NoError(t, contained(func() error { return nil }))
}
