package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestScopeSelection(t *testing.T) {
	for _, tc := range []struct {
		name, selected, candidate string
		ok                        bool
	}{
		{"cpu", "node-a", `{"target_id":"node-a","checks":["cpu"]}`, true},
		{"logs", "node-a", `{"target_id":"node-a","checks":["recent_logs"],"log_id":"app","lines":100}`, true},
		{"no selection", "", `{"target_id":"node-a","checks":["cpu"]}`, false},
		{"mismatch", "node-b", `{"target_id":"node-a","checks":["cpu"]}`, false},
		{"ambiguous or mixed", "node-a", "null", false},
		{"duplicate", "node-a", `{"target_id":"node-a","checks":["cpu","cpu"]}`, false},
		{"mixed", "node-a", `{"target_id":"node-a","checks":["cpu","restart"]}`, false},
		{"path", "node-a", `{"target_id":"node-a","checks":["recent_logs"],"log_id":"/tmp/file","lines":10}`, false},
		{"overflow", "node-a", `{"target_id":"node-a","checks":["recent_logs"],"log_id":"app","lines":101}`, false},
		{"missing service", "node-a", `{"target_id":"node-a","checks":["service_status"]}`, false},
		{"unrelated", "node-a", `{"target_id":"node-a","checks":["disk"],"service_id":"web"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(request{Type: "resolve_run_input", Context: map[string]string{"target": tc.selected}, Candidate: json.RawMessage(tc.candidate)})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := Run(t.Context(), bytes.NewReader(raw), &out); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Status string
				Value  json.RawMessage
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if tc.ok && (got.Status != "matched" || string(got.Value) != tc.candidate) || !tc.ok && (got.Status != "ambiguous" || len(got.Value) != 0) {
				t.Fatalf("unexpected scope %s", out.String())
			}
		})
	}
}

func TestScopeRejectsExplicitPlan(t *testing.T) {
	var out bytes.Buffer
	if err := Run(t.Context(), strings.NewReader(`{"type":"resolve_run_input","explicit_value":{"target_id":"node-a","checks":["disk"]},"context_inputs":{"target":"node-a"}}`), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"status":"ambiguous"`) {
		t.Fatal(out.String())
	}
}
