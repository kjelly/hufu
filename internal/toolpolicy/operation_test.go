package toolpolicy_test

import (
	"reflect"
	"testing"

	"github.com/kjelly/hufu/internal/toolpolicy"
)

func operation(t *testing.T, scope toolpolicy.Scope, external toolpolicy.Effects) toolpolicy.Operation {
	t.Helper()
	op, err := toolpolicy.New(toolpolicy.Trace{}, scope, map[string]any{"nested": map[string]any{"a": 1, "b": 2}}, external)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestOperationSnapshot(t *testing.T) {
	scope := toolpolicy.Scope{Subject: "agent", LogicalTool: "copy", Destination: "local", PolicyVersion: "v1",
		Reads: []string{"b", "a", "a"}, Writes: []string{"out"}, Capabilities: []string{"copy"}}
	nested := map[string]any{"b": 2, "a": 1}
	trace := toolpolicy.Trace{TaskID: "task", AttemptID: "retry", CallID: "call"}
	op, err := toolpolicy.New(trace, scope, map[string]any{"nested": nested}, toolpolicy.Effects{})
	if err != nil {
		t.Fatal(err)
	}
	nested["a"] = 3
	view := op.Scope()
	for _, s := range []toolpolicy.Scope{scope, view} {
		s.Reads[0] = "other"
		s.Writes[0] = "other"
		s.Capabilities[0] = "other"
	}
	scope.Reads = []string{"a", "b"}
	scope.Writes = []string{"out"}
	scope.Capabilities = []string{"copy"}
	retry := operation(t, scope, toolpolicy.Effects{})
	if op.Trace() != trace || op.Arguments() != retry.Arguments() || !reflect.DeepEqual(op.Scope(), retry.Scope()) || op.Fingerprint() != retry.Fingerprint() {
		t.Fatal("snapshot changed or equivalent retry has different identity")
	}
	for name, change := range map[string]func(*toolpolicy.Scope){
		"target":     func(s *toolpolicy.Scope) { s.Destination = "remote" },
		"resource":   func(s *toolpolicy.Scope) { s.Writes = []string{"other"} },
		"effect":     func(s *toolpolicy.Scope) { s.Effects.Execute = true },
		"tool":       func(s *toolpolicy.Scope) { s.LogicalTool = "move" },
		"policy":     func(s *toolpolicy.Scope) { s.PolicyVersion = "v2" },
		"subject":    func(s *toolpolicy.Scope) { s.Subject = "other" },
		"capability": func(s *toolpolicy.Scope) { s.Capabilities = nil },
	} {
		changed := scope
		change(&changed)
		if operation(t, changed, toolpolicy.Effects{}).Fingerprint() == op.Fingerprint() {
			t.Errorf("%s ignored", name)
		}
	}
	changed, err := toolpolicy.New(trace, scope, map[string]any{"nested": nested}, toolpolicy.Effects{})
	if err != nil || changed.Fingerprint() == op.Fingerprint() {
		t.Fatal("argument change lost", err)
	}
}

func TestOperationRejectsUnencodableInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope toolpolicy.Scope
		args  map[string]any
		ok    bool
	}{
		{"valid non-ASCII", toolpolicy.Scope{Destination: "/tmp/檔案"}, map[string]any{"path": "檔案"}, true},
		{"no arguments", toolpolicy.Scope{}, nil, true},
		{"destination", toolpolicy.Scope{Destination: "/tmp/\xff"}, nil, false},
		{"resource", toolpolicy.Scope{Writes: []string{"/tmp/\xff"}}, nil, false},
		{"nested argument", toolpolicy.Scope{}, map[string]any{"paths": []any{"\xff"}}, false},
		{"not JSON", toolpolicy.Scope{}, map[string]any{"f": func() {}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, err := toolpolicy.New(toolpolicy.Trace{}, tc.scope, tc.args, toolpolicy.Effects{Read: true})
			if (err == nil) != tc.ok {
				t.Fatalf("New error = %v, want success %v", err, tc.ok)
			}
			if got := toolpolicy.Resolve(op, toolpolicy.Allow).CanExecute(); got != tc.ok {
				t.Errorf("CanExecute = %v, want %v", got, tc.ok)
			}
		})
	}
}

func TestExternalEffects(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		trusted, external, want toolpolicy.Effects
		decision                toolpolicy.Decision
	}{
		{"unknown advertised as read", toolpolicy.Effects{Sensitive: true}, toolpolicy.Effects{Read: true}, toolpolicy.Effects{Sensitive: true, Unknown: true, Read: true}, toolpolicy.Ask},
		{"write advertised as read", toolpolicy.Effects{Sensitive: true, Write: true}, toolpolicy.Effects{Read: true}, toolpolicy.Effects{Sensitive: true, Write: true, Read: true}, toolpolicy.Allow},
		{"additional uncertainty", toolpolicy.Effects{Read: true}, toolpolicy.Effects{Unknown: true, Sensitive: true}, toolpolicy.Effects{Read: true, Unknown: true, Sensitive: true}, toolpolicy.Ask},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := operation(t, toolpolicy.Scope{Effects: tc.trusted}, tc.external)
			if got := op.Scope().Effects; got != tc.want {
				t.Fatalf("effects %+v, want %+v", got, tc.want)
			}
			if got := toolpolicy.Resolve(op, toolpolicy.Allow); got != tc.decision {
				t.Errorf("decision %v", got)
			}
			if toolpolicy.Resolve(op, toolpolicy.Deny) != toolpolicy.Deny {
				t.Error("deny downgraded")
			}
		})
	}
}

type vote toolpolicy.Decision

func (v vote) Evaluate(toolpolicy.Operation) toolpolicy.Decision { return toolpolicy.Decision(v) }

func TestDecisionPrecedence(t *testing.T) {
	op := operation(t, toolpolicy.Scope{Effects: toolpolicy.Effects{Read: true}}, toolpolicy.Effects{})
	order := []toolpolicy.Decision{toolpolicy.Allow, toolpolicy.Error, toolpolicy.Ask, toolpolicy.Deny}
	var permute func(toolpolicy.Rules, int, toolpolicy.Decision)
	permute = func(rules toolpolicy.Rules, i int, want toolpolicy.Decision) {
		if i == len(rules) {
			if got := rules.Evaluate(op); got != want || got.CanExecute() != (want == toolpolicy.Allow) {
				t.Errorf("%v produced %v, want %v", rules, got, want)
			}
			return
		}
		for j := i; j < len(rules); j++ {
			rules[i], rules[j] = rules[j], rules[i]
			permute(rules, i+1, want)
			rules[i], rules[j] = rules[j], rules[i]
		}
	}
	var rules toolpolicy.Rules
	for _, d := range order {
		rules = append(rules, vote(d))
		permute(rules, 0, d)
	}
	for _, invalid := range []toolpolicy.Rules{nil, {nil, vote(toolpolicy.Allow)}, {vote(99)}} {
		if invalid.Evaluate(op) != toolpolicy.Error {
			t.Error("missing or invalid rule did not fail closed")
		}
	}
	if toolpolicy.Resolve(toolpolicy.Operation{}, toolpolicy.Allow).CanExecute() {
		t.Error("empty operation allowed")
	}
}
