package driverv1alpha1_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

func TestParseDeclarations(t *testing.T) {
	const monitor = `{"kind":"monitor/v1alpha1","contract":"v1alpha1","service":"screen","port":5000,"sharedMemoryBytes":4096,"settings":{"type":"object"}}`
	const pointer = `{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"pointer","port":5001,"later":1}`

	ds, err := driverv1alpha1.ParseDeclarations([]byte("[" + monitor + "," + pointer + "]"))
	require.NoError(t, err)
	require.Len(t, ds, 2)
	assert.Equal(t, "monitor/v1alpha1", ds[0].Kind)
	assert.Equal(t, uint64(4096), ds[0].SharedMemoryBytes)
	assert.Equal(t, uint32(5001), ds[1].Port)

	for name, change := range map[string]map[string]any{
		"kind with no version":    {"kind": "pointer"},
		"another contract":        {"contract": "v1alpha2"},
		"no service":              {"service": ""},
		"the Guest Agent's port":  {"port": 1024},
		"the port that means any": {"port": 4294967295},
		"memory for a pointer":    {"sharedMemoryBytes": 4096},
		"a monitor with none":     {"kind": "monitor/v1alpha1"},
		"settings not an object":  {"settings": []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			d := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(pointer), &d))
			maps.Copy(d, change)
			data, err := json.Marshal([]any{d})
			require.NoError(t, err)
			_, err = driverv1alpha1.ParseDeclarations(data)
			assert.Error(t, err)
		})
	}

	for name, list := range map[string]string{
		"one kind twice": "[" + pointer + `,{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"other","port":5002}]`,
		"one port twice": "[" + pointer + `,{"kind":"keyboard/v1alpha1","contract":"v1alpha1","service":"other","port":5001}]`,
		"not a list":     pointer,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := driverv1alpha1.ParseDeclarations([]byte(list))
			assert.Error(t, err)
		})
	}
}
