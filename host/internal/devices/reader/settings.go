package reader

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// maxDeep is how deep a declaration's schema may be nested.
	maxDeep = 64
	// maxParts bounds the parts of a schema, each counted again wherever it is referred to: as many are
	// checked at most, and give an error, for a value. maxWork bounds the parts times the bytes of the
	// settings.
	maxParts = 10_000
	maxWork  = 1 << 20
)

// closed is a loader of schemas that has none: a declaration refers to nothing outside itself.
type closed struct{}

func (closed) Load(url string) (any, error) {
	return nil, fmt.Errorf("%s is outside the declaration", url)
}

// checkSettings says whether the settings of a device fit the schema its plugin declared. The plugin
// may have written any, so how much there is to check is bounded before it is done.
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
	if deeper(doc, maxDeep) {
		return fmt.Errorf("the declaration's settings are nested more than %d deep", maxDeep)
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
	n, err := parts(compiled, map[*jsonschema.Schema]int{})
	if err != nil {
		return fmt.Errorf("the declaration's settings %w", err)
	}
	if n > maxParts || n*len(settings) > maxWork {
		return fmt.Errorf("the declaration's settings are too much to check: %d parts or more, for settings of %d bytes", n, len(settings))
	}
	if err := compiled.Validate(value); err != nil {
		return fmt.Errorf("the settings do not fit the declaration: %w", first(err))
	}
	return nil
}

func deeper(v any, most int) bool {
	if most < 0 {
		return true
	}
	switch v := v.(type) {
	case map[string]any:
		for _, value := range v {
			if deeper(value, most-1) {
				return true
			}
		}
	case []any:
		for _, value := range v {
			if deeper(value, most-1) {
				return true
			}
		}
	}
	return false
}

// parts counts the schemas a schema has, itself and those it refers to with them, each as often as it is
// reached, and no further than just above maxParts. counted holds those that were counted, and 0 for one
// that is being counted.
func parts(s *jsonschema.Schema, counted map[*jsonschema.Schema]int) (int, error) {
	if n, there := counted[s]; there {
		if n == 0 {
			return 0, errors.New("refer to themselves")
		}
		return n, nil
	}
	if d := s.DynamicRef; d != nil && d.Anchor != "" {
		return 0, errors.New("have a $dynamicRef to a $dynamicAnchor, which this node does not follow")
	}
	counted[s] = 0
	n := 1
	fields := reflect.ValueOf(s).Elem()
	for i := range fields.NumField() {
		if !fields.Type().Field(i).IsExported() {
			continue
		}
		for _, below := range schemasIn(fields.Field(i)) {
			more, err := parts(below, counted)
			if err != nil {
				return 0, err
			}
			n = min(n+more, maxParts+1)
		}
	}
	counted[s] = n
	return n, nil
}

// schemasIn answers the schemas a field of a schema holds. It looks at the fields by their types, so
// that none is forgotten, one of a later version of the validator neither.
func schemasIn(v reflect.Value) (found []*jsonschema.Schema) {
	switch v.Kind() {
	case reflect.Pointer:
		switch is := v.Interface().(type) {
		case *jsonschema.Schema:
			if is != nil {
				found = append(found, is)
			}
		case *jsonschema.DynamicRef:
			if is != nil {
				found = append(found, is.Ref)
			}
		}
	case reflect.Interface:
		if !v.IsNil() {
			found = schemasIn(v.Elem())
		}
	case reflect.Slice:
		for i := range v.Len() {
			found = append(found, schemasIn(v.Index(i))...)
		}
	case reflect.Map:
		for each := v.MapRange(); each.Next(); {
			found = append(found, schemasIn(each.Value())...)
		}
	}
	return found
}

// first is the first thing that does not fit, by itself: the text of all may be very long.
func first(err error) error {
	var e *jsonschema.ValidationError
	if !errors.As(err, &e) {
		return err
	}
	for len(e.Causes) > 0 {
		e = e.Causes[0]
	}
	return &jsonschema.ValidationError{SchemaURL: e.SchemaURL, InstanceLocation: e.InstanceLocation, ErrorKind: e.ErrorKind}
}
