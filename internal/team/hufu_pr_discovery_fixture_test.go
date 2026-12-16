package team

import (
	"encoding/json"
	"fmt"
	"strings"
)

func hufuPRDiscoveryFixture(item *TodoItem, wantCount int, dual, localized bool) map[string]any {
	model := strings.TrimPrefix(item.ExecutionTarget.String(), "ollama/")
	findings := []map[string]any{}
	if wantCount > 0 {
		add := func(path, claim string) map[string]any {
			finding := map[string]any{"path": path, "line": json.Number("1.0"), "side": "new", "severity": "warning", "summary": claim, "detail": claim,
				"evidence": []string{item.WorksetBinding.Inputs[0].ID}}
			findings = append(findings, finding)
			return finding
		}
		if wantCount == ordinaryBatchCandidates || wantCount == fullBatchCandidates {
			for index := range wantCount / 2 {
				add("source.go", fmt.Sprintf("Subprocess can run without a timeout (%d)", index+1))
			}
			return map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}}
		}
		add("source.go", "Empty quote may match")["context"] = []map[string]any{{"path": "old guard.go", "side": "old", "match": `quote != ""`}}
		if !dual || model == "primary" {
			add("source.go", "Subprocess can run without a timeout")
			deleted := add("old guard.go", "Low-impact follow-up")
			delete(deleted, "line")
			deleted["side"] = "old"
			deleted["context"] = []map[string]any{{"path": "old guard.go", "side": "old", "line": json.Number("1e0")}}
			add("missing.go", "Caller impact unknown")
			add("source.go", "Pre-existing issue")["line"] = json.Number("2")
			add("mismatch.go", "Contradictory anchor")
		}
		if wantCount == 9 && model == "secondary" {
			add("source.go", "Every subprocess hangs")
			add("source.go", "Cleanup error")
		}
	}
	report := map[string]any{"report": model + " report", "findings": findings, "limitations": []string{}}
	if localized {
		report["labels"] = map[string]string{
			"head": "審查版本", "base": "基礎版本", "old": "舊版", "source_paths": "來源路徑",
			"actionable": "值得修正的問題", "no_actionable": "未確認需要修正的問題。",
			"low_priority": "低優先觀察", "inconclusive": "證據不足的候選問題", "refuted": "已排除的候選問題",
			"limitations": "證據限制", "trigger": "觸發條件", "impact": "影響", "evidence": "驗證證據", "readiness": "GitHub 合併就緒判定",
		}
	}
	if item.WorksetBinding.Bindings["pr_action"] == "assess_readiness" {
		report["report"] = "READY TO MERGE"
		report["gap_labels"] = map[string]string{"thread_coverage": "審查討論串涵蓋不完整（筆數上限）", "no_checks": "GitHub 未回傳檢查結果"}
	}
	return report
}
