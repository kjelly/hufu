package main

import (
	"os"
	"reflect"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRecordFromSavedRun(t *testing.T) {
	completed, err := recordFromReport(fixture(t, "completed-report.json"), fixture(t, "completed-trace.json"), fixture(t, "completed-routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := recordFromReport(fixture(t, "blocked-report.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		got, want any
	}{
		{"completed target", completed.Target, "kjelly/hufu#180"},
		{"completed run", completed.RunID, "run-20261216T113047.481466177Z-7b225f5fc7da"},
		{"completed is complete", completed.complete(), true},
		{"completed hufu revision", completed.Version, Version{HufuRevision: "9009ab73ca5b", HufuModified: true}},
		{"completed repairs attempted", *completed.RepairsAttempted, 3},
		{"completed repairs succeeded", *completed.RepairsSucceeded, 3},
		{"completed tokens", *completed.TotalTokens, int64(504528)},
		{"completed duration", *completed.DurationMS, int64(396274)},
		{"completed publication", *completed.Published, false},
		{"completed frozen base", completed.BaseSHA, "438a5269b53562ad3e3111c37ef45f5c33dc2cf4"},
		{"completed frozen head", completed.HeadSHA, "5ec6ef7548169e463ed8c0a012ad00aaf3f2b2fd"},
		{"completed routes", completed.Models, []string{"ollama/glm-5.3-flash:cloud"}},
		{"completed has no block", completed.BlockedStage + completed.BlockedReason, ""},
		{"completed tasks", len(completed.Tasks), 12},
		{"repeated stage keys stay distinct", completed.Tasks[2].Key, "analyze-pr/2"},
		{"executed task", *completed.Tasks[0].Changed, true},
		{"blocked target", blocked.Target, "kjelly/hufu#175"},
		{"blocked is not complete", blocked.complete(), false},
		{"blocked outcome is known", blocked.undetermined(), false},
		{"blocked stage", blocked.BlockedStage, "integrate-pr"},
		{"blocked reason", blocked.BlockedReason, "policy_violation/preparation_failed"},
		{"blocked repairs attempted", *blocked.RepairsAttempted, 4},
		{"blocked tokens are missing, not zero", blocked.TotalTokens, (*int64)(nil)},
		{"blocked task routes are missing", blocked.Tasks[0].Changed, (*bool)(nil)},
	}
	for _, tc := range cases {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestRecordFromSavedRunRejectsUnusableInput(t *testing.T) {
	cases := []struct {
		name                  string
		report, trace, routes []byte
	}{
		{"report is not JSON", []byte("{"), nil, nil},
		{"report names no run", []byte(`{"report":{}}`), nil, nil},
		{"trace is not JSON", fixture(t, "completed-report.json"), []byte("no"), nil},
		{"routes are not JSON", fixture(t, "completed-report.json"), nil, []byte("no")},
	}
	for _, tc := range cases {
		if _, err := recordFromReport(tc.report, tc.trace, tc.routes); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

func TestBlockedReasonDoesNotDependOnMapOrder(t *testing.T) {
	report := []byte(`{"report":{"run_id":"r","result":{"outcome":"blocked","stop_reason":"stop","metrics":{"protocol_repair_failures_by_reason":{"c":1,"a":1,"d":1,"b":1}}}}}`)
	for range 20 {
		rec, err := recordFromReport(report, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rec.BlockedReason != "stop/a/b/c/d" {
			t.Fatalf("blocked reason = %q", rec.BlockedReason)
		}
	}
}

func TestTraceWithoutUsageLeavesTokensMissing(t *testing.T) {
	tokens, err := traceTokens([]byte(`{"data":{"run_id":"r","entries":[{"kind":"provider_invocation_settled","provider_invocation":{}},{"kind":"run_finished"}]}}`), "r")
	if err != nil || tokens != nil {
		t.Fatalf("tokens = %v, err = %v", tokens, err)
	}
}
