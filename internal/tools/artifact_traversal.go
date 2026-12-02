package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// resolveSearchRoot applies the merged policy before either an explicit or
// default search root is handed to a recursive tool. A default root retains
// the historical working-directory behavior; its descendants are filtered by
// the traversal helpers below.
func resolveSearchRoot(path, workDir, operation string, cfg ToolConfig) (string, error) {
	if cfg.TaskPathScopeError != nil {
		return "", pathDenied(cfg, cfg.TaskPathScopeError)
	}
	if cfg.TaskPathScope != nil && cfg.TaskPathScope.ReadBounded {
		root, err := resolveScopedSearchRoot(path, workDir, cfg)
		if err != nil {
			return "", pathDenied(cfg, err)
		}
		return root, nil
	}
	if path != "" {
		return checkPathOrConsent(path, workDir, operation, cfg)
	}
	root := workDir
	if root == "" {
		root = "."
	}
	if err := enforceArtifactPathPolicy(canonicalPathForAuthorization(root), cfg); err != nil {
		return "", err
	}
	return root, nil
}

func resolveScopedSearchRoot(path, workDir string, cfg ToolConfig) (string, error) {
	if err := validateAgentTaskPathScope(cfg.TaskPathScope); err != nil {
		return "", err
	}
	if workDir == "" {
		workDir = "."
	}
	base, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return "", err
	}
	if path == "" {
		path = "."
	}
	resolved, err := ResolveWorkspacePath(path, base, cfg.WorkspaceName)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	allowed := cfg.TaskPathScope.ReadPaths
	if !pathAuthorizedByTaskScope(resolved, allowed) {
		return "", fmt.Errorf("search root is outside the admitted task read scope")
	}
	canonical, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", err
	}
	if !pathAuthorizedByTaskScope(canonical, allowed) {
		return "", fmt.Errorf("search root is outside the admitted task read scope")
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		allowed = slices.DeleteFunc(slices.Clone(allowed), func(path string) bool {
			return !strings.HasSuffix(path, string(filepath.Separator))
		})
		if !pathAuthorizedByTaskScope(canonical, allowed) {
			return "", fmt.Errorf("search directory is outside the admitted task read scope")
		}
	}
	if err := enforceArtifactPathPolicy(canonical, cfg); err != nil {
		return "", err
	}
	return canonical, nil
}

// An empty blocked list still constrains traversal to the authorized root
// when the task has a bounded read scope.
func searchTraversalPolicy(cfg ToolConfig) *ArtifactPathPolicy {
	if cfg.ArtifactPathPolicy == nil && cfg.TaskPathScope != nil && cfg.TaskPathScope.ReadBounded {
		return &ArtifactPathPolicy{}
	}
	return cfg.ArtifactPathPolicy
}

func boundedSearchContext(ctx context.Context, cfg ToolConfig) context.Context {
	if cfg.TaskPathScope != nil && cfg.TaskPathScope.ReadBounded {
		return context.WithValue(ctx, AgentTaskPathScopeKey, *cfg.TaskPathScope)
	}
	return ctx
}

func boundedSearch(ctx context.Context) bool {
	scope, _ := ctx.Value(AgentTaskPathScopeKey).(AgentTaskPathScope)
	return scope.ReadBounded
}

func searchRgCommand(ctx context.Context, args ...string) *exec.Cmd {
	if boundedSearch(ctx) {
		args = append([]string{"--no-config", "--no-ignore-parent", "--no-ignore-global"}, args...)
	}
	return exec.CommandContext(ctx, "rg", args...)
}

// artifactTraversalCandidate returns the canonical path only when a
// recursively discovered entry remains under the authorized root and outside
// every blocked artifact root. Symlink entries are canonicalized before they
// are returned, so backends never receive an alias that can be retargeted
// across the artifact boundary as part of normal traversal.
func artifactTraversalCandidate(path, root string, policy *ArtifactPathPolicy) (string, bool) {
	if policy == nil {
		return path, true
	}
	canonicalPath := canonicalPathForAuthorization(path)
	canonicalRoot := canonicalPathForAuthorization(root)
	if isArtifactPathBlocked(canonicalPath, policy) {
		return "", false
	}
	if canonicalPath != canonicalRoot && !strings.HasPrefix(canonicalPath, canonicalRoot+string(filepath.Separator)) {
		return "", false
	}
	return canonicalPath, true
}

func collectAuthorizedFileCandidates(ctx context.Context, root string, policy *ArtifactPathPolicy) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() {
		candidate, ok := artifactTraversalCandidate(root, root, policy)
		if !ok {
			return []string{}, nil
		}
		return []string{candidate}, nil
	}

	candidates := make([]string, 0)
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		canonical, ok := artifactTraversalCandidate(path, root, policy)
		if !ok {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			return nil
		}
		// filepath.Walk reports symlinks as non-directories. Only retain a
		// symlink when its target is a regular file and was canonicalized
		// inside the authorized root above.
		if targetInfo, statErr := os.Stat(path); statErr != nil || !targetInfo.Mode().IsRegular() {
			return nil
		}
		candidates = append(candidates, canonical)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk authorized search candidates: %w", err)
	}
	return uniqueStrings(candidates), nil
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}
