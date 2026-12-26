package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/runtimestore"
	"github.com/kjelly/hufu/internal/team"
)

func doctorCheckByID(t *testing.T, report doctorReport, id string) doctorCheck {
	t.Helper()
	for _, check := range report.Checks {
		if check.ID == id {
			return check
		}
	}
	t.Fatalf("missing doctor check %s: %#v", id, report.Checks)
	return doctorCheck{}
}

func collectWorkspaceReport(t *testing.T, workspace string) doctorReport {
	t.Helper()
	report := doctorReport{SchemaVersion: 1, Checks: []doctorCheck{}}
	collectDoctorWorkspace(t.Context(), &report, workspace)
	report.finish()
	return report
}

func appendDoctorTaskEvent(t *testing.T, store *team.EventStore, id string, branch string) {
	t.Helper()
	store.SetBranchID(branch)
	item := team.TodoItem{ID: id, Agent: "worker", Desc: "external task", Status: team.TaskBlocked,
		SideEffect: team.SideEffectExternalWrite, RecoveryState: team.RecoveryStateUnknown}
	payload, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(team.RunEvent{ID: "event-" + id, Type: "task_created", TaskID: id, Actor: "worker", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorReportStatusSortingAndTextParity(t *testing.T) {
	tests := []struct {
		name   string
		checks []doctorCheck
		want   string
	}{
		{"ready", []doctorCheck{{ID: "provider.reachable", Status: "pass", Message: "provider reachable"}}, "ready"},
		{"warning", []doctorCheck{{ID: "teams.discovery", Status: "warning", Message: "no teams"}}, "degraded"},
		{"unknown", []doctorCheck{{ID: "recovery.unresolved", Status: "unknown", Message: "checkpoint absent"}}, "degraded"},
		{"provider failure", []doctorCheck{{ID: "provider.reachable", Status: "fail", Message: "provider unavailable"}}, "failed"},
		{"team contract failure", []doctorCheck{{ID: "teams.contract", Subject: "team-a", Status: "fail", Message: "contract invalid"}}, "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := doctorReport{SchemaVersion: 1, Checks: tt.checks}
			report.finish()
			if report.Status != tt.want {
				t.Fatalf("status = %q, want %q", report.Status, tt.want)
			}
			var text bytes.Buffer
			if err := renderDoctorReportText(&text, report); err != nil {
				t.Fatal(err)
			}
			for _, check := range report.Checks {
				if !strings.Contains(text.String(), check.ID) || !strings.Contains(text.String(), check.Message) {
					t.Fatalf("text did not render JSON finding %#v: %s", check, text.String())
				}
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var decoded doctorReport
			if err := json.Unmarshal(data, &decoded); err != nil || decoded.Status != report.Status {
				t.Fatalf("JSON report = %#v, err=%v", decoded, err)
			}
		})
	}
	report := doctorReport{Checks: []doctorCheck{{ID: "z", Subject: "b", Status: "pass"}, {ID: "a", Status: "pass"}, {ID: "z", Subject: "a", Status: "pass"}}}
	report.finish()
	if report.Checks[0].ID != "a" || report.Checks[1].Subject != "a" || report.Checks[2].Subject != "b" {
		t.Fatalf("checks are not sorted: %#v", report.Checks)
	}
}

func TestDoctorWorkspacePreflight(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"test"}]}`))
	}))
	t.Cleanup(server.Close)
	previous := opts
	t.Cleanup(func() { opts = previous })
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HUFU_STATE_HOME", t.TempDir())
	opts = runOptions{agentTeamSearchPath: t.TempDir(), providerURL: server.URL}

	unwritable := t.TempDir()
	if err := os.Chmod(unwritable, 0o555); err != nil {
		t.Fatal(err)
	}
	// Privileged users can bypass mode bits. A file also prevents probe creation.
	if os.Geteuid() == 0 {
		unwritable = filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(unwritable, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "runtime.sqlite"), []byte("invalid database"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, workspace, writable, history string
		wantFailure                        bool
	}{
		{"first run", "", "fail", "unknown", true},
		{"writable", t.TempDir(), "pass", "pass", false},
		{"unwritable", unwritable, "fail", "", true},
		{"unreadable store", broken, "pass", "unknown", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts.workspace = tt.workspace
			run := func(format string) string {
				t.Helper()
				cmd := &cobra.Command{}
				addTextJSONOutputFlag(cmd)
				cmd.Flags().Bool("json", false, "")
				if err := cmd.Flags().Set("output", format); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&out)
				cmd.SetContext(t.Context())
				if err := runDoctorReport(cmd, nil); (err != nil) != tt.wantFailure {
					t.Fatalf("%s error = %v, output = %s", format, err, out.String())
				}
				return out.String()
			}
			var report doctorReport
			if err := json.Unmarshal([]byte(run("json")), &report); err != nil {
				t.Fatal(err)
			}
			text := run("text")
			want := map[string]string{"workspace.writable": tt.writable}
			if tt.history != "" {
				want["events.integrity"] = tt.history
				want["recovery.unresolved"] = tt.history
			}
			if tt.workspace == broken {
				want["runtime.store"] = "fail"
			}
			for id, status := range want {
				check := doctorCheckByID(t, report, id)
				marker := map[string]string{"pass": "✓", "fail": "✗", "unknown": "⚠"}[status]
				if check.Status != status || !strings.Contains(text, marker+" "+id+": "+check.Message) {
					t.Fatalf("want %s %s in both formats, got %+v and %s", id, status, check, text)
				}
			}
			if tt.workspace == "" && !strings.Contains(doctorCheckByID(t, report, "workspace.writable").Message, "--workspace") {
				t.Fatal("missing first-run guidance for selecting a workspace")
			}
		})
	}
}

func TestDoctorWorkspaceEmptyHistoryAndProbeSafety(t *testing.T) {
	workspace := t.TempDir()
	legacyProbe := filepath.Join(workspace, ".hufu-doctor-probe")
	if err := os.WriteFile(legacyProbe, []byte("owner data"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := collectWorkspaceReport(t, workspace)
	if report.Status != "ready" || doctorCheckByID(t, report, "events.integrity").Status != "pass" {
		t.Fatalf("empty workspace report = %#v", report)
	}
	if check := doctorCheckByID(t, report, "recovery.unresolved"); check.Message != "no prior session" || check.Count != nil {
		t.Fatalf("empty workspace recovery = %#v", check)
	}
	data, err := os.ReadFile(legacyProbe)
	if err != nil || string(data) != "owner data" {
		t.Fatalf("legacy probe changed: data=%q err=%v", data, err)
	}
	if matches, err := filepath.Glob(filepath.Join(workspace, ".hufu-doctor-probe-*")); err != nil || len(matches) != 0 {
		t.Fatalf("temporary doctor probes remain: %v, err=%v", matches, err)
	}
	if files := runtimeStoreFiles(t, workspace); len(files) != 0 {
		t.Fatalf("doctor created event journal files: %v", slices.Sorted(maps.Keys(files)))
	}
}

func TestDoctorWorkspaceExistingEmptyCheckpointReportsZero(t *testing.T) {
	workspace := t.TempDir()
	if err := team.SaveSession(workspace, team.NewSession()); err != nil {
		t.Fatal(err)
	}
	check := doctorCheckByID(t, collectWorkspaceReport(t, workspace), "recovery.unresolved")
	if check.Status != "pass" || check.Count == nil || *check.Count != 0 {
		t.Fatalf("existing empty checkpoint = %#v", check)
	}
}

func TestDoctorProbeErrorPreservesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "occupied")
	if err := os.WriteFile(path, []byte("owner data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkWritable(path); err == nil {
		t.Fatal("file path should not be treated as writable workspace")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "owner data" {
		t.Fatalf("existing file changed: data=%q err=%v", data, err)
	}
}

func TestDoctorWorkspaceHistoryCheckpointAndIntegrity(t *testing.T) {
	workspace := t.TempDir()
	store, err := team.NewEventStore(workspace, "run-doctor", "session-doctor")
	if err != nil {
		t.Fatal(err)
	}
	appendDoctorTaskEvent(t, store, "main-task", "main")
	appendDoctorTaskEvent(t, store, "sibling-task", "experiment")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	tree := team.NewSessionTree()
	tree.Branches["experiment"] = &team.SessionBranch{ID: "experiment", Name: "experiment", ParentID: "main"}
	if err := team.SaveSessionTree(workspace, tree); err != nil {
		t.Fatal(err)
	}
	withoutCheckpoint := collectWorkspaceReport(t, workspace)
	if check := doctorCheckByID(t, withoutCheckpoint, "recovery.unresolved"); check.Status != "unknown" || check.Count != nil {
		t.Fatalf("missing checkpoint = %#v", check)
	}
	session := team.NewSession()
	if err := team.SaveSession(workspace, session); err != nil {
		t.Fatal(err)
	}
	report := collectWorkspaceReport(t, workspace)
	if check := doctorCheckByID(t, report, "recovery.unresolved"); check.Status != "warning" || check.Count == nil || *check.Count != 1 {
		t.Fatalf("active-branch recovery = %#v", check)
	}
	// The type is hashed; changing the first task event's type breaks the chain.
	tamperEventJournal(t, workspace, `UPDATE events SET type = 'task_started' WHERE sequence = (SELECT MIN(sequence) FROM events WHERE type = 'task_created')`)
	broken := collectWorkspaceReport(t, workspace)
	if doctorCheckByID(t, broken, "events.integrity").Status != "fail" || doctorCheckByID(t, broken, "recovery.unresolved").Status != "unknown" {
		t.Fatalf("corrupt history report = %#v", broken)
	}
	if check := doctorCheckByID(t, broken, "events.integrity"); strings.Contains(check.Message, "main-task") {
		t.Fatalf("event payload leaked: %#v", check)
	}
}

func TestDoctorWorkspaceRejectsMalformedCheckpointAndBranch(t *testing.T) {
	workspace := t.TempDir()
	putRuntimeDocument(t, workspace, runtimestore.DocumentSession, []byte("{"))
	if check := doctorCheckByID(t, collectWorkspaceReport(t, workspace), "recovery.unresolved"); check.Status != "fail" {
		t.Fatalf("malformed checkpoint = %#v", check)
	}
	putRuntimeDocument(t, workspace, runtimestore.DocumentSession, []byte("{}"))
	lost := &team.SessionTree{ActiveBranch: "lost", Branches: map[string]*team.SessionBranch{"main": {ID: "main"}}}
	if err := team.SaveSessionTree(workspace, lost); err != nil {
		t.Fatal(err)
	}
	if check := doctorCheckByID(t, collectWorkspaceReport(t, workspace), "recovery.unresolved"); check.Status != "fail" {
		t.Fatalf("invalid branch = %#v", check)
	}
}

func TestDoctorJSONFailureIsOneObjectWithoutSecrets(t *testing.T) {
	previous := opts
	defer func() { opts = previous }()
	opts.workspace = t.TempDir()
	opts.agentTeamSearchPath = t.TempDir()
	opts.providerURL = "http://user:super-secret@127.0.0.1:1/v1"
	if err := doctorCmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = doctorCmd.Flags().Set("json", "false") }()
	var stdout, stderr bytes.Buffer
	doctorCmd.SetOut(&stdout)
	doctorCmd.SetErr(&stderr)
	doctorCmd.SetContext(t.Context())
	defer doctorCmd.SetOut(nil)
	defer doctorCmd.SetErr(nil)
	defer doctorCmd.SetContext(nil)
	if err := runDoctorReport(doctorCmd, nil); err == nil {
		t.Fatal("provider failure should retain nonzero exit")
	}
	var report doctorReport
	decoder := json.NewDecoder(&stdout)
	if err := decoder.Decode(&report); err != nil {
		t.Fatalf("invalid JSON: %v; stdout=%q", err, stdout.String())
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		t.Fatalf("JSON stdout has trailing content: %v, %q", err, stdout.String())
	}
	if report.Status != "failed" || doctorCheckByID(t, report, "provider.reachable").Status != "fail" {
		t.Fatalf("failed report = %#v", report)
	}
	if check := doctorCheckByID(t, report, "provider.reachable"); check.ReasonCode == "" {
		t.Fatalf("provider failure has no safe diagnostic: %#v", check)
	}
	if strings.Contains(stdout.String(), "super-secret") || strings.Contains(stderr.String(), "super-secret") {
		t.Fatal("doctor leaked provider credentials")
	}
}

func TestDoctorProviderTransportDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		code  string
	}{
		{"cancelled", context.Canceled, "request_cancelled"},
		{"deadline", context.DeadlineExceeded, "timeout"},
		{"network timeout", &net.DNSError{Err: "secret", Name: "secret.invalid", IsTimeout: true}, "timeout"},
		{"dns", &net.DNSError{Err: "secret", Name: "secret.invalid"}, "dns_failed"},
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, "connection_refused"},
		{"tls", &tls.CertificateVerificationError{Err: errors.New("secret certificate")}, "tls_failed"},
		{"other", errors.New("secret transport detail"), "transport_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			wrapped := &url.Error{Op: "Get", URL: "https://user:secret@example.com/private?token=secret", Err: test.cause}
			failure := doctorProviderTransportError(wrapped)
			if failure.Code != test.code || failure.Message == "" || strings.Contains(failure.Error(), "secret") || strings.Contains(failure.Error(), "example.com") {
				t.Fatalf("unsafe or incorrect diagnostic: %#v", failure)
			}
			if !errors.Is(failure, test.cause) {
				t.Fatal("safe diagnostic lost its original error cause")
			}
		})
	}
}

func TestDoctorProviderResponseDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		body     string
		code     string
		wantHTTP int
	}{
		{"unauthorized", http.StatusUnauthorized, "secret response body", "http_error", http.StatusUnauthorized},
		{"unavailable", http.StatusServiceUnavailable, "secret response body", "http_error", http.StatusServiceUnavailable},
		{"invalid model list", http.StatusOK, `{"data":"secret"}`, "invalid_model_list", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.status)
				_, _ = io.WriteString(writer, test.body)
			}))
			defer server.Close()
			previous := opts
			defer func() { opts = previous }()
			t.Setenv("HOME", t.TempDir())
			opts.workspace, opts.agentTeamSearchPath, opts.providerURL = t.TempDir(), t.TempDir(), server.URL+"/private?token=secret"
			report := collectDoctorReport(t.Context())
			check := doctorCheckByID(t, report, "provider.reachable")
			if check.Status != "fail" || check.ReasonCode != test.code || check.HTTPStatus != test.wantHTTP {
				t.Fatalf("provider diagnostic = %#v", check)
			}
			if test.wantHTTP != 0 && !strings.Contains(check.Message, fmt.Sprint(test.wantHTTP)) {
				t.Fatalf("HTTP diagnostic omits status: %#v", check)
			}
			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var text bytes.Buffer
			if err := renderDoctorReportText(&text, report); err != nil {
				t.Fatal(err)
			}
			for _, output := range []string{string(encoded), text.String()} {
				if strings.Contains(output, "secret") || strings.Contains(output, server.URL) || !strings.Contains(output, check.Message) {
					t.Fatalf("unsafe or missing provider diagnostic: %s", output)
				}
			}
		})
	}
	_, err := fetchModelsContext(t.Context(), "http://user:secret@invalid/%zz", "secret")
	failure, ok := errors.AsType[*doctorProviderError](err)
	if !ok || failure.Code != "invalid_request" || strings.Contains(failure.Error(), "secret") {
		t.Fatalf("invalid request diagnostic = %v", err)
	}
}

func TestDoctorModelStateDistinguishesDeferredConfiguration(t *testing.T) {
	previous := opts
	defer func() { opts = previous }()
	opts = runOptions{}
	report := doctorReport{}
	collectDoctorModels(t.Context(), &report, &config.Config{}, new(team.TeamSession), doctorModelList{})
	for _, check := range report.Checks {
		if check.ID == "models.resolved" && (check.ModelState != "deferred" || check.Status != "pass") {
			t.Fatalf("unset model is not deferred: %#v", check)
		}
	}
	if len(report.Checks) == 0 {
		t.Fatal("no role model checks were emitted")
	}
	report.finish()
	if report.Status != "ready" {
		t.Fatalf("deferred configuration degraded the report: %#v", report)
	}
	report = doctorReport{}
	collectDoctorModels(t.Context(), &report, &config.Config{Model: "ollama/available", SidecarModel: "ollama/available"}, new(team.TeamSession), doctorModelList{available: []string{"available"}})
	for _, check := range report.Checks {
		if check.ID == "models.resolved" && (check.ModelState != "configured" || check.Status != "pass") {
			t.Fatalf("configured model state = %#v", check)
		}
	}
}

func TestDoctorModelOmittedFromProviderListIsLookedUp(t *testing.T) {
	previous := opts
	defer func() { opts = previous }()
	opts = runOptions{}
	cfg := &config.Config{Model: "ollama/unlisted:cloud", SidecarModel: "ollama/unlisted:cloud"}
	for _, tc := range []struct {
		name                    string
		available               []string
		presence                providerModelPresence
		worker, sidecar, report string
		reason                  string
		wantLookups             int
	}{
		{name: "listed", available: []string{"unlisted:cloud"}, worker: "pass", sidecar: "pass", report: "ready"},
		{name: "served although unlisted", available: []string{"other"}, presence: providerModelServed,
			worker: "pass", sidecar: "pass", report: "ready", reason: "model_served_unlisted", wantLookups: 1},
		{name: "provider has no such model", available: []string{"other"}, presence: providerModelMissing,
			worker: "fail", sidecar: "warning", report: "failed", reason: "model_not_found", wantLookups: 1},
		{name: "provider cannot confirm", available: []string{"other"}, presence: providerModelUnconfirmed,
			worker: "warning", sidecar: "warning", report: "degraded", reason: "model_unconfirmed", wantLookups: 1},
		{name: "empty list is not compared", presence: providerModelMissing, worker: "pass", sidecar: "pass", report: "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := map[string]int{}
			report := doctorReport{}
			collectDoctorModels(t.Context(), &report, cfg, new(team.TeamSession), doctorModelList{available: tc.available, lookup: func(model string) providerModelPresence {
				asked[model]++
				return tc.presence
			}})
			report.finish()
			statuses := map[string]doctorCheck{}
			for _, check := range report.Checks {
				statuses[check.Subject] = check
			}
			for subject, want := range map[string]string{"worker": tc.worker, "coordinator": tc.worker, "sidecar": tc.sidecar} {
				got := statuses[subject]
				if got.Status != want || got.ReasonCode != tc.reason || got.ModelState != "configured" {
					t.Fatalf("%s check = %#v, want status %q reason %q", subject, got, want, tc.reason)
				}
			}
			if report.Status != tc.report {
				t.Fatalf("report status = %q, want %q", report.Status, tc.report)
			}
			if tc.wantLookups == 0 && len(asked) != 0 || tc.wantLookups > 0 && asked["unlisted:cloud"] == 0 {
				t.Fatalf("lookups = %v", asked)
			}
		})
	}
}

// A provider that serves a model its list omits must not fail the preflight.
// runDoctorReport exits nonzero only for a failed report, and the text and
// JSON renderings must agree about each role.
func TestDoctorReportAcceptsModelServedOutsideProviderList(t *testing.T) {
	for _, served := range []bool{true, false} {
		t.Run(fmt.Sprintf("served=%v", served), func(t *testing.T) {
			var generations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch {
				case request.URL.Path == "/v1/models":
					_, _ = writer.Write([]byte(`{"data":[{"id":"listed:latest"}]}`))
				case request.URL.Path == "/v1/models/unlisted:cloud" && served:
					_, _ = writer.Write([]byte(`{"id":"unlisted","object":"model"}`))
				case strings.HasPrefix(request.URL.Path, "/v1/models/"):
					http.NotFound(writer, request)
				default:
					generations.Add(1)
					http.Error(writer, "unexpected request", http.StatusTeapot)
				}
			}))
			t.Cleanup(server.Close)
			previous := opts
			t.Cleanup(func() { opts = previous })
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Chdir(t.TempDir())
			opts = runOptions{workspace: t.TempDir(), agentTeamSearchPath: t.TempDir(), providerURL: server.URL + "/v1",
				modelOverride: "ollama/unlisted:cloud", coordinatorModelOverride: "ollama/unlisted:cloud"}
			report := collectDoctorReport(t.Context())
			if generations.Load() != 0 {
				t.Fatalf("doctor sent %d request(s) outside the model endpoints", generations.Load())
			}
			var text bytes.Buffer
			if err := renderDoctorReportText(&text, report); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			var decoded doctorReport
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			want, marker, reason := "fail", "✗", "model_not_found"
			if served {
				want, marker, reason = "pass", "✓", "model_served_unlisted"
			}
			roles := 0
			for _, check := range decoded.Checks {
				if check.ID != "models.resolved" || (check.Subject != "worker" && check.Subject != "coordinator") {
					continue
				}
				roles++
				line := "  " + marker + " models.resolved (" + check.Subject + "): " + check.Message
				if check.Status != want || check.ReasonCode != reason || !strings.Contains(text.String(), line) {
					t.Fatalf("%s check = %#v; text=%q", check.Subject, check, text.String())
				}
				if !served && !strings.Contains(check.Message, "--") {
					t.Fatalf("failure does not name the setting that selected the model: %q", check.Message)
				}
			}
			if roles != 2 {
				t.Fatalf("role checks = %d, want worker and coordinator", roles)
			}
			if served == (decoded.Status == "failed") {
				t.Fatalf("report status = %q with served=%v; checks=%#v", decoded.Status, served, decoded.Checks)
			}
		})
	}
}

func TestDoctorOutputJSONWarningKeepsZeroExit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()
	previous := opts
	defer func() { opts = previous }()
	opts.workspace = t.TempDir()
	opts.agentTeamSearchPath = t.TempDir()
	opts.providerURL = server.URL
	outputFlag := doctorCmd.Flags().Lookup("output")
	oldOutput, outputChanged := outputFlag.Value.String(), outputFlag.Changed
	jsonFlag := doctorCmd.Flags().Lookup("json")
	jsonChanged := jsonFlag.Changed
	jsonFlag.Changed = false
	t.Cleanup(func() {
		_ = outputFlag.Value.Set(oldOutput)
		outputFlag.Changed = outputChanged
		jsonFlag.Changed = jsonChanged
	})
	if err := doctorCmd.Flags().Set("output", "json"); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	doctorCmd.SetOut(&stdout)
	doctorCmd.SetErr(&stderr)
	doctorCmd.SetContext(t.Context())
	defer doctorCmd.SetOut(nil)
	defer doctorCmd.SetErr(nil)
	defer doctorCmd.SetContext(nil)
	if err := runDoctorReport(doctorCmd, nil); err != nil {
		t.Fatalf("warning must keep exit zero: %v", err)
	}
	var report doctorReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.Status != "degraded" {
		t.Fatalf("warning report = %#v err=%v stdout=%q", report, err, stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("JSON mode emitted diagnostics to stderr: %q", stderr.String())
	}
}

func TestDoctorTextDiagnosticsUseStderr(t *testing.T) {
	previous := opts
	defer func() { opts = previous }()
	opts.workspace = t.TempDir()
	opts.agentTeamSearchPath = t.TempDir()
	opts.providerURL = "http://127.0.0.1:1/v1"
	if err := doctorCmd.Flags().Set("json", "false"); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	doctorCmd.SetOut(&stdout)
	doctorCmd.SetErr(&stderr)
	doctorCmd.SetContext(t.Context())
	defer doctorCmd.SetOut(nil)
	defer doctorCmd.SetErr(nil)
	defer doctorCmd.SetContext(nil)
	if err := runDoctorReport(doctorCmd, nil); err == nil {
		t.Fatal("provider failure should retain nonzero exit")
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "hufu doctor") || !strings.Contains(stderr.String(), "provider.reachable") {
		t.Fatalf("text streams: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestDoctorContractFailureIsCollected(t *testing.T) {
	searchPath := t.TempDir()
	teamDir := filepath.Join(searchPath, "broken-team")
	if err := os.Mkdir(teamDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(teamDir, "team.yaml"), []byte("name: [invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := opts
	defer func() { opts = previous }()
	opts.agentTeamSearchPath = searchPath
	report := doctorReport{SchemaVersion: 1, Checks: []doctorCheck{}}
	collectDoctorTeams(&report, &config.Config{})
	report.finish()
	if report.Status != "failed" || doctorCheckByID(t, report, "teams.contract").Status != "fail" {
		t.Fatalf("team contract report = %#v", report)
	}
}

func TestDoctorReportsTheRuntimeStore(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, workspace string)
		wantStatus  string
		wantMessage string
		wantEvents  string
	}{
		{name: "no store yet", wantStatus: "pass", wantMessage: "no runtime store yet", wantEvents: "pass"},
		{name: "current store", setup: func(t *testing.T, workspace string) {
			if err := team.SaveSession(workspace, team.NewSession()); err != nil {
				t.Fatal(err)
			}
		}, wantStatus: "pass", wantMessage: "runtime.sqlite schema v", wantEvents: "pass"},
		{name: "file-based workspace", setup: func(t *testing.T, workspace string) {
			if err := os.WriteFile(filepath.Join(workspace, "session.json"), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, wantStatus: "fail", wantMessage: "hufu workspace delete", wantEvents: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, workspace)
			}
			report := collectWorkspaceReport(t, workspace)
			check := doctorCheckByID(t, report, "runtime.store")
			if check.Status != tt.wantStatus || !strings.Contains(check.Message, tt.wantMessage) {
				t.Fatalf("runtime.store = %#v, want %s containing %q", check, tt.wantStatus, tt.wantMessage)
			}
			if events := doctorCheckByID(t, report, "events.integrity"); events.Status != tt.wantEvents {
				t.Fatalf("events.integrity = %#v, want %s", events, tt.wantEvents)
			}
		})
	}
}

func TestDoctorRoleBackend(t *testing.T) {
	for _, tc := range []struct {
		name, target, primary, other string
		lookup, lists                int
		status, reason               string
	}{
		{"only named lists model", "other/foo", "base", "foo", 0, 1, "pass", ""},
		{"only default lists model", "other/foo", "foo", "base", 1, 1, "fail", "model_not_found"},
		{"named serves unlisted", "other/foo", "base", "base", 1, 1, "pass", "model_served_unlisted"},
		{"list unavailable", "other/foo", "foo", "", 0, 1, "warning", "model_unconfirmed"},
		{"no endpoint", "unknown/foo", "foo", "base", 0, 0, "warning", "model_unconfirmed"},
		{"agent", "codex/foo", "base", "base", 0, 0, "pass", ""},
		{"bare", "foo", "foo", "base", 0, 0, "pass", ""},
		{"named default", "foo", "base", "foo", 0, 1, "pass", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists, lookups atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					t.Errorf("unexpected default lookup %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `{"data":[{"id":"base"},{"id":%q}]}`, tc.primary)
			}))
			t.Cleanup(primary.Close)
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Error("missing named provider key")
				}
				switch r.URL.Path {
				case "/v1/models":
					lists.Add(1)
					if tc.other == "" {
						http.Error(w, "private-response", http.StatusBadGateway)
						return
					}
					_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, tc.other)
				case "/v1/models/foo":
					lookups.Add(1)
					if tc.reason == "model_served_unlisted" {
						_, _ = io.WriteString(w, `{"id":"foo","object":"model"}`)
						return
					}
					http.NotFound(w, r)
				default:
					t.Errorf("unexpected named request %s", r.URL.Path)
				}
			}))
			t.Cleanup(other.Close)
			previous := opts
			t.Cleanup(func() { opts = previous })
			t.Setenv("HOME", t.TempDir())
			t.Chdir(t.TempDir())
			cfg := fmt.Sprintf("worker-model: %s\ncoordinator-model: ollama/base\nbackends:\n  other:\n    kind: llm\n    base-url: %s/v1\n    provider-api-key: fixture-key\n", tc.target, other.URL)
			if tc.name == "named default" {
				cfg += "default-llm-backend: other\n"
			}
			if err := os.WriteFile("hufu.yaml", []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			opts = runOptions{workspace: t.TempDir(), agentTeamSearchPath: t.TempDir(), providerURL: primary.URL + "/v1"}
			report := collectDoctorReport(t.Context())
			var text bytes.Buffer
			if err := renderDoctorReportText(&text, report); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{primary.URL, other.URL, "fixture-key", "private-response"} {
				if bytes.Contains(data, []byte(secret)) || strings.Contains(text.String(), secret) {
					t.Fatal("provider details leaked")
				}
			}
			var worker doctorCheck
			for _, check := range report.Checks {
				if check.ID == "models.resolved" && check.Subject == "worker" {
					worker = check
				}
			}
			marker := map[string]string{"pass": "✓", "fail": "✗", "warning": "⚠"}[tc.status]
			if worker.Status != tc.status || worker.ReasonCode != tc.reason || (report.Status == "failed") != (tc.status == "fail") ||
				!strings.Contains(text.String(), marker+" models.resolved (worker): "+worker.Message) {
				t.Errorf("worker = %+v, report = %s", worker, report.Status)
			}
			if int(lists.Load()) != tc.lists || int(lookups.Load()) != tc.lookup {
				t.Errorf("named lists=%d lookups=%d", lists.Load(), lookups.Load())
			}
		})
	}
}
