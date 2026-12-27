package reader

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// closed is a loader of schemas that has none: a declaration refers to nothing outside itself.
type closed struct{}

func (closed) Load(url string) (any, error) {
	return nil, fmt.Errorf("%s is outside the declaration", url)
}

// checkSettings says whether the settings of a device fit the schema its plugin declared. The plugin
// may have written one that takes very long to check, and mica-node ends a process that says nothing
// about a device in time.
func checkSettings(schema []byte, settings string) error {
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(settings))
	if err != nil {
		return fmt.Errorf("the settings are not JSON: %w", err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return errors.New("the settings are not a JSON object")
	}
	if len(schema) == 0 {
		if len(object) > 0 {
			return errors.New("the device declares no settings, and some were given")
		}
		return nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return fmt.Errorf("the declaration's settings are not JSON: %w", err)
	}
	// An absolute URL, since the compiler asks for the working directory to complete another.
	const name = "declaration:///settings"
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(closed{})
	if err := c.AddResource(name, doc); err != nil {
		return fmt.Errorf("the declaration's settings are no schema: %w", err)
	}
	compiled, err := c.Compile(name)
	if err != nil {
		return fmt.Errorf("the declaration's settings are no schema: %w", err)
	}
	if err := compiled.Validate(value); err != nil {
		return fmt.Errorf("the settings do not fit the declaration: %w", err)
	}
	return nil
}
