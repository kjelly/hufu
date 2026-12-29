package team

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// The pr.target resolver receives pr.publish-review as a context input, so a
// publication request for an action other than review fails during input
// resolution before Hufu reads the checkout or calls GitHub.
func TestHufuPRRejectsPublicationOutsideReviewBeforeGitHub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture GitHub CLI uses a POSIX shell")
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	for _, tc := range []struct {
		name, prompt, intent, structured string
		wantModelCalls                   int
		allowed                          bool
	}{
		{name: "explicit target", prompt: "Summarize kjelly/hufu#62", structured: `{"action":"summarize","number":62,"repository":"kjelly/hufu"}`},
		{name: "prompt number", prompt: "Summarize PR #62", intent: `{"action":"summarize","number":62}`, wantModelCalls: 1},
		{name: "prompt description", prompt: "Diagnose CI for the race integration PR", intent: `{"action":"triage_ci","search_terms":["race","integration"]}`, wantModelCalls: 1},
		{name: "review publishes", prompt: "Review PR #62", intent: `{"action":"review","number":62}`, wantModelCalls: 1, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout, logPath := fakePRLookupCheckout(t, nil)
			session, err := LoadTeam(filepath.Join(filepath.Dir(source), "..", "..", ".agent-teams", "hufu-pr"), nil, nil, DefaultProviderRegistry)
			if err != nil {
				t.Fatal(err)
			}
			session.Workspace = t.TempDir()
			c := newTestCoordinator(t, withCoordinatorWorkspace(session.Workspace))
			c.session = session
			c.projectDir = session.Workspace
			c.SetRunInputInvocationDir(checkout)
			c.SetSessionData(NewSession())
			assignments := []RunInputAssignment{{Name: "pr.publish-review", RawValue: []byte(`true`), Source: RunInputSourceCLI}}
			if tc.structured != "" {
				assignments = append(assignments, RunInputAssignment{Name: "pr.target", RawValue: []byte(tc.structured), Source: RunInputSourceCLI})
			}
			c.SetRunInputAssignments(assignments)
			modelCalls := 0
			c.SetSemanticRunInputResolver(prLookupModel(func(_ context.Context, request SemanticRunInputRequest) (json.RawMessage, error) {
				if request.InputName == "pr.target-language" {
					if !tc.allowed {
						t.Error("language resolution ran after publication was rejected")
					}
					return json.RawMessage(`"en"`), nil
				}
				modelCalls++
				return json.RawMessage(tc.intent), nil
			}))
			c.initEventStore()

			// Start from the invocation's input preparation, which runs
			// before input resolution and any provider execution.
			err = c.prepareInvocationInputs(t.Context(), tc.prompt)
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if modelCalls != tc.wantModelCalls {
				t.Fatalf("semantic calls = %d, want %d", modelCalls, tc.wantModelCalls)
			}
			if tc.allowed {
				if err != nil || len(calls) == 0 || c.RunInputSnapshot() == nil {
					t.Fatalf("review with publication = %v, gh calls %q", err, calls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "pr.publish-review requires the review action") || c.RunInputSnapshot() != nil {
				t.Fatalf("resolution = %v, want a publication rejection and no frozen input", err)
			}
			if len(calls) != 0 {
				t.Fatalf("rejected invocation called GitHub: %q", calls)
			}
		})
	}
}

// prPublicationWrite is one review publication request that the fake GitHub
// CLI received, with its complete request body.
type prPublicationWrite struct {
	Command string `json:"-"`
	Title   string `json:"title"`
	Body    string `json:"body"`
}

// prPublicationWrites decodes every GitHub write in the fake CLI log. The fake
// logs the command line and then the request body on the following line.
func prPublicationWrites(t *testing.T, logPath string) []prPublicationWrite {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	var writes []prPublicationWrite
	for i, line := range lines {
		if strings.HasPrefix(line, "{") || !strings.Contains(line, "--method POST") && !strings.Contains(line, "--method PATCH") {
			continue
		}
		write := prPublicationWrite{Command: line}
		if i+1 == len(lines) || json.Unmarshal([]byte(lines[i+1]), &write) != nil {
			t.Fatalf("GitHub write %q has no complete JSON body", line)
		}
		writes = append(writes, write)
	}
	return writes
}

// assertPRPublicationCalls checks the publication requests that the fake
// GitHub CLI received and returns the complete body of the single write. A
// read-only review must not identify the account, look up an earlier
// publication or write anything.
func assertPRPublicationCalls(t *testing.T, logPath string, published bool, markers ...string) string {
	t.Helper()
	writes := prPublicationWrites(t, logPath)
	if !published {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(writes) != 0 || strings.Contains(string(raw), "api --hostname github.com user") || strings.Contains(string(raw), "&creator=") {
			t.Fatalf("read-only review made publication calls: %s", raw)
		}
		return ""
	}
	return assertPRPublicationWrite(t, writes, "POST", "issues", "Code review follow-up for PR #62", markers...)
}

const prPublicationIssueURL = "https://github.com/kjelly/hufu/issues/99"

func prCommentDestination(scenario string) (method, endpoint, url string) {
	switch scenario {
	case "create PR comment":
		return "POST", "issues/62/comments", "https://github.com/kjelly/hufu/pull/62#issuecomment-1234"
	case "update PR comment":
		return "PATCH", "issues/comments/4321", "https://github.com/kjelly/hufu/pull/62#issuecomment-4321"
	default:
		return "", "", ""
	}
}

func assertPRPublicationWrite(t *testing.T, writes []prPublicationWrite, method, endpoint, title string, markers ...string) string {
	t.Helper()
	if len(writes) != 1 {
		t.Fatalf("GitHub writes = %d, want 1", len(writes))
	}
	write := writes[0]
	// GitHub limits an issue or comment body to 65,536 characters.
	if runes := utf8.RuneCountInString(write.Body); runes > 65536 {
		t.Fatalf("GitHub received a %d-character body", runes)
	}
	wantCommand := "api --hostname github.com --method " + method + " --input - repos/kjelly/hufu/" + endpoint
	if write.Command != wantCommand || write.Title != title || !strings.HasPrefix(write.Body, "<!-- hufu-pr-review:62 -->\n\n") {
		t.Fatalf("GitHub write = %q (title %q, marker present: %t), want %q (title %q) with the PR marker",
			write.Command, write.Title, strings.HasPrefix(write.Body, "<!-- hufu-pr-review:62 -->\n\n"), wantCommand, title)
	}
	for _, want := range markers {
		if !strings.Contains(write.Body, want) {
			t.Errorf("GitHub publication body did not include %q", want)
		}
	}
	return write.Body
}

func assertPRPublicationReport(t *testing.T, workspace, runID, url string) {
	t.Helper()
	events, err := readValidatedEventJournal(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(events, func(event RunEvent) bool {
		return event.Type == string(EventRunFinished) && event.RunID == runID
	})
	if index < 0 {
		t.Fatal("publication run has no terminal event")
	}
	saved, err := LoadRunReport(t.Context(), workspace, events[index].ID)
	if err != nil {
		t.Fatal(err)
	}
	pubIdx := slices.IndexFunc(saved.Sections, func(section RunReportSection) bool {
		return section.ID == "review-publication"
	})
	detailIdx := slices.IndexFunc(saved.Sections, func(section RunReportSection) bool {
		return section.ID == "review-detail"
	})
	if pubIdx < 0 || saved.Sections[pubIdx].Markdown != url || detailIdx < 0 || strings.TrimSpace(saved.Sections[detailIdx].Markdown) == "" {
		t.Fatalf("saved report did not expose verified publication URL and detail record: %+v", saved.Sections)
	}
}

// savedReviewDetailSection returns the review-detail section of the report saved for runID.
func savedReviewDetailSection(t *testing.T, workspace, runID string) string {
	t.Helper()
	events, err := readValidatedEventJournal(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(events, func(event RunEvent) bool {
		return event.Type == string(EventRunFinished) && event.RunID == runID
	})
	if index < 0 {
		t.Fatal("review run has no terminal event")
	}
	saved, err := LoadRunReport(t.Context(), workspace, events[index].ID)
	if err != nil {
		t.Fatal(err)
	}
	detailIdx := slices.IndexFunc(saved.Sections, func(section RunReportSection) bool {
		return section.ID == "review-detail"
	})
	if detailIdx < 0 {
		t.Fatalf("missing review-detail section: %+v", saved.Sections)
	}
	return saved.Sections[detailIdx].Markdown
}

// assertFindingReviewDetail checks the review_completion detail of the finish task against the
// accepted dispositions of the shared finding review fixture.
func assertFindingReviewDetail(t *testing.T, c *Coordinator, completionID string, wantRefuted int) {
	t.Helper()
	completion, _ := c.todoItemByID(completionID).TypedResult.RuntimeOutputs["review_completion"].(map[string]any)
	detail, _ := completion["detail_report"].(string)
	for _, want := range []string{"Subprocess lacks a timeout", "` old guard.go ` (old)", "### Inconclusive candidates (3)", "### Refuted candidates", "Pre-existing issue", "Contradictory anchor"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail report lost accepted disposition %q: %s", want, detail)
		}
	}
	if got := strings.Count(detail, "Empty quote may match"); got != wantRefuted {
		t.Errorf("detail report lists the refuted finding %d times, want %d: %s", got, wantRefuted, detail)
	}
}

func assertPRPublicationResume(t *testing.T, c *Coordinator, providerURL, logPath string, visible bool, use func(*Coordinator)) {
	t.Helper()
	workspace, runID, profile := c.session.Workspace, c.LastRunResult().RunID, c.ExecutionProfile()
	session := cloneSession(c.session, workspace)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := ReadResumeSource(workspace, "", runID)
	if err != nil {
		t.Fatal(err)
	}
	find := func(items []*TodoItem, contract string) *TodoItem {
		for _, item := range items {
			if item.ContractID == contract {
				return item
			}
		}
		t.Fatalf("missing %s", contract)
		return nil
	}
	initialReport := find(source.Session.Tasks, "finish-finding-review")
	initialWrite := find(source.Session.Tasks, "publish-pr-review")
	if initialWrite.Status != TaskDone || initialWrite.TypedResult == nil || initialReport.Status != TaskDone || initialReport.TypedResult == nil {
		t.Fatal("interruption lost the publication attempt or assembled report")
	}
	marker := prPublishedFinding
	if visible {
		marker = "## Report truncated"
	}
	initialBody := assertPRPublicationCalls(t, logPath, true, marker)
	before, err := os.ReadFile(logPath)
	if err != nil || strings.Count(string(before), "&creator=fixture") != 1 {
		t.Fatalf("expected one lookup before resume: %v", err)
	}
	resumed := newPRProviderCoordinator(t, session, providerURL)
	resumed.SetExecutionProfile(profile)
	if err := resumed.AuthorizeSessionRestore(source); err != nil {
		t.Fatal(err)
	}
	resumed.SetSessionData(source.Session)
	use(resumed)
	report, resumeErr := resumed.Run(WithSessionResume(t.Context()), "Resume the review and verify the publication.")
	items := resumed.taskTracker.TodoList().Items()
	verify := find(items, "verify-pr-publication")
	final := resumed.LastRunResult()
	if visible {
		if resumeErr != nil || final == nil || !final.GoalSatisfied || !isVerifySuccess(verify.VerifyResult) {
			t.Fatalf("resume did not verify the publication: %v (%s), verifier: %s", resumeErr, report, verify.Detail)
		}
		assertPRPublicationSaved(t, initialBody, final.Response, prPublicationIssueURL, runID)
		if final.RunInputOriginRunID != runID || final.RunID == runID {
			t.Fatal("resumed report was not saved with the review origin from its notice")
		}
		assertPRPublicationReport(t, workspace, final.RunID, prPublicationIssueURL)
	} else if final == nil || final.GoalSatisfied || verify.Status == TaskDone || !strings.Contains(verify.Detail, "GitHub publication needs operator attention") || !strings.Contains(verify.Detail, "no publication matches") {
		t.Fatalf("unknown publication was not left for operator attention: %v (%s), verifier: %s (%s)", resumeErr, report, verify.Status, verify.Detail)
	}
	for _, retained := range []*TodoItem{initialReport, initialWrite} {
		after := find(items, retained.ContractID)
		beforeJSON, beforeErr := json.Marshal(retained.TypedResult)
		afterJSON, afterErr := json.Marshal(after.TypedResult)
		if beforeErr != nil || afterErr != nil || retained.ID != after.ID || !slices.Equal(beforeJSON, afterJSON) {
			t.Fatalf("resume changed the original %s receipt or outputs", retained.ContractID)
		}
	}
	calls, err := os.ReadFile(logPath)
	wantDetailReads := 0
	if visible {
		wantDetailReads = 1
	}
	if err != nil || strings.Count(string(calls), "&creator=fixture") != 2 || strings.Count(string(calls), "--method GET repos/kjelly/hufu/issues/99") != wantDetailReads {
		t.Fatalf("expected one read-only reconciliation with %d detail reads: %v", wantDetailReads, err)
	}
	assertPRPublicationCalls(t, logPath, true, marker)
	t.Logf("reopened %s: 1 POST, 2 publication list GETs, %d detail GETs, verify status %s", runID, wantDetailReads, verify.Status)
}

// verifyPRReviewSources checks that a final review identifies the frozen
// revisions it reviewed and the file whose patch GitHub omitted.
func verifyPRReviewSources(t *testing.T, report string) {
	t.Helper()
	pinned := "Head `" + strings.Repeat("b", 40) + "` · Base `" + strings.Repeat("a", 40) + "`"
	if !strings.Contains(report, pinned) || !strings.Contains(report, "## Missing or incomplete patches\n\n- "+prMissingPatch) {
		t.Errorf("the final review does not identify its frozen revisions or missing patch: %.1000q", report)
	}
}

var prTruncationNotice = regexp.MustCompile("\n\n## Report truncated\n\nThis publication shows ([0-9]+) of ([0-9]+) characters of the review report and omits ([0-9]+) findings\\. " +
	"Read the full report with `hufu results final --team hufu-pr --all-branches --run (run-[A-Za-z0-9.-]+)`\\.\n$")

// assertPRPublicationSaved compares the complete body GitHub received with
// the saved final response. A body that fits is the whole report. A truncated
// body is a leading part of it, and its notice states the shown and total
// characters and the number of findings that only the saved report holds.
func assertPRPublicationSaved(t *testing.T, body, saved, url, runID string) {
	t.Helper()
	nonEmptyLines := func(text string) []string {
		var lines []string
		for line := range strings.SplitSeq(text, "\n") {
			if line = strings.TrimRight(line, " "); line != "" {
				lines = append(lines, line)
			}
		}
		return lines
	}
	published := strings.TrimPrefix(body, "<!-- hufu-pr-review:62 -->\n\n")
	savedLines := nonEmptyLines(saved)
	notice := prTruncationNotice.FindStringSubmatchIndex(published)
	if notice == nil {
		if strings.Count(published, "## Missing or incomplete patches") > 1 {
			t.Fatalf("published report duplicated missing patches section: %q", published)
		}
		want := append(nonEmptyLines(published), "Published review: "+url)
		if !slices.Equal(savedLines, want) {
			t.Fatalf("the publication is not the complete saved report:\npublished: %q\nsaved: %q", published, saved)
		}
		return
	}
	if strings.Count(saved, "## Missing or incomplete patches") != 1 {
		t.Fatalf("saved report has %d missing patches sections, want 1", strings.Count(saved, "## Missing or incomplete patches"))
	}
	if got := published[notice[8]:notice[9]]; got != runID {
		t.Fatalf("publication points to %q, want review run %q", got, runID)
	}
	kept := published[:notice[0]]
	shown, _ := strconv.Atoi(published[notice[2]:notice[3]])
	total, _ := strconv.Atoi(published[notice[4]:notice[5]])
	omitted, _ := strconv.Atoi(published[notice[6]:notice[7]])
	savedReview := strings.TrimSpace(strings.TrimSuffix(saved, "\nPublished review: "+url+"\n"))
	keptLines := nonEmptyLines(kept)
	if shown != utf8.RuneCountInString(kept) || total != utf8.RuneCountInString(savedReview) || shown >= total ||
		len(keptLines) >= len(savedLines) || !slices.Equal(savedLines[:len(keptLines)], keptLines) {
		t.Fatalf("the truncated publication is not a counted leading part of the saved report: shown %d of %d (saved review %d)", shown, total, utf8.RuneCountInString(savedReview))
	}
	if !strings.Contains(kept, "## Actionable findings") || !strings.Contains(kept, "Verification evidence `sha256-") {
		t.Fatal("the truncated publication lost its actionable findings or evidence references")
	}
	rest := 0
	omittedPatch := false
	for _, line := range savedLines[len(keptLines):] {
		if strings.HasPrefix(line, "- **") {
			rest++
		}
		omittedPatch = omittedPatch || strings.HasPrefix(line, "- oversized-unavailable-")
	}
	if !omittedPatch {
		t.Fatal("saved report did not contain a missing patch omitted from publication")
	}
	if rest != omitted {
		t.Fatalf("the notice omits %d findings, but the saved report holds %d more", omitted, rest)
	}
}

func assertPRCloseoutRedispatchRejected(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	before := cloneTodoItem(c.todoItemByID(id))
	count := len(c.taskTracker.TodoList().Items())
	_, err := c.ExecuteTasks(t.Context(), []TaskDef{{Agent: "reviewer", ContractID: before.ContractID, Goal: "Finalize again"}})
	if err == nil || !strings.Contains(err.Error(), "already completed") || len(c.taskTracker.TodoList().Items()) != count {
		t.Fatalf("duplicate closeout was not rejected before task creation: %v", err)
	}
	after := c.todoItemByID(id)
	if !sameCanonicalEvidence(before.ExecutionReceipt, after.ExecutionReceipt) ||
		!sameCanonicalEvidence(before.ExecutionReceipts, after.ExecutionReceipts) {
		t.Fatal("redispatch changed closeout receipts")
	}
}
