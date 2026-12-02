package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kjelly/hufu/internal/agent"
)

func TestRunInputResultCheckRequiresGitVisibleWriterChange(t *testing.T) {
	project := t.TempDir()
	initGitRepo(t, project)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = project
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	path := filepath.Join(project, "tracked.txt")
	other := filepath.Join(project, "other.sh")
	const script = "#!/bin/sh\nprintf '%s\\n' fixture\n"
	for name, content := range map[string]string{path: "original\n", other: script} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("config", "core.fileMode", "false")
	git("config", "core.autocrlf", "input")
	git("config", "core.safecrlf", "false")
	git("add", "tracked.txt", "other.sh")
	git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "PR")

	subdir := filepath.Join(project, "subdir")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, requested := range []string{"assume-unchanged", "skip-worktree"} {
		git("update-index", "--"+requested, "tracked.txt")
		if _, err := observeProjectCheckout(t.Context(), project, "", "fixture"); err == nil || !strings.Contains(err.Error(), "are hidden by Git") {
			t.Fatalf("%s was accepted: %v", requested, err)
		}
		git("update-index", "--no-"+requested, "tracked.txt")
	}
	if _, err := observeProjectCheckout(t.Context(), subdir, "", "fixture"); err == nil || !strings.Contains(err.Error(), "worktree root") {
		t.Fatalf("partial checkout scan: %v", err)
	}
	initial, err := observeProjectCheckout(t.Context(), project, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	binding := runInputCheckout{dir: project, producer: true, head: initial.head, initial: initial.fingerprint, tracked: initial.tracked, untracked: initial.untracked}
	ctx := context.WithValue(t.Context(), runInputCheckoutKey{}, binding)
	capture := func(ctx context.Context) runInputCheckout {
		t.Helper()
		observed, err := captureRunInputWriterCheckout(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return observed.Value(runInputCheckoutKey{}).(runInputCheckout)
	}
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := captureRunInputWriterCheckout(ctx); err == nil || !strings.Contains(err.Error(), `"tracked.txt" changed outside the Git patch`) {
		t.Fatalf("raw mode change was counted as a Git-visible repair: %v", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("repaired\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(strings.ReplaceAll(script, "\n", "\r\n")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := captureRunInputWriterCheckout(ctx); err == nil || !strings.Contains(err.Error(), `"other.sh" changed outside the Git patch`) {
		t.Fatalf("a visible repair concealed unrelated line ending changes: %v", err)
	}
	if err := os.WriteFile(other, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	repaired := capture(ctx)
	if !repaired.hasVisibleChange {
		t.Fatal("changed tracked patch did not qualify as a Git-visible repair")
	}
	untracked := filepath.Join(project, "local-notes.txt")
	if err := os.WriteFile(untracked, []byte("keep local notes"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty := func(wantDirty bool) {
		t.Helper()
		observation, err := observeProjectCheckout(t.Context(), project, "", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		err = observation.requireCleanTracked(t.Context(), project)
		if (err != nil) != wantDirty || (err != nil && !strings.Contains(err.Error(), "clean tracked worktree and index")) {
			t.Fatalf("tracked cleanliness: %v", err)
		}
	}
	overwrite := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	overwrite(other, "second dirty path\n")
	dirty(true)
	overwrite(path, "original\n")
	dirty(true)
	git("add", "other.sh")
	overwrite(other, script)
	dirty(true)
	git("reset", "HEAD", "--", "other.sh")
	dirty(false)
	if got, err := os.ReadFile(untracked); err != nil || string(got) != "keep local notes" {
		t.Fatalf("untracked user data changed: %q (%v)", got, err)
	}
	protected, err := observeProjectCheckout(t.Context(), project, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	binding.initial, binding.tracked, binding.untracked = protected.fingerprint, protected.tracked, protected.untracked
	ctx = context.WithValue(t.Context(), runInputCheckoutKey{}, binding)
	overwrite(untracked, "unrelated changes")
	if _, err := captureRunInputWriterCheckout(ctx); err == nil || !strings.Contains(err.Error(), "pre-existing untracked file") {
		t.Fatalf("candidate capture accepted changed untracked work: %v", err)
	}
	if err := os.Remove(untracked); err != nil {
		t.Fatal(err)
	}
	if _, err := captureRunInputWriterCheckout(ctx); err == nil || !strings.Contains(err.Error(), "pre-existing untracked file") {
		t.Fatalf("candidate capture accepted deleted untracked work: %v", err)
	}
	c := &Coordinator{projectDir: subdir}
	if err := c.requireRunInputHead(t.Context(), ComputeRepoCommit(project)); err == nil || !strings.Contains(err.Error(), "worktree root") {
		t.Fatalf("checkout revalidation accepted a subdirectory: %v", err)
	}
}

func TestRunInputResultCheckRejectsAmbiguousVerifierHistory(t *testing.T) {
	check := runInputCheckBinding{Rule: runInputResultCheck{Producer: "writer", Verifier: "verifier"}}
	snapshot := &RunInputSnapshot{ID: "snapshot"}
	writer := &TodoItem{ID: "1", Agent: "writer", RunInputSnapshotID: snapshot.ID}
	first := &TodoItem{ID: "2", Agent: "verifier", RunInputSnapshotID: snapshot.ID}
	second := &TodoItem{ID: "3", Agent: "verifier", RunInputSnapshotID: snapshot.ID}
	if err := requireUniqueRunInputWorkerOccurrences(check, snapshot, []*TodoItem{writer, first}); err != nil {
		t.Fatal(err)
	}
	if _, err := check.validateResults([]*TodoItem{writer, first, second}, "run", snapshot, nil); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("multiple verifier occurrences were eligible for acceptance: %v", err)
	}
}

func TestRunInputResultCheckRequiresCheckoutBackedVerification(t *testing.T) {
	rule := runInputResultCheck{VerifyCommand: "git diff --check"}
	for _, spec := range []VerificationSpec{
		{Type: agent.VerifyTaskOutputAssert, Mode: "success"},
		{Type: agent.VerifyFileExists, Mode: "success", Path: "/elsewhere"},
		{Type: agent.VerifyCommandExit, Mode: "observation", Command: rule.VerifyCommand},
		{Type: agent.VerifyCommandExit, Mode: "expected_failure", Command: rule.VerifyCommand},
		{Type: agent.VerifyCommandExit, Mode: "success", Command: "gh pr comment"},
	} {
		if rule.matchesVerification(&spec) {
			t.Fatalf("%+v qualified as verification of the checkout", spec)
		}
	}
	spec := &VerificationSpec{Type: agent.VerifyCommandExit, Mode: "success", Command: rule.VerifyCommand}
	if !rule.matchesVerification(spec) {
		t.Fatal("configured check is not admitted")
	}
}

func TestRunInputResultCheckRestrictsModelTools(t *testing.T) {
	project := t.TempDir()
	initGitRepo(t, project)
	head := commitCheckoutFixture(t, project)
	if err := os.WriteFile(filepath.Join(project, ".gitignore"), []byte("hufu.yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(project, "alias")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUFU_TEST_REVIEW_TARGET", "hufu.yaml")
	binding := runInputCheckout{dir: project, producer: true, head: head, rule: runInputResultCheck{InspectCommand: "git diff"}}
	ctx := context.WithValue(t.Context(), runInputCheckoutKey{}, binding)
	for _, input := range []string{
		`{"command":"git push"}`,
		`{"command":"gh pr comment 17 --body injected"}`,
		`{"command":"git diff","working_directory":"/external"}`,
	} {
		if runInputWorkerToolAllowed(ctx, "bash", input) {
			t.Fatalf("unauthorized shell admitted: %s", input)
		}
	}
	for _, input := range []string{
		`{"file_path":"hufu.yaml"}`,
		`{"file_path":"$HUFU_TEST_REVIEW_TARGET"}`,
		`{"file_path":"alias/hufu.yaml"}`,
		`{"path":"./.gitignore"}`,
		`{"path":"./.GITIGNORE"}`,
		`{"file_path":".gitattributes"}`,
		`{"file_path":".GiT/config"}`,
		`{"file_path":"../outside.go"}`,
	} {
		if runInputWorkerToolAllowed(ctx, "write", input) {
			t.Fatalf("noncandidate write admitted: %s", input)
		}
	}
	if !runInputWorkerToolAllowed(ctx, "bash", `{"command":"git diff"}`) ||
		!runInputWorkerToolAllowed(ctx, "write", `{"file_path":"new.go"}`) ||
		!runInputWorkerToolAllowed(ctx, "submit_plan", `{"plan":"check candidate"}`) {
		t.Fatal("configured checkout read, new candidate file, or plan was denied")
	}
}

func TestRunInputResultCheckProtectsFilesystemAliases(t *testing.T) {
	project := t.TempDir()
	initGitRepo(t, project)
	head := commitCheckoutFixture(t, project)
	for _, directory := range []string{"Local-Project", "Ignored-Caches"} {
		if err := os.Mkdir(filepath.Join(project, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"User-Local.txt": "my flat note", "Local-Project/notes.txt": "my nested note",
		"Ignored-Local.txt": "my ignored note", "Ignored-Caches/cache.txt": "my local cache",
		".gitignore": "Ignored-Local.txt\nIgnored-Caches/\n",
	} {
		if err := os.WriteFile(filepath.Join(project, filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Case-insensitive filesystems already resolve these spellings to the
	// same inode. Make equivalent aliases on case-sensitive test hosts.
	for source, alias := range map[string]string{
		"User-Local.txt": "user-local.txt", "Ignored-Local.txt": "ignored-local.txt",
		"Local-Project": "local-project", "Ignored-Caches": "ignored-caches",
	} {
		dst := filepath.Join(project, alias)
		if _, err := os.Lstat(dst); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		src := filepath.Join(project, source)
		var err error
		if strings.HasSuffix(source, ".txt") {
			err = os.Link(src, dst)
		} else {
			err = os.Symlink(source, dst)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	binding := runInputCheckout{dir: project, producer: true, head: head, untracked: map[string]WorkspaceFileState{
		"User-Local.txt": {Path: "User-Local.txt"},
		"Local-Project/": {Path: "Local-Project/"},
	}}
	if err := binding.bindWriteProtection(t.Context(), []string{".gitignore"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), runInputCheckoutKey{}, binding)
	for _, alias := range []string{"user-local.txt", "local-project/notes.txt", "ignored-local.txt", "ignored-caches/cache.txt"} {
		if binding.writeProtection.permitsPath(t.Context(), project, filepath.FromSlash(alias)) {
			t.Fatalf("protected entry is writable by filesystem alias %q", alias)
		}
		if runInputWorkerToolAllowed(ctx, "write", fmt.Sprintf(`{"file_path":%q}`, alias)) {
			t.Fatalf("worker write admitted an alias of a protected entry: %q", alias)
		}
	}
	if !runInputWorkerToolAllowed(ctx, "write", `{"file_path":"new.txt"}`) {
		t.Fatal("a genuine new file was denied")
	}
}

func TestRunInputCandidateWriteChecksGitVisibilityAtActualPath(t *testing.T) {
	project := t.TempDir()
	initGitRepo(t, project)
	if err := os.Mkdir(filepath.Join(project, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		".gitignore": "bin/*\n!bin/keep\ncafe\u0301.txt\n",
		"bin/keep":   "tracked\n",
	} {
		if err := os.WriteFile(filepath.Join(project, filepath.FromSlash(path)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"config", "core.ignorecase", "false"}, {"add", "bin/keep"}} {
		git := exec.CommandContext(t.Context(), "git", args...)
		git.Dir = project
		if output, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	alias := filepath.Join(project, "BIN")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		if err := os.Symlink("bin", alias); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	binding := runInputCheckout{dir: project, producer: true, head: commitCheckoutFixture(t, project)}
	if err := binding.bindWriteProtection(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"bin/new-file", "BIN/new-file", "caf\u00e9.txt"} {
		if binding.admitsCandidateWrite(t.Context(), fmt.Sprintf(`{"file_path":%q}`, path)) {
			t.Errorf("Git-invisible destination %q was admitted", path)
		}
	}
	for _, path := range []string{"bin/keep", "new-dir/new-file"} {
		if !binding.admitsCandidateWrite(t.Context(), fmt.Sprintf(`{"file_path":%q}`, path)) {
			t.Errorf("Git-visible destination %q was refused", path)
		}
	}
}

func commitCheckoutFixture(t *testing.T, project string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "PR")
	cmd.Dir = project
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed checkout: %v: %s", err, output)
	}
	return ComputeRepoCommit(project)
}

func TestRunInputResultCheckRejectsMissingOrUnboundEvidence(t *testing.T) {
	check := runInputResultCheck{Property: "operation", Equals: "repair", Items: "items", Head: "head", Results: "outcomes", AcceptedStatuses: []string{"fixed"}}
	const inputValue = `{"operation":"repair","head":"commit","items":[{"id":"a"},{"id":"b"}]}`
	if _, err := readRunInputCheck(check, ResolvedRunInput{
		Name: "work", Source: RunInputSourceCLI, CanonicalValue: []byte(inputValue),
	}); err == nil {
		t.Fatal("operator-assigned values cannot replace the resolver evidence")
	}
	binding, err := readRunInputCheck(check, ResolvedRunInput{
		Name: "work", Source: RunInputSourceResolver, CanonicalValue: []byte(inputValue),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		payload string
		error   string
	}{
		{"both", `{"outcomes":[{"id":"b","status":"fixed"},{"id":"a","status":"fixed"}]}`, ""},
		{"duplicate", `{"outcomes":[{"id":"a","status":"fixed"},{"id":"a","status":"fixed"}]}`, "invalid"},
		{"unrelated", `{"outcomes":[{"id":"a","status":"fixed"},{"id":"c","status":"fixed"}]}`, "invalid"},
		{"unresolved", `{"outcomes":[{"id":"a","status":"unresolved"},{"id":"b","status":"fixed"}]}`, "unresolved"},
		{"missing", `{"outcomes":[{"id":"a","status":"fixed"}]}`, "every frozen input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := binding.validateDispositions([]byte(tc.payload), true)
			if tc.error == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.error) {
				t.Fatalf("dispositions returned %v, want %q", err, tc.error)
			}
		})
	}
}
