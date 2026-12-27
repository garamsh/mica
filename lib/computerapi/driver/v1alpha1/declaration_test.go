package driverv1alpha1_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

func TestParseDeclarations(t *testing.T) {
	const monitor = `{"kind":"monitor/v1alpha1","contract":"v1alpha1","service":"screen","port":5000,"sharedMemory":{"slots":3,"slotBytes":8192},"settings":{"type":"object","properties":{"$ref":{"$ref":"#/$defs/a"}}}}`
	const pointer = `{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"pointer","port":5001,"later":1}`

	const later = `{"kind":"keyboard/v1beta1","contract":"v1beta1","port":"another form"}`

	ds, others, err := driverv1alpha1.ParseDeclarations([]byte("[" + monitor + "," + later + "," + pointer + "]"))
	require.NoError(t, err)
	assert.Equal(t, []string{"keyboard/v1beta1"}, others)
	require.Len(t, ds, 2)
	assert.Equal(t, "monitor/v1alpha1", ds[0].Kind)
	assert.Equal(t, &driverv1alpha1.SlotLayout{Slots: 3, SlotBytes: 8192}, ds[0].SharedMemory)
	assert.Equal(t, uint32(5001), ds[1].Port)

	for name, change := range map[string]map[string]any{
		"kind with no version":    {"kind": "pointer"},
		"no contract":             {"contract": ""},
		"no service":              {"service": ""},
		"the Guest Agent's port":  {"port": 1024},
		"the port that means any": {"port": 4294967295},
		"memory for a pointer":    {"sharedMemory": map[string]any{"slots": 2, "slotBytes": 4096}},
		"a monitor with none":     {"kind": "monitor/v1alpha1"},
		"one slot":                {"kind": "monitor/v1alpha1", "sharedMemory": map[string]any{"slots": 1, "slotBytes": 4096}},
		"a slot off a page":       {"kind": "monitor/v1alpha1", "sharedMemory": map[string]any{"slots": 2, "slotBytes": 5000}},
		"settings not an object":  {"settings": []int{1}},
		"settings too long":       {"settings": map[string]any{"title": strings.Repeat("a", 64<<10)}},
		"settings from elsewhere": {"settings": map[string]any{"anyOf": []any{map[string]any{"$ref": "https://example.com/a.json"}}}},
		"settings of an old form": {"settings": map[string]any{"$schema": "http://json-schema.org/draft-07/schema#"}},
		"an old form deep inside": {"settings": map[string]any{"$defs": map[string]any{"a": map[string]any{"$schema": "http://json-schema.org/draft-07/schema#"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			d := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(pointer), &d))
			maps.Copy(d, change)
			data, err := json.Marshal([]any{d})
			require.NoError(t, err)
			_, _, err = driverv1alpha1.ParseDeclarations(data)
			assert.Error(t, err)
		})
	}

	for name, list := range map[string]string{
		"one device in two versions": "[" + pointer + `,{"kind":"pointer/v1beta1","contract":"v1alpha1","service":"other","port":5002}]`,
		"one kind twice":             "[" + pointer + `,{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"other","port":5002}]`,
		"one port twice":             "[" + pointer + `,{"kind":"keyboard/v1alpha1","contract":"v1alpha1","service":"other","port":5001}]`,
		"not a list":                 pointer,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := driverv1alpha1.ParseDeclarations([]byte(list))
			assert.Error(t, err)
		})
	}
}
