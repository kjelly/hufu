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
    "note": {"type": "string"}
  },
  "$defs": {"share": {"type": "integer", "minimum": 0, "maximum": 100}},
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
