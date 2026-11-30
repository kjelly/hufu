package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	reviewBatchedCriticContract = "critic-review-batched"
	reviewBatchedReportContract = "synthesize-review-batched"
)

func isReviewCriticContract(id string) bool {
	return id == "critic-review" || id == reviewBatchedCriticContract
}

// Verify every group's input membership and semantic gap decisions before
// combining results. The inventory is recomputed from current accepted
// sources and the individual critics already crossed verifyCritique.
func verifyBatchedReportInputs(current sourceSession, inventory handoffInventory, allTasks map[string]sourceTask, values map[string]payload, records map[string]record) ([]gapResolution, error) {
	critics := make([]map[string]string, len(inventory.Batches))
	reports := make([]sourceTask, len(inventory.Batches))
	groupOf := make(map[string]int)
	for index, batch := range inventory.Batches {
		for _, id := range batch.SourceTaskIDs {
			groupOf[id] = index
		}
	}
	for _, item := range current.Tasks {
		switch item.ContractID {
		case reviewBatchedCriticContract:
			if len(item.EvidenceFrom) != 1 {
				return nil, fmt.Errorf("review batch critic %s lacks a single source", item.ID)
			}
			source := item.EvidenceFrom[0]
			index, ok := groupOf[source]
			if !ok {
				return nil, fmt.Errorf("review batch critic %s selected an unplanned source", item.ID)
			}
			if critics[index] == nil {
				critics[index] = make(map[string]string)
			}
			if critics[index][source] != "" {
				return nil, fmt.Errorf("duplicate critic for review batch source %s", source)
			}
			critics[index][source] = item.ID
		case reviewBatchedReportContract:
			if len(item.EvidenceFrom) == 0 {
				return nil, fmt.Errorf("review batch report %s lacks bound sources", item.ID)
			}
			index, ok := groupOf[item.EvidenceFrom[0]]
			if !ok {
				return nil, fmt.Errorf("review batch report %s selected an unplanned source", item.ID)
			}
			if reports[index].ID != "" {
				return nil, fmt.Errorf("duplicate review batch report for group %d", index+1)
			}
			reports[index] = item
		case "critic-review", "synthesize-review":
			return nil, fmt.Errorf("single-batch review contract %q cannot certify grouped evidence", item.ContractID)
		}
	}
	resolutions := []gapResolution{}
	for index, batch := range inventory.Batches {
		gaps, err := verifyBatchedReport(batch, critics[index], reports[index], allTasks, values, records)
		if err != nil {
			return nil, fmt.Errorf("review batch %d: %w", index+1, err)
		}
		resolutions = append(resolutions, gaps...)
	}
	return resolutions, nil
}

func verifyBatchedReport(batch handoffBatch, critics map[string]string, author sourceTask, allTasks map[string]sourceTask, values map[string]payload, records map[string]record) ([]gapResolution, error) {
	if len(critics) != len(batch.RequiredCriticSources) {
		return nil, fmt.Errorf("review batch critique coverage differs from inventory")
	}
	ids := append([]string{}, batch.SourceTaskIDs...)
	for _, source := range batch.RequiredCriticSources {
		if critics[source] == "" {
			return nil, fmt.Errorf("review batch lacks accepted critique of %s", source)
		}
		ids = append(ids, critics[source])
	}
	report, err := accepted(author)
	if err != nil {
		return nil, err
	}
	if len(author.EvidenceFrom) != len(ids) {
		return nil, fmt.Errorf("review batch report omitted or added evidence sources")
	}
	tasks := make(map[string]sourceTask, len(ids))
	subset := make(map[string]record, len(ids))
	for index, id := range ids {
		if author.EvidenceFrom[index] != id || allTasks[id].ID == "" || tasks[id].ID != "" {
			return nil, fmt.Errorf("review batch report substituted or repeated evidence source %s", id)
		}
		tasks[id] = allTasks[id]
		subset[id] = records[id]
	}
	if err := bind(report.InputReview, ids, tasks, values); err != nil {
		return nil, err
	}
	if err := verifyBoundGaps(report, subset, tasks, author); err != nil {
		return nil, err
	}
	return report.GapResolutions, nil
}

// Publish the complete canonical evidence as an artifact. Only the compact
// conclusion and artifact identity are injected into the terminal report.
func publishBatchedReviewReport(current sourceSession, out io.Writer) error {
	if err := verifyHandoffInventory(current); err != nil {
		return err
	}
	inventory, err := collectReviewHandoffs(current)
	if err != nil {
		return err
	}
	if len(inventory.Batches) < 2 {
		return fmt.Errorf("batched report requires a multi-batch review inventory")
	}
	tasks, values, records, err := collectReportSources(current)
	if err != nil {
		return err
	}
	snapshot, err := collectSnapshotCoverage(current)
	if err != nil {
		return err
	}
	tests := reportTestEvidence(current)
	coverage, completion, err := deriveReportCompletion(tasks, values, records, tests, snapshot)
	if err != nil {
		return err
	}
	resolutions, err := verifyBatchedReportInputs(current, inventory, tasks, values, records)
	if err != nil {
		return err
	}
	findings, err := canonicalDraftFindings(current, tasks, records)
	if err != nil {
		return err
	}
	outcomes, err := collectSupplementOutcomes(current)
	if err != nil {
		return err
	}
	var scope json.RawMessage
	for _, item := range current.Tasks {
		if item.ContractID == "produce-workset" && item.VerifiedOutputs && item.Result != nil {
			scope = item.Result.RuntimeOutputs["scope"]
		}
	}
	if err := verifyActionEvidence(current, payload{Scope: scope, Tests: tests}); err != nil {
		return err
	}
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sources := make([]inputReview, 0, len(ids))
	for _, id := range ids {
		sources = append(sources, inputReview{TaskID: id, Hash: tasks[id].Result.Payload.Hash, Record: values[id].Record})
	}
	data, err := json.Marshal(map[string]any{
		"audit_complete": true, "coverage": coverage, "completion": completion,
		"scope": scope, "test_verification": tests, "snapshot_coverage": snapshot,
		"canonical_findings": findings, "input_review": sources,
		"gap_resolutions": resolutions, "supplement_outcomes": outcomes,
	})
	if err != nil {
		return err
	}
	workspace := os.Getenv("HUFU_WORKSPACE")
	if workspace == "" || current.ArtifactDataDirectory == "" {
		return fmt.Errorf("verified batched report requires the action workspace")
	}
	data, pages, err := partitionCanonicalReport(workspace, data)
	if err != nil {
		return err
	}
	artifact, err := writeBatchedReportArtifact(workspace, "canonical_report.json", "canonical_review_report", data)
	if err != nil {
		return err
	}
	path := filepath.Join(current.ArtifactDataDirectory, artifact.ID)
	markdown, err := renderBatchedReport(completion, findings, ids, records, tests, path)
	if err != nil {
		return err
	}
	markdown, readerPages, err := partitionReaderReport(workspace, current.ArtifactDataDirectory, markdown)
	if err != nil {
		return err
	}
	pages = append(pages, readerPages...)
	readerReport, err := writeBatchedReportArtifact(workspace, "review_report.md", "review_report_markdown", []byte(markdown))
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{
		"outputs": map[string]any{
			"review_report_verification": map[string]any{"passed": true, "report_payload_sha256": artifact.SHA256, "report_artifact": artifact, "reader_report_artifact": readerReport, "pages": pages},
			"review_completion":          completion,
			"report_artifact":            artifact,
			"report_path":                path,
			"reader_report_path":         filepath.Join(current.ArtifactDataDirectory, readerReport.ID),
		},
		"artifacts": append([]snapshotInventoryReference{artifact, readerReport}, pages...),
	})
}

func partitionCanonicalReport(workspace string, data []byte) ([]byte, []snapshotInventoryReference, error) {
	if len(data) <= maxSnapshotArtifactBytes {
		return data, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, nil, err
	}
	type pagedField struct {
		Count int                          `json:"count"`
		Pages []snapshotInventoryReference `json:"pages"`
	}
	index := make(map[string]pagedField)
	var pages []snapshotInventoryReference
	for _, name := range []string{"input_review", "canonical_findings", "gap_resolutions", "supplement_outcomes"} {
		var rows []json.RawMessage
		if err := json.Unmarshal(fields[name], &rows); err != nil {
			return nil, nil, err
		}
		field := pagedField{Count: len(rows), Pages: []snapshotInventoryReference{}}
		for start := 0; start < len(rows); {
			end, size := start, 0
			for end < len(rows) && size < maxSnapshotArtifactBytes/2 {
				size += len(rows[end]) + 1
				end++
			}
			body, err := json.Marshal(rows[start:end])
			if err != nil {
				return nil, nil, err
			}
			ref, err := writeBatchedReportArtifact(workspace, fmt.Sprintf("report-%s-%04d.json", name, len(field.Pages)+1), "review_report_evidence_page", body)
			if err != nil {
				return nil, nil, err
			}
			field.Pages = append(field.Pages, ref)
			pages = append(pages, ref)
			start = end
		}
		index[name] = field
		delete(fields, name)
	}
	encoded, err := json.Marshal(index)
	if err != nil {
		return nil, nil, err
	}
	fields["evidence_pages"] = encoded
	root, err := json.Marshal(fields)
	return root, pages, err
}

func partitionReaderReport(workspace, directory, report string) (string, []snapshotInventoryReference, error) {
	if len(report) <= maxSnapshotArtifactBytes {
		return report, nil, nil
	}
	var root strings.Builder
	fmt.Fprint(&root, "# 審查報告\n\n")
	var pages []snapshotInventoryReference
	for len(report) > 0 {
		end := len(report)
		if end > maxSnapshotArtifactBytes/2 {
			end = strings.LastIndex(report[:maxSnapshotArtifactBytes/2], "\n") + 1
			if end == 0 {
				return "", nil, fmt.Errorf("report contains an oversized line")
			}
		}
		name := fmt.Sprintf("review-report-%04d.md", len(pages)+1)
		ref, err := writeBatchedReportArtifact(workspace, name, "review_report_markdown_page", []byte(report[:end]))
		if err != nil {
			return "", nil, err
		}
		fmt.Fprintf(&root, "- [審查報告第 %d 部分](<%s>)\n", len(pages)+1, filepath.Join(directory, ref.ID))
		pages = append(pages, ref)
		report = report[end:]
	}
	return root.String(), pages, nil
}

func writeBatchedReportArtifact(directory, name, kind string, data []byte) (snapshotInventoryReference, error) {
	if len(data) == 0 || len(data) > maxSnapshotArtifactBytes {
		return snapshotInventoryReference{}, fmt.Errorf("report %s requires 1..%d artifact bytes", name, maxSnapshotArtifactBytes)
	}
	if err := os.WriteFile(filepath.Join(directory, name), data, 0o600); err != nil {
		return snapshotInventoryReference{}, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	return snapshotInventoryReference{ID: "sha256-" + digest, Kind: kind, Path: name, SHA256: digest, Bytes: int64(len(data))}, nil
}

func renderBatchedReport(completion reportCompletion, findings []canonicalFinding, ids []string, records map[string]record, testData json.RawMessage, appendix string) (string, error) {
	var tests targetedTestEvidence
	if err := json.Unmarshal(testData, &tests); err != nil || tests.Passed == nil || tests.ExitCode == nil {
		return "", fmt.Errorf("missing report test outcome")
	}
	var output strings.Builder
	fmt.Fprintf(&output, "# 審查結果\n\n%s\n\n## Go 測試\n\n通過 `%t`，退出碼 `%d`。\n", completion.Summary, *tests.Passed, *tests.ExitCode)
	if !*tests.Passed {
		fmt.Fprintf(&output, "\n%s\n\n%s\n", tests.Gap, tests.Diagnostic)
	}
	fmt.Fprint(&output, "\n## Findings\n")
	critics := make(map[string][]decision)
	for _, id := range ids {
		r := records[id]
		if r.Kind == "critique" && len(r.InputReview) == 1 {
			critics[r.InputReview[0].TaskID] = r.Decisions
		}
	}
	if len(findings) == 0 {
		fmt.Fprint(&output, "\n審查來源未提出具體 findings。\n")
	}
	for _, group := range findings {
		for _, source := range group.Sources {
			f := records[source.TaskID].Findings[source.Index]
			fmt.Fprintf(&output, "\n### %s\n\n位置 `%s`，原始嚴重度 `%s`。\n\n%s\n", f.Summary, group.Location, f.Severity, f.Detail)
			if group.SourceSide == "old" {
				fmt.Fprintf(&output, "\n此位置位於刪除側版本 `%s`。\n", group.SourceRevision)
			}
			for _, verdict := range critics[source.TaskID] {
				if verdict.FindingIndex == source.Index {
					fmt.Fprintf(&output, "\n獨立複核 `%s`，複核嚴重度 `%s`。\n\n%s\n", verdict.Verdict, verdict.Severity, verdict.Rationale)
					if verdict.MissingEvidence != "" {
						fmt.Fprintf(&output, "\n待補證據為 %s\n", verdict.MissingEvidence)
					}
					fmt.Fprintf(&output, "\n%s\n", critiqueNextStep(verdict.Verdict))
				}
			}
		}
	}
	fmt.Fprintf(&output, "\n## 完整證據\n\n[審查稽核附錄](<%s>) 包含固定範圍、各分區收據、缺口、跨工作集判定和測試證據。\n", appendix)
	return output.String(), nil
}

func critiqueNextStep(verdict string) string {
	switch verdict {
	case "confirmed":
		return "依確認的嚴重度修正後重新驗證。"
	case "downgraded":
		return "依複核後的嚴重度評估並處理。"
	case "rejected":
		return "在稽核附錄保留原始提案與駁回理由。"
	default:
		return "先補齊缺少的證據，再評估這項發現是否成立。"
	}
}

func verifyReviewCompletion(current sourceSession, out io.Writer) error {
	inventory, err := collectReviewHandoffs(current)
	if err != nil {
		return err
	}
	if err := verifyHandoffInventory(current); err != nil {
		return err
	}
	auditContract := "verify-review-report"
	if len(inventory.Batches) > 0 {
		auditContract = "verify-batched-review-report"
	}
	var verified, artifact, completion, path, readerPath json.RawMessage
	var terminal sourceTask
	for _, item := range current.Tasks {
		if item.ContractID == "synthesize-large-review" {
			if terminal.ID != "" {
				return fmt.Errorf("ambiguous batched terminal report")
			}
			terminal = item
		}
		if item.ContractID != auditContract {
			continue
		}
		if verified != nil || !item.VerifiedOutputs || item.Result == nil {
			return fmt.Errorf("missing or ambiguous native report audit")
		}
		verified = item.Result.RuntimeOutputs["review_report_verification"]
		artifact = item.Result.RuntimeOutputs["report_artifact"]
		completion = item.Result.RuntimeOutputs["review_completion"]
		path = item.Result.RuntimeOutputs["report_path"]
		readerPath = item.Result.RuntimeOutputs["reader_report_path"]
	}
	var audit struct {
		Passed bool                         `json:"passed"`
		SHA256 string                       `json:"report_payload_sha256"`
		Report snapshotInventoryReference   `json:"report_artifact"`
		Reader snapshotInventoryReference   `json:"reader_report_artifact"`
		Pages  []snapshotInventoryReference `json:"pages"`
	}
	if err := json.Unmarshal(verified, &audit); err != nil || !audit.Passed {
		return fmt.Errorf("required report audit did not pass")
	}
	if len(inventory.Batches) > 0 {
		if _, err := accepted(terminal); err != nil {
			return err
		}
		var final struct {
			Artifact   json.RawMessage `json:"report_artifact"`
			Completion json.RawMessage `json:"completion"`
			Path       json.RawMessage `json:"report_path"`
			ReaderPath json.RawMessage `json:"reader_report_path"`
		}
		if err := json.Unmarshal(terminal.Result.Payload.Value, &final); err != nil ||
			!equalJSON(final.Artifact, artifact) || !equalJSON(final.Completion, completion) || !equalJSON(final.Path, path) || !equalJSON(final.ReaderPath, readerPath) {
			return fmt.Errorf("batched terminal report changed the verified report binding")
		}
		var ref snapshotInventoryReference
		if json.Unmarshal(artifact, &ref) != nil || ref != audit.Report || ref.SHA256 != audit.SHA256 || ref.Kind != "canonical_review_report" || audit.Reader.Kind != "review_report_markdown" {
			return fmt.Errorf("batched terminal report lacks its audited artifact identities")
		}
		if err := verifyBatchedReportArtifact(current.ArtifactDataDirectory, ref, path); err != nil {
			return err
		}
		if err := verifyBatchedReportArtifact(current.ArtifactDataDirectory, audit.Reader, readerPath); err != nil {
			return err
		}
		for _, ref := range audit.Pages {
			if ref.Kind != "review_report_markdown_page" && ref.Kind != "review_report_evidence_page" {
				return fmt.Errorf("invalid batched report page kind")
			}
			if _, err := readSnapshotArtifact(current.ArtifactDataDirectory, ref); err != nil {
				return err
			}
		}
	} else if terminal.ID != "" {
		return fmt.Errorf("single-batch audit has an unexpected batched terminal report")
	}
	return json.NewEncoder(out).Encode(map[string]any{"outputs": map[string]any{"review_report_verification": verified}})
}

func verifyBatchedReportArtifact(directory string, ref snapshotInventoryReference, rawPath json.RawMessage) error {
	var path string
	if json.Unmarshal(rawPath, &path) != nil || path != filepath.Join(directory, ref.ID) {
		return fmt.Errorf("batched report link does not name the verified artifact")
	}
	_, err := readSnapshotArtifact(directory, ref)
	return err
}
