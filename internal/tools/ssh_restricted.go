//go:build linux || darwin
// +build linux darwin

package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/audit"
	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/utils"
)

type restrictedSSHArgs struct {
	TargetID    string
	OperationID string
	Params      map[string]any
}

var forbiddenRestrictedSSHKeys = map[string]bool{
	"host":             true,
	"user":             true,
	"port":             true,
	"command":          true,
	"identity_file":    true,
	"proxy_jump":       true,
	"proxy_command":    true,
	"connection_reuse": true,
	"control_path":     true,
	"interactive":      true,
	"password":         true,
	"ssh_config":       true,
}

var hostKeyMismatchPattern = regexp.MustCompile(`(?i)(REMOTE HOST IDENTIFICATION HAS CHANGED|Host key verification failed|Offending .* key|No .* host key is known)`)

var strippedSSHEnvPrefixes = []string{
	"SSH_AUTH_SOCK=",
	"SSH_AGENT_PID=",
	"SSH_ASKPASS=",
	"SSH_ASKPASS_REQUIRE=",
	"DISPLAY=",
	"SSHPASS=",
	"SSH_CONNECTION=",
	"SSH_CLIENT=",
	"SSH_TTY=",
}

func newRestrictedSshTool(command sshCommandFactory, rt *sshpolicy.Runtime, networkBlock bool) fantasy.AgentTool {
	return &coreTool{
		workspaceScope: workspaceReadWriteUnsupportedScope(),
		info: fantasy.ToolInfo{
			Name:        "ssh",
			Description: "Execute an approved structured operation on an authorized target via restricted SSH. Only target_id, operation_id, and schema-validated params are accepted.",
			Parameters: map[string]any{
				"target_id": map[string]any{
					"type":        "string",
					"description": "Logical target identifier from the operator-managed SSH inventory.",
				},
				"operation_id": map[string]any{
					"type":        "string",
					"description": "Approved structured operation identifier defined in the SSH inventory.",
				},
				"params": map[string]any{
					"type":        "object",
					"description": "Structured parameters matching the operation's params_schema.",
				},
			},
			Required: []string{"target_id", "operation_id"},
		},
		handler: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if networkBlock {
				ctx = context.WithValue(ctx, AgentNetworkBlockKey, true)
			}
			return executeRestrictedSSH(ctx, call, command, rt)
		},
	}
}

func decodeStrictRestrictedSSHArgs(raw string) (restrictedSSHArgs, sshpolicy.DenialCategory, error) {
	var args restrictedSSHArgs
	if strings.TrimSpace(raw) == "" {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("restricted ssh arguments are required")
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("invalid JSON arguments: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("arguments must be a JSON object")
	}

	seen := make(map[string]bool)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("invalid JSON key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("JSON object key must be a string")
		}
		if seen[key] {
			return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("duplicate argument key %q", key)
		}
		seen[key] = true

		if forbiddenRestrictedSSHKeys[key] {
			return args, sshpolicy.DenialNoDowngrade, fmt.Errorf("override argument %q is forbidden in restricted SSH mode", key)
		}
		switch key {
		case "target_id":
			var v string
			if err := dec.Decode(&v); err != nil {
				return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("target_id must be a string")
			}
			args.TargetID = v
		case "operation_id":
			var v string
			if err := dec.Decode(&v); err != nil {
				return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("operation_id must be a string")
			}
			args.OperationID = v
		case "params":
			var rawVal json.RawMessage
			if err := dec.Decode(&rawVal); err != nil {
				return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("params must be a JSON object")
			}
			trimmed := bytes.TrimSpace(rawVal)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				args.Params = map[string]any{}
				continue
			}
			if trimmed[0] != '{' {
				return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("params must be a JSON object")
			}
			var m map[string]any
			if err := json.Unmarshal(trimmed, &m); err != nil {
				return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("params must be a valid JSON object: %w", err)
			}
			args.Params = m
		default:
			return args, sshpolicy.DenialUnknownField, fmt.Errorf("unknown argument %q is rejected in restricted SSH mode", key)
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("unterminated JSON object: %w", err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("expected closing '}' in JSON arguments")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("unexpected trailing data after JSON object")
	}

	if args.TargetID == "" {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("target_id is required")
	}
	if args.OperationID == "" {
		return args, sshpolicy.DenialInvalidArguments, fmt.Errorf("operation_id is required")
	}
	if err := validateRestrictedID("target_id", args.TargetID); err != nil {
		return args, sshpolicy.DenialOptionLikeInput, err
	}
	if err := validateRestrictedID("operation_id", args.OperationID); err != nil {
		return args, sshpolicy.DenialOptionLikeInput, err
	}
	if args.Params == nil {
		args.Params = map[string]any{}
	}
	return args, "", nil
}

func validateRestrictedID(field, val string) error {
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s must not start with '-'", field)
	}
	if strings.ContainsAny(val, " \t\r\n@") {
		return fmt.Errorf("%s must not contain whitespace or '@'", field)
	}
	return nil
}

func buildHardenedSSHArgs(target sshpolicy.TargetSpec, op sshpolicy.OperationSpec, credPath, knownHostsPath string, timeout time.Duration) []string {
	connectTimeout := max(5, int(timeout.Seconds()/4))
	return []string{
		"-F", "/dev/null",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + knownHostsPath,
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "CanonicalizeHostname=no",
		"-o", "IdentitiesOnly=yes",
		"-o", "PreferredAuthentications=publickey",
		"-o", "PasswordAuthentication=no",
		"-o", "KbdInteractiveAuthentication=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "PermitLocalCommand=no",
		"-o", "Tunnel=no",
		"-o", "ProxyJump=none",
		"-o", "ProxyCommand=none",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ControlPersist=no",
		"-o", "CheckHostIP=no",
		"-o", fmt.Sprintf("ConnectTimeout=%d", connectTimeout),
		"-T",
		"-p", strconv.Itoa(target.Port),
		"-l", target.User,
		"-i", credPath,
		"--",
		target.Endpoint,
		op.RemoteEntrypoint,
	}
}

func formatKnownHostsEntries(target sshpolicy.TargetSpec) string {
	var b strings.Builder
	for _, key := range target.HostKeys {
		key = strings.TrimSpace(key)
		hostEntry := fmt.Sprintf("[%s]:%d", target.Endpoint, target.Port)
		if target.Port == 22 {
			fmt.Fprintf(&b, "%s %s\n", target.Endpoint, key)
		}
		fmt.Fprintf(&b, "%s %s\n", hostEntry, key)
	}
	return b.String()
}

func sanitizedRestrictedSSHEnv(homeDir string) []string {
	base := utils.SanitizeSubprocessEnv(os.Environ())
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		skip := strings.HasPrefix(kv, "HOME=")
		if !skip {
			for _, prefix := range strippedSSHEnvPrefixes {
				if strings.HasPrefix(kv, prefix) {
					skip = true
					break
				}
			}
		}
		if !skip {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+homeDir)
	return env
}

func loadInventoryForRuntime(rt *sshpolicy.Runtime, path string) (*sshpolicy.Inventory, string, error) {
	if rt != nil && rt.LoadInventory != nil {
		return rt.LoadInventory(path)
	}
	return sshpolicy.LoadInventoryFile(path)
}

func emitRestrictedSSHDecision(ctx context.Context, rt *sshpolicy.Runtime, rec sshpolicy.DecisionRecord) {
	emitRestrictedSSHDecisionWithAuditor(ctx, GetAuditLogger(ctx), rt, rec)
}

func emitRestrictedSSHDecisionWithAuditor(ctx context.Context, auditor *audit.AuditLogger, rt *sshpolicy.Runtime, rec sshpolicy.DecisionRecord) {
	rec.Error = utils.RedactSecrets(rec.Error)
	if rt != nil {
		rt.Emit(rec)
	}
	// The process default may belong to a different team's workspace.
	if auditor != nil {
		agentName, _ := ctx.Value(AgentNameKey).(string)
		auditor.LogSSHDecision(agentName, audit.SSHDecisionLog{
			Decision:       rec.Decision,
			TaskID:         rec.TaskID,
			Attempt:        rec.Attempt,
			TargetID:       rec.TargetID,
			OperationID:    rec.OperationID,
			PolicyVersion:  rec.PolicyVersion,
			DenialCategory: string(rec.DenialCategory),
			DurationMs:     rec.DurationMs,
			Outcome:        string(rec.Outcome),
			ExitCode:       rec.ExitCode,
			Error:          rec.Error,
		})
	}
}

// ReportRestrictedSSHRefusal records a restricted-SSH refusal that happens
// before an execution context can be bound: the gate may have no runtime yet,
// but the owning coordinator still must leave one decision in its own
// workspace. The caller supplies the coordinator's audit sink explicitly
// because a global default can belong to another loaded team.
func ReportRestrictedSSHRefusal(ctx context.Context, auditor *audit.AuditLogger, rt *sshpolicy.Runtime, rec sshpolicy.DecisionRecord, cat sshpolicy.DenialCategory, msg string) {
	rec.Decision = "deny"
	rec.DenialCategory = cat
	rec.Outcome = sshpolicy.OutcomeNotExecuted
	rec.Error = msg
	emitRestrictedSSHDecisionWithAuditor(ctx, auditor, rt, rec)
}

// reportRestrictedSSHInvalidInput records a call that failed schema validation
// before the restricted handler ran. Without it a malformed call is invisible
// in the task's audit trail even though the tool was bound and refused.
func reportRestrictedSSHInvalidInput(ctx context.Context, msg string) {
	rctx, ok := GetRestrictedSSHContext(ctx)
	if !ok {
		return
	}
	rec := sshpolicy.DecisionRecord{TaskID: rctx.TaskID, Attempt: rctx.Attempt}
	if rctx.Snapshot != nil {
		rec.PolicyVersion = rctx.Snapshot.PolicyVersion
	}
	ReportRestrictedSSHRefusal(ctx, GetAuditLogger(ctx), rctx.Runtime, rec, sshpolicy.DenialInvalidArguments, msg)
}

func denyRestrictedSSH(ctx context.Context, rt *sshpolicy.Runtime, call fantasy.ToolCall, start time.Time, rec sshpolicy.DecisionRecord, cat sshpolicy.DenialCategory, msg string) (fantasy.ToolResponse, error) {
	rec.Decision = "deny"
	rec.DenialCategory = cat
	rec.Outcome = sshpolicy.OutcomeNotExecuted
	rec.DurationMs = time.Since(start).Milliseconds()
	rec.Error = utils.RedactSecrets(msg)
	ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{
		Kind:       "policy_denied",
		ReasonCode: string(cat),
		ToolName:   "ssh",
		ToolCallID: call.ID,
		Executed:   false,
	})
	emitRestrictedSSHDecision(ctx, rt, rec)
	return fantasy.NewTextErrorResponse(fmt.Sprintf("[SSH Denied: %s] %s", cat, rec.Error)), nil
}

func prepareRestrictedSSHDir(target sshpolicy.TargetSpec) (tmpDir, emptyHome, knownHostsPath string, err error) {
	tmpDir, err = os.MkdirTemp("", "hufu-ssh-*")
	if err != nil {
		return "", "", "", fmt.Errorf("failed to create isolated SSH directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err = os.Chmod(tmpDir, 0o700); err != nil {
		return "", "", "", fmt.Errorf("failed to secure isolated SSH directory: %w", err)
	}
	emptyHome = filepath.Join(tmpDir, "home")
	if err = os.Mkdir(emptyHome, 0o700); err != nil {
		return "", "", "", fmt.Errorf("failed to create isolated SSH HOME: %w", err)
	}
	knownHostsPath = filepath.Join(tmpDir, "known_hosts")
	if err = os.WriteFile(knownHostsPath, []byte(formatKnownHostsEntries(target)), 0o600); err != nil {
		return "", "", "", fmt.Errorf("failed to write isolated known_hosts: %w", err)
	}
	cleanup = false
	return tmpDir, emptyHome, knownHostsPath, nil
}

type restrictedSSHOutcome struct {
	rt         *sshpolicy.Runtime
	call       fantasy.ToolCall
	taskID     string
	target     sshpolicy.TargetSpec
	op         sshpolicy.OperationSpec
	paramsHash string
	rec        sshpolicy.DecisionRecord
	env        []string
	stdout     string
	stderr     string
	waitErr    error
	ctxErr     error
}

func classifyRestrictedSSHResult(ctx context.Context, res restrictedSSHOutcome) (response fantasy.ToolResponse, err error) {
	rec := res.rec
	if change, _ := ctx.Value(sshChangeKey{}).(*SSHChange); change != nil {
		defer func() { change.outcome = rec.Outcome }()
	}
	redactedStdout := utils.RedactSecrets(utils.RedactSubprocessOutput(res.stdout, res.env))
	redactedStderr := utils.RedactSecrets(utils.RedactSubprocessOutput(res.stderr, res.env))

	exitCode := 0
	if res.waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(res.waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	rec.ExitCode = exitCode
	if read := boundSSHRead(ctx); read != nil && (res.waitErr != nil || res.ctxErr != nil) {
		// Preserve the trusted process status independently of remote text.
		// The ordinary classifier still owns the policy and audit decision.
		cause := res.waitErr
		if res.ctxErr != nil {
			cause = res.ctxErr
		}
		defer func() {
			if rec.DenialCategory != "" {
				cause = fmt.Errorf("%s: %w", rec.DenialCategory, cause)
			}
			response = read.failure(redactedStdout, redactedStderr, exitCode, cause)
			if response.Content == "" {
				response.Content = cause.Error()
			}
		}()
		redactedStderr = read.trim(redactedStderr, sshReadBytes)
	}

	// Classify host-key verification failure before remote execution. Only
	// read-only operations may claim "not executed": remote entrypoints can
	// print these same patterns after a partial mutation, and an executed
	// mutation misreported as not executed would leave its approval unspent
	// and re-runnable. Mutating failures therefore fall through to the
	// unknown-outcome latch or the reserved-approval path below.
	if exitCode != 0 && res.op.Mode != sshpolicy.OperationModeMutating && hostKeyMismatchPattern.MatchString(redactedStderr) {
		rec.Decision = "deny"
		rec.DenialCategory = sshpolicy.DenialHostKeyMismatch
		rec.Outcome = sshpolicy.OutcomeNotExecuted
		rec.Error = redactedStderr
		ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{
			Kind:       "policy_denied",
			ReasonCode: string(sshpolicy.DenialHostKeyMismatch),
			ToolName:   "ssh",
			ToolCallID: res.call.ID,
			Executed:   false,
		})
		emitRestrictedSSHDecision(ctx, res.rt, rec)
		return fantasy.NewTextErrorResponse(fmt.Sprintf("[SSH Denied: %s]\n\n%s", sshpolicy.DenialHostKeyMismatch, redactedStderr)), nil
	}

	// OpenSSH exits 255 for its own client-side failures. A refusal that names
	// an auth or connectivity failure therefore never reached the entrypoint
	// for a read-only operation. A remote entrypoint can print the same text and
	// exit 255, so a mutating operation stays ambiguous: latch the unknown
	// outcome instead of claiming the mutation never ran.
	preExecutionRefusal := exitCode == 255 &&
		(strings.Contains(redactedStderr, "Permission denied") ||
			strings.Contains(redactedStderr, "Connection refused") ||
			strings.Contains(redactedStderr, "No route to host"))
	if res.ctxErr == nil && preExecutionRefusal {
		rec.Error = redactedStderr
		if res.op.Mode != sshpolicy.OperationModeMutating {
			rec.Outcome = sshpolicy.OutcomeNotExecuted
			emitRestrictedSSHDecision(ctx, res.rt, rec)
			return fantasy.NewTextErrorResponse(fmt.Sprintf("[SSH Not Executed] %s", redactedStderr)), nil
		}
		rec.Outcome = sshpolicy.OutcomeUnknown
		rec.DenialCategory = sshpolicy.DenialMutationOutcomeUnk
		res.rt.MarkMutationOutcomeUnknown(res.taskID, res.target.TargetID, res.op.OperationID, res.paramsHash)
		rec.Error = fmt.Sprintf("ssh refused before the remote entrypoint; mutating outcome is ambiguous: %s", redactedStderr)
		ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{
			Kind:       string(sshpolicy.OutcomeUnknown),
			ReasonCode: string(rec.DenialCategory),
			ToolName:   "ssh",
			ToolCallID: res.call.ID,
			Executed:   true,
		})
		emitRestrictedSSHDecision(ctx, res.rt, rec)
		return fantasy.NewTextErrorResponse(fmt.Sprintf("[SSH Outcome Unknown] %s", rec.Error)), nil
	}

	// Detect timeout, cancellation, or mid-flight transport disconnect (exit 255
	// without an explicit client-side refusal).
	isTransportDisconnect := exitCode == 255 && !preExecutionRefusal
	if res.ctxErr != nil || (res.waitErr != nil && exitCode == -1) || isTransportDisconnect {
		rec.Outcome = sshpolicy.OutcomeUnknown
		if res.op.Mode == sshpolicy.OperationModeMutating {
			res.rt.MarkMutationOutcomeUnknown(res.taskID, res.target.TargetID, res.op.OperationID, res.paramsHash)
			rec.DenialCategory = sshpolicy.DenialMutationOutcomeUnk
		}
		if res.ctxErr != nil {
			rec.Error = fmt.Sprintf("ssh execution %s: %v", sshpolicy.OutcomeUnknown, res.ctxErr)
		} else {
			rec.Error = fmt.Sprintf("ssh transport disconnected with unknown outcome: %s", redactedStderr)
		}
		ReportToolExecutionDisposition(ctx, ToolExecutionDisposition{
			Kind:       string(sshpolicy.OutcomeUnknown),
			ReasonCode: string(rec.DenialCategory),
			ToolName:   "ssh",
			ToolCallID: res.call.ID,
			Executed:   true,
		})
		emitRestrictedSSHDecision(ctx, res.rt, rec)
		return fantasy.NewTextErrorResponse(fmt.Sprintf("[SSH Outcome Unknown] %s", rec.Error)), nil
	}

	if res.waitErr != nil {
		rec.Outcome = sshpolicy.OutcomeExecutedFailed
		rec.Error = redactedStderr
		emitRestrictedSSHDecision(ctx, res.rt, rec)
		response := buildBashResponse(redactedStdout, redactedStderr, exitCode)
		response.IsError = true
		return response, nil
	}

	rec.Outcome = sshpolicy.OutcomeExecutedSuccess
	emitRestrictedSSHDecision(ctx, res.rt, rec)
	if read := boundSSHRead(ctx); read != nil {
		return read.finish(redactedStdout, redactedStderr), nil
	}
	return buildBashResponse(redactedStdout, redactedStderr, 0), nil
}

func executeRestrictedSSH(ctx context.Context, call fantasy.ToolCall, command sshCommandFactory, toolRuntime *sshpolicy.Runtime) (fantasy.ToolResponse, error) {
	start := time.Now()
	rctx, hasCtx := GetRestrictedSSHContext(ctx)
	rt := toolRuntime
	if rctx.Runtime != nil {
		rt = rctx.Runtime
	}
	taskID := rctx.TaskID
	if taskID == "" {
		taskID, _ = ctx.Value(TaskIDKey).(string)
	}
	rec := sshpolicy.DecisionRecord{
		TaskID:  taskID,
		Attempt: rctx.Attempt,
	}
	if rctx.Snapshot != nil {
		rec.PolicyVersion = rctx.Snapshot.PolicyVersion
	}

	if fm, ok := ctx.Value(AgentForceMCPKey).(bool); ok && fm {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialForceMCPBlocked, "ssh tool is blocked by --force-mcp")
	}
	if blocked, ok := ctx.Value(AgentNetworkBlockKey).(bool); ok && blocked {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialNetworkBlocked, "ssh tool is blocked by --no-net")
	}
	if rt == nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialNoDowngrade, "restricted SSH runtime is not configured; refusing to fall back to legacy SSH")
	}

	args, cat, err := decodeStrictRestrictedSSHArgs(call.Input)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, cat, err.Error())
	}
	rec.TargetID = args.TargetID
	rec.OperationID = args.OperationID

	snap := rctx.Snapshot
	if !hasCtx || snap == nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialTargetNotAllowed, "no immutable task policy snapshot is bound for restricted SSH")
	}
	rec.PolicyVersion = snap.PolicyVersion

	invPath := cmp.Or(snap.InventoryPath, rt.OperatorPolicy.InventoryPath, rt.TeamPolicy.InventoryPath)
	currentInv, digest, err := loadInventoryForRuntime(rt, invPath)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialPolicyDrift, fmt.Sprintf("failed to reload SSH inventory: %v", err))
	}

	if driftCat, driftErr := sshpolicy.CheckRevocationAndDrift(snap, currentInv, args.TargetID, args.OperationID); driftErr != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, driftCat, driftErr.Error())
	}

	target, ok := snap.Targets[args.TargetID]
	if !ok {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialTargetNotAllowed, fmt.Sprintf("target %q is not authorized in task snapshot", args.TargetID))
	}
	op, ok := snap.Operations[args.OperationID]
	if !ok || !snap.TargetOperations[args.TargetID][args.OperationID] {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialOperationNotAllowed, fmt.Sprintf("operation %q is not authorized on target %q", args.OperationID, args.TargetID))
	}

	if err := boundSSHRead(ctx).validate(call.Input, op); err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialOperationNotAllowed, err.Error())
	}
	canonicalParams, paramsHash, err := sshpolicy.ValidateOperationParams(op, args.Params)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialParamsSchemaViolation, err.Error())
	}

	if op.Mode == sshpolicy.OperationModeMutating && rt.IsMutationOutcomeUnknown(taskID, target.TargetID, op.OperationID, paramsHash) {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialMutationOutcomeUnk, "previous mutating execution ended with unknown outcome; automatic retry is forbidden until reconciled")
	}

	change, _ := ctx.Value(sshChangeKey{}).(*SSHChange)
	approvals, err := change.approvalStore(rt, snap, op, call.Input, digest)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialPolicyDrift, err.Error())
	}

	// Reserve the approval atomically before preparing or launching anything. A
	// model may issue the same approved call twice from concurrent workers; only
	// the reservation winner may proceed toward the remote process. Failures
	// before launch hand the reservation back because no remote side effect can
	// have happened; once the process starts the reservation is spent.
	var reserved sshpolicy.MutationApproval
	var reservationToken string
	var holdReservation bool
	if op.Mode == sshpolicy.OperationModeMutating {
		var apCat sshpolicy.DenialCategory
		reserved, reservationToken, apCat, err = approvals.Reserve(taskID, target.TargetID, op.OperationID, paramsHash, rt.EffectiveNow(), sshpolicy.RevokedApprovalIDs(currentInv))
		if err != nil {
			return denyRestrictedSSH(ctx, rt, call, start, rec, apCat, err.Error())
		}
		holdReservation = true
		defer func() {
			if holdReservation && change == nil {
				approvals.Release(reserved.ApprovalID, reservationToken)
			}
		}()
	}

	credPath, err := sshpolicy.ResolveCredentialPath(target.CredentialRef, rt.OperatorPolicy.Credentials)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialCredentialInvalid, err.Error())
	}
	if err := sshpolicy.VerifyCredentialBinding(snap, target.TargetID, credPath); err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialPolicyDrift, err.Error())
	}

	tmpDir, emptyHome, knownHostsPath, err := prepareRestrictedSSHDir(target)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialCredentialInvalid, err.Error())
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	timeout := restrictedSSHTimeout(op)
	payloadObj := struct {
		TargetID    string          `json:"target_id"`
		OperationID string          `json:"operation_id"`
		Params      json.RawMessage `json:"params"`
	}{
		TargetID:    target.TargetID,
		OperationID: op.OperationID,
		Params:      canonicalParams,
	}
	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialInvalidArguments, fmt.Sprintf("failed to encode structured operation payload: %v", err))
	}

	sshArgsList := buildHardenedSSHArgs(target, op, credPath, knownHostsPath, timeout)
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := checkSSHPreflight(ctx); err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialPolicyRevoked, err.Error())
	}
	if change.expired(rt, reserved) {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialApprovalExpired, "SSH approval expired before dispatch")
	}
	cmd := command(cmdCtx, "ssh", sshArgsList...)
	cmd.Env = sanitizedRestrictedSSHEnv(emptyHome)
	cmd.Stdin = bytes.NewReader(payloadBytes)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialInvalidArguments, "failed to create stdout pipe")
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return denyRestrictedSSH(ctx, rt, call, start, rec, sshpolicy.DenialInvalidArguments, "failed to create stderr pipe")
	}
	if err := cmd.Start(); err != nil {
		rec.Decision = "allow"
		rec.Outcome = sshpolicy.OutcomeNotExecuted
		rec.DurationMs = time.Since(start).Milliseconds()
		rec.Error = utils.RedactSecrets(fmt.Sprintf("failed to start ssh: %v", err))
		emitRestrictedSSHDecision(ctx, rt, rec)
		return fantasy.NewTextErrorResponse(rec.Error), nil
	}
	holdReservation = false

	var wg sync.WaitGroup
	read := boundSSHRead(ctx)
	var stdout, stderr string
	var stdoutCut, stderrCut bool
	bounded := read != nil || change != nil
	wg.Add(2)
	go func() {
		defer wg.Done()
		stdout, stdoutCut = captureSSHStream(stdoutPipe, bounded)
	}()
	go func() {
		defer wg.Done()
		stderr, stderrCut = captureSSHStream(stderrPipe, bounded)
	}()

	// waitAndDrain avoids the truncation race documented in bash_exec.go:
	// cmd.Wait closes the read ends before the copiers necessarily reached EOF.
	waitErr := waitAndDrain(cmd, &wg)
	if read != nil {
		read.truncated = stdoutCut || stderrCut
	}

	rec.Decision = "allow"
	rec.DurationMs = time.Since(start).Milliseconds()

	return classifyRestrictedSSHResult(ctx, restrictedSSHOutcome{
		rt:         rt,
		call:       call,
		taskID:     taskID,
		target:     target,
		op:         op,
		paramsHash: paramsHash,
		rec:        rec,
		env:        cmd.Env,
		stdout:     stdout,
		stderr:     stderr,
		waitErr:    waitErr,
		ctxErr:     cmdCtx.Err(),
	})
}

func restrictedSSHTimeout(op sshpolicy.OperationSpec) time.Duration {
	if op.TimeoutSeconds <= 0 {
		return defaultSSHTimeout
	}
	return min(time.Duration(op.TimeoutSeconds)*time.Second, maxBashTimeout)
}
