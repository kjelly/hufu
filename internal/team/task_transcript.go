package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

const (
	taskTranscriptMediaType  = "application/x-ndjson"
	taskTranscriptDir        = "task-output"
	rawTranscriptOutputName  = "raw_transcript"
	compactEvidenceReadLimit = 64 * 1024
)

const (
	TaskOutputModeSummary  = "summary"
	TaskOutputModeVerbatim = "verbatim"
)

func taskUsesVerbatimTranscript(task TaskDef) bool {
	return task.OutputMode == TaskOutputModeVerbatim
}

func validateTaskOutputMode(task TaskDef) error {
	switch task.OutputMode {
	case "", TaskOutputModeSummary:
		return nil
	case TaskOutputModeVerbatim:
		if task.Sidecar {
			return fmt.Errorf("output_mode=verbatim is not supported for sidecar tasks because they have no tool transcript")
		}
		if task.Summarize {
			return fmt.Errorf("output_mode=verbatim cannot be combined with summarize")
		}
		if task.AdversarialVerify > 0 {
			return fmt.Errorf("output_mode=verbatim cannot be combined with adversarial_verify because verification would send task output to a sidecar")
		}
		return nil
	default:
		return fmt.Errorf("invalid output_mode %q; expected summary or verbatim", task.OutputMode)
	}
}

// taskTranscript is a runner-owned, append-only record of a verbatim task's
// tool activity. It deliberately sits below the model: workers cannot replace
// command output with a prose summary.
type taskTranscript struct {
	mu              sync.Mutex
	path            string
	workspace       string
	todoID          string
	runID           string
	attempt         int
	agent           string
	f               *os.File
	toolResults     int
	assistantOutput bool
	sealed          *ArtifactRef
	evidence        []taskTranscriptRecord
	evidenceBytes   int
	evidenceInvalid bool
	modelInputs     bool
}

type taskTranscriptRecord struct {
	ReadResponseSHA256 string                  `json:"read_response_sha256,omitempty"`
	SubmissionFailure  RepairFailureReason     `json:"submission_failure,omitempty"`
	ModelInput         *toolModelInputReceipt  `json:"model_input,omitempty"`
	ProviderResult     *toolModelInputResult   `json:"provider_result,omitempty"`
	Historical         *ObservationReadPayload `json:"historical,omitempty"`
	HistoricalTarget   string                  `json:"historical_target,omitempty"`
	Timestamp          string                  `json:"timestamp"`
	Event              string                  `json:"event"`
	ToolCallID         string                  `json:"tool_call_id"`
	Tool               string                  `json:"tool"`
	Input              string                  `json:"input,omitempty"`
	Output             string                  `json:"output,omitempty"`
	Error              bool                    `json:"error,omitempty"`
	ExitCode           *int                    `json:"exit_code,omitempty"`
}

// evidenceRecords uses only observations held by this runner-owned attempt,
// never the writable transcript file or an upstream worker's observations.
// A closed original recorder is still usable by a result-only repair.
func (t *taskTranscript) evidenceRecords() []taskTranscriptRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.evidenceInvalid {
		return nil // Unavailable bounded observations must downgrade, not invent evidence.
	}
	return append([]taskTranscriptRecord(nil), t.evidence...)
}

// retainEvidence is called under mu only after a successful transcript write.
// Bounding retained bytes avoids an unbounded second copy of large tool output.
func (t *taskTranscript) retainEvidence(record taskTranscriptRecord, bytes int) {
	if t.evidenceInvalid {
		return
	}
	if bytes > 1<<20 || t.evidenceBytes+bytes > 16<<20 {
		t.evidenceInvalid = true
		t.evidence = nil
		return
	}
	t.evidenceBytes += bytes
	t.evidence = append(t.evidence, record)
}

// CompactEvidence returns a bounded, redacted text view for a text-only
// finalization turn.  It never grants transcript access to a worker; the
// coordinator injects this small excerpt only after the original read-only
// attempt stopped without a final response.  Keeping the excerpt bounded is
// essential because replaying a large git diff is exactly what caused the
// recovery turn to exhaust its context before it could write a report.
func (t *taskTranscript) CompactEvidence(maxRecords, maxRunes int) string {
	if t == nil || maxRecords <= 0 || maxRunes <= 0 {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f != nil {
		_ = t.f.Sync()
	}
	data, err := readTranscriptTail(t.path, compactEvidenceReadLimit)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	type entry struct{ text string }
	entries := make([]entry, 0, len(lines))
	for _, line := range lines {
		var record taskTranscriptRecord
		if json.Unmarshal([]byte(line), &record) != nil || record.Event != "tool_result" {
			continue
		}
		output := strings.TrimSpace(utils.TruncateRunes(utils.RedactSecrets(record.Output), maxRunes))
		if output == "" {
			continue
		}
		suffix := ""
		if record.Error {
			suffix = " (error)"
		}
		entries = append(entries, entry{text: fmt.Sprintf("- %s result%s: %s", record.Tool, suffix, output)})
	}
	if len(entries) > maxRecords {
		entries = entries[len(entries)-maxRecords:]
	}
	var b strings.Builder
	for _, entry := range entries {
		b.WriteString(entry.text)
		b.WriteByte('\n')
	}
	return b.String()
}

// readTranscriptTail bounds memory used by recovery helpers. NDJSON records
// are line-oriented, so discard a partial first record after seeking to the
// requested tail window.
func readTranscriptTail(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := max(int64(0), info.Size()-limit)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil || start == 0 {
		return data, err
	}
	if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
		return data[newline+1:], nil
	}
	return nil, nil
}

func newTaskTranscript(workspace, todoID, runID string) (*taskTranscript, error) {
	return newTaskTranscriptForAttempt(workspace, todoID, runID, 0, "")
}

// newTaskTranscriptForAttempt creates a distinct runner-owned transcript for
// one execution attempt. Attempt transcripts are never truncated by retries
// or by repair; the receipt can therefore identify the exact original
// execution that produced its evidence. agent is the producer recorded on the
// transcript artifact: a dependent task only accepts an upstream artifact
// whose agent matches the producer's typed result.
func newTaskTranscriptForAttempt(workspace, todoID, runID string, attempt int, agent string) (*taskTranscript, error) {
	if workspace == "" {
		return nil, fmt.Errorf("create task transcript: empty workspace")
	}
	if todoID == "" {
		return nil, fmt.Errorf("create task transcript: empty todo ID")
	}
	dir := filepath.Join(workspace, logsDir, taskTranscriptDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create task transcript directory: %w", err)
	}
	name := todoID + ".jsonl"
	if attempt > 0 && runID != "" {
		name = fmt.Sprintf("%s-%s", todoID, runID)
		if attempt > 0 {
			name += fmt.Sprintf("-attempt-%d", attempt)
		}
		name += ".jsonl"
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create task transcript: %w", err)
	}
	return &taskTranscript{path: path, workspace: workspace, todoID: todoID, runID: runID, attempt: attempt, agent: strings.TrimSpace(agent), f: f}, nil
}

// RecordAssistantOutput preserves the original worker's final response in
// the same immutable attempt transcript. It is deliberately separate from
// tool_result so a task that used no tools still has durable execution
// evidence for protocol repair and reconciliation.
func (t *taskTranscript) RecordAssistantOutput(output string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return fmt.Errorf("record task transcript: closed")
	}
	record := taskTranscriptRecord{
		Timestamp: time.Now().Format(time.RFC3339Nano),
		Event:     "assistant_output",
		Output:    utils.RedactSecrets(output),
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode task transcript: %w", err)
	}
	if _, err := t.f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write task transcript: %w", err)
	}
	t.assistantOutput = true
	return nil
}

func (t *taskTranscript) RecordToolCall(id, tool, input string) error {
	return t.append(taskTranscriptRecord{Timestamp: time.Now().Format(time.RFC3339Nano), Event: "tool_call", ToolCallID: id, Tool: tool, Input: input})
}

func (t *taskTranscript) RecordToolResult(id, tool, output string, isError bool) error {
	return t.recordToolResult(id, tool, output, isError, "")
}

func (t *taskTranscript) recordToolResult(id, tool, output string, isError bool, reason RepairFailureReason) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return fmt.Errorf("record task transcript: closed")
	}
	record := taskTranscriptRecord{Timestamp: time.Now().Format(time.RFC3339Nano), Event: "tool_result", ToolCallID: id, Tool: tool, Output: utils.RedactSecrets(output), Error: isError, SubmissionFailure: reason}
	if !isError && (tool == "view" || tool == tools.ArtifactViewToolName) {
		record.ReadResponseSHA256 = sha256HexBytes([]byte(output))
	}
	if code, ok := transcriptExitCode(tool, output); ok {
		record.ExitCode = &code
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode task transcript: %w", err)
	}
	if _, err := t.f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write task transcript: %w", err)
	}
	t.toolResults++
	t.retainEvidence(record, len(data))
	return nil
}

func transcriptExitCode(tool, output string) (int, bool) {
	if tool != "bash" {
		return 0, false
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Exit code: ") {
			continue
		}
		code, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Exit code: ")))
		if err == nil {
			return code, true
		}
	}
	return 0, false
}

func (t *taskTranscript) append(record taskTranscriptRecord) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return fmt.Errorf("record task transcript: closed")
	}
	record.Input = utils.RedactSecrets(record.Input)
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode task transcript: %w", err)
	}
	if _, err := t.f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write task transcript: %w", err)
	}
	if record.Event == "model_input" {
		t.modelInputs = true
	}
	t.retainEvidence(record, len(data))
	return nil
}

func (t *taskTranscript) Manifest() (*ArtifactRef, error) {
	return t.manifest(false, "")
}

func (t *taskTranscript) manifest(submissionInProgress bool, acceptedCallID string) (*ArtifactRef, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return nil, fmt.Errorf("create task transcript manifest: closed")
	}
	if t.toolResults == 0 && !t.assistantOutput && !submissionInProgress {
		return nil, fmt.Errorf("task produced no tool results or assistant output")
	}
	if err := t.f.Sync(); err != nil {
		return nil, fmt.Errorf("sync task transcript: %w", err)
	}
	store, err := NewFileArtifactStore(t.workspace, t.workspace)
	if err != nil {
		return nil, fmt.Errorf("open task transcript artifact store: %w", err)
	}
	request := PutArtifactRequest{
		Kind:        taskTranscriptMediaType,
		Path:        t.path,
		Description: "Complete tool-call transcript captured by hufu",
		MediaType:   taskTranscriptMediaType,
		SourcePath:  t.path,
		RunID:       t.runID,
		TaskID:      t.todoID,
		Agent:       t.agent,
		Attempt:     t.attempt,
	}
	if acceptedCallID != "" {
		// Seal the acknowledgment in the accepted snapshot. The streaming
		// callback records it in the live transcript after the handoff commits.
		path, err := resolveArtifactSourcePath(t.workspace, t.path)
		if err != nil {
			return nil, err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read transcript for accepted submission: %w", err)
		}
		acknowledgment, err := json.Marshal(taskTranscriptRecord{
			Timestamp: time.Now().Format(time.RFC3339Nano), Event: "tool_result", ToolCallID: acceptedCallID,
			Tool: submitResultToolName, Output: submitResultSuccessText,
		})
		if err != nil {
			return nil, fmt.Errorf("encode accepted submission acknowledgment: %w", err)
		}
		request.Content, request.SourcePath = append(append(body, acknowledgment...), '\n'), ""
	}
	putResult, err := store.Put(context.Background(), request)
	if err != nil {
		return nil, fmt.Errorf("snapshot task transcript: %w", err)
	}
	// Repeated snapshots of unchanged bytes share immutable CAS metadata.
	// Put can return this call's timestamp even when an earlier metadata
	// object already exists; use the stored canonical reference throughout
	// receipt, collection commit, and terminal finalization.
	ref, err := store.Get(context.Background(), putResult.ID)
	if err != nil {
		return nil, fmt.Errorf("read canonical task transcript metadata: %w", err)
	}
	return &ref, nil
}

func (t *taskTranscript) Close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.f == nil {
		return nil
	}
	err := t.f.Close()
	t.f = nil
	return err
}

func formatVerbatimTranscriptManifest(ref *ArtifactRef) string {
	if ref == nil {
		return ""
	}
	if ref.ID == "" {
		return fmt.Sprintf("VERBATIM TRANSCRIPT CAPTURED (LEGACY REFERENCE)\nlegacy_path=%s\nsha256=%s\nbytes=%d\n\nThe transcript has no opaque artifact reference and cannot be consumed by a reference-only tool.", ref.Path, ref.SHA256, ref.Bytes)
	}
	return fmt.Sprintf("VERBATIM TRANSCRIPT CAPTURED\nartifact_ref=%s\nsha256=%s\nbytes=%d\n\nThis is an artifact ID, not a Todo ID. Use artifact_ref exactly as issued only where an artifact reference is requested. Do not reconstruct or copy a filesystem path.", ref.ID, ref.SHA256, ref.Bytes)
}

func sealVerbatimTaskTranscript(transcript *taskTranscript) (*ArtifactRef, error) {
	if transcript == nil {
		return nil, fmt.Errorf("verbatim task transcript was not initialized")
	}
	transcript.mu.Lock()
	sealed := transcript.sealed
	transcript.mu.Unlock()
	if sealed != nil {
		return new(*sealed), nil
	}
	ref, err := transcript.Manifest()
	if err != nil {
		return nil, err
	}
	// A terminal result may only publish a manifest after its writer is closed.
	// This makes the path/hash/bytes stable across the done event and a process
	// restart; callers can no longer observe a "done" task whose transcript is
	// still appendable.
	if err := transcript.Close(); err != nil {
		return nil, fmt.Errorf("seal task transcript: %w", err)
	}
	transcript.mu.Lock()
	transcript.sealed = new(*ref)
	transcript.mu.Unlock()
	return ref, nil
}

func attachVerbatimTaskResult(ref *ArtifactRef, transcript *taskTranscript, result *TaskResult) error {
	if ref == nil || transcript == nil || result == nil {
		return nil
	}
	result.RawOutputRef = ref
	if result.Outputs == nil {
		result.Outputs = make(map[string]StructuredOutputValue)
	}
	copyRef := *ref
	result.Outputs[rawTranscriptOutputName] = StructuredOutputValue{
		Kind: ExecutionOutputArtifact, Schema: taskTranscriptMediaType, Scope: "task", Artifact: &copyRef,
	}
	sec, err := GetSystemSecret()
	if err != nil {
		return fmt.Errorf("failed to obtain system secret for transcript signing: %w", err)
	}
	ev := EvidenceRef{
		TaskID:      transcript.todoID,
		RunID:       transcript.runID,
		Type:        "task_transcript",
		Description: "Complete runner-captured tool transcript",
		Value:       ref.ID,
	}
	for _, existing := range result.Evidence {
		if existing.Type == ev.Type && existing.Value == ev.Value && existing.TaskID == ev.TaskID && existing.RunID == ev.RunID && VerifyEvidenceSignature(existing, sec, ev.TaskID, ev.RunID) {
			return nil
		}
	}
	result.Evidence = append(result.Evidence, SignEvidence(ev, sec))
	return nil
}

// finalizeVerbatimTaskResult associates runner-owned evidence with the typed
// result and returns the only text safe to pass back into coordinator context.
// Persisted execution uses the occurrence transaction, which passes this
// helper a deep-cloned canonical candidate.
func finalizeVerbatimTaskResult(transcript *taskTranscript, result *TaskResult) (string, error) {
	ref, err := sealVerbatimTaskTranscript(transcript)
	if err != nil {
		return "", err
	}
	if err := attachVerbatimTaskResult(ref, transcript, result); err != nil {
		return "", err
	}
	return formatVerbatimTranscriptManifest(ref), nil
}
