package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRestartScope(t *testing.T) {
	const valid = `{"target_id":"node-a","operation_id":"restart_service","service_id":"web"}`
	for _, tc := range []struct {
		name, raw string
		matched   bool
	}{
		{"service", valid, true},
		{"ambiguous", "null", false},
		{"other target", strings.Replace(valid, "node-a", "node-b", 1), false},
		{"other operation", strings.Replace(valid, "restart_service", "stop_service", 1), false},
		{"unit", strings.Replace(valid, "web", "web.service", 1), false},
		{"command", strings.Replace(valid, "web", "web;echo", 1), false},
		{"unknown field", strings.Replace(valid, "}", `,"command":"other"}`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := Run(t.Context(), strings.NewReader(`{"type":"resolve_run_input","context_inputs":{"target":"node-a"},"candidate_value":`+tc.raw+`}`), &out)
			var result struct {
				Status string
				Value  json.RawMessage
			}
			if err != nil || json.Unmarshal(out.Bytes(), &result) != nil || (result.Status == "matched") != tc.matched || (len(result.Value) > 0) != tc.matched {
				t.Fatalf("candidate %v: %s", err, out.String())
			}
		})
	}
}
