package taiexforecast_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/kjelly/hufu/internal/team"
)

const (
	twseBaseURL   = "https://www.twse.com.tw/indicesReport/MI_5MINS_HIST?date=20261101&response=html"
	twseTargetURL = "https://www.twse.com.tw/indicesReport/MI_5MINS_HIST?date=20261201&response=html"
)

func officialSource(url, quote string) map[string]any {
	return map[string]any{"url": url, "publisher": "臺灣證券交易所", "quote": quote, "page_status": "fetched"}
}

func officialClose(date string, close any, sourceIndex int) map[string]any {
	return map[string]any{"date": date, "close": close, "source_index": sourceIndex}
}

// settlementFinding builds a reflection settlement. A nil closes map omits the
// structured values, as in text-only records written under research-v1.
func settlementFinding(assessment string, closes map[string]any, sources ...any) map[string]any {
	finding := map[string]any{
		"kind": "settlement", "assessment": assessment, "date_or_time": "2026-12-01",
		"claim":   "結果 R1：基準 2026-11-30 收盤 25000 點，目標 2026-12-01 收盤 25500 點，實際 +2% 漲，原預測 漲，命中。",
		"sources": append([]any{}, sources...),
	}
	if closes != nil {
		finding["closes"] = closes
	}
	return finding
}

func bothCloses(baseSource, targetSource int) map[string]any {
	return map[string]any{
		"baseline": officialClose("2026-11-30", 25000, baseSource),
		"target":   officialClose("2026-12-01", 25500.5, targetSource),
	}
}

func TestResearchSettlementRecordsBothOfficialCloses(t *testing.T) {
	schema, _ := compileSchema(t, "schemas/research-v2.json")
	shared := officialSource(twseTargetURL, "115/11/30 25,000.00 115/12/01 25,500.50")
	base := officialSource(twseBaseURL, "115/11/30 25,000.00")
	target := officialSource(twseTargetURL, "115/12/01 25,500.50")
	for _, test := range []struct {
		name        string
		finding     map[string]any
		wantInvalid bool
	}{
		{name: "one snapshot covers both closes", finding: settlementFinding("verified", bothCloses(0, 0), shared)},
		{name: "one source per close", finding: settlementFinding("verified", bothCloses(0, 1), base, target)},
		{name: "two sources may reverse order", finding: settlementFinding("verified", bothCloses(1, 0), target, base)},
		{name: "close cites a source that is not present", finding: settlementFinding("verified", bothCloses(0, 1), shared), wantInvalid: true},
		{name: "source index beyond the source limit", finding: settlementFinding("verified", bothCloses(0, 2), base, target), wantInvalid: true},
		{name: "verified settlement without structured closes", finding: settlementFinding("verified", nil, shared), wantInvalid: true},
		{name: "verified settlement missing the target close", finding: settlementFinding("verified",
			map[string]any{"baseline": officialClose("2026-11-30", 25000, 0)}, base), wantInvalid: true},
		{name: "unverified settlement keeps the one confirmed close", finding: settlementFinding("unverified",
			map[string]any{"baseline": officialClose("2026-11-30", 25000, 0)}, base)},
		{name: "unverified settlement without closes", finding: settlementFinding("unverified", nil, base)},
		{name: "empty closes object", finding: settlementFinding("unverified", map[string]any{}, base), wantInvalid: true},
		{name: "zero close", finding: settlementFinding("verified", map[string]any{
			"baseline": officialClose("2026-11-30", 0, 0), "target": officialClose("2026-12-01", 25500, 0)}, shared), wantInvalid: true},
		{name: "negative close", finding: settlementFinding("verified", map[string]any{
			"baseline": officialClose("2026-11-30", 25000, 0), "target": officialClose("2026-12-01", -1, 0)}, shared), wantInvalid: true},
		{name: "close as text", finding: settlementFinding("verified", map[string]any{
			"baseline": officialClose("2026-11-30", "25,000", 0), "target": officialClose("2026-12-01", 25500, 0)}, shared), wantInvalid: true},
		{name: "close date in ROC calendar", finding: settlementFinding("verified", map[string]any{
			"baseline": officialClose("115/11/30", 25000, 0), "target": officialClose("2026-12-01", 25500, 0)}, shared), wantInvalid: true},
		{name: "close without date", finding: settlementFinding("verified", map[string]any{
			"baseline": map[string]any{"close": 25000, "source_index": 0}, "target": officialClose("2026-12-01", 25500, 0)}, shared), wantInvalid: true},
		{name: "unknown close field", finding: settlementFinding("verified", map[string]any{
			"baseline": officialClose("2026-11-30", 25000, 0), "target": officialClose("2026-12-01", 25500, 0),
			"return": 2}, shared), wantInvalid: true},
		{name: "closes on a baseline finding", finding: map[string]any{
			"kind": "baseline", "assessment": "verified", "claim": "base", "date_or_time": "2026-11-30", "close": 25000,
			"closes": bothCloses(0, 0), "sources": []any{shared}}, wantInvalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := map[string]any{"track": "reflection", "summary": "fixture", "limitations": "fixture",
				"findings": []any{test.finding}}
			if err := schema.Validate(value); (err != nil) != test.wantInvalid {
				t.Fatalf("schema validation: %v, want invalid = %t", err, test.wantInvalid)
			}
		})
	}
}

// forecastWithReflection is an accepted forecast whose runtime-bound reflection
// input carries the given findings.
func forecastWithReflection(reflection ...any) map[string]any {
	input := func(track string, findings ...any) map[string]any {
		return map[string]any{"task_id": track, "payload_sha256": strings.Repeat("a", 64),
			"track": track, "findings": append([]any{}, findings...)}
	}
	source := []any{map[string]any{"publisher": "fixture", "url": "https://example.org/market"}}
	return map[string]any{
		"review_complete": true, "status": "forecast", "cutoff": "2026-12-02T17:00:00+08:00",
		"category": "漲", "probabilities": map[string]any{"大漲": 2, "漲": 55, "跌": 42, "大跌": 1},
		"reasoning": "fixture", "reflection_impact": "fixture", "limitations": "fixture",
		"input_review": []any{
			input("news", map[string]any{"kind": "news", "assessment": "verified", "claim": "news",
				"date_or_time": "2026-12-02T15:00:00+08:00", "sources": source}),
			input("market",
				map[string]any{"kind": "calendar", "assessment": "verified", "claim": "calendar", "date_or_time": "2026-12-03", "sources": source},
				map[string]any{"kind": "baseline", "assessment": "verified", "claim": "baseline", "date_or_time": "2026-12-02",
					"close": 25600, "sources": source}),
			input("reflection", reflection...),
		},
	}
}

func renderReport(t *testing.T, document map[string]any, value map[string]any) string {
	t.Helper()
	report := template.Must(template.New("report").Option("missingkey=error").
		Parse(document["x-hufu-final-report"].(string)))
	var out bytes.Buffer
	if err := report.Execute(&out, value); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestForecastHandoffCarriesSettlementCloses(t *testing.T) {
	for _, version := range []string{"v2", "v3"} {
		t.Run(version, func(t *testing.T) { testForecastHandoffCarriesSettlementCloses(t, "schemas/forecast-"+version+".json") })
	}
}

func testForecastHandoffCarriesSettlementCloses(t *testing.T, path string) {
	schema, document := compileSchema(t, path)
	shared := officialSource(twseTargetURL, "115/11/30 25,000.00 115/12/01 25,500.50")
	base := officialSource(twseBaseURL, "115/11/30 25,000.00")
	target := officialSource(twseTargetURL, "115/12/01 25,500.50")
	const closesLine = "（基準 2026-11-30 官方收盤 25000 點；目標 2026-12-01 官方收盤 25500.5 點）"
	for _, test := range []struct {
		name        string
		finding     map[string]any
		wantInvalid bool
		wantSources []string
		wantCloses  bool
	}{
		{name: "single shared source", finding: settlementFinding("verified", bothCloses(0, 0), shared),
			wantSources: []string{twseTargetURL}, wantCloses: true},
		{name: "two sources", finding: settlementFinding("verified", bothCloses(0, 1), base, target),
			wantSources: []string{twseBaseURL, twseTargetURL}, wantCloses: true},
		{name: "downgraded settlement missing the target close", finding: settlementFinding("unverified",
			map[string]any{"baseline": officialClose("2026-11-30", 25000, 0)}, base)},
		{name: "verified settlement without structured closes", finding: settlementFinding("verified", nil, shared), wantInvalid: true},
		{name: "verified settlement missing the baseline close", finding: settlementFinding("verified",
			map[string]any{"target": officialClose("2026-12-01", 25500.5, 0)}, target), wantInvalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := forecastWithReflection(test.finding)
			if err := schema.Validate(value); (err != nil) != test.wantInvalid {
				t.Fatalf("schema validation: %v, want invalid = %t", err, test.wantInvalid)
			}
			if test.wantInvalid {
				return
			}
			text := renderReport(t, document, value)
			if got := strings.Contains(text, closesLine); got != test.wantCloses {
				t.Fatalf("report shows settlement closes = %t, want %t: %s", got, test.wantCloses, text)
			}
			for _, url := range test.wantSources {
				if !strings.Contains(text, "("+url+")") {
					t.Fatalf("report lost settlement source %s: %s", url, text)
				}
			}
			if !test.wantCloses && strings.Contains(text, twseBaseURL) {
				t.Fatalf("report promoted a downgraded settlement: %s", text)
			}
		})
	}
}

// Records written before structured closes keep validating and rendering under
// the contracts they were produced with; their prose is never reparsed.
func TestTextOnlySettlementReadsUnderOriginalContract(t *testing.T) {
	legacy := settlementFinding("verified", nil, officialSource(twseTargetURL, "115/11/30 25,000.00 115/12/01 25,500.50"))

	researchV1, _ := compileSchema(t, "schemas/research-v1.json")
	reflection := map[string]any{"track": "reflection", "summary": "fixture", "limitations": "fixture", "findings": []any{legacy}}
	if err := researchV1.Validate(reflection); err != nil {
		t.Fatalf("research-v1 rejected a text-only settlement: %v", err)
	}
	researchV2, _ := compileSchema(t, "schemas/research-v2.json")
	if err := researchV2.Validate(reflection); err == nil {
		t.Fatal("research-v2 accepted a new verified settlement without structured closes")
	}

	forecastV1, document := compileSchema(t, "schemas/forecast-v1.json")
	value := forecastWithReflection(legacy)
	if err := forecastV1.Validate(value); err != nil {
		t.Fatalf("forecast-v1 rejected a stored text-only settlement: %v", err)
	}
	text := renderReport(t, document, value)
	if !strings.Contains(text, legacy["claim"].(string)) || strings.Contains(text, "官方收盤 25500.5") {
		t.Fatalf("legacy report changed: %s", text)
	}
	_, current := compileSchema(t, "schemas/forecast-v3.json")
	if text2 := renderReport(t, current, value); !strings.Contains(text2, legacy["claim"].(string)) || strings.Contains(text2, "（基準") {
		t.Fatalf("current template must render a stored text-only settlement as prose only: %s", text2)
	}
}

// Stored results stay bound to the contract hash they were accepted under.
func TestOriginalContractsRemainUnchanged(t *testing.T) {
	for path, want := range map[string]string{
		"schemas/research-v1.json": "b810c2da7d4718235d98ab03defcc804c65112eb6b8cc7f6c80fb7cdee2aad7f",
		"schemas/forecast-v1.json": "70b1f57de8ba717b115abb2b22ad0c7547cb2cc4ba8ba9973bf6e999403c6446",
		"schemas/forecast-v2.json": "ed263251d8a5521c65e63ae2aebd31ddcd1c0ea71d3892cfb9ac5462d5f0237f",
	} {
		raw, err := os.ReadFile("../" + path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want {
			t.Fatalf("original contract %s changed: %s", path, got)
		}
	}
}

// A forecast accepted under forecast-v2 before the forecaster moved to
// forecast-v3 still renders from the upgraded team, because forecast-v2 keeps
// its frozen bytes and the new rule lives in a new contract version.
func TestSavedForecastV2ReportRendersFromUpgradedTeam(t *testing.T) {
	agent, err := os.ReadFile("../forecaster.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agent), "schema: schemas/forecast-v3.json") {
		t.Fatal("forecaster no longer binds forecast-v3; update this regression with the new contract version")
	}
	// The canonical schema hash that forecast-v2 results accepted on main
	// since #99 carry in their payload identity.
	const path = "schemas/forecast-v2.json"
	const frozenSchemaSHA256 = "a1e046cb15451498ee55f5ccc321c2d22f32ef41fcbbfa726f9f2f522182ba2b"
	value, err := json.Marshal(forecastWithReflection())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(value)
	saved := &team.TaskResult{Status: team.TaskResultStatusSuccess, StructuredPayload: &team.ResultPayload{
		Contract: team.ResultContractRef{ID: path, SchemaSHA256: frozenSchemaSHA256, RequireStructured: true},
		Value:    value,
		SHA256:   hex.EncodeToString(sum[:]),
	}}
	teamDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	text, declared, err := team.RenderAcceptedResultReport(teamDir, saved)
	if err != nil || !declared {
		t.Fatalf("saved forecast-v2 report did not render: declared=%t err=%v", declared, err)
	}
	for _, want := range []string{"2026-12-03 預測 漲", "| 2% | 55% | 42% | 1% |", "25600 點"} {
		if !strings.Contains(text, want) {
			t.Fatalf("saved forecast-v2 report lacks %q: %s", want, text)
		}
	}
}
