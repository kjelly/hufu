//go:build linux || darwin
// +build linux darwin

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"charm.land/fantasy"
)

const defaultGrepLimit = 100
const maxGrepArgumentBytes = 128 * 1024

var errGrepBackendUnavailable = errors.New("grep backend unavailable")

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path,omitempty"`
	Include    string `json:"include,omitempty"`
	IgnoreCase bool   `json:"ignore_case,omitempty"`
	Literal    bool   `json:"literal_text,omitempty"`
	Context    int    `json:"context,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Glob       string `json:"glob,omitempty"`
}

func NewGrepTool(opts ...ToolOption) fantasy.AgentTool {
	cfg := ApplyOptions(opts)
	cfg.ToolName = "grep"
	return &coreTool{
		workspaceScope:         workspaceReadUnsupportedScope(),
		artifactPathPolicySafe: true,
		info: fantasy.ToolInfo{
			Name:        "grep",
			Description: "Search file contents for a pattern. Returns matching lines with file paths and line numbers. Respects .gitignore. Hufu workspace execution records (session/journal files and logs under the workspace directory) are excluded unless the search path points inside the workspace. Output truncated to limit matching lines (default 100) or 50KB.",
			Parameters: map[string]any{
				"pattern":      map[string]any{"type": "string", "description": "The regex pattern to search for in file contents"},
				"path":         map[string]any{"type": "string", "description": "Directory or file to search in (default: current directory)"},
				"include":      map[string]any{"type": "string", "description": "File glob to search (e.g. '*.go', '*.{ts,tsx}'); a leading '!' excludes matching files (e.g. '!*_test.go')"},
				"glob":         map[string]any{"type": "string", "description": "Another file glob, applied together with include (e.g. include '*.go' with glob '!*_test.go' searches Go files except tests)"},
				"ignore_case":  map[string]any{"type": "boolean", "description": "Case-insensitive search (default: false)"},
				"literal_text": map[string]any{"type": "boolean", "description": "Treat pattern as literal text instead of regex (default: false)"},
				"context":      map[string]any{"type": "number", "description": "Number of context lines before and after each match (default: 0)"},
				"limit":        map[string]any{"type": "number", "description": "Maximum number of matching lines to return (default: 100). Context lines do not count toward it"},
			},
			Required: []string{"pattern"},
			Parallel: true,
		},
		handler: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return executeGrep(ctx, call, executionWorkDir(ctx, cfg), cfg)
		},
	}
}

func executeGrep(ctx context.Context, call fantasy.ToolCall, workDir string, cfg ToolConfig) (fantasy.ToolResponse, error) {
	var args grepArgs
	if err := parseArgs(call.Input, &args); err != nil || args.Pattern == "" {
		return fantasy.NewTextErrorResponse("pattern parameter is required"), nil
	}

	limit := defaultGrepLimit
	if args.Limit > 0 {
		limit = args.Limit
	}
	effectiveCfg := cfgWithMergedPaths(cfg, ctx)
	ctx = boundedSearchContext(ctx, effectiveCfg)
	searchPath, err := resolveSearchRoot(args.Path, workDir, "search", effectiveCfg)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid path: %v", err)), nil
	}
	globs := grepGlobPatterns(args)
	// A file supplied as the explicit operand is searched directly by ripgrep,
	// even when the caller also supplied a recursive include filter. Keep the
	// parsed filter for the GNU fallback, whose native direct-operand behavior
	// still applies it.
	nativeGlobs := globs
	if !isDirectory(searchPath) {
		nativeGlobs = nil
	}
	wsName := workspaceDirName(cfg)
	excludeRecords := !pathHasComponent(searchPath, wsName)
	policy := searchTraversalPolicy(effectiveCfg)
	policyActive := policy != nil && (len(policy.BlockedPaths) > 0 || (effectiveCfg.TaskPathScope != nil && effectiveCfg.TaskPathScope.ReadBounded))

	// No policy and exact-file searches retain the backend's direct operand
	// semantics. resolveSearchRoot has already enforced an exact path.
	if !policyActive || !isDirectory(searchPath) {
		result, err := grepWithRg(ctx, args, searchPath, nativeGlobs, limit, wsName, excludeRecords)
		if err == nil {
			return result, nil
		}
		return grepFallback(ctx, args, searchPath, limit, wsName, excludeRecords)
	}

	// Artifact authorization subtracts from rg's native directory selection;
	// it must not replace that selection with a filepath.Walk.
	candidates, rgAvailable, err := collectNativeRgCandidates(ctx, searchPath, globs, wsName, excludeRecords, args.Path != "", policy)
	if err != nil && rgAvailable {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("grep failed: %v", err)), nil
	}
	if !rgAvailable {
		candidates, err = collectNativeFallbackCandidates(ctx, searchPath, wsName, excludeRecords, policy)
		if err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("grep failed: %v", err)), nil
		}
		return grepFallbackCandidates(ctx, args, searchPath, globs, limit, wsName, excludeRecords, candidates)
	}

	result, err := grepWithRgCandidates(ctx, args, searchPath, globs, limit, wsName, excludeRecords, candidates)
	if errors.Is(err, errGrepBackendUnavailable) {
		// GNU grep has different recursive, hidden, ignored, and include
		// semantics, so do not reuse the rg candidate set on fallback.
		candidates, err = collectNativeFallbackCandidates(ctx, searchPath, wsName, excludeRecords, policy)
		if err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("grep failed: %v", err)), nil
		}
		return grepFallbackCandidates(ctx, args, searchPath, globs, limit, wsName, excludeRecords, candidates)
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("grep failed: %v", err)), nil
	}
	return result, nil
}

func grepWithRg(ctx context.Context, args grepArgs, searchPath string, globs []string, limit int, wsName string, excludeRecords bool) (fantasy.ToolResponse, error) {
	return grepWithRgCandidates(ctx, args, searchPath, globs, limit, wsName, excludeRecords, nil)
}

func grepWithRgCandidates(ctx context.Context, args grepArgs, searchPath string, globs []string, limit int, wsName string, excludeRecords bool, candidates []string) (fantasy.ToolResponse, error) {
	if candidates != nil && len(candidates) == 0 {
		return fantasy.NewTextResponse("No matches found."), nil
	}
	// --null ends each printed path at a NUL byte so matching and context
	// lines can be told apart. One match past the limit per file shows that
	// the file has more.
	baseArgs := []string{"--line-number", "--no-heading", "--color=never", "--null", "--max-count=" + strconv.Itoa(limit+1)}
	if candidates != nil {
		baseArgs = append(baseArgs, "--with-filename")
	}
	if args.IgnoreCase {
		baseArgs = append(baseArgs, "--ignore-case")
	}
	if args.Literal {
		baseArgs = append(baseArgs, "--fixed-strings")
	}
	if args.Context > 0 {
		baseArgs = append(baseArgs, fmt.Sprintf("--context=%d", args.Context))
	}
	for _, glob := range globs {
		baseArgs = append(baseArgs, "--glob="+glob)
	}
	if excludeRecords {
		for _, g := range workspaceRecordRgGlobs(wsName) {
			baseArgs = append(baseArgs, "--glob="+g)
		}
	}
	if !boundedSearch(ctx) {
		baseArgs = appendRgIgnoreFiles(baseArgs, searchPath)
	}
	if args.Path != "" && isDirectory(searchPath) {
		// An explicitly named directory is a direct operand. Ignore rules from
		// its parents must not hide the operand, while nested ignore files still
		// apply to descendants.
		baseArgs = append(baseArgs, "--no-ignore-parent")
	}

	operands := []string{searchPath}
	if candidates != nil {
		operands = candidates
	}
	var output strings.Builder
	for _, batch := range grepPathBatches(operands, grepFixedArgumentBytes(baseArgs, args.Pattern), maxGrepArgumentBytes) {
		rgArgs := append(append([]string(nil), baseArgs...), "-e", args.Pattern, "--")
		rgArgs = append(rgArgs, batch...)
		cmd := searchRgCommand(ctx, rgArgs...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				if exitErr.ExitCode() == 1 {
					continue
				}
				if exitErr.ExitCode() == 2 {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("rg error: %s", stderr.String())), nil
				}
			}
			if errors.Is(err, exec.ErrNotFound) {
				return fantasy.ToolResponse{}, errGrepBackendUnavailable
			}
			return fantasy.ToolResponse{}, fmt.Errorf("running rg: %w", err)
		}
		output.Write(stdout.Bytes())
	}
	outputText := output.String()
	if outputText == "" {
		return fantasy.NewTextResponse("No matches found."), nil
	}
	return fantasy.NewTextResponse(finishGrepOutput(outputText, limit)), nil
}

func collectNativeRgCandidates(ctx context.Context, searchPath string, globs []string, wsName string, excludeRecords, explicitRoot bool, policy *ArtifactPathPolicy) ([]string, bool, error) {
	if _, err := exec.LookPath("rg"); err != nil {
		return nil, false, nil
	}
	rgArgs := []string{"--files", "--null"}
	for _, glob := range globs {
		rgArgs = append(rgArgs, "--glob", glob)
	}
	if excludeRecords {
		for _, g := range workspaceRecordRgGlobs(wsName) {
			rgArgs = append(rgArgs, "--glob", g)
		}
	}
	if !boundedSearch(ctx) {
		rgArgs = appendRgIgnoreFiles(rgArgs, searchPath)
	}
	if explicitRoot && isDirectory(searchPath) {
		rgArgs = append(rgArgs, "--no-ignore-parent")
	}
	rgArgs = append(rgArgs, searchPath)
	cmd := searchRgCommand(ctx, rgArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return []string{}, true, nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("rg file discovery failed: %s", stderr.String())
	}
	return filterNativeCandidates(bytes.Split(stdout.Bytes(), []byte{0}), searchPath, policy), true, nil
}

// appendRgIgnoreFiles makes ripgrep apply repository-style ignore files even
// when the search root is outside a Git worktree, as is common for temporary
// workspaces and tests. The nearest ignore file is not necessarily enough for
// a nested search root, so include each ancestor file up to the filesystem
// root; ripgrep resolves each file's patterns relative to its location.
func appendRgIgnoreFiles(args []string, searchPath string) []string {
	root, err := filepath.Abs(searchPath)
	if err != nil {
		return args
	}
	if info, statErr := os.Stat(root); statErr == nil && !info.IsDir() {
		root = filepath.Dir(root)
	}
	seen := make(map[string]struct{})
	for {
		ignoreFile := filepath.Join(root, ".gitignore")
		if _, ok := seen[ignoreFile]; !ok {
			if info, statErr := os.Stat(ignoreFile); statErr == nil && !info.IsDir() {
				args = append(args, "--ignore-file", ignoreFile)
			}
			seen[ignoreFile] = struct{}{}
		}
		parent := filepath.Dir(root)
		if parent == root {
			break
		}
		root = parent
	}
	return args
}

// GNU grep recursively considers hidden and ignored files, does not follow
// directory symlinks or symlink files discovered below a directory, and
// accepts explicit files. An explicit symlink-directory operand is the one
// exception: grep -r follows that root. This fallback enumeration preserves
// those native recursive candidates while subtracting artifacts.
func collectNativeFallbackCandidates(ctx context.Context, root, wsName string, excludeRecords bool, policy *ArtifactPathPolicy) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	walkRoot := root
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("stat fallback grep root: %w", err)
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, fmt.Errorf("resolve fallback grep root: %w", err)
		}
		resolvedInfo, err := os.Stat(resolvedRoot)
		if err != nil {
			return nil, fmt.Errorf("stat resolved fallback grep root: %w", err)
		}
		if !resolvedInfo.IsDir() {
			return nil, nil
		}
		walkRoot = resolvedRoot
	}

	canonicalRoot := canonicalPathForAuthorization(root)
	candidates := make([]string, 0)
	err = filepath.Walk(walkRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		candidatePath := path
		if walkRoot != root {
			rel, err := filepath.Rel(walkRoot, path)
			if err != nil {
				return err
			}
			candidatePath = filepath.Join(root, rel)
		}
		if info.IsDir() {
			canonical, allowed := artifactTraversalCandidate(candidatePath, canonicalRoot, policy)
			if !allowed || isArtifactPathBlocked(canonical, policy) {
				return filepath.SkipDir
			}
			return nil
		}
		// filepath.Walk reports nested symlinks without following them. GNU grep
		// -r likewise excludes those entries; only the explicit root symlink is
		// resolved above.
		if !info.Mode().IsRegular() {
			return nil
		}
		canonical, allowed := artifactTraversalCandidate(candidatePath, canonicalRoot, policy)
		if !allowed || isArtifactPathBlocked(canonical, policy) {
			return nil
		}
		if excludeRecords && isWorkspaceRecordPath(candidatePath, wsName) {
			return nil
		}
		candidates = append(candidates, candidatePath)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk fallback grep candidates: %w", err)
	}
	return candidates, nil
}

func filterNativeCandidates(raw [][]byte, root string, policy *ArtifactPathPolicy) []string {
	candidates := make([]string, 0, len(raw))
	for _, entry := range raw {
		if len(entry) == 0 {
			continue
		}
		path, allowed := artifactTraversalCandidate(string(entry), root, policy)
		if !allowed {
			continue
		}
		candidates = append(candidates, path)
	}
	return candidates
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func grepPathBatches(paths []string, fixedBytes, maxBytes int) [][]string {
	if len(paths) == 0 {
		return nil
	}
	batches := make([][]string, 0, (len(paths)+31)/32)
	batch := make([]string, 0)
	bytesUsed := fixedBytes
	for _, path := range paths {
		pathBytes := len(path) + 1
		if len(batch) > 0 && bytesUsed+pathBytes > maxBytes {
			batches = append(batches, batch)
			batch = nil
			bytesUsed = fixedBytes
		}
		batch = append(batch, path)
		bytesUsed += pathBytes
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

func grepFixedArgumentBytes(baseArgs []string, pattern string) int {
	fixed := 0
	for _, arg := range baseArgs {
		fixed += len(arg) + 1
	}
	for _, arg := range []string{"-e", pattern, "--"} {
		fixed += len(arg) + 1
	}
	return fixed
}

func grepFallback(ctx context.Context, args grepArgs, searchPath string, limit int, wsName string, excludeRecords bool) (fantasy.ToolResponse, error) {
	return grepFallbackCandidates(ctx, args, searchPath, grepGlobPatterns(args), limit, wsName, excludeRecords, nil)
}

func grepFallbackCandidates(ctx context.Context, args grepArgs, searchPath string, globs []string, limit int, wsName string, excludeRecords bool, candidates []string) (fantasy.ToolResponse, error) {
	if candidates != nil && len(candidates) == 0 {
		return fantasy.NewTextResponse("No matches found."), nil
	}
	// -Z is GNU grep's --null; -m mirrors ripgrep's per-file cap.
	baseArgs := []string{"-rn", "-Z", "-m", strconv.Itoa(limit + 1), "--color=never"}
	if candidates != nil {
		baseArgs = append(baseArgs, "-H")
	}
	if args.IgnoreCase {
		baseArgs = append(baseArgs, "-i")
	}
	if args.Literal {
		baseArgs = append(baseArgs, "-F")
	}
	if args.Context > 0 {
		baseArgs = append(baseArgs, fmt.Sprintf("-C%d", args.Context))
	}
	baseArgs = append(baseArgs, gnuGrepGlobArgs(globs)...)
	operands := []string{searchPath}
	if candidates != nil {
		operands = candidates
	}
	var output strings.Builder
	for _, batch := range grepPathBatches(operands, grepFixedArgumentBytes(baseArgs, args.Pattern), maxGrepArgumentBytes) {
		grepArgs := append(append([]string(nil), baseArgs...), "-e", args.Pattern, "--")
		grepArgs = append(grepArgs, batch...)
		cmd := exec.CommandContext(ctx, "grep", grepArgs...)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				continue
			}
			return fantasy.NewTextErrorResponse(fmt.Sprintf("grep error: %v", err)), nil
		}
		output.Write(stdout.Bytes())
	}
	outputText := output.String()
	if excludeRecords {
		outputText = filterWorkspaceRecordLines(outputText, wsName)
	}
	if strings.TrimSpace(outputText) == "" {
		return fantasy.NewTextResponse("No matches found."), nil
	}
	return fantasy.NewTextResponse(finishGrepOutput(outputText, limit)), nil
}
