package chat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// schema is the part of JSON Schema checked on tool inputs before a tool runs: type,
// properties, required, additionalProperties: false, enum, items, minimum and maximum.
// Other keywords still reach Claude in the tool definition but are not checked here.
type schema struct {
	Type                 json.RawMessage    `json:"type"`
	Properties           map[string]*schema `json:"properties"`
	Required             []string           `json:"required"`
	AdditionalProperties json.RawMessage    `json:"additionalProperties"`
	Enum                 []json.RawMessage  `json:"enum"`
	Items                *schema            `json:"items"`
	Minimum              *float64           `json:"minimum"`
	Maximum              *float64           `json:"maximum"`

	types []string // Type as a list; empty allows any type
}

func parseSchema(raw json.RawMessage) (*schema, error) {
	var s schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if err := s.prepare(); err != nil {
		return nil, err
	}
	return &s, nil
}

// prepare reads Type, which may be a string or a list of strings, here and in sub-schemas.
func (s *schema) prepare() error {
	if t := bytes.TrimSpace(s.Type); len(t) > 0 {
		if t[0] == '"' {
			var one string
			if err := json.Unmarshal(t, &one); err != nil {
				return err
			}
			s.types = []string{one}
		} else if err := json.Unmarshal(t, &s.types); err != nil {
			return fmt.Errorf("type must be a string or a list of strings")
		}
	}
	for _, property := range s.Properties {
		if property == nil {
			continue
		}
		if err := property.prepare(); err != nil {
			return err
		}
	}
	if s.Items != nil {
		return s.Items.prepare()
	}
	return nil
}

// validate checks a tool input (raw JSON) against the schema.
func (s *schema) validate(input json.RawMessage) error {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("input is not valid JSON: %w", err)
	}
	return s.check(value, "input")
}

func (s *schema) check(value any, path string) error {
	if len(s.types) > 0 && !matchesAnyType(value, s.types) {
		return fmt.Errorf("%s must be %s", path, strings.Join(s.types, " or "))
	}

	if len(s.Enum) > 0 {
		text, _ := json.Marshal(value)
		found := false
		for _, option := range s.Enum {
			var normalised any
			decoder := json.NewDecoder(bytes.NewReader(option))
			decoder.UseNumber()
			if decoder.Decode(&normalised) == nil {
				optionText, _ := json.Marshal(normalised)
				if bytes.Equal(text, optionText) {
					found = true
					break
				}
			}
		}
		if !found {
			return fmt.Errorf("%s must be one of %s", path, joinRaw(s.Enum))
		}
	}

	switch v := value.(type) {
	case map[string]any:
		return s.checkObject(v, path)
	case []any:
		if s.Items != nil {
			for i, item := range v {
				if err := s.Items.check(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case json.Number:
		n, err := v.Float64()
		if err != nil {
			return fmt.Errorf("%s is not a valid number", path)
		}
		if s.Minimum != nil && n < *s.Minimum {
			return fmt.Errorf("%s must be at least %v", path, *s.Minimum)
		}
		if s.Maximum != nil && n > *s.Maximum {
			return fmt.Errorf("%s must be at most %v", path, *s.Maximum)
		}
	}
	return nil
}

func (s *schema) checkObject(object map[string]any, path string) error {
	for _, name := range s.Required {
		if value, ok := object[name]; !ok || value == nil {
			return fmt.Errorf("%s.%s is required", path, name)
		}
	}

	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names) // report the same error for the same input

	closed := string(bytes.TrimSpace(s.AdditionalProperties)) == "false"
	for _, name := range names {
		property, known := s.Properties[name]
		if !known {
			if closed {
				return fmt.Errorf("%s.%s is not an allowed field", path, name)
			}
			continue
		}
		if property == nil || (object[name] == nil && !contains(property.types, "null")) {
			// A null optional field is treated as left out.
			continue
		}
		if err := property.check(object[name], path+"."+name); err != nil {
			return err
		}
	}
	return nil
}

func matchesAnyType(value any, types []string) bool {
	for _, t := range types {
		if matchesType(value, t) {
			return true
		}
	}
	return false
}

func matchesType(value any, t string) bool {
	switch v := value.(type) {
	case nil:
		return t == "null"
	case bool:
		return t == "boolean"
	case string:
		return t == "string"
	case map[string]any:
		return t == "object"
	case []any:
		return t == "array"
	case json.Number:
		if t == "number" {
			return true
		}
		if t == "integer" {
			n, err := v.Float64()
			return err == nil && n == math.Trunc(n) && !math.IsInf(n, 0)
		}
	}
	return false
}

func contains(list []string, item string) bool {
	for _, s := range list {
		if s == item {
			return true
		}
	}
	return false
}

func joinRaw(values []json.RawMessage) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = string(v)
	}
	return strings.Join(parts, ", ")
}
