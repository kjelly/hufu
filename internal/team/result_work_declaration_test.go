package team

import (
	"errors"
	"strings"
	"testing"
)

func TestParseWorkDeclaration(t *testing.T) {
	block := func(body string) string { return "```" + workDeclarationFence + "\n" + body + "\n```" }
	delivered := block(`{"report_status": "delivered"}`)
	for _, tt := range []struct {
		name   string
		report string
		want   string
	}{
		{name: "declaration after the report", report: "Reviewed the patch.\n\n" + delivered, want: "delivered"},
		{name: "windows line endings", report: strings.ReplaceAll("Reviewed.\n"+delivered, "\n", "\r\n"), want: "delivered"},
		{name: "indented fences", report: "  ```" + workDeclarationFence + "\n{\"report_status\":\"unavailable\"}\n  ```", want: "unavailable"},
		{name: "progress text without declaration", report: "已讀取變更，準備開始審查"},
		{name: "json fence is not a declaration", report: "```json\n{\"report_status\": \"delivered\"}\n```"},
		{name: "repeated declaration", report: delivered + "\n" + delivered},
		{name: "unterminated declaration", report: "```" + workDeclarationFence + "\n{\"report_status\": \"delivered\"}"},
		{name: "invalid json", report: block(`{"report_status": delivered}`)},
		{name: "duplicate keys", report: block(`{"report_status": "unavailable", "report_status": "delivered"}`)},
		{name: "not an object", report: block(`["delivered"]`)},
		{name: "oversized", report: block(`{"report_status": "delivered", "note": "` + strings.Repeat("x", maxWorkDeclarationBytes) + `"}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			declaration, err := parseWorkDeclaration(tt.report)
			if tt.want == "" {
				if !errors.Is(err, errWorkDeclarationUnavailable) {
					t.Fatalf("parseWorkDeclaration() = %v, %v; want %v", declaration, err, errWorkDeclarationUnavailable)
				}
				return
			}
			if err != nil || declaration["report_status"] != tt.want {
				t.Fatalf("parseWorkDeclaration() = %v, %v; want report_status %q", declaration, err, tt.want)
			}
		})
	}
}

func TestWithoutWorkDeclarationInputs(t *testing.T) {
	compiled := &CompiledResultContract{runtimeInputs: []resultRuntimeInputSpec{
		{Target: "/scope", SourceTask: "fetch-pr", Output: "scope"},
		{Target: "/report_status", SourceKind: workDeclarationSourceKind, Output: "report_status"},
	}}
	subset := withoutWorkDeclarationInputs(compiled)
	if len(subset.runtimeInputs) != 1 || subset.runtimeInputs[0].Target != "/scope" || len(compiled.runtimeInputs) != 2 {
		t.Fatalf("withoutWorkDeclarationInputs() = %+v; original %+v", subset.runtimeInputs, compiled.runtimeInputs)
	}
	if withoutWorkDeclarationInputs(nil) != nil {
		t.Fatal("withoutWorkDeclarationInputs(nil) should stay nil")
	}
}
