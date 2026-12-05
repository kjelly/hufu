package team

import (
	"fmt"
	"strings"
	"testing"
)

// recursiveDistributionSchema reaches the same node through both a named
// property and a matching pattern at every step, so traversal that kept
// duplicates would double its work per pointer token.
func recursiveDistributionSchema(shares, pointer string) string {
	return `{
  "type": "object",
  "properties": {"tree": {"$ref": "#/$defs/node"}, "pick": {"enum": ["a", "b"]}},
  "$defs": {
    "node": {
      "type": "object",
      "properties": {"n": {"$ref": "#/$defs/node"}, "shares": ` + shares + `},
      "patternProperties": {"^n$": {"$ref": "#/$defs/node"}}
    }
  },
  "x-hufu-distributions": [{"values_pointer": "` + pointer + `", "total": 100, "selection_pointer": "/pick"}]
}`
}

// chainedDistributionSchema puts the numeric members in the first of layers
// reference layers and last into the final layer.
func chainedDistributionSchema(layers int, last string) string {
	var defs []string
	for i := 0; i < layers-1; i++ {
		extra := ""
		if i == 0 {
			extra = `"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}, `
		}
		defs = append(defs, fmt.Sprintf(`"l%d": {%s"$ref": "#/$defs/l%d"}`, i, extra, i+1))
	}
	defs = append(defs, fmt.Sprintf(`"l%d": %s`, layers-1, last))
	return `{
  "type": "object",
  "properties": {"shares": {"$ref": "#/$defs/l0"}},
  "$defs": {` + strings.Join(defs, ",\n") + `},
  "x-hufu-distributions": [{"values_pointer": "/shares", "total": 100}]
}`
}

// loopedDistributionSchema reaches /n again through a chain of links
// reference layers, so every pointer token walks the whole chain.
func loopedDistributionSchema(links, tokens int) string {
	var defs []string
	for i := 0; i < links; i++ {
		next := fmt.Sprintf("#/$defs/c%d", i+1)
		if i == links-1 {
			next = "#/$defs/node"
		}
		defs = append(defs, fmt.Sprintf(`"c%d": {"$ref": %q}`, i, next))
	}
	return `{
  "type": "object",
  "properties": {"tree": {"$ref": "#/$defs/node"}},
  "$defs": {
    "node": {"type": "object", "properties": {"n": {"$ref": "#/$defs/c0"}, "shares": {"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}}},
    ` + strings.Join(defs, ",\n") + `
  },
  "x-hufu-distributions": [{"values_pointer": "/tree` + strings.Repeat("/n", tokens) + `/shares", "total": 100}]
}`
}

// sharedDistributionSchema declares count distributions over objects whose
// members each reference one chain of links layers.
func sharedDistributionSchema(count, members, links int) string {
	var props, chain, decls, values []string
	for i := 0; i < members; i++ {
		props = append(props, fmt.Sprintf(`"m%d": {"$ref": "#/$defs/c0"}`, i))
	}
	for i := 0; i < links; i++ {
		next := fmt.Sprintf(`{"$ref": "#/$defs/c%d"}`, i+1)
		if i == links-1 {
			next = `{"type": "number"}`
		}
		chain = append(chain, fmt.Sprintf(`"c%d": %s`, i, next))
	}
	for i := 0; i < count; i++ {
		values = append(values, fmt.Sprintf(`"v%d": {"$ref": "#/$defs/pair"}`, i))
		decls = append(decls, fmt.Sprintf(`{"values_pointer": "/v%d", "total": 100}`, i))
	}
	return `{
  "type": "object",
  "properties": {` + strings.Join(values, ", ") + `},
  "$defs": {
    "pair": {"type": "object", "properties": {` + strings.Join(props, ", ") + `}},
    ` + strings.Join(chain, ",\n") + `
  },
  "x-hufu-distributions": [` + strings.Join(decls, ", ") + `]
}`
}

func TestResultDistributionsTraversal(t *testing.T) {
	const numeric = `{"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}`
	const labeled = `{"type": "object", "required": ["label"], "properties": {"a": {"type": "number"}, "b": {"type": "number"}, "label": {"type": "string"}}}`
	deep := "/tree" + strings.Repeat("/n", 12)
	for _, test := range []struct {
		name    string
		schema  string
		wantErr string
	}{
		{name: "convergent recursive path", schema: recursiveDistributionSchema(numeric, deep+"/shares")},
		{name: "string member on a convergent recursive path", schema: recursiveDistributionSchema(labeled, deep+"/shares"), wantErr: `member "label" must allow only numbers`},
		{name: "numeric chain beyond 32 layers", schema: chainedDistributionSchema(40, `{"properties": {"c": {"type": "integer"}}}`)},
		{name: "required string member beyond 32 layers", schema: chainedDistributionSchema(40, `{"required": ["label"], "properties": {"label": {"type": "string"}}}`), wantErr: `member "label" must allow only numbers`},
		{name: "reference cycle", schema: chainedDistributionSchema(40, `{"$ref": "#/$defs/l0"}`)},
		{name: "long acyclic chain is walked completely", schema: chainedDistributionSchema(1100, `{"required": ["label"], "properties": {"label": {"type": "string"}}}`), wantErr: `member "label" must allow only numbers`},
		{name: "looped pointer within the budget", schema: loopedDistributionSchema(100, 100)},
		{name: "looped pointer beyond the budget", schema: loopedDistributionSchema(600, 120), wantErr: "exceeds the 65536 step preflight budget"},
		{name: "pointer longer than the pointer limit", schema: loopedDistributionSchema(1, 300), wantErr: "pointer is longer than 512 bytes"},
		{name: "one declaration within the budget", schema: sharedDistributionSchema(1, 40, 300)},
		{name: "declarations share one budget", schema: sharedDistributionSchema(8, 40, 300), wantErr: "exceeds the 65536 step preflight budget"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := CompileResultContractDocument("distribution.json", []byte(test.schema))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("compile: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("compile error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

// Each pointer step keeps one copy of every schema that applies, so work on
// a convergent recursive path stays bounded by the distinct schemas.
func TestResultDistributionSchemaNodesDeduplicate(t *testing.T) {
	const numeric = `{"type": "object", "properties": {"a": {"type": "number"}, "b": {"type": "number"}}}`
	pointer := "/tree" + strings.Repeat("/n", 12)
	compiled, err := CompileResultContractDocument("distribution.json", []byte(recursiveDistributionSchema(numeric, pointer+"/shares")))
	if err != nil {
		t.Fatal(err)
	}
	walk := newResultDistributionWalk()
	nodes, err := walk.schemaNodes(compiled.schema, pointer)
	if err != nil {
		t.Fatal(err)
	}
	// The named property and the matching pattern are the only two schemas
	// that apply to /n at any depth.
	if len(nodes) != 2 {
		t.Fatalf("pointer traversal kept %d schemas, want the 2 distinct ones", len(nodes))
	}
	layers, err := walk.layers(append(nodes, nodes...))
	if err != nil {
		t.Fatal(err)
	}
	if len(layers) != 3 {
		t.Fatalf("layer traversal kept %d schemas, want the 2 references and their shared target", len(layers))
	}
}
