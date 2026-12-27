package driverv1alpha1_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

const (
	monitor = `{"kind":"monitor/v1alpha1","contract":"v1alpha1","service":"screen","port":5000,"sharedMemory":{"slots":3,"slotBytes":8192},"settings":{"type":"object","properties":{"$ref":{"$ref":"#/$defs/a"}}}}`
	pointer = `{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"pointer","port":5001,"later":1}`
)

func TestParseDeclarations(t *testing.T) {
	const later = `{"kind":"keyboard/v1beta1","contract":"v1beta1","port":"another form"}`
	const camera = `{"kind":"camera/v1alpha1","contract":"v1alpha1","service":"eye","port":5001,"sharedMemory":{"slots":1}}`
	const newer = `{"kind":"pointer/v1beta1","contract":"v1alpha1","service":"pointer2","port":5000}`

	ds, unknown, err := driverv1alpha1.ParseDeclarations([]byte("[" + strings.Join([]string{monitor, later, pointer, camera, newer}, ",") + "]"))
	require.NoError(t, err)
	assert.Equal(t, []driverv1alpha1.Unknown{
		{Kind: "keyboard/v1beta1", Contract: "v1beta1"},
		{Kind: "camera/v1alpha1", Contract: "v1alpha1", Service: "eye"},
		{Kind: "pointer/v1beta1", Contract: "v1alpha1", Service: "pointer2"},
	}, unknown)
	require.Len(t, ds, 2)
	assert.Equal(t, "monitor/v1alpha1", ds[0].Kind)
	assert.Equal(t, &driverv1alpha1.SlotLayout{Slots: 3, SlotBytes: 8192}, ds[0].SharedMemory)
	assert.Equal(t, uint32(5001), ds[1].Port)
}

// The schema is for those who write a declaration in another language, so it has to say what the Go
// code does, but for what no schema can say.
func TestDeclarationSchema_TakesWhatParseDeclarationsDoes(t *testing.T) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(driverv1alpha1.DeclarationSchema))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	require.NoError(t, c.AddResource("drivers:///schema", doc))
	schema, err := c.Compile("drivers:///schema")
	require.NoError(t, err)
	check := func(t *testing.T, list string, bySchema, byGo bool) {
		t.Helper()
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(list))
		require.NoError(t, err)
		err = schema.Validate(value)
		assert.Equal(t, bySchema, err == nil, "the schema: %v", err)
		_, _, err = driverv1alpha1.ParseDeclarations([]byte(list))
		assert.Equal(t, byGo, err == nil, "ParseDeclarations: %v", err)
	}
	memory := func(slots, slotBytes any) map[string]any {
		return map[string]any{"kind": "monitor/v1alpha1", "sharedMemory": map[string]any{"slots": slots, "slotBytes": slotBytes}}
	}
	for name, c := range map[string]struct {
		// change is made to the declaration of a pointer; a nil takes a field out.
		change map[string]any
		taken  bool
	}{
		"as it is":                {nil, true},
		"no settings":             {map[string]any{"settings": map[string]any{}}, true},
		"a whole port":            {map[string]any{"port": json.RawMessage("5001.0")}, true},
		"the highest port":        {map[string]any{"port": 4294967294}, true},
		"the most memory":         {memory(16, 256<<20), true},
		"another device":          {map[string]any{"kind": "camera/v1alpha1", "port": "any"}, true},
		"another contract":        {map[string]any{"contract": "v2", "kind": "Any", "port": nil}, true},
		"a kind with no version":  {map[string]any{"kind": "pointer"}, false},
		"no kind":                 {map[string]any{"kind": nil}, false},
		"no contract":             {map[string]any{"contract": nil}, false},
		"an empty contract":       {map[string]any{"contract": ""}, false},
		"no service":              {map[string]any{"service": nil}, false},
		"an empty service":        {map[string]any{"service": ""}, false},
		"a service in capitals":   {map[string]any{"service": nil, "Service": "pointer"}, false},
		"no port":                 {map[string]any{"port": nil}, false},
		"a port in capitals":      {map[string]any{"port": nil, "PORT": 5001}, false},
		"a port as text":          {map[string]any{"port": "5001"}, false},
		"half a port":             {map[string]any{"port": 5001.5}, false},
		"the Guest Agent's port":  {map[string]any{"port": 1024}, false},
		"the port that means any": {map[string]any{"port": 4294967295}, false},
		"memory for a pointer":    {map[string]any{"sharedMemory": map[string]any{"slots": 2, "slotBytes": 4096}}, false},
		"null for a pointer":      {map[string]any{"sharedMemory": json.RawMessage("null")}, false},
		"a monitor with none":     {map[string]any{"kind": "monitor/v1alpha1"}, false},
		"a monitor with null":     {map[string]any{"kind": "monitor/v1alpha1", "sharedMemory": json.RawMessage("null")}, false},
		"one slot":                {memory(1, 4096), false},
		"17 slots":                {memory(17, 4096), false},
		"a slot off a page":       {memory(2, 5000), false},
		"a slot that is too big":  {memory(2, 256<<20+4096), false},
		"settings not an object":  {map[string]any{"settings": []int{1}}, false},
		"settings that are null":  {map[string]any{"settings": json.RawMessage("null")}, false},
		"settings of an old form": {map[string]any{"settings": map[string]any{"$schema": "http://json-schema.org/draft-07/schema#"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(pointer), &d))
			for field, value := range c.change {
				if d[field] = value; value == nil {
					delete(d, field)
				}
			}
			data, err := json.Marshal([]any{d})
			require.NoError(t, err)
			check(t, string(data), c.taken, c.taken)
		})
	}
	t.Run("not a list", func(t *testing.T) { check(t, pointer, false, false) })

	with := func(settings string) string {
		return `[{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"pointer","port":5001,"settings":` + settings + `}]`
	}
	for name, list := range map[string]string{
		"one device twice":        "[" + pointer + `,{"kind":"pointer/v1alpha1","contract":"v1alpha1","service":"other","port":5002}]`,
		"one port twice":          "[" + pointer + `,{"kind":"keyboard/v1alpha1","contract":"v1alpha1","service":"other","port":5001}]`,
		"settings too long":       with(`{"title":"` + strings.Repeat("a", 64<<10) + `"}`),
		"settings from elsewhere": with(`{"anyOf":[{"$ref":"https://example.com/a.json"}]}`),
		"an old form deep inside": with(`{"$defs":{"a":{"$schema":"http://json-schema.org/draft-07/schema#"}}}`),
	} {
		t.Run("no schema can say/"+name, func(t *testing.T) { check(t, list, true, false) })
	}
}
