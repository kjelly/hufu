package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	inspectpkg "github.com/kjelly/hufu/internal/inspect"
	"github.com/kjelly/hufu/internal/team"
)

func TestResultsDefaultReprintsCompleteLatestFinalResponse(t *testing.T) {
	workspace, _ := resultsTestFixture(t)
	deps := resultsTestDeps(t)
	_, output, err := executeResultsTest(t, deps, "--team", "review", "--workspace", workspace)
	if err != nil || output != "coordinator final response\n" {
		t.Fatalf("default output is not the final response body: %q, %v", output, err)
	}
	root := &cobra.Command{Use: "hufu"}
	root.AddCommand(newResultsCommandWithDeps(deps))
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"result", "--team", "review", "--workspace", workspace})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != output {
		t.Fatalf("singular alias changed the response: %q", stdout.String())
	}
}

func TestResultsDefaultDoesNotPreviewMergeOrReplaceFinalBody(t *testing.T) {
	workspace, _ := resultsTestFixture(t)
	deps := resultsTestDeps(t)
	body := "完整最終回覆\n\n```go\n\tif  ready {\n    value := \"a  b\"\n}\n```\nMarkdown line break  \n" + strings.Repeat("完整 findings 內容，不能截斷。\n", 2000) + "最後一行"
	deps.load = func(_ context.Context, scope inspectpkg.HistoricalResultScope) (inspectpkg.HistoricalSnapshot, error) {
		return inspectpkg.HistoricalSnapshot{Coverage: inspectpkg.HistoricalCoverage{Scope: scope}, Results: []inspectpkg.HistoricalResult{
			{Kind: "run_response", Team: "review", RunID: "old", Output: "OLD_RESPONSE", CompletedAt: time.Unix(1, 0)},
			{Kind: "run_response", Team: "review", RunID: "latest", Output: body, Summary: "SUMMARY_MUST_NOT_REPLACE_BODY", CompletedAt: time.Unix(2, 0)},
			{Kind: "task", Team: "review", RunID: "latest", Output: "WORKER_RECEIPT", CompletedAt: time.Unix(3, 0)},
		}}, nil
	}
	_, output, err := executeResultsTest(t, deps, "--team", "review", "--workspace", workspace)
	if err != nil || output != body+"\n" {
		t.Fatalf("default altered or truncated the final body (length %d): %v", len(output), err)
	}
	value, _, err := executeResultsTest(t, deps, "--team", "review", "--workspace", workspace, "--output", "json")
	if err != nil || len(value.Results) != 1 || value.Results[0].Output != body || value.Results[0].Kind != "run_response" {
		t.Fatalf("default JSON changed final body: %v", err)
	}
}

func TestResultsFinalByRunRetainsOriginalReview(t *testing.T) {
	const origin = "run-original"
	const teamName = "hufu-pr"
	body := "PR #62 · Head `" + strings.Repeat("b", 40) + "`\n" + strings.Repeat("- **original finding**\n", 4000) + "- omitted-patch.go"
	newer := "PR #63 · Head `" + strings.Repeat("c", 40) + "`"
	for _, name := range []string{"completed", "resumed"} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			store, err := team.NewEventStore(workspace, origin, "session-review")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			appendEvent := func(runID string, kind team.EventType, payload any) {
				t.Helper()
				if err := store.Append(team.RunEvent{RunID: runID, Type: string(kind), Actor: "coordinator", Payload: resultsTestJSON(t, payload)}); err != nil {
					t.Fatal(err)
				}
			}
			start := func(runID string) { appendEvent(runID, team.EventRunStarted, map[string]string{"team": teamName}) }
			start(origin)
			completed := team.RunFinishedEventPayload{Outcome: team.RunOutcomeCompleted, Response: body}
			if name == "resumed" {
				snapshot, err := team.ResolveRunInputSnapshot(nil, nil, origin, "inv-original", teamName)
				if err != nil {
					t.Fatal(err)
				}
				appendEvent(origin, team.EventRunInputsResolved, snapshot)
				appendEvent(origin, team.EventRunFinished, team.RunFinishedEventPayload{Outcome: team.RunOutcomeFailed, Response: "publication unconfirmed"})
				start("run-resume")
				completed.RunInputs, completed.RunInputOriginRunID = snapshot, origin
				appendEvent("run-resume", team.EventRunFinished, completed)
			} else {
				appendEvent(origin, team.EventRunFinished, completed)
			}
			start("run-new")
			appendEvent("run-new", team.EventRunFinished, team.RunFinishedEventPayload{Outcome: team.RunOutcomeCompleted, Response: newer})
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			deps := resultsTestDeps(t)
			args := []string{"final", "--team", teamName, "--all-branches", "--workspace", workspace}
			if _, output, err := executeResultsTest(t, deps, args...); err != nil || output != newer+"\n" {
				t.Fatalf("unscoped notice did not select the newer review (length %d): %v", len(output), err)
			}
			if _, output, err := executeResultsTest(t, deps, append(args, "--run", origin)...); err != nil || output != body+"\n" {
				t.Fatalf("pinned notice did not recover the original report (length %d): %v", len(output), err)
			}
		})
	}
}

func TestResultsReadPreservesFormattingAndStripsTerminalControls(t *testing.T) {
	var output bytes.Buffer
	response := resultsEnvelope{Results: []inspectpkg.HistoricalResult{{Kind: "run_response", Output: "\x1b]52;c;clipboard-data\a## Final\n\t    a  b  \n\x1b[31mred\x1b[0m"}}}
	if err := writeFinalResponse(&output, "text", response); err != nil {
		t.Fatal(err)
	}
	if output.String() != "## Final\n\t    a  b  \nred\n" {
		t.Fatalf("body formatting or terminal safety changed: %q", output.String())
	}
}

func TestResultsDefaultHasNoWorkerOrDiagnosticFallback(t *testing.T) {
	workspace, _ := resultsTestFixture(t)
	for _, rows := range [][]inspectpkg.HistoricalResult{
		{},
		{{Kind: "task", Team: "review", Output: "WORKER_RECEIPT"}},
		{{Kind: "run_response", Team: "review", Summary: "REASON_IS_NOT_RESPONSE"}},
	} {
		deps := resultsTestDeps(t)
		deps.load = func(_ context.Context, scope inspectpkg.HistoricalResultScope) (inspectpkg.HistoricalSnapshot, error) {
			return inspectpkg.HistoricalSnapshot{Coverage: inspectpkg.HistoricalCoverage{Scope: scope}, Results: rows}, nil
		}
		for _, format := range []string{"text", "json"} {
			_, output, err := executeResultsTest(t, deps, "--team", "review", "--workspace", workspace, "--output", format)
			if err == nil || output != "" {
				t.Fatalf("missing final response printed a fallback in %s: %q, %v", format, output, err)
			}
		}
	}
	for _, flags := range [][]string{{"--agent", "helper"}, {"--status", "done"}, {"--cursor", "cursor"}} {
		if _, _, err := executeResultsTest(t, resultsTestDeps(t), append([]string{"--workspace", workspace}, flags...)...); err == nil {
			t.Fatalf("default accepted an irrelevant worker/pagination flag: %v", flags)
		}
	}
}

func TestResultsReportByRunRetainsOriginalReportSections(t *testing.T) {
	const origin = "run-original"
	const teamName = "hufu-pr"
	for _, name := range []string{"completed", "resumed"} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			store, err := team.NewEventStore(workspace, origin, "session-review")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			appendEvent := func(runID string, kind team.EventType, payload any) {
				t.Helper()
				if err := store.Append(team.RunEvent{RunID: runID, Type: string(kind), Actor: "coordinator", Payload: resultsTestJSON(t, payload)}); err != nil {
					t.Fatal(err)
				}
			}
			pins := []team.RunReportSection{{ID: "review-detail", Title: "Detailed Finding Review Record", Renderer: "template", RendererDigest: "digest-1"}}
			appendEvent(origin, team.EventRunStarted, map[string]any{"team": teamName, "report_section_pins": pins})
			originSections := []team.RunReportSection{{
				ID: "review-detail", Title: "Detailed Finding Review Record", Renderer: "template", RendererDigest: "digest-1",
				Markdown:   "### Inconclusive candidates (3)\n- original candidate detail",
				Provenance: &team.ReportSectionProvenance{RunID: origin, TaskID: "finish-1"},
			}}
			if name == "resumed" {
				snapshot, err := team.ResolveRunInputSnapshot(nil, nil, origin, "inv-original", teamName)
				if err != nil {
					t.Fatal(err)
				}
				appendEvent(origin, team.EventRunInputsResolved, snapshot)
				appendEvent(origin, team.EventRunFinished, team.LifecycleEventPayload{RunID: origin, Outcome: team.RunOutcomeFailed, Response: "interrupted"})
				appendEvent("run-resume", team.EventRunStarted, map[string]any{"team": teamName, "report_section_pins": pins})
				appendEvent("run-resume", team.EventRunFinished, team.LifecycleEventPayload{
					RunID: "run-resume", Outcome: team.RunOutcomeCompleted, Response: "original default report",
					RunInputs: snapshot, RunInputOriginRunID: origin, ReportSections: originSections,
				})
			} else {
				appendEvent(origin, team.EventRunFinished, team.LifecycleEventPayload{
					RunID: origin, Outcome: team.RunOutcomeCompleted, Response: "original default report", ReportSections: originSections,
				})
			}
			appendEvent("run-newer", team.EventRunStarted, map[string]any{"team": teamName, "report_section_pins": pins})
			appendEvent("run-newer", team.EventRunFinished, team.LifecycleEventPayload{
				RunID: "run-newer", Outcome: team.RunOutcomeCompleted, Response: "newer default report",
				ReportSections: []team.RunReportSection{{
					ID: "review-detail", Title: "Detailed Finding Review Record", Renderer: "template", RendererDigest: "digest-1",
					Markdown:   "### Actionable findings\n- newer run detail",
					Provenance: &team.ReportSectionProvenance{RunID: "run-newer", TaskID: "finish-2"},
				}},
			})
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			deps := resultsTestDeps(t)
			args := []string{"report", "--team", teamName, "--all-branches", "--workspace", workspace}
			if _, output, err := executeResultsTest(t, deps, args...); err != nil || !strings.Contains(output, "newer run detail") || strings.Contains(output, "original candidate detail") {
				t.Fatalf("unscoped report did not pick newer run: err=%v output=%s", err, output)
			}
			if _, output, err := executeResultsTest(t, deps, append(args, "--run", origin)...); err != nil || !strings.Contains(output, "original candidate detail") || strings.Contains(output, "newer run detail") {
				t.Fatalf("pinned report did not retain original run detail record: err=%v output=%s", err, output)
			}
		})
	}
}
