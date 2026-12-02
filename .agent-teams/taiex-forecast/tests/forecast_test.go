package taiexforecast_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"text/template"

	"github.com/kjelly/hufu/internal/team"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestForecastRequiresAcceptedNewsAndMarketEvidence(t *testing.T) {
	const path = "schemas/forecast-v1.json"
	raw, err := os.ReadFile("../" + path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.CompileResultContractDocument(path, raw); err != nil {
		t.Fatal(err)
	}

	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(path, document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	report := template.Must(template.New("report").Option("missingkey=error").
		Parse(document["x-hufu-final-report"].(string)))

	for _, test := range []struct {
		name        string
		news        string
		calendar    string
		baseline    string
		status      string
		category    string
		wantInvalid bool
	}{
		{name: "forecast", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲"},
		{name: "invalid category", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "平盤", wantInvalid: true},
		{name: "unverified news", news: "unverified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "unverified calendar", news: "verified", calendar: "unverified", baseline: "verified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "unverified close", news: "verified", calendar: "verified", baseline: "unverified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "evidence gap", news: "unverified", calendar: "verified", baseline: "verified", status: "insufficient_evidence"},
		{name: "evidence gap cannot publish a category", news: "unverified", calendar: "verified", baseline: "verified", status: "insufficient_evidence", category: "漲", wantInvalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			finding := func(kind, assessment, day string) map[string]any {
				return map[string]any{
					"kind": kind, "assessment": assessment, "date_or_time": day, "claim": kind,
					"sources": []any{map[string]any{"publisher": "fixture", "url": "https://example.org/" + kind}},
				}
			}
			input := func(track string, findings ...any) map[string]any {
				return map[string]any{"task_id": track, "payload_sha256": strings.Repeat("a", 64),
					"track": track, "findings": append([]any{}, findings...)}
			}
			base := finding("baseline", test.baseline, "2026-12-02")
			base["close"] = 25000
			value := map[string]any{
				"review_complete": true, "status": test.status, "cutoff": "2026-12-02T17:00:00+08:00",
				"reasoning": "fixture", "reflection_impact": "no history", "limitations": "fixture",
				"input_review": []any{
					input("news", finding("news", test.news, "2026-12-02T15:00:00+08:00")),
					input("market", finding("calendar", test.calendar, "2026-12-03"), base),
					input("reflection"),
				},
			}
			if test.category != "" {
				value["category"] = test.category
				value["probabilities"] = map[string]any{"大漲": 2, "漲": 55, "跌": 42, "大跌": 1}
			}
			if err := schema.Validate(value); (err != nil) != test.wantInvalid {
				t.Fatalf("schema validation: %v, want invalid = %t", err, test.wantInvalid)
			}
			if test.wantInvalid {
				return
			}
			var out bytes.Buffer
			if err := report.Execute(&out, value); err != nil {
				t.Fatal(err)
			}
			text := out.String()
			if test.status == "forecast" {
				if !strings.Contains(text, "2026-12-03 預測 漲") || !strings.Contains(text, "25000 點") {
					t.Fatalf("report lost the verified market dates or close: %s", text)
				}
			} else if !strings.Contains(text, "證據不足") || strings.Contains(text, "https://example.org/news") {
				t.Fatalf("report promoted unverified evidence: %s", text)
			}
		})
	}
}
