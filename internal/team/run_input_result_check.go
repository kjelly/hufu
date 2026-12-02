package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
)

// runInputResultCheck binds a worker's disposition of every input item to a
// prior producer task and to the local checkout independently verified.
type runInputResultCheck struct {
	Property         string   `json:"property" yaml:"property"`
	Equals           string   `json:"equals" yaml:"equals"`
	Items            string   `json:"items" yaml:"items"`
	Head             string   `json:"head" yaml:"head"`
	Producer         string   `json:"producer" yaml:"producer"`
	Verifier         string   `json:"verifier" yaml:"verifier"`
	Results          string   `json:"results" yaml:"results"`
	VerifyCommand    string   `json:"verify_command" yaml:"verify-command"`
	InspectCommand   string   `json:"inspect_command" yaml:"inspect-command"`
	AcceptedStatuses []string `json:"accepted_statuses" yaml:"accepted-statuses"`
	ChangedStatuses  []string `json:"changed_statuses" yaml:"changed-statuses"`
}

func validateRunInputResultCheck(definition RunInputDefinition) error {
	if definition.Resolver == nil || definition.Resolver.ResultCheck == nil {
		return nil
	}
	check := definition.Resolver.ResultCheck
	properties := definition.Schema.Properties
	if properties[check.Property].Type != "string" || check.Equals == "" ||
		properties[check.Head].Type != "string" || properties[check.Items].Type != "array" {
		return fmt.Errorf("result-check requires a selector, a checkout head and an item array from the input schema")
	}
	if check.Producer == "" || check.Verifier == "" || check.Producer == check.Verifier ||
		check.Results == "" || len(check.AcceptedStatuses) == 0 || check.VerifyCommand == "" {
		return fmt.Errorf("result-check requires distinct workers, a result array, accepted statuses and a fixed verification command")
	}
	for _, status := range check.ChangedStatuses {
		if !slices.Contains(check.AcceptedStatuses, status) {
			return fmt.Errorf("result-check changed status %q must be an accepted status", status)
		}
	}
	return nil
}

type runInputCheckBinding struct {
	Rule runInputResultCheck
	Head string
	IDs  map[string]bool
}

func (c *Coordinator) activeRunInputChecks() ([]runInputCheckBinding, *RunInputSnapshot, error) {
	if c.session == nil || len(c.session.RunInputDefinitions) == 0 {
		return nil, nil, nil
	}
	snapshot := c.RunInputSnapshot()
	if snapshot == nil {
		return nil, nil, nil
	}
	var checks []runInputCheckBinding
	for _, definition := range c.session.RunInputDefinitions {
		if definition.Resolver == nil || definition.Resolver.ResultCheck == nil {
			continue
		}
		for _, input := range snapshot.Inputs {
			if input.Name != definition.Name {
				continue
			}
			check, err := readRunInputCheck(*definition.Resolver.ResultCheck, input)
			if err != nil {
				return nil, nil, err
			}
			if check != nil {
				checks = append(checks, *check)
			}
		}
	}
	return checks, snapshot, nil
}

// The coordinator needs the target and number of items. Give item text only
// to explicitly authorized workers in a historical evidence section.
func (c *Coordinator) coordinatorRunInputValue(input ResolvedRunInput) json.RawMessage {
	for _, definition := range c.session.RunInputDefinitions {
		if definition.Name != input.Name || definition.Resolver == nil || definition.Resolver.ResultCheck == nil {
			continue
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(input.CanonicalValue, &object) != nil {
			return nil
		}
		field := definition.Resolver.ResultCheck.Items
		var items []json.RawMessage
		if json.Unmarshal(object[field], &items) == nil {
			object[field], _ = json.Marshal(len(items))
		}
		projected, _ := json.Marshal(object)
		return projected
	}
	return input.CanonicalValue
}

func readRunInputCheck(rule runInputResultCheck, input ResolvedRunInput) (*runInputCheckBinding, error) {
	var object map[string]json.RawMessage
	var selector string
	if err := json.Unmarshal(input.CanonicalValue, &object); err != nil {
		return nil, err
	}
	if json.Unmarshal(object[rule.Property], &selector) != nil || selector != rule.Equals {
		return nil, nil
	}
	var items []struct{ ID string }
	binding := runInputCheckBinding{Rule: rule, IDs: make(map[string]bool)}
	if input.Source != RunInputSourceResolver || json.Unmarshal(object[rule.Head], &binding.Head) != nil ||
		binding.Head == "" || json.Unmarshal(object[rule.Items], &items) != nil || items == nil {
		return nil, fmt.Errorf("input %s requires resolver-owned checkout and item evidence", input.Name)
	}
	for _, item := range items {
		if item.ID == "" || binding.IDs[item.ID] {
			return nil, fmt.Errorf("input %s contains an invalid or repeated item identity", input.Name)
		}
		binding.IDs[item.ID] = true
	}
	return &binding, nil
}

func (c *Coordinator) checkRunInputCheckout(ctx context.Context) error {
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil {
		return err
	}
	for _, check := range checks {
		if err := requireUniqueRunInputWorkerOccurrences(check, snapshot, c.taskTracker.TodoList().Items()); err != nil {
			return err
		}
		if err := c.requireRunInputHead(ctx, check.Head); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) validateDirectRunInput() error {
	checks, _, err := c.activeRunInputChecks()
	if err == nil && len(checks) > 0 {
		return fmt.Errorf("the frozen input requires the team workflow; invoke the team without selecting a worker")
	}
	return err
}

func (c *Coordinator) requireRunInputHead(ctx context.Context, head string) error {
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	if err := requireGitCheckoutRoot(ctx, c.projectDir); err != nil {
		return err
	}
	return requireWorkingTreeHead(ctx, c.projectDir, head)
}

func requireWorkingTreeHead(ctx context.Context, project, head string) error {
	actual, err := checkoutGitOutput(ctx, project, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	return requireExpectedHead(strings.TrimSpace(actual), head)
}

func requireExpectedHead(actual, expected string) error {
	if expected == "" || actual != expected {
		return fmt.Errorf("project checkout no longer matches input head %s", expected)
	}
	return nil
}

type runInputCheckoutKey struct{}
type runInputCheckout struct {
	dir              string
	workspace        string
	team             string
	head             string
	fingerprint      string
	initial          string
	tracked          map[string]WorkspaceFileState
	untracked        map[string]WorkspaceFileState
	writeProtection  checkoutWriteProtection
	addedPaths       []string
	evidence         string
	hasVisibleChange bool
	producer         bool
	rule             runInputResultCheck
}

func validateRunInputTaskForm(task TaskDef) error {
	if task.Action != nil || task.CatalogAction != nil || task.CatalogInvocation != nil || len(task.Execution.Steps) != 0 ||
		len(task.Execution.ToolSequence) != 0 || task.Sidecar || task.FanOut != nil || len(task.ModelTopology) > 1 || len(task.ExecutionTopology) > 1 {
		return fmt.Errorf("the frozen input requires one checkout-bound worker with ordinary tools")
	}
	return nil
}

func (c *Coordinator) validateRunInputDispatchForms(tasks []TaskDef) error {
	checks, _, err := c.activeRunInputChecks()
	if err != nil || len(checks) == 0 {
		return err
	}
	for _, task := range tasks {
		if err := validateRunInputTaskForm(task); err != nil {
			return c.rejectDelegationPolicy(err.Error())
		}
		if task.SideEffect != "" || task.Recovery != "" || task.ReconcileTool != "" {
			return c.rejectDelegationPolicy("the frozen input uses configured worker recovery; omit task recovery fields")
		}
	}
	return nil
}

func (c *Coordinator) validateRunInputTaskExecution(task TaskDef, leaf bool) error {
	checks, _, err := c.activeRunInputChecks()
	if err != nil || len(checks) == 0 {
		return err
	}
	if err := validateRunInputTaskForm(task); err != nil {
		return err
	}
	if leaf {
		return fmt.Errorf("the frozen input cannot run a separate worker execution")
	}
	worker := strings.ToLower(strings.TrimSpace(task.Agent))
	for _, check := range checks {
		if len(check.IDs) == 0 || (worker != check.Rule.Producer && worker != check.Rule.Verifier) ||
			!check.Rule.matchesVerification(normalizedVerificationSpecForCache(task.VerifySpec, task.Verify, task.VerifyMode)) {
			return fmt.Errorf("the frozen input requires a configured worker and checkout check")
		}
	}
	def := c.session.Agents[worker]
	if def == nil {
		return fmt.Errorf("the frozen input worker definition is unavailable")
	}
	effect, recovery, reconcile := resolveTaskRecovery(def, TaskDef{})
	actualEffect, actualRecovery, actualReconcile := resolveTaskRecovery(def, task)
	if effect != actualEffect || recovery != actualRecovery || reconcile != "" || actualReconcile != "" || recovery == RecoveryReconcile {
		return fmt.Errorf("the frozen input requires the configured non-reconciling worker recovery")
	}
	return nil
}

func (c *Coordinator) validateRunInputDispatch(tasks []TaskDef, items []*TodoItem) error {
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil {
		return err
	}
	if len(checks) != 0 {
		if err := c.validateRunInputDispatchForms(tasks); err != nil {
			return err
		}
	}
	for _, check := range checks {
		writers, verifiers := 0, 0
		for _, task := range tasks {
			worker := strings.TrimSpace(task.Agent)
			switch {
			case strings.EqualFold(worker, check.Rule.Producer):
				if len(check.IDs) == 0 {
					return c.rejectDelegationPolicy("the frozen input has no items to repair")
				}
				if !check.Rule.matchesVerification(normalizedVerificationSpecForCache(task.VerifySpec, task.Verify, task.VerifyMode)) {
					return c.rejectDelegationPolicy("the input writer requires the configured checkout check")
				}
				writers++
			case strings.EqualFold(worker, check.Rule.Verifier) && len(check.IDs) != 0:
				if err := c.validateRunInputVerifierDispatch(task, check.Rule, snapshot, items); err != nil {
					return err
				}
				verifiers++
			default:
				return c.rejectDelegationPolicy("only the configured writer and verifier may work on the frozen input")
			}
		}
		if writers > 1 || (writers == 1 && countRunInputWorkerOccurrences(items, check.Rule.Producer, snapshot.ID) != 0) {
			return c.rejectDelegationPolicy("the frozen input permits one writer task; continue the original task")
		}
		if verifiers > 1 || (verifiers == 1 && countRunInputWorkerOccurrences(items, check.Rule.Verifier, snapshot.ID) != 0) {
			return c.rejectDelegationPolicy("the frozen input permits one verifier task; continue the original task")
		}
	}
	return nil
}

func countRunInputWorkerOccurrences(items []*TodoItem, worker, snapshotID string) int {
	count := 0
	for _, item := range items {
		if isPersistedModelWorkerTask(item) && strings.EqualFold(item.Agent, worker) && item.RunInputSnapshotID == snapshotID {
			count++
		}
	}
	return count
}

func requireUniqueRunInputWorkerOccurrences(check runInputCheckBinding, snapshot *RunInputSnapshot, items []*TodoItem) error {
	if countRunInputWorkerOccurrences(items, check.Rule.Producer, snapshot.ID) > 1 ||
		countRunInputWorkerOccurrences(items, check.Rule.Verifier, snapshot.ID) > 1 {
		return fmt.Errorf("frozen input has ambiguous writer or verifier task history")
	}
	return nil
}

func (c *Coordinator) validateRunInputVerifierDispatch(task TaskDef, rule runInputResultCheck, snapshot *RunInputSnapshot, items []*TodoItem) error {
	if !rule.matchesVerification(normalizedVerificationSpecForCache(task.VerifySpec, task.Verify, task.VerifyMode)) {
		return c.rejectDelegationPolicy("the input verifier requires the configured checkout check")
	}
	if !slices.ContainsFunc(items, func(item *TodoItem) bool {
		return isPersistedModelWorkerTask(item) && item.Agent == rule.Producer && item.Status == TaskDone &&
			item.RunInputSnapshotID == snapshot.ID && item.RunInputSnapshotHash == snapshot.SnapshotHash &&
			slices.Contains(task.EvidenceFrom, item.ID)
	}) {
		return c.rejectDelegationPolicy("the input verifier must cite the completed writer task")
	}
	return nil
}

func (c *Coordinator) runInputWorkerRequiresEvidence(worker string) bool {
	checks, _, err := c.activeRunInputChecks()
	return err != nil || slices.ContainsFunc(checks, func(check runInputCheckBinding) bool {
		return len(check.IDs) != 0 && (strings.EqualFold(worker, check.Rule.Producer) || strings.EqualFold(worker, check.Rule.Verifier))
	})
}

func (c *Coordinator) bindRunInputTaskCheckout(ctx context.Context, worker string) (context.Context, error) {
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil {
		return ctx, err
	}
	items := c.taskTracker.TodoList().Items()
	for _, check := range checks {
		if err := requireUniqueRunInputWorkerOccurrences(check, snapshot, items); err != nil {
			return ctx, err
		}
		if err := c.requireRunInputHead(ctx, check.Head); err != nil {
			return ctx, err
		}
		binding := runInputCheckout{dir: c.projectDir, workspace: c.session.Workspace, team: c.session.Config.Name, head: check.Head, rule: check.Rule}
		switch worker {
		case check.Rule.Producer:
			binding.producer = true
			initial, err := observeProjectCheckout(ctx, binding.dir, binding.workspace, binding.team)
			if err != nil {
				return ctx, err
			}
			if err := requireExpectedHead(initial.head, binding.head); err != nil {
				return ctx, err
			}
			if err := initial.requireCleanTracked(ctx, binding.dir); err != nil {
				return ctx, err
			}
			binding.initial, binding.tracked, binding.untracked = initial.fingerprint, initial.tracked, initial.untracked
			if err := binding.bindWriteProtection(ctx, initial.gitControls); err != nil {
				return ctx, err
			}
			ctx = context.WithValue(ctx, runInputCheckoutKey{}, binding)
		case check.Rule.Verifier:
			origins, err := c.recoveredTaskOutputOrigins(ctx, items)
			if err != nil {
				return ctx, err
			}
			_, writer := currentRunInputResult(items, check.Rule.Producer, c.executionRunID, snapshot, origins)
			if writer == nil || writer.InputCheckoutFingerprint == "" || !check.Rule.verifiedCheckout(writer) {
				return ctx, fmt.Errorf("input verifier has no verified writer checkout")
			}
			binding.fingerprint = writer.InputCheckoutFingerprint
			binding.addedPaths = slices.Clone(writer.InputCheckoutAddedPaths)
			if err := binding.loadVerifierEvidence(ctx); err != nil {
				return ctx, err
			}
			ctx = context.WithValue(ctx, runInputCheckoutKey{}, binding)
		}
	}
	return ctx, nil
}

func (b runInputCheckout) requireUnchanged(ctx context.Context) error {
	fingerprint, err := checkedProjectFingerprint(ctx, b.dir, b.workspace, b.team)
	if err != nil {
		return err
	}
	if fingerprint != b.fingerprint {
		return fmt.Errorf("project checkout changed after the recorded repair observation")
	}
	return nil
}

func captureRunInputWriterCheckout(ctx context.Context) (context.Context, error) {
	binding, ok := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if !ok || !binding.producer {
		return ctx, nil
	}
	observation, err := observeProjectCheckout(ctx, binding.dir, binding.workspace, binding.team)
	if err != nil {
		return ctx, err
	}
	if err := requireExpectedHead(observation.head, binding.head); err != nil {
		return ctx, err
	}
	if err := observation.requireVisibleTrackedChanges(ctx, binding.dir, binding.tracked); err != nil {
		return ctx, err
	}
	binding.addedPaths, err = newUntrackedCheckoutPaths(binding.untracked, observation.untracked)
	if err != nil {
		return ctx, err
	}
	binding.fingerprint = observation.fingerprint
	binding.hasVisibleChange = len(binding.addedPaths) > 0 || observation.patch != ""
	return context.WithValue(ctx, runInputCheckoutKey{}, binding), nil
}

// Restore the original observation for result-only repair. A worktree scanned
// after a restart cannot attest to what the verifier inspected before it.
func (c *Coordinator) restoreRunInputTaskCheckout(ctx context.Context, item *TodoItem) (context.Context, error) {
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil {
		return ctx, err
	}
	if len(checks) != 0 && item == nil {
		return ctx, fmt.Errorf("result repair has no admitted task occurrence")
	}
	for _, check := range checks {
		if err := requireUniqueRunInputWorkerOccurrences(check, snapshot, c.taskTracker.TodoList().Items()); err != nil {
			return ctx, err
		}
		if item.Agent != check.Rule.Verifier && item.Agent != check.Rule.Producer {
			continue
		}
		if err := c.requireRunInputHead(ctx, check.Head); err != nil {
			return ctx, err
		}
		receipt := item.ExecutionReceipt
		if receipt == nil || receipt.TaskID != item.ID || receipt.RunInputSnapshotID != snapshot.ID ||
			receipt.RunInputSnapshotHash != snapshot.SnapshotHash || receipt.InputCheckoutFingerprint == "" {
			return ctx, fmt.Errorf("result repair has no original checkout binding")
		}
		binding := runInputCheckout{dir: c.projectDir, workspace: c.session.Workspace, team: c.session.Config.Name, head: check.Head,
			fingerprint: receipt.InputCheckoutFingerprint, initial: receipt.InputCheckoutInitialFingerprint,
			hasVisibleChange: receipt.InputCheckoutHasVisibleChange,
			addedPaths:       slices.Clone(receipt.InputCheckoutAddedPaths), rule: check.Rule, producer: item.Agent == check.Rule.Producer}
		if binding.producer {
			if err := binding.requireUnchanged(ctx); err != nil {
				return ctx, err
			}
		} else {
			if err := binding.loadVerifierEvidence(ctx); err != nil {
				return ctx, err
			}
			if binding.evidenceDigest() != receipt.InputCheckoutEvidenceDigest {
				return ctx, fmt.Errorf("result repair does not match the verifier's original candidate evidence")
			}
		}
		return context.WithValue(ctx, runInputCheckoutKey{}, binding), nil
	}
	return ctx, nil
}

func runInputCandidateEvidence(ctx context.Context) []ContextItem {
	binding, _ := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if binding.evidence == "" {
		return nil
	}
	return []ContextItem{{
		ID: "run_input_candidate_evidence", Kind: "run_input_evidence", Source: "runtime",
		Content:  binding.evidence,
		Priority: PriorityHardConstraints, Required: true, Authority: ContextAuthorityHistorical,
	}}
}

func (b runInputCheckout) evidenceDigest() string {
	if b.evidence == "" {
		return ""
	}
	return sha256HexBytes([]byte(b.evidence))
}

func bindRunInputToolScope(ctx context.Context) (context.Context, error) {
	binding, ok := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if !ok {
		return ctx, nil
	}
	root, err := resolveSnapshotRoot(binding.dir)
	if err != nil {
		return ctx, err
	}
	project := []string{root + string(filepath.Separator)}
	scope, _ := ctx.Value(tools.AgentTaskPathScopeKey).(tools.AgentTaskPathScope)
	if !scope.ReadBounded {
		scope.ReadBounded, scope.ReadPaths = true, project
	} else if _, err := tools.IntersectReadPathScopes(project, scope.ReadPaths); err != nil {
		return ctx, err
	}
	if binding.producer && !scope.WriteBounded {
		scope.WriteBounded, scope.WritePaths = true, project
	} else if scope.WriteBounded {
		if _, err := tools.IntersectPathScopeCeilings(scope.WritePaths, project); err != nil {
			return ctx, err
		}
	}
	scope.Digest = sha256HexBytes(fmt.Appendf(nil, "%q %q %t", scope.Digest, binding.dir, scope.WriteBounded))
	ctx = context.WithValue(ctx, tools.AgentTaskPathScopeKey, scope)
	if binding.rule.InspectCommand != "" {
		ctx = context.WithValue(ctx, tools.WorkflowBoundedBashKey, tools.WorkflowBoundedBash{Command: binding.rule.InspectCommand, SkipProjectEnv: true})
	}
	policy, _ := ctx.Value(tools.ArtifactPathPolicyKey).(tools.ArtifactPathPolicy)
	policy.BlockedPaths = append(slices.Clone(policy.BlockedPaths), filepath.Join(binding.dir, ".git"))
	policy.MatchBlockedPathAliases = true
	// Protect runtime files without excluding unrelated project code in a
	// project-local workspace.
	for _, filename := range checkoutControlNames(binding.team) {
		policy.BlockedPaths = append(policy.BlockedPaths, filepath.Join(binding.workspace, filename))
	}
	return context.WithValue(ctx, tools.ArtifactPathPolicyKey, policy), nil
}

func runInputWorkerToolAllowed(ctx context.Context, name, input string) bool {
	binding, bound := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if !bound {
		return true
	}
	switch name {
	case "view", "grep", "glob", "ls", submitResultToolName, "return_result", "submit_plan":
		return true
	case "write", "edit", "multiedit":
		return binding.producer && binding.admitsCandidateWrite(ctx, input)
	case "bash":
		var args struct {
			Command string `json:"command"`
			WorkDir string `json:"working_directory"`
		}
		return binding.rule.InspectCommand != "" && json.Unmarshal([]byte(input), &args) == nil &&
			args.Command == binding.rule.InspectCommand && args.WorkDir == ""
	default:
		return false
	}
}

func (b runInputCheckout) admitsCandidateWrite(ctx context.Context, input string) bool {
	var args struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if json.Unmarshal([]byte(input), &args) != nil {
		return false
	}
	path := args.FilePath
	if path == "" {
		path = args.Path
	}
	resolved, err := tools.ResolveWorkspacePath(path, b.dir, filepath.Base(b.workspace))
	if err != nil {
		return false
	}
	path, err = filepath.Rel(b.dir, resolved)
	if err != nil {
		return false
	}
	if path == "." || !filepath.IsLocal(path) || strings.HasPrefix(path, ":") || isCheckoutGitControlPath(path) {
		return false
	}
	path = filepath.ToSlash(path)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return !b.protectsUntrackedPath(path) && b.writeProtection.permitsPath(ctx, b.dir, filepath.FromSlash(path)) &&
		gitAllowsCandidatePath(ctx, b.dir, path) && requireWorkingTreeHead(ctx, b.dir, b.head) == nil
}

func gitAllowsCandidatePath(ctx context.Context, project, path string) bool {
	// Some filesystems or Git installations normalize names when creating or
	// enumerating them. Check both forms before creating a potentially hidden
	// file, in addition to the path actually requested.
	paths := []string{path, norm.NFC.String(path), norm.NFD.String(path)}
	slices.Sort(paths)
	for _, spelling := range slices.Compact(paths) {
		cmd := exec.CommandContext(ctx, "git", "check-ignore", "--quiet", "--", spelling)
		cmd.Dir = project
		status, exited := errors.AsType[*exec.ExitError](cmd.Run())
		if !exited || status.ExitCode() != 1 {
			return false
		}
	}
	return true
}

func (b runInputCheckout) protectsUntrackedPath(path string) bool {
	if _, exists := b.untracked[path]; exists {
		return true
	}
	// Git represents an untracked nested repository as a directory entry
	// ending in slash and does not enumerate the working files beneath it.
	// Protect the entire opaque subtree from candidate writes.
	for ancestor := filepath.FromSlash(path); ancestor != "."; ancestor = filepath.Dir(ancestor) {
		if _, exists := b.untracked[filepath.ToSlash(ancestor)+"/"]; exists {
			return true
		}
	}
	return false
}

func (rule runInputResultCheck) matchesVerification(spec *VerificationSpec) bool {
	return spec != nil && spec.Type == agent.VerifyCommandExit && spec.Mode == "success" && spec.Command == rule.VerifyCommand
}

func (rule runInputResultCheck) verifiedCheckout(receipt *ExecutionReceipt) bool {
	result := receipt.VerifyResult
	return isVerifySuccess(result) && !result.WeakWarning && !result.Overturned && rule.matchesVerification(result.Spec) &&
		result.ProjectFingerprint != "" && result.ProjectFingerprint == receipt.InputCheckoutFingerprint
}

func validateRunInputVerification(ctx context.Context, workDir string, spec *VerificationSpec) error {
	before, ok := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if !ok {
		return nil
	}
	if !before.rule.matchesVerification(spec) || filepath.Clean(workDir) != filepath.Clean(before.dir) {
		return fmt.Errorf("input result requires the configured check in the project checkout")
	}
	return before.requireUnchanged(ctx)
}

func bindRunInputVerification(ctx context.Context, workDir string, result *VerificationResult) error {
	before, ok := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
	if !ok {
		return nil
	}
	if !isVerifySuccess(result) || result.WeakWarning || result.Overturned {
		return fmt.Errorf("input result requires a successful check in the project checkout")
	}
	if err := validateRunInputVerification(ctx, workDir, result.Spec); err != nil {
		return err
	}
	if err := verifyUntrackedCheckoutPaths(ctx, workDir, before.addedPaths); err != nil {
		return err
	}
	result.ProjectFingerprint = before.fingerprint
	return nil
}

func (c *Coordinator) runInputAcceptance(ctx context.Context) (*AcceptanceResult, error) {
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil || len(checks) == 0 {
		return nil, err
	}
	items := c.taskTracker.TodoList().Items()
	if len(failedTodoItems(items))+len(pendingTodoItems(items)) > 0 {
		return nil, fmt.Errorf("input repair still has unresolved tasks")
	}
	origins, err := c.recoveredTaskOutputOrigins(ctx, items)
	if err != nil {
		return nil, err
	}
	result := &AcceptanceResult{State: AcceptancePassed, Passed: true}
	for _, check := range checks {
		if err := c.requireRunInputHead(ctx, check.Head); err != nil {
			return nil, err
		}
		if len(check.IDs) == 0 {
			continue
		}
		receipt, err := check.validateResults(items, c.executionRunID, snapshot, origins)
		if err != nil {
			return nil, err
		}
		candidate := runInputCheckout{dir: c.projectDir, workspace: c.session.Workspace, team: c.session.Config.Name,
			fingerprint: receipt.VerifyResult.ProjectFingerprint, addedPaths: receipt.InputCheckoutAddedPaths}
		if err := candidate.loadVerifierEvidence(ctx); err != nil {
			return nil, fmt.Errorf("project checkout changed after independent input result verification: %w", err)
		}
		if candidate.evidenceDigest() != receipt.InputCheckoutEvidenceDigest {
			return nil, fmt.Errorf("candidate evidence differs from independent input result verification")
		}
		result.VerificationEvidence = append(result.VerificationEvidence, receipt.VerifyResult)
	}
	return result, nil
}

func (binding runInputCheckBinding) validateResults(items []*TodoItem, runID string, snapshot *RunInputSnapshot, origins map[string]string) (*ExecutionReceipt, error) {
	if err := requireUniqueRunInputWorkerOccurrences(binding, snapshot, items); err != nil {
		return nil, err
	}
	producer, producerReceipt := currentRunInputResult(items, binding.Rule.Producer, runID, snapshot, origins)
	verifier, verifierReceipt := currentRunInputResult(items, binding.Rule.Verifier, runID, snapshot, origins)
	if producerReceipt == nil || verifierReceipt == nil ||
		!slices.Contains(verifier.EvidenceFrom, producer.ID) ||
		verifierReceipt.StartedAt.Before(producerReceipt.FinishedAt) {
		return nil, fmt.Errorf("input result requires %s and subsequent %s citing that exact task", binding.Rule.Producer, binding.Rule.Verifier)
	}
	if !binding.Rule.verifiedCheckout(producerReceipt) || !binding.Rule.verifiedCheckout(verifierReceipt) ||
		verifierReceipt.InputCheckoutEvidenceDigest == "" ||
		producerReceipt.InputCheckoutFingerprint != verifierReceipt.InputCheckoutFingerprint ||
		!slices.Equal(producerReceipt.InputCheckoutAddedPaths, verifierReceipt.InputCheckoutAddedPaths) {
		return nil, fmt.Errorf("input result requires objective checks of the same repair checkout")
	}
	payload := verifier.TypedResult.StructuredPayload
	if payload == nil || payload.SHA256 == "" || payload.SHA256 != verifierReceipt.ResultPayloadSHA256 ||
		sha256HexBytes(payload.Value) != payload.SHA256 {
		return nil, fmt.Errorf("input results are missing a receipt-bound structured payload")
	}
	changed := producerReceipt.InputCheckoutHasVisibleChange && producerReceipt.InputCheckoutInitialFingerprint != "" &&
		producerReceipt.InputCheckoutInitialFingerprint != producerReceipt.InputCheckoutFingerprint
	if err := binding.validateDispositions(payload.Value, changed); err != nil {
		return nil, err
	}
	return verifierReceipt, nil
}

func currentRunInputResult(items []*TodoItem, worker, runID string, snapshot *RunInputSnapshot, origins map[string]string) (*TodoItem, *ExecutionReceipt) {
	for _, item := range slices.Backward(items) {
		if item == nil || item.Agent != worker || item.Status != TaskDone || item.TypedResult == nil ||
			item.TypedResult.Status != "success" || item.RunInputSnapshotID != snapshot.ID ||
			item.RunInputSnapshotHash != snapshot.SnapshotHash {
			continue
		}
		receipt := latestSuccessfulExecutionReceipt(item, taskOutputOriginRun(runID, item.ID, []map[string]string{origins}))
		if receipt != nil && receipt.TaskID == item.ID && receipt.RunInputSnapshotID == snapshot.ID &&
			receipt.RunInputSnapshotHash == snapshot.SnapshotHash && !receipt.StartedAt.IsZero() && !receipt.FinishedAt.IsZero() {
			return item, receipt
		}
	}
	return nil, nil
}

type runInputDisposition struct {
	ID     string
	Status string
}

func (c *Coordinator) validateRunInputVerifierResult(ctx context.Context, todoID string, result *TaskResult) error {
	if !taskResultStatusIsSuccessful(result.Status) {
		return nil
	}
	checks, snapshot, err := c.activeRunInputChecks()
	if err != nil || len(checks) == 0 {
		return err
	}
	item := c.todoItemByID(todoID)
	if item == nil || item.RunInputSnapshotID != snapshot.ID || item.RunInputSnapshotHash != snapshot.SnapshotHash {
		return fmt.Errorf("input result is missing its frozen input snapshot")
	}
	for _, check := range checks {
		if item.Agent == check.Rule.Verifier {
			binding, ok := ctx.Value(runInputCheckoutKey{}).(runInputCheckout)
			if !ok || binding.evidenceDigest() == "" || binding.rule.Verifier != item.Agent {
				return fmt.Errorf("input verification requires the runtime's candidate contents")
			}
			var payload json.RawMessage
			if result.StructuredPayload != nil {
				payload = result.StructuredPayload.Value
			}
			if _, err := check.readDispositions(payload); err != nil {
				return err
			}
		}
	}
	return nil
}

func (binding runInputCheckBinding) readDispositions(payload json.RawMessage) ([]runInputDisposition, error) {
	var object map[string]json.RawMessage
	var results []runInputDisposition
	if json.Unmarshal(payload, &object) != nil || json.Unmarshal(object[binding.Rule.Results], &results) != nil ||
		len(results) != len(binding.IDs) {
		return nil, fmt.Errorf("report one %s disposition for every frozen input item", binding.Rule.Results)
	}
	seen := make(map[string]bool, len(results))
	for _, result := range results {
		if !binding.IDs[result.ID] || seen[result.ID] {
			return nil, fmt.Errorf("invalid or repeated input disposition ID %q", result.ID)
		}
		seen[result.ID] = true
	}
	return results, nil
}

func (binding runInputCheckBinding) validateDispositions(payload json.RawMessage, changed bool) error {
	results, err := binding.readDispositions(payload)
	if err != nil {
		return err
	}
	for _, result := range results {
		if !slices.Contains(binding.Rule.AcceptedStatuses, result.Status) {
			return fmt.Errorf("unresolved input disposition for %q", result.ID)
		}
		if !changed && slices.Contains(binding.Rule.ChangedStatuses, result.Status) {
			return fmt.Errorf("input disposition %q for %q requires a writer checkout change", result.Status, result.ID)
		}
	}
	return nil
}
