package team

import (
	"strings"
	"testing"
)

func distributionTestSchema(extension string) string {
	return `{
  "type": "object",
  "additionalProperties": false,
  "required": ["status"],
  "properties": {
    "status": {"enum": ["ok", "none"]},
    "pick": {"enum": ["a", "b", "c"]},
    "shares": {
      "type": "object",
      "additionalProperties": false,
      "required": ["a", "b", "c"],
      "properties": {
        "a": {"$ref": "#/$defs/share"},
        "b": {"$ref": "#/$defs/share"},
        "c": {"$ref": "#/$defs/share"}
      }
    },
    "weights": {
      "type": "object",
      "properties": {"x": {"type": "number"}, "y": {"type": "number"}}
    },
    "note": {"type": "string"},
    "labels": {
      "type": "string",
      "properties": {"a": {"type": "number"}, "b": {"type": "number"}}
    },
    "nullable": {
      "type": ["object", "null"],
      "properties": {"a": {"type": "number"}, "b": {"type": "number"}}
    },
    "texts": {
      "type": "object",
      "properties": {"a": {"type": "number"}, "b": {"type": ["number", "string"]}}
    },
    "ref_string": {"$ref": "#/$defs/pair", "type": "string"},
    "ref_member": {
      "type": "object",
      "properties": {"a": {"type": "number"}, "b": {"$ref": "#/$defs/untyped", "type": "string"}}
    },
    "extra_text": {
      "type": "object",
      "properties": {"a": {"type": "number"}, "b": {"type": "number"}},
      "additionalProperties": {"type": "string"}
    },
    "pattern_text": {
      "type": "object",
      "properties": {"a": {"type": "number"}, "b": {"type": "number"}},
      "patternProperties": {"^x": {"type": "boolean"}}
    },
    "extra_numbers": {
      "type": "object",
      "properties": {"a": {"type": "integer"}, "b": {"type": ["integer", "number"]}},
      "additionalProperties": {"type": "number"}
    },
    "ref_sibling_text": {
      "$ref": "#/$defs/open_pair",
      "required": ["label"],
      "properties": {"label": {"type": "string"}}
    },
    "ref_sibling_layers": {
      "$ref": "#/$defs/open_pair",
      "properties": {"a": {"minimum": 0}, "c": {"type": "integer"}}
    },
    "ref_sibling_narrowed": {
      "$ref": "#/$defs/mixed_pair",
      "properties": {"b": {"type": "number"}}
    },
    "wrap": {
      "$ref": "#/$defs/wrapper",
      "properties": {"shares": {"required": ["label"], "properties": {"label": {"type": "string"}}}}
    },
    "wrap_sibling_only": {
      "$ref": "#/$defs/empty_object",
      "properties": {"shares": {"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}}
    },
    "wrap_additional": {
      "$ref": "#/$defs/wrapper",
      "additionalProperties": {"required": ["label"], "properties": {"label": {"type": "string"}}}
    },
    "wrap_pattern": {
      "type": "object",
      "properties": {"shares": {"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}},
      "patternProperties": {"^sh": {"properties": {"label": {"type": "string"}}}}
    },
    "rank": {"type": "integer", "enum": ["a", "b", "c"]},
    "optional_pick": {"type": ["string", "null"], "enum": ["a", "b", "c"]}
  },
  "$defs": {
    "share": {"type": "integer", "minimum": 0, "maximum": 100},
    "pair": {"properties": {"a": {"type": "number"}, "b": {"type": "number"}}},
    "untyped": {"minimum": 0},
    "wrapper": {"type": "object", "properties": {"shares": {"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}}},
    "empty_object": {"type": "object"},
    "open_pair": {"type": "object", "required": ["a", "b"], "properties": {"a": {"type": "number"}, "b": {"type": "number"}}},
    "mixed_pair": {"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": ["number", "string"]}}}
  },
  "x-hufu-distributions": ` + extension + `
}`
}

func TestResultDistributionsCompile(t *testing.T) {
	for _, test := range []struct {
		name      string
		extension string
		wantErr   string
	}{
		{name: "values and selection", extension: `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/pick"}]`},
		{name: "values only", extension: `[{"values_pointer": "/shares", "total": 100}]`},
		{name: "fractional total", extension: `[{"values_pointer": "/weights", "total": 1.5}]`},
		{name: "two declarations", extension: `[{"values_pointer": "/shares", "total": 100}, {"values_pointer": "/weights", "total": 1}]`},
		{name: "not an array", extension: `{"values_pointer": "/shares", "total": 100}`, wantErr: "x-hufu-distributions"},
		{name: "empty", extension: `[]`, wantErr: "requires 1–8 declarations"},
		{name: "unknown field", extension: `[{"values_pointer": "/shares", "total": 100, "sum": 100}]`, wantErr: "unknown field"},
		{name: "missing total", extension: `[{"values_pointer": "/shares"}]`, wantErr: "total must be a non-negative number"},
		{name: "negative total", extension: `[{"values_pointer": "/shares", "total": -1}]`, wantErr: "total must be a non-negative number"},
		{name: "undeclared values", extension: `[{"values_pointer": "/missing", "total": 100}]`, wantErr: "not a declared schema property path"},
		{name: "scalar values", extension: `[{"values_pointer": "/note", "total": 100}]`, wantErr: "at least two properties"},
		{name: "explicitly non-object values", extension: `[{"values_pointer": "/labels", "total": 100}]`, wantErr: "must select an object schema"},
		{name: "nullable values", extension: `[{"values_pointer": "/nullable", "total": 100}]`, wantErr: "must select an object schema"},
		{name: "non-number member", extension: `[{"values_pointer": "/texts", "total": 100}]`, wantErr: `member "b" must allow only numbers`},
		{name: "non-object type beside $ref", extension: `[{"values_pointer": "/ref_string", "total": 100}]`, wantErr: "must select an object schema"},
		{name: "non-number type beside member $ref", extension: `[{"values_pointer": "/ref_member", "total": 100}]`, wantErr: `member "b" must allow only numbers`},
		{name: "required string member beside $ref", extension: `[{"values_pointer": "/ref_sibling_text", "total": 100}]`, wantErr: `member "label" must allow only numbers`},
		{name: "numeric members across $ref layers", extension: `[{"values_pointer": "/ref_sibling_layers", "total": 100, "selection_pointer": "/pick"}]`},
		{name: "member narrowed to numbers beside $ref", extension: `[{"values_pointer": "/ref_sibling_narrowed", "total": 100}]`},
		{name: "string member beside an ancestor $ref", extension: `[{"values_pointer": "/wrap/shares", "total": 100}]`, wantErr: `member "label" must allow only numbers`},
		{name: "values declared only beside an ancestor $ref", extension: `[{"values_pointer": "/wrap_sibling_only/shares", "total": 100}]`},
		{name: "string member from an ancestor's additionalProperties", extension: `[{"values_pointer": "/wrap_additional/shares", "total": 100}]`, wantErr: `member "label" must allow only numbers`},
		{name: "string member from an ancestor's patternProperties", extension: `[{"values_pointer": "/wrap_pattern/shares", "total": 100}]`, wantErr: `member "label" must allow only numbers`},
		{name: "non-number additional properties", extension: `[{"values_pointer": "/extra_text", "total": 100}]`, wantErr: "additionalProperties must allow only numbers"},
		{name: "non-number pattern properties", extension: `[{"values_pointer": "/pattern_text", "total": 100}]`, wantErr: "patternProperties"},
		{name: "numeric additional properties", extension: `[{"values_pointer": "/extra_numbers", "total": 100}]`},
		{name: "explicitly non-string selection", extension: `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/rank"}]`, wantErr: "string enum"},
		{name: "selection type admits string", extension: `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/optional_pick"}]`},
		{name: "invalid pointer", extension: `[{"values_pointer": "shares", "total": 100}]`, wantErr: "non-empty JSON Pointer"},
		{name: "selection without enum", extension: `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/note"}]`, wantErr: "string enum"},
		{name: "selection option outside values", extension: `[{"values_pointer": "/weights", "total": 1, "selection_pointer": "/pick"}]`, wantErr: "is not a property"},
		{name: "selection inside values", extension: `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/shares/a"}]`, wantErr: "must not overlap"},
		{name: "duplicate values", extension: `[{"values_pointer": "/shares", "total": 100}, {"values_pointer": "/shares", "total": 1}]`, wantErr: "overlaps another declaration"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compiled, err := CompileResultContractDocument("distribution.json", []byte(distributionTestSchema(test.extension)))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("compile: %v", err)
				}
				if len(compiled.distributions) == 0 {
					t.Fatal("compiled contract lost its distributions")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("compile error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestResultDistributionsValidatePayload(t *testing.T) {
	compiled, err := CompileResultContractDocument("distribution.json", []byte(distributionTestSchema(
		`[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/pick"}, {"values_pointer": "/weights", "total": 1.5}]`)))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		payload string
		want    []string
	}{
		{name: "sums to total with largest selection", payload: `{"status": "ok", "pick": "b", "shares": {"a": 20, "b": 50, "c": 30}}`},
		{name: "tied largest selection", payload: `{"status": "ok", "pick": "c", "shares": {"a": 20, "b": 40, "c": 40}}`},
		{name: "absent distribution", payload: `{"status": "none"}`},
		{name: "exact fractional total", payload: `{"status": "none", "weights": {"x": 0.1, "y": 1.4}}`},
		{name: "sum above total", payload: `{"status": "ok", "pick": "a", "shares": {"a": 60, "b": 50, "c": 50}}`,
			want: []string{"- /shares: values sum to 160, want exactly 100"}},
		{name: "sum below total", payload: `{"status": "ok", "pick": "b", "shares": {"a": 2, "b": 50, "c": 28}}`,
			want: []string{"- /shares: values sum to 80, want exactly 100"}},
		{name: "selection below largest", payload: `{"status": "ok", "pick": "c", "shares": {"a": 3, "b": 55, "c": 42}}`,
			want: []string{`- /pick: selects "c" with 42, below the largest value 55 (b)`}},
		{name: "both violations", payload: `{"status": "ok", "pick": "a", "shares": {"a": 1, "b": 40, "c": 40}}`,
			want: []string{"- /shares: values sum to 81", `- /pick: selects "a" with 1, below the largest value 40 (b, c)`}},
		{name: "selection without distribution", payload: `{"status": "ok", "pick": "a"}`,
			want: []string{"- /pick: a selection requires the distribution at /shares"}},
		{name: "inexact fractional total", payload: `{"status": "none", "weights": {"x": 0.1, "y": 1.3}}`,
			want: []string{"- /weights: values sum to 1.400000, want exactly 1.500000"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := compiled.ValidateStructuredPayload([]byte(test.payload))
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validate accepted an invalid distribution")
			}
			message := err.Error()
			if !strings.Contains(message, structuredPayloadInvalidCode) {
				t.Fatalf("error lacks the %s code: %s", structuredPayloadInvalidCode, message)
			}
			for _, want := range test.want {
				if !strings.Contains(message, want) {
					t.Fatalf("error = %s, want it to contain %q", message, want)
				}
			}
		})
	}
}
