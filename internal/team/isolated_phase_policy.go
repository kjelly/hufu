package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

// Internal only. WorkerWorkspaceSpec.Validate must keep rejecting this value
// until staging, combined verification and publication are wired together.
const integrateOnPhaseVerified = "on-phase-verified"

type isolatedPhaseMember struct {
	item     *TodoItem
	resolved ResolvedWorkerTools
}

// isolatedPhaseSnapshot is transient. The scheduler supplies the complete
// admitted group and remains responsible for dependency readiness.
type isolatedPhaseSnapshot struct {
	phase                                       Phase
	policy                                      agent.WorkerWorkspaceSpec
	runID, branchID, subject, control, baseline string
	acceptance                                  *AcceptanceSpec
	revision                                    int
	members                                     map[string]isolatedPhaseMember
}

func (c *Coordinator) freezeIsolatedPhase(ctx context.Context, phase Phase, group []isolatedPhaseMember) (*isolatedPhaseSnapshot, error) {
	if c == nil || c.session == nil || phase == "" || len(group) == 0 {
		return nil, fmt.Errorf("isolated phase requires a session and nonempty group")
	}
	if err := c.requireIsolatedWorkspaceScope(); err != nil {
		return nil, err
	}
	scope := c.session.Scope
	subject, control, err := isolatedWorldRoots(ExecutionWorldSpec{Root: scope.SubjectRoot, ControlWorkspace: scope.ControlRoot})
	if err != nil {
		return nil, err
	}
	s := &isolatedPhaseSnapshot{
		phase: phase, policy: agent.WorkerWorkspaceSpec{Mode: agent.WorkerWorkspaceIsolated, Integrate: integrateOnPhaseVerified},
		runID: coordinatorRuntimeRunID(c), branchID: c.activeBranchID(), subject: subject, control: control,
		members: make(map[string]isolatedPhaseMember, len(group)),
	}
	s.acceptance, s.revision = c.teamAcceptanceContract()
	for _, m := range group {
		item := m.item
		if item == nil || strings.TrimSpace(item.ID) == "" || item.Phase != phase || s.members[item.ID].item != nil {
			return nil, fmt.Errorf("invalid or duplicate isolated phase member")
		}
		def := sessionAgentDef(c.session, item.Agent)
		spec := workerWorkspaceSpecFor(c.session, def)
		if spec == nil || *spec != s.policy {
			return nil, fmt.Errorf("task %q requires explicit isolated phase integration", item.ID)
		}
		if err := c.validateIsolatedPhaseMember(def, m); err != nil {
			return nil, fmt.Errorf("task %q: %w", item.ID, err)
		}
		s.members[item.ID] = isolatedPhaseMember{item: cloneTodoItem(item), resolved: cloneResolvedWorkerTools(m.resolved)}
	}
	lock, err := c.phaseReadLock(subject, control)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	s.baseline, err = isolatedPhaseBaseline(ctx, subject)
	if err != nil {
		return nil, err
	}
	if err := c.session.WorkspaceVersion.checkPhaseRead(c.eventStore); err != nil {
		return nil, err
	}
	for _, m := range s.members {
		if b := m.item.WorkItem; b != nil && b.BaselineDigest != "" && b.BaselineDigest != s.baseline {
			return nil, fmt.Errorf("stale baseline for %q", m.item.ID)
		}
	}
	return s, nil
}

func (c *Coordinator) validateIsolatedPhaseMember(def *agent.AgentDef, m isolatedPhaseMember) error {
	t := m.item
	if t.ContractID == "" || t.ContractHash == "" ||
		t.Sidecar || t.Action != nil || len(t.Execution.Steps) > 0 ||
		len(t.ModelTopology) > 1 || len(t.ExecutionTopology) > 1 || len(def.ExtraModels) > 0 ||
		agentUsesExternalBackend(c.session, def) || len(def.MCPTools) > 0 {
		return fmt.Errorf("requires a single contracted built-in worker")
	}
	if len(t.ExecutionTopology) == 1 && t.ExecutionTopology[0] != t.ExecutionTarget {
		return fmt.Errorf("inconsistent execution topology")
	}
	backend, err := c.ExecutionRegistry().LanguageModelBackend(t.ExecutionTarget)
	if err != nil {
		return err
	}
	if _, ok := backend.(*LLMExecutionBackend); !ok {
		return fmt.Errorf("requires built-in LLM backend")
	}
	if err := validateWorkItemBinding(t.WorkItem); err != nil {
		return err
	}
	if b := t.WorkItem; b != nil && (b.ContractID != t.ContractID || b.ContractHash != t.ContractHash ||
		b.ContractRevision != t.ContractRevision || b.OwnershipMode.isExclusive() != (t.SideEffect == SideEffectWorkspaceWrite)) {
		return fmt.Errorf("inconsistent work item")
	}
	if t.SideEffect != SideEffectNone && t.SideEffect != SideEffectWorkspaceWrite {
		return fmt.Errorf("unsupported side effect %q", t.SideEffect)
	}
	return validatePhaseTools(def.Tools, m.resolved, t.SideEffect)
}

func validatePhaseTools(declared string, r ResolvedWorkerTools, effect SideEffectClass) error {
	if err := isolatedResolvedToolsUnsupported(r); err != nil {
		return err
	}
	allowed := func(name string) bool {
		switch name {
		case "view", "ls", "glob", "grep", submitResultToolName:
			return true
		case "write", "edit":
			return effect == SideEffectWorkspaceWrite
		}
		return false
	}
	for name := range strings.SplitSeq(declared, ",") {
		if !allowed(strings.TrimSpace(name)) {
			return fmt.Errorf("unsupported declared tool %q", name)
		}
	}
	for _, name := range slices.Concat(r.Names, r.AuthorizedNames) {
		if !allowed(name) {
			return fmt.Errorf("unsupported resolved tool %q", name)
		}
	}
	writer := false
	for _, tool := range r.Tools {
		if tool == nil {
			return fmt.Errorf("missing resolved tool")
		}
		name := tool.Info().Name
		if !allowed(name) || !slices.Contains(r.AuthorizedNames, name) {
			return fmt.Errorf("unauthorized tool %q", name)
		}
		if name == submitResultToolName {
			if _, ok := tool.(*submitResultTool); !ok {
				return fmt.Errorf("invalid result tool")
			}
			continue
		}
		d := tools.DescribeToolWorkspaceScope(tool)
		write := name == "write" || name == "edit"
		if !tools.IsBuiltInTool(tool) || !d.MayReadWorkspace || d.ReadBehavior != tools.PathScopeEnforced ||
			d.MayWriteWorkspace != write || write && d.WriteBehavior != tools.PathScopeEnforced {
			return fmt.Errorf("unbounded tool %q", name)
		}
		writer = writer || write
	}
	if len(r.Tools) == 0 || effect == SideEffectWorkspaceWrite && !writer {
		return fmt.Errorf("missing phase file tools")
	}
	return nil
}

// Hash exactly the paths Prepare would copy, including dirty managed files.
func isolatedPhaseBaseline(ctx context.Context, subject string) (string, error) {
	lock := attemptWorkspaceIntegrationLock(subject)
	lock.RLock()
	defer lock.RUnlock()
	m, err := managedPhaseManifest(ctx, subject)
	if err != nil {
		return "", err
	}
	return m.digest(), nil
}

func managedPhaseManifest(ctx context.Context, subject string) (attemptManifest, error) {
	set, err := versionstore.DiscoverManagedPaths(ctx, subject, versionstore.DiscoveryOptions{})
	if err != nil {
		return nil, err
	}
	if len(set.Nested) > 0 {
		return nil, fmt.Errorf("nested repositories cannot be isolated")
	}
	root, err := os.OpenRoot(subject)
	if err != nil {
		return nil, fmt.Errorf("open isolated phase subject: %w", err)
	}
	defer func() { _ = root.Close() }()
	plan, _, _, err := planIsolatedCopy(root, set.Paths)
	if err != nil {
		return nil, err
	}
	manifest := make(attemptManifest, len(plan))
	for _, p := range plan {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := observeAttemptEntry(root, p.rel)
		if err != nil {
			return nil, err
		}
		if entry == nil || entry.Kind != AttemptEntryFile {
			return nil, fmt.Errorf("isolated phase requires stable regular files: %s", p.rel)
		}
		manifest[p.rel] = *entry
	}
	return manifest, nil
}

// bindWorld checks a fresh private copy before exposing it, even to readers.
// File tools must be constructed with WithWorkDir(w.Root). Use the bounded
// os.Root path, which excludes the legacy execution-root override and apply.
func (s *isolatedPhaseSnapshot) bindWorld(ctx context.Context, id string, w *PreparedExecutionWorld) (context.Context, error) {
	if err := s.checkWorld(id, s.runID, w); err != nil {
		return nil, err
	}
	root := w.Root
	m := s.members[id]
	current, err := scanAttemptRoot(ctx, root)
	if err != nil {
		return nil, err
	}
	baseline, err := isolatedPhaseBaseline(ctx, s.subject)
	if err != nil {
		return nil, err
	}
	if current.digest() != s.baseline || baseline != s.baseline {
		return nil, fmt.Errorf("isolated phase snapshot drift")
	}
	if _, exists := ctx.Value(tools.AgentTaskPathScopeKey).(tools.AgentTaskPathScope); exists {
		return nil, fmt.Errorf("cannot replace existing path scope")
	}
	if ctx.Value(tools.AgentExecutionRootKey) != nil {
		return nil, fmt.Errorf("cannot combine phase scope and execution root")
	}
	paths := []string{root + string(filepath.Separator)}
	if m.item.SideEffect == SideEffectNone {
		ctx = context.WithValue(ctx, tools.AgentReadOnlyExecutionKey, true)
	}
	return context.WithValue(ctx, tools.AgentTaskPathScopeKey, tools.AgentTaskPathScope{ReadBounded: true, WriteBounded: true, ReadPaths: paths, WritePaths: slices.Clone(paths), Digest: s.baseline}), nil
}

func (s *isolatedPhaseSnapshot) checkWorld(id, runID string, w *PreparedExecutionWorld) error {
	m, ok := s.members[id]
	state, err := isolatedStateOf(w)
	if !ok || err != nil || state.sourceRoot != s.subject || state.baseline.digest() != s.baseline {
		return fmt.Errorf("invalid phase world or baseline")
	}
	dir := filepath.Join(attemptWorldsDir(s.control), state.worldID)
	root := filepath.Join(dir, attemptWorldRootDir)
	physical, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Base(state.worldID) != state.worldID || physical != root || state.worldDir != dir || w.Root != root || w.ID != state.worldID {
		return fmt.Errorf("invalid phase world root")
	}
	owner, err := readAttemptWorldOwner(dir)
	if err != nil || owner.TaskID != id || owner.RunID != runID || owner.SourceRoot != s.subject || owner.OccurrenceAttempt != m.item.Retries+1 {
		return fmt.Errorf("foreign phase world")
	}
	return nil
}
