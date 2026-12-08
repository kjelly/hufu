package taiexforecast_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/kjelly/hufu/internal/team"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// compileSchema compiles a team result schema both through Hufu's runtime
// contract compiler and as a plain JSON Schema for direct validation. Like the
// runtime, the plain compiler does not assert "format", so date shapes must be
// enforced with patterns.
func compileSchema(t *testing.T, path string) (*jsonschema.Schema, map[string]any) {
	t.Helper()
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
	return schema, document
}

func TestResearchMarketDatesUseISODates(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) { testResearchMarketDates(t, "schemas/research-"+version+".json") })
	}
}

func testResearchMarketDates(t *testing.T, path string) {
	schema, _ := compileSchema(t, path)
	for _, test := range []struct {
		name        string
		kind        string
		day         string
		wantInvalid bool
	}{
		{name: "baseline date", kind: "baseline", day: "2026-12-02"},
		{name: "calendar date", kind: "calendar", day: "2026-12-03"},
		{name: "baseline prose date", kind: "baseline", day: "last friday", wantInvalid: true},
		{name: "calendar timestamp", kind: "calendar", day: "2026-12-03T09:00:00+08:00", wantInvalid: true},
		{name: "baseline impossible date", kind: "baseline", day: "2026-99-99", wantInvalid: true},
		{name: "calendar impossible date", kind: "calendar", day: "2026-13-01", wantInvalid: true},
		{name: "calendar day past month end", kind: "calendar", day: "2026-04-31", wantInvalid: true},
		{name: "baseline non-leap february 29", kind: "baseline", day: "2026-02-29", wantInvalid: true},
		{name: "baseline leap day", kind: "baseline", day: "2028-02-29"},
		{name: "news timestamp", kind: "news", day: "2026-12-02T15:00:00+08:00"},
	} {
		t.Run(test.name, func(t *testing.T) {
			finding := map[string]any{
				"kind": test.kind, "assessment": "verified", "claim": "fixture", "date_or_time": test.day,
				"sources": []any{map[string]any{"url": "https://example.org/a", "publisher": "fixture", "quote": "q", "page_status": "fetched"}},
			}
			if test.kind == "baseline" {
				finding["close"] = 25000
			}
			value := map[string]any{"track": "market", "summary": "fixture", "limitations": "fixture", "findings": []any{finding}}
			if err := schema.Validate(value); (err != nil) != test.wantInvalid {
				t.Fatalf("schema validation: %v, want invalid = %t", err, test.wantInvalid)
			}
		})
	}
}

func TestForecastRequiresAcceptedNewsAndMarketEvidence(t *testing.T) {
	for _, version := range []string{"v1", "v2", "v3"} {
		t.Run(version, func(t *testing.T) { testForecastEvidence(t, "schemas/forecast-"+version+".json") })
	}
}

func testForecastEvidence(t *testing.T, path string) {
	schema, document := compileSchema(t, path)
	report := template.Must(template.New("report").Option("missingkey=error").
		Parse(document["x-hufu-final-report"].(string)))

	for _, test := range []struct {
		name        string
		news        string
		calendar    string
		baseline    string
		status      string
		category    string
		cutoff      string
		wantInvalid bool
	}{
		{name: "forecast", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲"},
		{name: "invalid category", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "平盤", wantInvalid: true},
		{name: "unverified news", news: "unverified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "unverified calendar", news: "verified", calendar: "unverified", baseline: "verified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "unverified close", news: "verified", calendar: "verified", baseline: "unverified", status: "forecast", category: "漲", wantInvalid: true},
		{name: "evidence gap", news: "unverified", calendar: "verified", baseline: "verified", status: "insufficient_evidence"},
		{name: "cutoff must be an RFC 3339 Taipei time", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", cutoff: "garbage+08:00", wantInvalid: true},
		{name: "cutoff with impossible date and time", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", cutoff: "2026-99-99T99:99:99+08:00", wantInvalid: true},
		{name: "cutoff day past month end", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", cutoff: "2026-02-30T17:00:00+08:00", wantInvalid: true},
		{name: "cutoff hour 24", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", cutoff: "2026-12-02T24:00:00+08:00", wantInvalid: true},
		{name: "cutoff with fractional seconds", news: "verified", calendar: "verified", baseline: "verified", status: "forecast", category: "漲", cutoff: "2026-12-02T17:00:00.5+08:00"},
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
			cutoff := test.cutoff
			if cutoff == "" {
				cutoff = "2026-12-02T17:00:00+08:00"
			}
			base := finding("baseline", test.baseline, "2026-12-02")
			base["close"] = 25000
			value := map[string]any{
				"review_complete": true, "status": test.status, "cutoff": cutoff,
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
			} else if !strings.Contains(text, "證據不足") || strings.Contains(text, "https://example.org/news") || strings.Contains(text, "| 大漲 |") {
				t.Fatalf("report promoted unverified evidence: %s", text)
			}
		})
	}
}

// TestDatePatternsMatchCalendar checks the market-date and cutoff patterns
// against Go's calendar for every year, month and day digit pair in a range
// that spans the Gregorian century rules, because the runtime does not assert
// JSON Schema "format" and the patterns are the only date check.
func TestDatePatternsMatchCalendar(t *testing.T) {
	_, research := compileSchema(t, "schemas/research-v1.json")
	_, forecast := compileSchema(t, "schemas/forecast-v1.json")
	finding := research["$defs"].(map[string]any)["finding"].(map[string]any)
	marketDate := finding["allOf"].([]any)[0].(map[string]any)["then"].(map[string]any)["properties"].(map[string]any)["date_or_time"].(map[string]any)
	cutoff := forecast["properties"].(map[string]any)["cutoff"].(map[string]any)
	datePattern := regexp.MustCompile(marketDate["pattern"].(string))
	cutoffPattern := regexp.MustCompile(cutoff["pattern"].(string))
	// The current contracts must keep the exact patterns checked below.
	_, researchV2 := compileSchema(t, "schemas/research-v2.json")
	if got := researchV2["$defs"].(map[string]any)["date"].(map[string]any)["pattern"]; got != marketDate["pattern"] {
		t.Fatalf("research-v2 date pattern diverged: %v", got)
	}
	for _, version := range []string{"v2", "v3"} {
		_, forecastCurrent := compileSchema(t, "schemas/forecast-"+version+".json")
		if got := forecastCurrent["properties"].(map[string]any)["cutoff"].(map[string]any)["pattern"]; got != cutoff["pattern"] {
			t.Fatalf("forecast-%s cutoff pattern diverged: %v", version, got)
		}
	}

	for year := 1896; year <= 2404; year++ {
		for month := 0; month <= 13; month++ {
			for day := 0; day <= 32; day++ {
				value := fmt.Sprintf("%04d-%02d-%02d", year, month, day)
				_, err := time.Parse(time.DateOnly, value)
				if got, want := datePattern.MatchString(value), err == nil; got != want {
					t.Fatalf("market date %s: pattern match = %t, calendar valid = %t", value, got, want)
				}
				stamp := value + "T17:00:00+08:00"
				if got, want := cutoffPattern.MatchString(stamp), err == nil; got != want {
					t.Fatalf("cutoff %s: pattern match = %t, calendar valid = %t", stamp, got, want)
				}
			}
		}
	}
	for _, test := range []struct {
		clock string
		want  bool
	}{
		{clock: "00:00:00", want: true},
		{clock: "23:59:59", want: true},
		{clock: "09:30:00.125", want: true},
		{clock: "24:00:00"},
		{clock: "23:60:00"},
		{clock: "23:59:60"},
		{clock: "9:30:00"},
	} {
		stamp := "2026-12-02T" + test.clock + "+08:00"
		if got := cutoffPattern.MatchString(stamp); got != test.want {
			t.Errorf("cutoff %s: pattern match = %t, want %t", stamp, got, test.want)
		}
	}
}

// TestForecastProbabilitiesSumAndSelectMaximum runs complete forecast payloads
// through Hufu's canonical result validation. JSON Schema alone accepts any
// four 0–100 integers, so the contract's x-hufu-distributions declaration must
// reject totals other than 100 and a category below the highest probability
// before an invalid forecast can be accepted or rendered.
func TestForecastProbabilitiesSumAndSelectMaximum(t *testing.T) {
	const path = "schemas/forecast-v3.json"
	raw, err := os.ReadFile("../" + path)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := team.CompileResultContractDocument(path, raw)
	if err != nil {
		t.Fatal(err)
	}
	_, document := compileSchema(t, path)
	report := template.Must(template.New("report").Option("missingkey=error").
		Parse(document["x-hufu-final-report"].(string)))

	verified := func(kind, day string) map[string]any {
		return map[string]any{
			"kind": kind, "assessment": "verified", "date_or_time": day, "claim": kind,
			"sources": []any{map[string]any{"publisher": "fixture", "url": "https://example.org/" + kind}},
		}
	}
	input := func(track string, findings ...any) map[string]any {
		return map[string]any{"task_id": track, "payload_sha256": strings.Repeat("a", 64),
			"track": track, "findings": append([]any{}, findings...)}
	}
	for _, test := range []struct {
		name          string
		status        string
		category      string
		probabilities []int // 大漲, 漲, 跌, 大跌
		wantErrors    []string
		wantReport    []string
	}{
		{name: "valid probabilities", status: "forecast", category: "漲", probabilities: []int{2, 55, 42, 1},
			wantReport: []string{"2026-12-03 預測 漲", "| 2% | 55% | 42% | 1% |"}},
		{name: "tied highest probability", status: "forecast", category: "跌", probabilities: []int{5, 45, 45, 5},
			wantReport: []string{"2026-12-03 預測 跌", "| 5% | 45% | 45% | 5% |"}},
		{name: "probabilities above 100", status: "forecast", category: "漲", probabilities: []int{40, 40, 40, 40},
			wantErrors: []string{"/probabilities: values sum to 160, want exactly 100"}},
		{name: "probabilities below 100", status: "forecast", category: "漲", probabilities: []int{2, 50, 27, 1},
			wantErrors: []string{"/probabilities: values sum to 80, want exactly 100"}},
		{name: "category below highest probability", status: "forecast", category: "跌", probabilities: []int{2, 55, 42, 1},
			wantErrors: []string{`/category: selects "跌" with 42, below the largest value 55 (漲)`}},
		{name: "insufficient evidence has no probabilities", status: "insufficient_evidence",
			wantReport: []string{"證據不足"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := verified("baseline", "2026-12-02")
			base["close"] = 25000
			value := map[string]any{
				"review_complete": true, "status": test.status, "cutoff": "2026-12-02T17:00:00+08:00",
				"reasoning": "fixture", "reflection_impact": "no history", "limitations": "fixture",
				"input_review": []any{
					input("news", verified("news", "2026-12-02T15:00:00+08:00")),
					input("market", verified("calendar", "2026-12-03"), base),
					input("reflection"),
				},
			}
			if test.category != "" {
				value["category"] = test.category
				value["probabilities"] = map[string]any{
					"大漲": test.probabilities[0], "漲": test.probabilities[1],
					"跌": test.probabilities[2], "大跌": test.probabilities[3],
				}
			}
			payload, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			err = compiled.ValidateStructuredPayload(payload)
			if len(test.wantErrors) > 0 {
				if err == nil {
					t.Fatal("result contract accepted an invalid forecast")
				}
				for _, want := range test.wantErrors {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("validation error = %v, want field error %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("result contract rejected a valid result: %v", err)
			}
			var out bytes.Buffer
			if err := report.Execute(&out, value); err != nil {
				t.Fatal(err)
			}
			text := out.String()
			for _, want := range test.wantReport {
				if !strings.Contains(text, want) {
					t.Fatalf("report lacks %q: %s", want, text)
				}
			}
			if test.status != "forecast" && strings.Contains(text, "| 大漲 |") {
				t.Fatalf("insufficient evidence report rendered a probability table: %s", text)
			}
		})
	}
}
