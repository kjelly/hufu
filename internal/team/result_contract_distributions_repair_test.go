package team

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const distributionRepairExtension = `[{"values_pointer": "/shares", "total": 100, "selection_pointer": "/pick"}]`

// Distribution violations over model-owned fields earn the same result-only
// repair as JSON Schema violations, while a constraint that reads any
// runtime-owned location stays fail-closed.
func TestDistributionRepairClassification(t *testing.T) {
	for _, tc := range []struct {
		name, runtimeOwned, payload string
		want                        bool
	}{
		{"total over model fields", "/note", `{"status":"ok","pick":"a","shares":{"a":40,"b":40,"c":0},"note":"bound"}`, true},
		{"selection over model fields", "/note", `{"status":"ok","pick":"c","shares":{"a":40,"b":40,"c":20},"note":"bound"}`, true},
		{"both violations over model fields", "", `{"status":"ok","pick":"c","shares":{"a":40,"b":40,"c":0}}`, true},
		{"runtime-owned values", "/shares", `{"status":"ok","pick":"a","shares":{"a":40,"b":40,"c":0}}`, false},
		{"runtime-owned value member", "/shares/c", `{"status":"ok","pick":"a","shares":{"a":40,"b":40,"c":0}}`, false},
		{"total read with runtime-owned selection", "/pick", `{"status":"ok","pick":"a","shares":{"a":40,"b":40,"c":0}}`, false},
		{"runtime-owned ancestor", "", `{"status":"ok","pick":"a","shares":{"a":40,"b":40,"c":0}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompileResultContractDocument("distribution.json", []byte(distributionTestSchema(distributionRepairExtension)))
			if err != nil {
				t.Fatal(err)
			}
			if tc.runtimeOwned != "" {
				compiled.runtimeInputs = []resultRuntimeInputSpec{{Target: tc.runtimeOwned}}
			}
			if tc.name == "runtime-owned ancestor" {
				compiled.evidenceInputs = &resultEvidenceInputsSpec{RuntimeOwned: true, ItemsPointer: "/shares"}
			}
			_, err = validateStructuredResultPayload(compiled, compiled.ref(true), []byte(tc.payload))
			if _, ok := errors.AsType[*resultPayloadSchemaError](err); !ok {
				t.Fatalf("distribution violation was not a canonical payload error: %v", err)
			}
			if got := collectionModelSchemaFailure(compiled, nil, err); got != tc.want {
				t.Fatalf("repairability=%t want=%t error=%v", got, tc.want, err)
			}
		})
	}
}

// The local submit_result/collector admission and the external proposal
// admission must classify the same canonical rejection the same way.
func TestDistributionRepairSharedByLocalAndExternalAdmission(t *testing.T) {
	compiled, err := CompileResultContractDocument("distribution.json", []byte(distributionTestSchema(distributionRepairExtension)))
	if err != nil {
		t.Fatal(err)
	}
	c, item, _, _ := resultCollectionTaskFixture(t, "http://127.0.0.1:1/v1", false, func(spec *TodoSpec) {
		spec.ResultContract = new(compiled.ref(true))
	}, func(c *Coordinator) {
		c.session.ResultContracts = map[string]*CompiledResultContract{compiled.ID: compiled}
	})
	for _, tc := range []struct {
		name, payload string
		wantRejected  bool
	}{
		{"valid", `{"status":"ok","pick":"a","shares":{"a":50,"b":40,"c":10}}`, false},
		{"tied largest", `{"status":"ok","pick":"b","shares":{"a":45,"b":45,"c":10}}`, false},
		{"total below", `{"status":"ok","pick":"a","shares":{"a":40,"b":30,"c":10}}`, true},
		{"selection below largest", `{"status":"ok","pick":"c","shares":{"a":50,"b":40,"c":10}}`, true},
		{"json schema violation", `{"status":"ok","pick":"a","shares":{"a":150,"b":0,"c":0}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, message, localRepairable := c.structuredPayloadForAdmission(item.ID, []byte(tc.payload))
			_, externalErr := validateExternalResultPayload(AttemptRequest{resultContractSchema: compiled}, nil, nil, compiled.ref(true), externalResultPayloadSources{}, nil, []byte(tc.payload))
			if (message != "") != tc.wantRejected || (externalErr != nil) != tc.wantRejected {
				t.Fatalf("local=%q external=%v, want rejected=%t", message, externalErr, tc.wantRejected)
			}
			if !tc.wantRejected {
				return
			}
			externalRepairable := localResultRejectionReason(externalErr) == RepairFailureInvalidSchema
			if !localRepairable || !externalRepairable {
				t.Fatalf("local repairable=%t external reason=%s: %s", localRepairable, localResultRejectionReason(externalErr), message)
			}
		})
	}
}

// The bundled taiex-forecast contract keeps input_review runtime-owned, so a
// forecast whose model-owned probabilities or category break the declared
// distribution must still earn a result-only correction.
func TestForecastContractDistributionRepairIsResultOnly(t *testing.T) {
	path := filepath.Join(bundledTeamsDir(t), "taiex-forecast", "schemas", "forecast-v3.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := CompileResultContractDocument("forecast-v3.json", raw)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.evidenceInputs.runtimeOwned() || len(compiled.distributions) != 1 {
		t.Fatal("forecast contract no longer declares runtime-owned inputs and one distribution")
	}
	finding := func(kind, day string) map[string]any {
		return map[string]any{"kind": kind, "assessment": "verified", "date_or_time": day, "claim": kind,
			"close": 25000, "sources": []any{map[string]any{"publisher": "fixture", "url": "https://example.org/" + kind}}}
	}
	input := func(track string, findings ...any) map[string]any {
		return map[string]any{"task_id": track, "payload_sha256": strings.Repeat("a", 64), "track": track, "findings": append([]any{}, findings...)}
	}
	for _, tc := range []struct {
		name          string
		category      string
		probabilities []int
		want          string
	}{
		{"total below 100", "漲", []int{2, 50, 27, 1}, "/probabilities: values sum to 80"},
		{"category below highest", "跌", []int{2, 55, 42, 1}, `/category: selects "跌"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"review_complete": true, "status": "forecast", "cutoff": "2026-12-02T17:00:00+08:00",
				"reasoning": "fixture", "reflection_impact": "no history", "limitations": "fixture",
				"input_review": []any{
					input("news", finding("news", "2026-12-02T15:00:00+08:00")),
					input("market", finding("calendar", "2026-12-03"), finding("baseline", "2026-12-02")),
					input("reflection"),
				},
				"category":      tc.category,
				"probabilities": map[string]any{"大漲": tc.probabilities[0], "漲": tc.probabilities[1], "跌": tc.probabilities[2], "大跌": tc.probabilities[3]},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = validateStructuredResultPayload(compiled, compiled.ref(true), payload)
			if err == nil || !strings.Contains(formatResultPayloadValidationError(err), tc.want) {
				t.Fatalf("error = %v, want field error %q", err, tc.want)
			}
			if !collectionModelSchemaFailure(compiled, nil, err) {
				t.Fatalf("forecast distribution error was not repairable: %v", err)
			}
		})
	}
}
