package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	workspacepkg "github.com/kjelly/hufu/internal/workspace"
)

func TestWriteWorkspaceGCReportsFailuresBeforeCandidates(t *testing.T) {
	candidates := []workspacepkg.TrashWorkspace{{TrashID: "tr_a", TrashPath: "/s/trash/tr_a"}, {TrashID: "tr_b", TrashPath: "/s/trash/tr_b"}}
	result := workspacepkg.GCResult{
		Outcome: "partial", Apply: true, Candidates: candidates,
		Purged:   []workspacepkg.LifecycleItem{{TrashID: "tr_b"}},
		Failures: []workspacepkg.GCFailure{{TrashID: "tr_a", Error: "trash workspace is not a real directory\nsecond line"}},
	}
	tests := []struct {
		name   string
		output string
		check  func(t *testing.T, text string)
	}{
		{name: "text lists failures before candidates", output: "text", check: func(t *testing.T, text string) {
			failed := strings.Index(text, "failed\ttr_a\ttrash workspace is not a real directory second line\n")
			candidate := strings.Index(text, "candidate\t")
			if failed < 0 || candidate < 0 || failed > candidate || !strings.Contains(text, "failures=1\n") {
				t.Fatalf("unexpected text output:\n%s", text)
			}
		}},
		{name: "json includes failures", output: "json", check: func(t *testing.T, text string) {
			var envelope struct {
				Data workspacepkg.GCResult `json:"data"`
			}
			if err := json.Unmarshal([]byte(text), &envelope); err != nil {
				t.Fatal(err)
			}
			decoded := envelope.Data
			if len(decoded.Failures) != 1 || decoded.Failures[0].TrashID != "tr_a" || decoded.Failures[0].Error == "" {
				t.Fatalf("decoded failures = %+v", decoded.Failures)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var buffer bytes.Buffer
			if err := writeWorkspaceGC(&buffer, test.output, result); err != nil {
				t.Fatal(err)
			}
			test.check(t, buffer.String())
		})
	}
}
