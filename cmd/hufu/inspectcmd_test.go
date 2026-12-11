package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/execution"
	inspectpkg "github.com/kjelly/hufu/internal/inspect"
	operatorpkg "github.com/kjelly/hufu/internal/operator"
	"github.com/kjelly/hufu/internal/team"
	"github.com/spf13/cobra"
)

func TestInspectTaskToolLoopText(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		loop *team.ToolLoopEvidence
		want []string
	}{
		{name: "legacy"},
		{name: "sanitized", loop: &team.ToolLoopEvidence{
			ToolName: "\x1b]0;hidden-title\x07view", TriggerCallID: "trigger\x1b[2J",
			Reason: "repeated_failure", Count: 2, Threshold: 2, ArgumentsFingerprint: "fingerprint",
			Results: []team.ToolLoopResult{{CallID: "before\x1b[31m"}},
		}, want: []string{"Tool loop: repeated_failure tool=view", "count=2 threshold=2", "trigger=trigger results=before", "arguments_fingerprint=fingerprint"}},
		{name: "protocol", loop: &team.ToolLoopEvidence{Reason: "repeated_protocol_rejection", ProtocolFailureFingerprint: "rejection"},
			want: []string{"Tool loop: repeated_protocol_rejection", "protocol_failure_fingerprint=rejection"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			if err := renderInspectTaskText(&output, "main", inspectpkg.TaskData{Attempts: []inspectpkg.AttemptData{{Attempt: 1, ToolLoop: tt.loop}}}); err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(output.String(), want) {
					t.Fatalf("output missing %q: %q", want, output.String())
				}
			}
			if strings.Contains(output.String(), "Tool loop:") != (tt.loop != nil) ||
				strings.ContainsAny(output.String(), "\x1b\x07") || strings.Contains(output.String(), "hidden-title") {
				t.Fatalf("unexpected terminal output: %q", output.String())
			}
		})
	}
}

func TestInspectCommandRunJSON(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "json", "run", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		SchemaVersion int                `json:"schema_version"`
		Kind          inspectpkg.Kind    `json:"kind"`
		Data          inspectpkg.RunData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode output: %v\n%s", err, stdout.String())
	}
	if envelope.SchemaVersion != inspectpkg.SchemaVersion || envelope.Kind != inspectpkg.KindRun || envelope.Data.RunID != runID {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestInspectCommandCostJSONAndTextUseCanonicalProjection(t *testing.T) {
	workspace, runID, taskID := buildInspectCommandFixture(t)
	t.Run("json task filter", func(t *testing.T) {
		command := newInspectCommand()
		var stdout bytes.Buffer
		command.SetOut(&stdout)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"--workspace", workspace, "--format", "json", "cost", runID, "--task", taskID})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			Kind inspectpkg.Kind     `json:"kind"`
			Data inspectpkg.CostData `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatalf("decode cost output: %v\n%s", err, stdout.String())
		}
		if envelope.Kind != inspectpkg.KindCost || !envelope.Data.Available || envelope.Data.KnownMicros == nil || *envelope.Data.KnownMicros != 200_000 || envelope.Data.TaskID != taskID {
			t.Fatalf("cost envelope = %#v", envelope)
		}
		if envelope.Data.Freshness.EventID == "" || envelope.Data.Freshness.EventHash == "" {
			t.Fatalf("cost freshness = %#v", envelope.Data.Freshness)
		}
		for _, secret := range []string{"inspect CLI", "private worker output", "provider.example", "sk-fixture-secret"} {
			if strings.Contains(stdout.String(), secret) {
				t.Fatalf("cost JSON exposed %q: %s", secret, stdout.String())
			}
		}
	})

	t.Run("text resolves sole run", func(t *testing.T) {
		command := newInspectCommand()
		var stdout bytes.Buffer
		command.SetOut(&stdout)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"--workspace", workspace, "cost"})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"Coverage: generation_only", "Run: " + runID, "Usage-derived: $0.200000", "Unknown invocations: 0", "Integrity: ok", "Freshness: event="} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("cost text missing %q:\n%s", want, stdout.String())
			}
		}
	})
}

func TestInspectCommandCostMissingWorkspaceDoesNotCreateIt(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "missing")
	command := newInspectCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "cost", "run-missing"})
	if err := command.Execute(); err == nil {
		t.Fatal("cost inspection unexpectedly succeeded")
	}
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("cost inspection created missing workspace: %v", err)
	}
}

func TestRenderInspectCostTextDistinguishesEstimateModes(t *testing.T) {
	data := inspectpkg.CostData{View: cost.View{
		SchemaVersion: cost.ViewSchemaVersion, Coverage: "generation_only", Available: true,
		RunID: "run-cost", TaskID: "task-cost", UsageDerivedMicros: new(int64(384_200)),
		AdmissionBoundMicros: new(int64(100_000)), OpenReservationMicros: new(int64(20_000)),
		OpenReservationCount: 1, UnknownInvocations: 1, LocalInvocations: 4, SubscriptionInvocations: 2,
		BudgetMicros: new(int64(1_500_000)), RemainingMicros: new(int64(995_800)), Integrity: "ok",
		Freshness: cost.Freshness{EventID: "event-cost", EventHash: "hash-cost"},
	}}
	var output bytes.Buffer
	if err := renderInspectText(&output, &inspectpkg.Envelope{Kind: inspectpkg.KindCost, Data: data}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Usage-derived: $0.384200", "Admission-bound: $0.100000", "Open reservations: $0.020000",
		"Unknown invocations: 1", "Local invocations: 4", "Subscription calls: 2",
		"Budget: $1.500000", "Remaining: $0.995800", "Integrity: ok", "event=event-cost hash=hash-cost",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("cost text missing %q:\n%s", want, output.String())
		}
	}
}

func TestInspectCommandOverviewJSONUsesQuerySuccessContract(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--workspace", workspace, "--output", "json", "overview", "--run", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Kind inspectpkg.Kind         `json:"kind"`
		Data inspectpkg.OverviewData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode overview: %v\n%s", err, stdout.String())
	}
	if envelope.Kind != inspectpkg.KindOverview || envelope.Data.Operation.Status != "succeeded" || envelope.Data.Snapshot == nil || envelope.Data.Error != nil {
		t.Fatalf("overview envelope = %#v", envelope)
	}
	if envelope.Data.Snapshot.Outcome.RunOutcome != string(team.RunOutcomePartial) || envelope.Data.Snapshot.Scope.RunID != runID {
		t.Fatalf("overview snapshot = %#v", envelope.Data.Snapshot)
	}
	if envelope.Data.Snapshot.Cost == nil || envelope.Data.Snapshot.Cost.KnownMicros == nil || *envelope.Data.Snapshot.Cost.KnownMicros != 200_000 {
		t.Fatalf("overview cost = %#v", envelope.Data.Snapshot.Cost)
	}
	if envelope.Data.Snapshot.PrimaryAction == nil || envelope.Data.Snapshot.PrimaryAction.ID != operatorpkg.ActionReviewResult {
		t.Fatalf("overview action = %#v", envelope.Data.Snapshot.PrimaryAction)
	}
	if stderr.Len() != 0 {
		t.Fatalf("overview JSON wrote stderr: %q", stderr.String())
	}
}

func TestInspectOverviewTextUsesUnifiedOperatorSummary(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "overview", "--run", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"Invocation:", "State:", "What:", "Next:", "Data:"} {
		if strings.Count(stdout.String(), label) != 1 {
			t.Fatalf("overview summary label %q missing or duplicated:\n%s", label, stdout.String())
		}
	}
}

func TestInspectOverviewSummaryDoesNotEmitPersistedTerminalControls(t *testing.T) {
	snapshot := operatorpkg.OperatorSnapshot{
		Scope:         operatorpkg.ResolvedScope{WorkspaceExact: "/work/\x1b]8;;https://evil.example\x07link\x1b]8;;\x07", TeamName: "team\x1b[31mred", RunID: "run\nnext", BranchID: "main"},
		Activity:      operatorpkg.ActivityView{State: operatorpkg.ActivityBlocked},
		Outcome:       operatorpkg.OutcomeView{RunOutcome: "blocked"},
		Integrity:     operatorpkg.IntegrityView{Status: "valid"},
		Freshness:     operatorpkg.FreshnessView{EventID: "event", LiveState: "not_applicable"},
		LatestChanges: []operatorpkg.ChangeView{{EventOrdinal: 1, Kind: "task_failed\x1b[2J", Refs: []string{"ref\x07"}}},
	}
	action, err := operatorpkg.BuildAction(operatorpkg.ActionInspectTaskRecovery, operatorpkg.ActionBuildInput{
		Target:     operatorpkg.ActionTarget{Workspace: snapshot.Scope.WorkspaceExact, RunID: snapshot.Scope.RunID, TaskID: "task"},
		ReasonCode: "external_effect_unknown",
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.PrimaryAction = &action
	var output bytes.Buffer
	if err := renderInspectText(&output, &inspectpkg.Envelope{Kind: inspectpkg.KindOverview, Data: inspectpkg.OverviewData{Snapshot: &snapshot}}); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(output.String(), "\x1b\x07") || strings.Contains(output.String(), "https://evil.example") {
		t.Fatalf("overview emitted terminal controls: %q", output.String())
	}
}

func TestInspectOverviewJSONFailureIsSingleDocumentAndSilentOnStderr(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "missing")
	command := newInspectCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--workspace", workspace, "--output", "json", "overview"})
	err := command.Execute()
	var exitError interface{ ProcessExitCode() int }
	if !errors.As(err, &exitError) || exitError.ProcessExitCode() != inspectpkg.ExitUsage {
		t.Fatalf("error = %v, want usage exit %d", err, inspectpkg.ExitUsage)
	}
	var envelope struct {
		Kind inspectpkg.Kind         `json:"kind"`
		Data inspectpkg.OverviewData `json:"data"`
	}
	if decodeErr := json.Unmarshal(stdout.Bytes(), &envelope); decodeErr != nil {
		t.Fatalf("failure output is not one JSON document: %v\n%s", decodeErr, stdout.String())
	}
	if envelope.Kind != inspectpkg.KindOverview || envelope.Data.Operation.Status != "failed" || envelope.Data.Snapshot != nil || envelope.Data.Error == nil || envelope.Data.Error.Code != "target_not_found" {
		t.Fatalf("failure envelope = %#v", envelope)
	}
	if !strings.Contains(envelope.Data.Error.Message, "workspace directory") || !strings.Contains(envelope.Data.Error.NextAction, "hufu workspace status") {
		t.Fatalf("missing workspace diagnosis = %#v", envelope.Data.Error)
	}
	if stderr.Len() != 0 {
		t.Fatalf("JSON failure duplicated stderr: %q", stderr.String())
	}
	if _, statErr := os.Stat(workspace); !os.IsNotExist(statErr) {
		t.Fatalf("overview created missing workspace: %v", statErr)
	}
}

func TestInspectOverviewTextFailureUsesOneStderrTemplate(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "missing")
	command := newInspectCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--workspace", workspace, "overview"})
	if err := command.Execute(); err == nil {
		t.Fatal("missing overview unexpectedly succeeded")
	}
	if stdout.Len() != 0 {
		t.Fatalf("text failure wrote stdout: %q", stdout.String())
	}
	if strings.Count(stderr.String(), "Error [target_not_found]") != 1 || !strings.Contains(stderr.String(), "no data was modified") ||
		!strings.Contains(stderr.String(), "hufu workspace status") || strings.Contains(stderr.String(), "with inspect overview") {
		t.Fatalf("text failure stderr = %q", stderr.String())
	}
}

func TestInspectOverviewMissingRunSuggestsSelectorDiscovery(t *testing.T) {
	workspace, _, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"overview", "--workspace", workspace, "--run", "missing"})
	if err := command.Execute(); !errors.Is(err, inspectpkg.ErrNotFound) {
		t.Fatalf("overview error = %v", err)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "hufu session list") || !strings.Contains(stderr.String(), "hufu results runs") {
		t.Fatalf("overview diagnostics: stdout=%q, stderr=%q", stdout.String(), stderr.String())
	}
}

func TestInspectOutputAliasConflictFailsBeforeReadingWorkspace(t *testing.T) {
	workspace := tamperedInspectWorkspace(t)
	command := newInspectCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "text", "--output", "json", "overview"})
	err := command.Execute()
	if !strings.Contains(fmt.Sprint(err), "conflicts") || strings.Contains(fmt.Sprint(err), "event") {
		t.Fatalf("conflict validation did not precede workspace read: %v", err)
	}
}

func TestInspectEquivalentFormatAndOutputAliasesAreAccepted(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "JSON", "--output", "json", "run", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(stdout.Bytes()) {
		t.Fatalf("equivalent aliases did not produce JSON: %q", stdout.String())
	}
}

func TestRenderInspectTaskKnowledgeCoverage(t *testing.T) {
	var output bytes.Buffer
	envelope := &inspectpkg.Envelope{
		Kind: inspectpkg.KindTask,
		Data: inspectpkg.TaskData{
			RunID: "run-1", TaskID: "task-1",
			ExecutionTopology: []string{}, Attempts: []inspectpkg.AttemptData{}, ArtifactRefs: []string{}, ContextRefs: []string{}, MemoryRefs: []string{},
			KnowledgeCoverage: &inspectpkg.KnowledgeCoverageData{
				OutcomeCoverage:   inspectpkg.OutcomeCoverageData{KnownCount: 3, AssumedCount: 1, StaleCount: 1},
				InvariantCoverage: inspectpkg.InvariantCoverageData{TouchedPathCount: 4, UncoveredPathCount: 1},
			},
		},
	}
	if err := renderInspectText(&output, envelope); err != nil {
		t.Fatal(err)
	}
	if want := "Knowledge: 3 known, 1 assumed, 1 stale; invariants: 3/4 paths covered"; !strings.Contains(output.String(), want) {
		t.Fatalf("inspect output missing %q:\n%s", want, output.String())
	}
}

func TestInspectTextAndJSONUseSameRunProjection(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	jsonCommand := newInspectCommand()
	var jsonOutput bytes.Buffer
	jsonCommand.SetOut(&jsonOutput)
	jsonCommand.SetErr(&bytes.Buffer{})
	jsonCommand.SetArgs([]string{"--workspace", workspace, "--format", "json", "run", runID})
	if err := jsonCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Data inspectpkg.RunData `json:"data"`
	}
	if err := json.Unmarshal(jsonOutput.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}

	textCommand := newInspectCommand()
	var textOutput bytes.Buffer
	textCommand.SetOut(&textOutput)
	textCommand.SetErr(&bytes.Buffer{})
	textCommand.SetArgs([]string{"--workspace", workspace, "run", runID})
	if err := textCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"Run: " + envelope.Data.RunID,
		"Outcome: " + envelope.Data.Outcome,
		fmt.Sprintf("Tasks: %d total, %d done, %d unresolved", envelope.Data.TaskSummary.Total, envelope.Data.TaskSummary.Done, envelope.Data.TaskSummary.Unresolved),
	} {
		if !strings.Contains(textOutput.String(), expected) {
			t.Fatalf("text output does not contain JSON projection %q:\n%s", expected, textOutput.String())
		}
	}
}

func TestInspectCommandTaskTextDoesNotExposeRawOutput(t *testing.T) {
	workspace, runID, taskID := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "task", taskID, "--run", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Execution target: ollama/frozen-cli-model") {
		t.Fatalf("text output = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "private worker output") {
		t.Fatalf("text output exposed task output: %q", stdout.String())
	}
}

func TestInspectCommandUsageErrorsExitTwo(t *testing.T) {
	command := newInspectCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"task", "task-1"})
	err := command.Execute()
	if err == nil {
		t.Fatal("task without --run succeeded")
	}
	var exitError interface{ ProcessExitCode() int }
	if !errors.As(err, &exitError) || exitError.ProcessExitCode() != inspectpkg.ExitUsage {
		t.Fatalf("error = %v, want exit code %d", err, inspectpkg.ExitUsage)
	}
}

func TestInspectContextCommandRequiresRunAndProject(t *testing.T) {
	workspace, _, taskID := buildInspectCommandFixture(t)
	command := newInspectCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "context", taskID, "--project", "project-1"})
	err := command.Execute()
	if err == nil {
		t.Fatal("context without --run succeeded")
	}
	var exitError interface{ ProcessExitCode() int }
	if !errors.As(err, &exitError) || exitError.ProcessExitCode() != inspectpkg.ExitUsage {
		t.Fatalf("error = %v, want exit code %d", err, inspectpkg.ExitUsage)
	}
}

func TestInspectEvidenceCommandJSON(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "json", "evidence", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Kind inspectpkg.Kind         `json:"kind"`
		Data inspectpkg.EvidenceData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Kind != inspectpkg.KindEvidence || envelope.Data.RunID != runID {
		t.Fatalf("evidence envelope = %#v", envelope)
	}
}

func TestInspectTraceCommandJSON(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "json", "trace", runID})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Kind inspectpkg.Kind      `json:"kind"`
		Data inspectpkg.TraceData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Kind != inspectpkg.KindTrace || len(envelope.Data.Entries) == 0 {
		t.Fatalf("trace envelope = %#v", envelope)
	}
}

func TestRenderInspectTraceProviderSettlement(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	trace := inspectpkg.TraceData{RunID: "run", Entries: []inspectpkg.TraceEntry{{
		Kind: string(team.EventProviderInvocationSettled), ReasonCode: "length",
		ProviderInvocation: &team.ProviderInvocationSettlement{
			InvocationID: "provider-call", Outcome: agent.ProviderInvocationSuccess,
			Usage: &agent.ProviderInvocationUsage{InputTokens: 2, CacheReadTokens: 3, CacheCreationTokens: 1, OutputTokens: 4, ReasoningTokens: 4, TotalTokens: 10},
		},
	}}}
	if err := renderInspectTraceText(&output, "main", trace); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"length", "invocation=provider-call", "outcome=success", "uncached_input=2 cache_read=3 cache_creation=1 output=4 total=10 reasoning=4"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("trace text missing %q: %s", want, output.String())
		}
	}
}

func TestInspectReplayCommandReturnsIntegrityExitAfterDriftOutput(t *testing.T) {
	workspace, runID, _ := buildInspectCommandFixture(t)
	var events []team.RunEvent
	if err := team.StreamValidatedRunEvents(t.Context(), workspace, func(event team.RunEvent) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkpoint := team.ReduceToSessionData(events)
	checkpoint.Tasks[0].Status = team.TaskError
	if err := team.SaveSession(workspace, checkpoint); err != nil {
		t.Fatal(err)
	}
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "json", "replay", runID})
	err := command.Execute()
	var exitError interface{ ProcessExitCode() int }
	if !errors.As(err, &exitError) || exitError.ProcessExitCode() != inspectpkg.ExitIntegrity {
		t.Fatalf("replay drift error = %v", err)
	}
	var envelope struct {
		Data inspectpkg.ReplayData `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode replay output: %v\n%s", err, stdout.String())
	}
	if envelope.Data.OverallStatus != "drift" {
		t.Fatalf("replay data = %#v", envelope.Data)
	}
}

func TestRootCommandIncludesInspect(t *testing.T) {
	command, _, err := newRootCommand().Find([]string{"inspect", "run"})
	if err != nil {
		t.Fatal(err)
	}
	if command.Name() != "run" || command.Parent().Name() != "inspect" {
		t.Fatalf("resolved command = %s", command.CommandPath())
	}
}

func TestRootCommandIncludesInspectOverview(t *testing.T) {
	command, _, err := newRootCommand().Find([]string{"inspect", "overview"})
	if err != nil {
		t.Fatal(err)
	}
	if command.Name() != "overview" || command.Parent().Name() != "inspect" {
		t.Fatalf("resolved command = %s", command.CommandPath())
	}
}

func TestInspectCommandHelpDescribesReadOnlyFacade(t *testing.T) {
	command := newInspectCommand()
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetArgs([]string{"--help"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"read-only facade", "overview", "run", "task", "evidence", "context", "trace", "replay", "--output"} {
		if !strings.Contains(stdout.String(), expected) {
			t.Fatalf("help does not contain %q:\n%s", expected, stdout.String())
		}
	}
}

func TestInspectCommandCompletesFormatWithoutFiles(t *testing.T) {
	command := newInspectCommand()
	complete, ok := command.GetFlagCompletionFunc("format")
	if !ok {
		t.Fatal("format completion is not registered")
	}
	values, directive := complete(command, nil, "j")
	if len(values) != 1 || values[0] != "json" {
		t.Fatalf("format completions = %v", values)
	}
	if directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("format completion directive = %v", directive)
	}
	complete, ok = command.GetFlagCompletionFunc("output")
	if !ok {
		t.Fatal("output completion is not registered")
	}
	values, directive = complete(command, nil, "t")
	if len(values) != 1 || values[0] != "text" || directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("output completions = %v directive=%v", values, directive)
	}
	runCommand, _, err := command.Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	_, directive = runCommand.ValidArgsFunction(runCommand, nil, "run-")
	if directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("run ID completion directive = %v", directive)
	}
}

func TestInspectInvalidFormatFailsBeforeReadingWorkspace(t *testing.T) {
	workspace := tamperedInspectWorkspace(t)

	command := newInspectCommand()
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--workspace", workspace, "--format", "yaml", "run", "run-1"})
	err := command.Execute()
	var exitError interface{ ProcessExitCode() int }
	if !errors.As(err, &exitError) || exitError.ProcessExitCode() != inspectpkg.ExitUsage {
		t.Fatalf("error = %v, want usage exit code %d", err, inspectpkg.ExitUsage)
	}
	if !strings.Contains(err.Error(), "invalid format") {
		t.Fatalf("error = %v, want format validation before corrupt event-store read", err)
	}
}

// tamperedInspectWorkspace returns a workspace whose event journal fails
// validation, so any command that reads it before validating its own flags
// reports an event-store error.
func tamperedInspectWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	writeEventJournal(t, workspace, team.RunEvent{RunID: "run-1", Type: "run_started", Payload: []byte(`{"goal":"tampered"}`)})
	tamperEventJournal(t, workspace, `UPDATE events SET type = 'tampered' WHERE sequence = 1`)
	return workspace
}

func buildInspectCommandFixture(t *testing.T) (workspace, runID, taskID string) {
	t.Helper()
	workspace = t.TempDir()
	runID = "run-cli-inspect"
	taskID = "task-cli-inspect"
	store, err := team.NewEventStore(workspace, runID, "session-cli-inspect")
	if err != nil {
		t.Fatal(err)
	}
	store.SetInvocationID("inv-cli-inspect")
	appendEvent := func(event team.RunEvent) {
		t.Helper()
		if _, err := store.AppendPersisted(event); err != nil {
			t.Fatal(err)
		}
	}
	target := execution.ExecutionTarget{Backend: "ollama", Model: "frozen-cli-model"}
	appendEvent(team.RunEvent{Type: "run_started", Actor: "coordinator", Payload: inspectCommandJSON(t, map[string]any{
		"goal": "inspect CLI", "provider_url": "https://provider.example/v1", "api_key": "sk-fixture-secret",
	})})
	appendEvent(team.RunEvent{Type: "task_created", Actor: "coordinator", TaskID: taskID, Payload: inspectCommandJSON(t, map[string]any{
		"id": taskID, "status": team.TaskPending, "agent": "worker", "execution_target": target,
		"execution_topology": []execution.ExecutionTarget{target},
	})})
	catalog, err := cost.NewCatalog(map[string]cost.PriceConfig{
		"openai/gpt": {BillingMode: cost.BillingMetered, InputUSDPerMillion: "1", OutputUSDPerMillion: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	price, ok := catalog.Resolve("openai/gpt")
	if !ok {
		t.Fatal("cost fixture price is unavailable")
	}
	identity := cost.InvocationIdentity{
		ProviderInvocationID: "pinv-cli-inspect", RunID: runID, TaskID: taskID, OccurrenceAttempt: 1,
		Agent: "worker", Role: "worker", Purpose: cost.PurposeWorker,
	}
	reservation := cost.ReservationEvent{
		SchemaVersion: cost.EventSchemaVersion, InvocationIdentity: identity, ExecutionTarget: "openai/gpt", PriceSnapshotID: price.ID,
		EstimatedInputTokens: 500_000, ReservedOutputTokens: 500_000, ReservedMicros: new(int64(1_000_000)),
		EstimateSource: cost.EstimateAdmissionBound, BillingMode: cost.BillingMetered, ReservedAt: "2026-09-29T00:00:00Z",
	}
	settlement := cost.SettlementEvent{
		SchemaVersion: cost.EventSchemaVersion, InvocationIdentity: identity, ExecutionTarget: "openai/gpt", PriceSnapshotID: price.ID,
		Usage: new(cost.TokenUsage{InputTokens: 100_000, OutputTokens: 100_000, TotalTokens: 200_000}), FinalMicros: new(int64(200_000)),
		EstimateSource: cost.EstimateUsage, BillingMode: cost.BillingMetered, Outcome: cost.OutcomeSuccess, SettledAt: "2026-09-29T00:00:01Z",
	}
	appendCost := func(kind team.EventType, event cost.Event, task string, attempt int) {
		t.Helper()
		payload, encodeErr := cost.EncodeEvent(event)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		appendEvent(team.RunEvent{Type: string(kind), Actor: "runtime", TaskID: task, Attempt: attempt, Payload: payload})
	}
	appendCost(team.EventCostPriceSnapshotResolved, cost.Event{Kind: cost.EventPriceSnapshotResolved, Price: &cost.PriceSnapshotResolvedEvent{
		SchemaVersion: cost.EventSchemaVersion, RunID: runID, Price: price,
	}}, "", 0)
	appendCost(team.EventCostReservationCommitted, cost.Event{Kind: cost.EventReservationCommitted, Reservation: &reservation}, taskID, 1)
	appendCost(team.EventCostSettled, cost.Event{Kind: cost.EventSettled, Settlement: &settlement}, taskID, 1)
	appendEvent(team.RunEvent{Type: "task_completed", Actor: "worker", TaskID: taskID, Payload: inspectCommandJSON(t, map[string]any{
		"id": taskID, "status": team.TaskDone, "agent": "worker", "output": "private worker output", "execution_target": target,
		"execution_topology": []execution.ExecutionTarget{target},
	})})
	appendEvent(team.RunEvent{Type: "run_finished", Actor: "coordinator", Payload: inspectCommandJSON(t, team.RunResult{
		RunID: runID, Outcome: team.RunOutcomePartial, StopReason: team.StopReasonUnresolvedTasks,
		Stats: team.RunStats{TasksTotal: 1, TasksDone: 1},
	})})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return workspace, runID, taskID
}

func inspectCommandJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestInspectTextMarksAttemptsWithoutReceipt(t *testing.T) {
	tests := []struct {
		name   string
		render func(*bytes.Buffer) error
		want   string
	}{
		{
			name: "run summary",
			render: func(output *bytes.Buffer) error {
				return renderInspectRunText(output, "main", inspectpkg.RunData{AttemptSummary: inspectpkg.AttemptSummary{Total: 2, Failed: 2, WithoutReceipt: 2}})
			},
			want: "Attempts: 2 total, 2 failed, 2 without receipt\n",
		},
		{
			name: "task attempt",
			render: func(output *bytes.Buffer) error {
				return renderInspectTaskText(output, "main", inspectpkg.TaskData{Attempts: []inspectpkg.AttemptData{
					{Attempt: 2, Receipt: inspectpkg.AttemptReceiptUnavailable, Status: "blocked", FailureClass: "execution"},
				}})
			},
			want: "Attempt 2: receipt=unavailable status=blocked failure_class=execution execution_target=unavailable\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			if err := tt.render(&output); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), tt.want) {
				t.Fatalf("output = %q, want it to contain %q", output.String(), tt.want)
			}
		})
	}
}
