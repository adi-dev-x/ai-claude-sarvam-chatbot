package chat

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSchemaValidate(t *testing.T) {
	s, err := parseSchema(json.RawMessage(`{
		"type": "object",
		"properties": {
			"name":   {"type": "string"},
			"limit":  {"type": "integer", "minimum": 1, "maximum": 20},
			"order":  {"type": "string", "enum": ["highest", "lowest"]},
			"ids":    {"type": "array", "items": {"type": "integer"}},
			"note":   {"type": ["string", "null"]}
		},
		"required": ["name"],
		"additionalProperties": false
	}`))
	if err != nil {
		t.Fatal(err)
	}

	for _, ok := range []string{
		`{"name": "Ravi"}`,
		`{"name": "Ravi", "limit": 5, "order": "lowest", "ids": [1, 2], "note": null}`,
		`{"name": "Ravi", "limit": 5.0}`,
		`{"name": "Ravi", "order": null}`,
	} {
		if err := s.validate(json.RawMessage(ok)); err != nil {
			t.Errorf("validate(%s) = %v, want nil", ok, err)
		}
	}

	for input, want := range map[string]string{
		`{}`:                               "input.name is required",
		`{"name": null}`:                   "input.name is required",
		`{"name": 3}`:                      "input.name must be string",
		`{"name": "R", "limit": 2.5}`:      "input.limit must be integer",
		`{"name": "R", "limit": 0}`:        "input.limit must be at least 1",
		`{"name": "R", "limit": 21}`:       "input.limit must be at most 20",
		`{"name": "R", "order": "middle"}`: `input.order must be one of "highest", "lowest"`,
		`{"name": "R", "ids": [1, "x"]}`:   "input.ids[1] must be integer",
		`{"name": "R", "extra": 1}`:        "input.extra is not an allowed field",
		`[]`:                               "input must be object",
		`{"name": `:                        "not valid JSON",
	} {
		err := s.validate(json.RawMessage(input))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("validate(%s) = %v, want %q", input, err, want)
		}
	}
}

func TestSchemaEmptyInput(t *testing.T) {
	s, err := parseSchema(json.RawMessage(`{"type": "object", "properties": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.validate(nil); err != nil {
		t.Errorf("empty input = %v, want it treated as {}", err)
	}
}
