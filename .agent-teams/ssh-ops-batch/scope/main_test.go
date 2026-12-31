package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestOrderedOperations(t *testing.T) {
	const restart = `{"target_id":"a","operation_id":"restart_service","params":{"service_id":"web"}}`
	const read = `{"target_id":"b","operation_id":"recent_logs","params":{"log_id":"app","lines":5}}`
	for _, tc := range []struct {
		name, rows string
		valid      bool
	}{
		{"mixed", restart + "," + read, true}, {"duplicate", restart + "," + restart, false},
		{"unit", strings.Replace(restart, "web", "web.service", 1), false},
		{"wildcard", strings.Replace(read, "b", "*", 1), false},
		{"excess", strings.Replace(read, ":5", ":101", 1), false},
		{"command", strings.Replace(restart, `"service_id"`, `"command"`, 1), false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"type": "prepare_ssh_batch", "payload": `{"batch":[` + tc.rows + `]}`})
			var out bytes.Buffer
			err := Run(t.Context(), bytes.NewReader(raw), &out)
			if (err == nil) != tc.valid || (!tc.valid && out.Len() != 0) {
				t.Fatalf("scope: %s %v", out.String(), err)
			}
			if tc.valid && (strings.Count(out.String(), `"receipted_change":true`) != 1 || !strings.Contains(out.String(), "dispatch-1") || strings.Contains(out.String(), "dispatch-2") || !strings.Contains(out.String(), `"max_lines":5`)) {
				t.Fatal(out.String())
			}
		})
	}
}
