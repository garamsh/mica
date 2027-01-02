package reader

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"
	"strconv"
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
	// maxPattern is the most bytes of a pattern. Written out, all of a schema's are no longer than maxParts.
	maxPattern = 1024
	// maxDigits and maxExponent bound a number, since the validator counts with all of its digits.
	maxDigits   = 100
	maxExponent = 1000
)

// closed is a loader of schemas that has none: a declaration refers to nothing outside itself.
type closed struct{}

func (closed) Load(url string) (any, error) {
	return nil, fmt.Errorf("%s is outside the declaration", url)
}

// checkSettings says whether the settings of a device fit the schema its plugin declared. The plugin
// may have written any, so how much there is to check is bounded before it is done.
func checkSettings(schema []byte, settings string) error {
	return contained(func() error { return check(schema, settings) })
}

// contained has a panic of the validator be an error, so that it ends no other device.
func contained(check func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the settings cannot be checked: %v", p)
		}
	}()
	return check()
}

func check(schema []byte, settings string) error {
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(settings))
	if err != nil {
		return fmt.Errorf("the settings are not JSON: %w", err)
	}
	if err := longNumber(value); err != nil {
		return fmt.Errorf("the settings have %w", err)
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
	if err := longNumber(doc); err != nil {
		return fmt.Errorf("the declaration's settings have %w", err)
	}
	// An absolute URL, since the compiler asks for the working directory to complete another.
	const name = "declaration:///settings"
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(closed{})
	all := &patterns{compiled: map[string]pattern{}}
	c.UseRegexpEngine(all.compile)
	if err := c.AddResource(name, doc); err != nil {
		return fmt.Errorf("the declaration's settings are no schema: %w", err)
	}
	compiled, err := c.Compile(name)
	if all.refused != nil {
		return fmt.Errorf("the declaration's settings have %w", all.refused)
	}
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

// longNumber finds a number that is too long to count with.
func longNumber(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for _, value := range v {
			if err := longNumber(value); err != nil {
				return err
			}
		}
	case []any:
		for _, value := range v {
			if err := longNumber(value); err != nil {
				return err
			}
		}
	case json.Number:
		if len(v) > maxDigits {
			return fmt.Errorf("a number of more than %d digits", maxDigits)
		}
		if i := strings.IndexAny(string(v), "eE"); i >= 0 {
			if e, err := strconv.Atoi(string(v[i+1:])); err != nil || e > maxExponent || e < -maxExponent {
				return fmt.Errorf("a number with an exponent above %d", maxExponent)
			}
		}
	}
	return nil
}

// patterns compiles the patterns of one schema, each once, and counts how long they are together.
type patterns struct {
	compiled map[string]pattern
	written  int
	// refused says why one was not compiled.
	refused error
}

// pattern is one with its length written out.
type pattern struct {
	*regexp.Regexp
	written int
}

func (p *patterns) compile(s string) (jsonschema.Regexp, error) {
	if re, there := p.compiled[s]; there {
		return re, nil
	}
	if len(s) > maxPattern {
		p.refused = fmt.Errorf("a pattern of more than %d bytes", maxPattern)
		return nil, p.refused
	}
	parsed, err := syntax.Parse(s, syntax.Perl)
	if err != nil {
		return nil, err
	}
	n := written(parsed)
	if p.written += n; p.written > maxParts {
		p.refused = fmt.Errorf("patterns that are longer than %d when what they repeat is written out", maxParts)
		return nil, p.refused
	}
	re, err := regexp.Compile(s)
	if err != nil {
		return nil, err
	}
	p.compiled[s] = pattern{re, n}
	return p.compiled[s], nil
}

// written answers how long a pattern is once what it repeats is written out, and no more than just above
// maxParts.
func written(re *syntax.Regexp) int {
	n := 1
	switch re.Op {
	case syntax.OpLiteral:
		n = len(re.Rune)
	case syntax.OpCharClass:
		n += len(re.Rune) / 64
	case syntax.OpRepeat:
		n = 0
	}
	for _, below := range re.Sub {
		n = min(n+written(below), maxParts+1)
	}
	if re.Op == syntax.OpRepeat {
		n *= max(re.Min+1, re.Max)
	}
	return min(n, maxParts+1)
}

// parts counts the schemas a schema has, itself and those it refers to with them, each with its own size
// and as often as it is reached, and no further than just above maxParts. counted holds those that were counted, and 0 for one
// that is being counted.
func parts(s *jsonschema.Schema, counted map[*jsonschema.Schema]int) (int, error) {
	if n, there := counted[s]; there {
		if n == 0 {
			return 0, errors.New("refer to themselves")
		}
		return n, nil
	}
	if s.RecursiveRef != nil {
		return 0, errors.New("have a $recursiveRef, which this node does not follow")
	}
	if d := s.DynamicRef; d != nil && d.Anchor != "" {
		return 0, errors.New("have a $dynamicRef to a $dynamicAnchor, which this node does not follow")
	}
	counted[s] = 0
	n := size(s)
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

// size counts what a schema has of its own that is gone through for a value: its lists of names, its
// values and its patterns.
func size(s *jsonschema.Schema) int {
	n := 1 + len(s.Required)
	for _, names := range s.DependentRequired {
		n += len(names)
	}
	for _, names := range s.Dependencies {
		if names, ok := names.([]string); ok {
			n += len(names)
		}
	}
	if s.Enum != nil {
		n += values(s.Enum.Values)
	}
	if s.Const != nil {
		n += values(*s.Const)
	}
	if p, ok := s.Pattern.(pattern); ok {
		n += p.written
	}
	for p := range s.PatternProperties {
		if p, ok := p.(pattern); ok {
			n += p.written
		}
	}
	return n
}

// values counts the values in one, itself with them.
func values(v any) int {
	n := 1
	switch v := v.(type) {
	case map[string]any:
		for _, value := range v {
			n += values(value)
		}
	case []any:
		for _, value := range v {
			n += values(value)
		}
	}
	return n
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
