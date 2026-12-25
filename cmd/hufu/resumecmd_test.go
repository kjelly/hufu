package main

import (
	"bytes"
	"encoding/json/v2"
	"github.com/kjelly/hufu/internal/team"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestResolveCommandWorkspaceAndTeam(t *testing.T) {
	tests := []struct {
		name              string
		workspace         string
		requestedTeam     string
		workspaceExplicit bool
		wantWorkspace     string
		wantTeam          string
		wantErr           string
	}{
		{
			name:              "explicit per-team workspace",
			workspace:         "./workspace/reviewer",
			workspaceExplicit: true,
			wantWorkspace:     "workspace/reviewer",
			wantTeam:          "reviewer",
		},
		{
			name:          "team flag uses default workspace root",
			workspace:     "./workspace",
			requestedTeam: "Reviewer",
			wantWorkspace: "workspace/reviewer",
			wantTeam:      "reviewer",
		},
		{
			name:      "root workspace needs team flag",
			workspace: "./workspace",
			wantErr:   "pass --agent-team",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace, teamName, err := resolveCommandWorkspaceAndTeam(tt.workspace, tt.requestedTeam, tt.workspaceExplicit)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveCommandWorkspaceAndTeam() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveCommandWorkspaceAndTeam() error = %v", err)
			}
			if workspace != tt.wantWorkspace || teamName != tt.wantTeam {
				t.Fatalf("resolveCommandWorkspaceAndTeam() = (%q, %q), want (%q, %q)", workspace, teamName, tt.wantWorkspace, tt.wantTeam)
			}
		})
	}
}

func TestResumeRecoveryPreviewFlags(t *testing.T) {
	oldOpts, oldResult, oldModel := opts, resumeRepairResult, resumeRepairModel
	oldLimit := resumeRepairMaxTokens
	t.Cleanup(func() {
		opts, resumeRepairResult, resumeRepairModel = oldOpts, oldResult, oldModel
		resumeRepairMaxTokens = oldLimit
	})
	for _, tc := range []struct {
		name             string
		dry, report, tui bool
		task, model      string
		limit            int
		wantErr          bool
	}{
		{name: "ordinary resume"},
		{name: "preview", dry: true, task: "7"},
		{name: "preview increased limit", dry: true, task: "7", limit: 65536},
		{name: "execute increased limit", task: "7", limit: 65536},
		{name: "limit without task", limit: 65536, wantErr: true},
		{name: "negative limit", task: "7", limit: -1, wantErr: true},
		{name: "ordinary source preflight", dry: true},
		{name: "model without task", model: "ollama/test", wantErr: true},
		{name: "preview model", dry: true, task: "7", model: "ollama/test", wantErr: true},
		{name: "preview report", dry: true, task: "7", report: true, wantErr: true},
		{name: "preview tui", dry: true, task: "7", tui: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts.dryRun, opts.reportMode, opts.tuiMode = tc.dry, tc.report, tc.tui
			resumeRepairResult, resumeRepairModel = tc.task, tc.model
			resumeRepairMaxTokens = tc.limit
			if err := validateResumeRepairFlags(); (err != nil) != tc.wantErr {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestResumeRecoveryPreviewDoesNotActivateBranch(t *testing.T) {
	originalOpts := opts
	originalTeam, originalSearch, originalBranch, originalRun, originalTask, originalModel := resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel
	t.Cleanup(func() {
		opts = originalOpts
		resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel = originalTeam, originalSearch, originalBranch, originalRun, originalTask, originalModel
	})
	root := t.TempDir()
	teamDir := filepath.Join(root, "teams", "fixture-team")
	for _, dir := range []string{teamDir, filepath.Join(root, ".git"), filepath.Join(root, "home")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("HUFU_STATE_HOME", filepath.Join(root, "unused-state"))
	t.Chdir(root)
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte("name: fixture-team\nworker-model: ollama/fixture\ncoordinator-model: ollama/fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "worker.md"), []byte("---\nname: worker\nrole: worker\n---\nInspect fixture only.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := writeSessionFacadeFixture(t, &team.TodoItem{ID: "7", Agent: "worker", Status: team.TaskBlocked, FailureEvent: &team.FailureEventPayload{FailureClass: team.FailureProtocol}})
	tree := team.NewSessionTree()
	tree.Branches["other"] = &team.SessionBranch{ID: "other", Name: "other", CreatedAt: "2026-10-28T00:00:00Z"}
	tree.ActiveBranch = "other"
	if err := team.SaveSessionTree(workspace, tree); err != nil {
		t.Fatal(err)
	}
	before := runtimeStoreFiles(t, workspace)
	namesBefore := completionDirectoryNames(t, workspace)
	opts = runOptions{workspace: workspace, workspaceMode: "exact", dryRun: true, canonicalRun: true, outputFormat: "json", displayMode: "plain", eventFormat: "text"}
	resumeTeamName, resumeSearch, resumeBranch, resumeRun, resumeRepairResult, resumeRepairModel = "fixture-team", filepath.Join(root, "teams"), "main", "run-1", "7", ""
	cmd := &cobra.Command{Use: "resume"}
	cmd.SetContext(t.Context())
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := runResumeCommand(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if opts.invocationID != "" {
		t.Fatal("read-only preview allocated an invocation identity")
	}
	var assessment team.ResultCollectionRecoveryAssessment
	if err := json.Unmarshal(output.Bytes(), &assessment); err != nil {
		t.Fatalf("invalid JSON: %v %s", err, output.String())
	}
	if assessment.Disposition != team.RecoveryBlocked {
		t.Fatalf("unsupported task disposition=%s", assessment.Disposition)
	}
	after := runtimeStoreFiles(t, workspace)
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(namesBefore, completionDirectoryNames(t, workspace)) {
		t.Fatal("preview wrote persistent workspace data")
	}
	tree, err := team.LoadSessionTree(workspace)
	if err != nil || tree.ActiveBranch != "other" {
		t.Fatalf("preview changed active branch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "unused-state")); !os.IsNotExist(err) {
		t.Fatalf("preview created managed state: %v", err)
	}
}

func TestResumeRecoveryAssessmentOutputPreservesUnknownAndBlocked(t *testing.T) {
	original := opts
	t.Cleanup(func() { opts = original })
	assessment := &team.ResultCollectionRecoveryAssessment{TaskID: "requested-task", BranchID: "selected-branch", SourceRunID: "original-run", Version: 1, Disposition: team.RecoveryBlocked, Checks: []team.ResultCollectionRecoveryCheck{{Code: "target", Passed: false, Diagnostic: "unsupported recovery target"}}}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			opts.outputFormat = format
			cmd := &cobra.Command{}
			var output bytes.Buffer
			cmd.SetOut(&output)
			if err := printResultRecoveryAssessment(cmd, assessment); err != nil {
				t.Fatal(err)
			}
			if format == "json" {
				var value map[string]any
				if err := json.Unmarshal(output.Bytes(), &value); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"accepted_tasks", "turns_used", "remaining_turns", "additional_turns"} {
					if _, present := value[name]; present {
						t.Fatalf("unknown %s rendered as zero", name)
					}
				}
				if value["task_id"] != "requested-task" || value["branch_id"] != "selected-branch" || value["source_run_id"] != "original-run" {
					t.Fatal("preview lost requested scope")
				}
			} else if !strings.Contains(output.String(), "unknown") || !strings.Contains(output.String(), "no grant") || !strings.Contains(output.String(), "unsupported recovery target") || !strings.Contains(output.String(), "requested-task") || !strings.Contains(output.String(), "selected-branch") || !strings.Contains(output.String(), "original-run") {
				t.Fatalf("output=%s", output.String())
			}
		})
	}
}

func TestResumeRecoveryAssessmentNamesRestatableFields(t *testing.T) {
	original := opts
	t.Cleanup(func() { opts = original })
	accepted := 3
	assessment := &team.ResultCollectionRecoveryAssessment{
		TaskID: "4", BranchID: "main", SourceRunID: "original-run", Disposition: team.RecoveryRepairSubmission, OriginalReason: team.RepairFailureSource,
		Checks:           []team.ResultCollectionRecoveryCheck{{Code: "submission", Passed: true, Diagnostic: "attribution=model_field, locations=/report"}},
		RestatableFields: []string{"/structured_payload/report"}, AdditionalTurns: 1, AcceptedTasks: &accepted, ContinuesWorkflow: true,
	}
	for format, wants := range map[string][]string{
		"text": {"Original rejection (source_invalid): attribution=model_field, locations=/report", "Only these fields may be restated: /structured_payload/report", "Accepted tasks retained: 3", "attempts used: 0; additional maximum: 1"},
		"json": {`"restatable_fields":["/structured_payload/report"]`, `"original_reason":"source_invalid"`, `"additional_turns":1`, `"accepted_tasks":3`},
	} {
		t.Run(format, func(t *testing.T) {
			opts.outputFormat = format
			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&output)
			if err := printResultRecoveryAssessment(cmd, assessment); err != nil {
				t.Fatal(err)
			}
			for _, want := range wants {
				if !strings.Contains(output.String(), want) {
					t.Errorf("preview lacks %q: %s", want, output.String())
				}
			}
		})
	}
}

func TestResumeRecoveryAssessmentKeepsAuthorizedProgressSeparate(t *testing.T) {
	original := opts
	t.Cleanup(func() { opts = original })
	opts.outputFormat = "json"

	assessment := &team.ResultCollectionRecoveryAssessment{
		TaskID:           "review",
		Disposition:      team.RecoveryResumeCollection,
		Checkpoint:       &team.ResultCollectionCheckpoint{Revision: 5, TurnsUsed: 2, TurnLimit: 2},
		CheckpointSHA256: "original-checkpoint",
		Fingerprint:      "original-fingerprint",
		TurnsUsed:        2,
		AdditionalTurns:  1,
		MaxOutputTokens:  65536,
	}
	render := func(t *testing.T) map[string]any {
		t.Helper()
		var output bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&output)
		if err := printResultRecoveryAssessment(cmd, assessment); err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(output.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := render(t)
	if _, ok := before["authorized_progress"]; ok {
		t.Fatal("initial assessment includes authorized progress")
	}
	if before["additional_turns"] != float64(1) {
		t.Fatalf("initial assessment additional turns = %v, want 1", before["additional_turns"])
	}
	originalCheckpoint, ok := before["checkpoint"].(map[string]any)
	if !ok || originalCheckpoint["revision"] != float64(5) || originalCheckpoint["turn_limit"] != float64(2) {
		t.Fatalf("original checkpoint = %+v, want revision 5 and turn limit 2", before["checkpoint"])
	}

	for _, tc := range []struct {
		name      string
		revision  int
		used      int
		remaining int
	}{
		{name: "before reservation", revision: 6, used: 2, remaining: 1},
		{name: "after reservation", revision: 7, used: 3, remaining: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assessment.AuthorizedCheckpoint = &team.ResultCollectionCheckpoint{Revision: tc.revision, TurnsUsed: tc.used, TurnLimit: 3}
			after := render(t)
			if _, ok := after["grant"]; ok {
				t.Fatal("authorized preview includes the legacy grant envelope")
			}
			progress, ok := after["authorized_progress"].(map[string]any)
			if !ok {
				t.Fatal("authorized preview is missing progress")
			}
			if _, ok := progress["additional_turns"]; ok {
				t.Fatal("authorized progress includes additional_turns")
			}
			checkpoint, ok := progress["checkpoint"].(map[string]any)
			if !ok || checkpoint["revision"] != float64(tc.revision) || checkpoint["turn_limit"] != float64(3) ||
				progress["turns_used"] != float64(tc.used) ||
				progress["remaining_turns"] != float64(tc.remaining) {
				t.Fatalf("authorized progress = %+v", progress)
			}
			delete(after, "authorized_progress")
			if !reflect.DeepEqual(after, before) {
				t.Fatalf("authorized preview changed the original assessment: got %+v, want %+v", after, before)
			}
		})
	}
}

func TestResumeRecoveryAssessmentDirectSubmission(t *testing.T) {
	original := opts
	t.Cleanup(func() { opts = original })
	a := &team.ResultCollectionRecoveryAssessment{TaskID: "2", Disposition: team.RecoveryRepairSubmission, AcceptedTasks: new(1), TurnsUsed: 2, AdditionalTurns: 2, ContinuesWorkflow: true}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			opts.outputFormat = format
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := printResultRecoveryAssessment(cmd, a); err != nil {
				t.Fatal(err)
			}
			if format == "json" {
				var got team.ResultCollectionRecoveryAssessment
				if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Disposition != a.Disposition || got.Checkpoint != nil || got.AdditionalTurns != 2 || got.TurnsUsed != 2 || got.AcceptedTasks == nil || *got.AcceptedTasks != 1 {
					t.Fatalf("unexpected direct preview %s: %v", out.String(), err)
				}
			} else if !strings.Contains(out.String(), "repair_submission") || !strings.Contains(out.String(), "additional maximum: 2") || strings.Contains(out.String(), "Collector turns") {
				t.Fatalf("unexpected direct preview %s", out.String())
			}
		})
	}
}
