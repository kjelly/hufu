//go:build linux || darwin
// +build linux darwin

package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"charm.land/fantasy"
)

const defaultGlobLimit = 100

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

func NewGlobTool(opts ...ToolOption) fantasy.AgentTool {
	cfg := ApplyOptions(opts)
	cfg.ToolName = "glob"
	return &coreTool{
		workspaceScope:         workspaceReadUnsupportedScope(),
		artifactPathPolicySafe: true,
		info: fantasy.ToolInfo{
			Name:        "glob",
			Description: "Search for files by glob pattern. Returns matching file paths. Uses ripgrep (rg) if available, falls back to Go implementation. Respects .gitignore. Hufu workspace execution records (session/journal files and logs under the workspace directory) are excluded unless the search path points inside the workspace. Limited to 100 results.",
			Parameters: map[string]any{
				"pattern": map[string]any{
					"type":        "string",
					"description": "The glob pattern to match files against (e.g. '*.ts', '**/*.json', 'src/**/*.go')",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "The directory to search in (default: current directory)",
				},
			},
			Required: []string{"pattern"},
			Parallel: true,
		},
		handler: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return executeGlob(ctx, call, executionWorkDir(ctx, cfg), cfg)
		},
	}
}

func executeGlob(ctx context.Context, call fantasy.ToolCall, workDir string, cfg ToolConfig) (fantasy.ToolResponse, error) {
	var args globArgs
	if err := parseArgs(call.Input, &args); err != nil {
		return fantasy.NewTextErrorResponse("pattern parameter is required"), nil
	}
	if args.Pattern == "" {
		return fantasy.NewTextErrorResponse("pattern parameter is required"), nil
	}

	effectiveCfg := cfgWithMergedPaths(cfg, ctx)
	ctx = boundedSearchContext(ctx, effectiveCfg)
	searchPath, err := resolveSearchRoot(args.Path, workDir, "search", effectiveCfg)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid path: %v", err)), nil
	}

	// Exclude hufu workspace execution records by default; searching with a
	// path inside the workspace directory bypasses the exclusion.
	wsName := workspaceDirName(cfg)
	excludeRecords := !pathHasComponent(searchPath, wsName)

	paths, truncated, err := globFilesWithPolicy(ctx, args.Pattern, searchPath, defaultGlobLimit, wsName, excludeRecords, searchTraversalPolicy(effectiveCfg))
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("glob failed: %v", err)), nil
	}

	if len(paths) == 0 {
		return fantasy.NewTextResponse("No files found."), nil
	}

	for i, p := range paths {
		rel, err := filepath.Rel(searchPath, p)
		if err == nil {
			paths[i] = filepath.ToSlash(rel)
		} else {
			paths[i] = filepath.ToSlash(p)
		}
	}

	sort.Slice(paths, func(i, j int) bool {
		return len(paths[i]) < len(paths[j])
	})

	var b strings.Builder
	for _, p := range paths {
		b.WriteString(p + "\n")
	}

	if truncated {
		b.WriteString("\n(Results are truncated. Use a more specific pattern to see more results.)")
	}

	return fantasy.NewTextResponse(strings.TrimRight(b.String(), "\n")), nil
}

func globFilesWithPolicy(ctx context.Context, pattern, searchPath string, limit int, wsName string, excludeRecords bool, policy *ArtifactPathPolicy) ([]string, bool, error) {
	paths, err := globWithRgPolicy(ctx, pattern, searchPath, limit, wsName, excludeRecords, policy)
	if err == nil && len(paths) > 0 {
		return paths, len(paths) >= limit, nil
	}

	return globWithWalkPolicy(pattern, searchPath, limit, wsName, excludeRecords, policy)
}

func globWithRgPolicy(ctx context.Context, pattern, searchPath string, limit int, wsName string, excludeRecords bool, policy *ArtifactPathPolicy) ([]string, error) {
	rgArgs := []string{
		"--files",
		"--glob", pattern,
		"--max-depth", "100",
	}
	if !boundedSearch(ctx) {
		rgArgs = append(rgArgs, "-L")
	}
	if excludeRecords {
		// Appended after the user pattern so the exclusion takes precedence.
		for _, g := range workspaceRecordRgGlobs(wsName) {
			rgArgs = append(rgArgs, "--glob", g)
		}
	}

	cmd := searchRgCommand(ctx, rgArgs...)
	cmd.Dir = searchPath
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rg failed: %w: %s", err, stderr.String())
	}

	output := strings.TrimSpace(stdout.String())
	if output == "" {
		return nil, nil
	}

	var paths []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		candidate := filepath.Join(searchPath, line)
		if _, allowed := artifactTraversalCandidate(candidate, searchPath, policy); !allowed {
			continue
		}
		paths = append(paths, canonicalPathForAuthorization(candidate))
		if len(paths) >= limit {
			break
		}
	}

	return paths, nil
}

func globWithWalk(pattern, searchPath string, limit int, wsName string, excludeRecords bool) ([]string, bool, error) {
	return globWithWalkPolicy(pattern, searchPath, limit, wsName, excludeRecords, nil)
}

func globWithWalkPolicy(pattern, searchPath string, limit int, wsName string, excludeRecords bool, policy *ArtifactPathPolicy) ([]string, bool, error) {
	var paths []string
	truncated := false

	matcher := buildGlobMatcher(pattern)

	walkFn := func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			if _, allowed := artifactTraversalCandidate(path, searchPath, policy); !allowed {
				return filepath.SkipDir
			}
			return nil
		}
		canonical, allowed := artifactTraversalCandidate(path, searchPath, policy)
		if !allowed {
			return nil
		}
		if excludeRecords && isWorkspaceRecordPath(path, wsName) {
			return nil
		}
		rel, err := filepath.Rel(searchPath, path)
		if err != nil {
			return nil
		}
		if matcher(rel) {
			paths = append(paths, canonical)
			if len(paths) >= limit {
				truncated = true
				return fmt.Errorf("limit reached")
			}
		}
		return nil
	}

	filepath.Walk(searchPath, walkFn)

	return paths, truncated, nil
}

func buildGlobMatcher(pattern string) func(string) bool {
	pattern = filepath.ToSlash(pattern)
	base := filepath.Base(pattern)
	hasDirPrefix := strings.Contains(pattern, "/")
	patSegs := strings.Split(pattern, "/")

	return func(relPath string) bool {
		if hasDirPrefix {
			return matchGlobSegments(patSegs, strings.Split(filepath.ToSlash(relPath), "/"))
		}
		matched, _ := filepath.Match(base, filepath.Base(relPath))
		return matched
	}
}

// matchGlobSegments matches a slash-split glob pattern against a slash-split
// relative path, giving `**` rg/gitignore semantics: it spans zero or more
// path segments, so `**/*.json` also matches a top-level `a.json`.
// filepath.Match alone cannot do this — its `*` never crosses a separator
// and it treats `**` the same as `*` — which made the walk fallback disagree
// with the ripgrep path whenever a pattern used `**`.
func matchGlobSegments(patSegs, pathSegs []string) bool {
	if len(patSegs) == 0 {
		return len(pathSegs) == 0
	}
	if patSegs[0] == "**" {
		if matchGlobSegments(patSegs[1:], pathSegs) {
			return true
		}
		return len(pathSegs) > 0 && matchGlobSegments(patSegs, pathSegs[1:])
	}
	if len(pathSegs) == 0 {
		return false
	}
	if matched, _ := filepath.Match(patSegs[0], pathSegs[0]); !matched {
		return false
	}
	return matchGlobSegments(patSegs[1:], pathSegs[1:])
}
