package team

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func TestRunInputResolverContextInputs(t *testing.T) {
	t.Parallel()
	resolved := func(context ...string) runInputDefinitionYAML {
		return runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "string"}, Resolver: &runInputResolverYAML{RunInputResolverSpec: RunInputResolverSpec{
			ID: "target", Capability: "read-target", Type: "resolve_target", Source: "invocation_prompt", SideEffect: "none", Timeout: 5,
			ContextInputs: context,
		}}}
	}
	flag := runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "boolean"}, Default: false}
	limit := runInputDefinitionYAML{runInputSchemaYAML: runInputSchemaYAML{Type: "integer"}}
	tooMany := make([]string, maxRunInputResolverContextInputs+1)
	for index := range tooMany {
		tooMany[index] = "flag"
	}
	for _, tc := range []struct {
		name    string
		inputs  map[string]runInputDefinitionYAML
		wantErr string
	}{
		{name: "declared inputs without resolvers", inputs: map[string]runInputDefinitionYAML{"target": resolved(" flag ", "limit"), "flag": flag, "limit": limit}},
		{name: "self", inputs: map[string]runInputDefinitionYAML{"target": resolved("target")}, wantErr: `"target" names the resolved input itself`},
		{name: "undeclared", inputs: map[string]runInputDefinitionYAML{"target": resolved("missing")}, wantErr: `"missing" is not a declared input`},
		{name: "resolved input", inputs: map[string]runInputDefinitionYAML{"target": resolved("other"), "other": resolved()}, wantErr: `"other" has its own resolver`},
		{name: "duplicate", inputs: map[string]runInputDefinitionYAML{"target": resolved("flag", "flag"), "flag": flag}, wantErr: `"flag" is listed more than once`},
		{name: "too many", inputs: map[string]runInputDefinitionYAML{"target": resolved(tooMany...), "flag": flag}, wantErr: "9 inputs exceed maximum 8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			definitions, err := normalizeRunInputDefinitions(tc.inputs)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), "inputs.target.resolver.context-inputs: "+tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// An explicit value replaces the default and an input with
			// neither is omitted.
			for _, run := range []struct {
				explicit map[string]json.RawMessage
				want     map[string]string
			}{
				{explicit: nil, want: map[string]string{"flag": "false"}},
				{explicit: map[string]json.RawMessage{"flag": json.RawMessage("true"), "limit": json.RawMessage("3")}, want: map[string]string{"flag": "true", "limit": "3"}},
			} {
				ctx := withRunInputResolverContext(t.Context(), definitions, run.explicit)
				got := make(map[string]string)
				selected, err := runInputResolverContextInputs(ctx, []string{"flag", "limit"})
				if err != nil {
					t.Fatal(err)
				}
				for name, value := range selected {
					got[name] = string(value)
				}
				if !maps.Equal(got, run.want) {
					t.Fatalf("context inputs = %v, want %v", got, run.want)
				}
			}
			if got, err := runInputResolverContextInputs(t.Context(), nil); got != nil || err != nil {
				t.Fatalf("resolver without context inputs = %v, %v", got, err)
			}
			if got, err := runInputResolverContextInputs(t.Context(), []string{"flag"}); got != nil || err == nil {
				t.Fatalf("context inputs without resolution context = %v, %v; want an error", got, err)
			}
		})
	}
}
