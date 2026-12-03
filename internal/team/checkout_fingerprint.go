package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/kjelly/hufu/internal/runtimestore"
)

const (
	checkoutFingerprintTimeout = 30 * time.Second
	checkoutGitOutputLimit     = 16 << 20
	checkoutReadLimit          = 512 << 20
	checkoutUntrackedPathLimit = 128
	checkoutUntrackedByteLimit = 16 << 10
)

type projectCheckoutObservation struct {
	head        string
	fingerprint string
	patch       string
	tracked     map[string]WorkspaceFileState
	untracked   map[string]WorkspaceFileState
	gitControls []string
}

// checkedProjectFingerprint binds the staged index and current Git-visible
// file bytes. Unlike the cache key, a failed scan is a failed verification.
func checkedProjectFingerprint(ctx context.Context, project, workspace, teamName string) (string, error) {
	observation, err := observeProjectCheckout(ctx, project, workspace, teamName)
	return observation.fingerprint, err
}

func observeProjectCheckout(ctx context.Context, project, workspace, teamName string) (projectCheckoutObservation, error) {
	var observation projectCheckoutObservation
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	if err := requireGitCheckoutRoot(ctx, project); err != nil {
		return observation, err
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		return observation, err
	}
	defer func() { _ = root.Close() }()
	head, err := checkoutGitOutput(ctx, project, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return observation, err
	}
	observation.head = strings.TrimSpace(head)
	index, err := checkoutGitOutput(ctx, project, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return observation, err
	}
	untracked, err := checkoutGitOutput(ctx, project, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return observation, err
	}
	control, err := resolveCheckoutControl(workspace, teamName)
	if err != nil {
		return observation, err
	}
	paths := make(map[string]bool)
	for stage := range strings.SplitSeq(strings.TrimSuffix(index, "\x00"), "\x00") {
		if _, path, ok := strings.Cut(stage, "\t"); ok {
			// ls-files -v lowercases assume-unchanged paths and marks
			// skip-worktree paths with S. Git may omit their real edits.
			if tag := stage[0]; tag == 'S' || (tag >= 'a' && tag <= 'z') {
				return observation, fmt.Errorf("checkout changes to %q are hidden by Git. Clear assume-unchanged or skip-worktree before repair", path)
			}
			paths[path] = true
		}
	}
	patch, err := checkoutGitOutput(ctx, project, "--no-pager", "-c", "core.fsmonitor=false", "diff",
		"--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "HEAD", "--")
	if err != nil {
		return observation, err
	}
	observation.patch = patch
	for path := range strings.SplitSeq(strings.TrimSuffix(untracked, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return observation, err
		}
		if path != "" && !paths[path] && !control.contains(root, path) {
			paths[path] = false
		}
	}
	if len(paths) > workspaceSnapshotMaxFiles {
		return observation, fmt.Errorf("project checkout exceeds file verification budget")
	}
	states := make(map[string]WorkspaceFileState, len(paths))
	observation.tracked = make(map[string]WorkspaceFileState)
	observation.untracked = make(map[string]WorkspaceFileState)
	remaining := int64(checkoutReadLimit)
	for path, tracked := range paths {
		state, err := observeCheckoutPath(ctx, root, path, remaining)
		if err != nil {
			return observation, fmt.Errorf("fingerprint checkout path %q: %w", path, err)
		}
		if state.Path != "" {
			states[path] = state
			remaining -= state.Bytes
			if tracked {
				observation.tracked[path] = state
				if isCheckoutGitControlPath(filepath.FromSlash(path)) {
					observation.gitControls = append(observation.gitControls, path)
				}
			} else {
				observation.untracked[path] = state
			}
		}
	}
	if err := requireWorkingTreeHead(ctx, project, observation.head); err != nil {
		return observation, err
	}
	observation.fingerprint = sha256HexBytes([]byte(head + index + sha256HexBytes([]byte(patch)) + workspaceManifestDigest(states)))
	return observation, nil
}

func (o projectCheckoutObservation) requireVisibleTrackedChanges(ctx context.Context, project string, initial map[string]WorkspaceFileState) error {
	if maps.Equal(initial, o.tracked) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	changed, err := gitCheckoutPatchEntries(ctx, project)
	if err != nil {
		return err
	}
	visible := map[string]bool{}
	for _, entry := range changed {
		visible[entry.path] = true
	}
	for path, state := range initial {
		if o.tracked[path] != state && !visible[path] {
			return fmt.Errorf("tracked path %q changed outside the Git patch available for verification", path)
		}
	}
	for path := range o.tracked {
		if _, existed := initial[path]; !existed && !visible[path] {
			return fmt.Errorf("tracked path %q changed outside the Git patch available for verification", path)
		}
	}
	return nil
}

type checkoutPatchEntry struct {
	path   string
	binary bool
}

func gitCheckoutPatchEntries(ctx context.Context, project string) ([]checkoutPatchEntry, error) {
	changed, err := checkoutGitOutput(ctx, project, "--no-pager", "-c", "core.fsmonitor=false", "diff",
		"--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", "HEAD", "--")
	if err != nil || changed == "" {
		return nil, err
	}
	var entries []checkoutPatchEntry
	for record := range strings.SplitSeq(strings.TrimSuffix(changed, "\x00"), "\x00") {
		fields := strings.SplitN(record, "\t", 3)
		if len(fields) != 3 || fields[2] == "" {
			return nil, fmt.Errorf("invalid candidate patch entry returned by Git")
		}
		entries = append(entries, checkoutPatchEntry{path: fields[2], binary: fields[0] == "-" && fields[1] == "-"})
	}
	return entries, nil
}

func (o projectCheckoutObservation) requireCleanTracked(ctx context.Context, project string) error {
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	staged, err := checkoutGitOutput(ctx, project, "--no-pager", "-c", "core.fsmonitor=false", "diff",
		"--cached", "--no-ext-diff", "--no-textconv", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return err
	}
	if o.patch != "" || staged != "" {
		return fmt.Errorf("review repair requires a clean tracked worktree and index before writing")
	}
	return nil
}

func requireGitCheckoutRoot(ctx context.Context, project string) error {
	root, err := resolveSnapshotRoot(project)
	if err != nil {
		return err
	}
	top, err := checkoutGitOutput(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	if strings.TrimSuffix(top, "\n") != root {
		return fmt.Errorf("project checkout must be the Git worktree root")
	}
	return nil
}

func newUntrackedCheckoutPaths(before, after map[string]WorkspaceFileState) ([]string, error) {
	// Opaque directory entries are protected recursively at write admission.
	// Keep their root state in the snapshot and reject new directories that
	// cannot be delivered as individual candidate files.
	for path, state := range before {
		if after[path] != state {
			return nil, fmt.Errorf("pre-existing untracked file %q changed during repair", path)
		}
	}
	var paths []string
	size := 0
	for path, state := range after {
		if _, existed := before[path]; existed {
			continue
		}
		if !utf8.ValidString(path) || !os.FileMode(state.Mode).IsRegular() {
			return nil, fmt.Errorf("unsupported candidate addition %q", path)
		}
		size += len(path)
		if len(paths) >= checkoutUntrackedPathLimit || size > checkoutUntrackedByteLimit {
			return nil, fmt.Errorf("candidate additions exceed the inspection budget")
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths, nil
}

func verifyUntrackedCheckoutPaths(ctx context.Context, project string, paths []string) error {
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	for _, path := range paths {
		if !filepath.IsLocal(path) {
			return fmt.Errorf("candidate addition is outside the checkout")
		}
		operand := checkoutFileOperand(path)
		command := exec.CommandContext(ctx, "git", "--no-pager", "-c", "core.fsmonitor=false", "diff", "--no-ext-diff", "--no-textconv", "--no-index", "--check", "--", os.DevNull, operand)
		command.Dir = project
		output := newBoundedBuffer(4096)
		command.Stdout, command.Stderr = output, output
		err := command.Run()
		// --no-index uses the difference bit (1) even when --check passed.
		if exit, exited := errors.AsType[*exec.ExitError](err); exited && exit.ExitCode() == 1 && output.String() == "" {
			continue
		}
		if err != nil {
			return fmt.Errorf("candidate addition %q failed Git check: %w\n%s", path, err, output.String())
		}
	}
	return nil
}

func checkoutFileOperand(path string) string {
	return "." + string(filepath.Separator) + filepath.FromSlash(path)
}

func checkoutGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	return checkoutGitOutputUpTo(ctx, dir, checkoutGitOutputLimit, args...)
}

func checkoutGitOutputUpTo(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = dir
	output := newBoundedBuffer(max(1, limit))
	command.Stdout = output
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("fingerprint project checkout using git: %w", err)
	}
	value, truncated := output.snapshot()
	if truncated || len(value) > limit {
		return "", fmt.Errorf("project checkout exceeds Git metadata verification budget")
	}
	return value, nil
}

type checkoutControl struct {
	root  os.FileInfo
	names []string
}

func resolveCheckoutControl(workspace, teamName string) (checkoutControl, error) {
	if workspace == "" {
		return checkoutControl{}, nil
	}
	_, root, err := resolveSnapshotDirectory(workspace)
	return checkoutControl{root: root, names: checkoutControlNames(teamName)}, err
}

func (c checkoutControl) contains(project *os.Root, path string) bool {
	if c.root == nil || !filepath.IsLocal(filepath.FromSlash(path)) {
		return false
	}
	for entry := filepath.Clean(filepath.FromSlash(path)); entry != "."; entry = filepath.Dir(entry) {
		name := filepath.Base(entry)
		normalized := norm.NFC.String(name)
		index := slices.IndexFunc(c.names, func(control string) bool {
			return strings.EqualFold(normalized, norm.NFC.String(control))
		})
		if index < 0 {
			continue
		}
		parent := filepath.Dir(entry)
		info, err := project.Lstat(parent)
		if err != nil || !os.SameFile(c.root, info) {
			continue
		}
		if name == c.names[index] {
			return true
		}
		// An equivalent spelling only denotes control state when it refers
		// to the same object, including on case-sensitive directories.
		actual, actualErr := project.Lstat(entry)
		expected, expectedErr := project.Lstat(filepath.Join(parent, c.names[index]))
		return actualErr == nil && expectedErr == nil && os.SameFile(actual, expected)
	}
	return false
}

func checkoutControlNames(teamName string) []string {
	names := slices.Concat(runtimestore.Files, []string{
		sessionMDFile, stmFile, filepath.Base(LTMPath("", teamName)), CompactionHistoryFile,
		"context.sqlite", "context.sqlite-wal", "context.sqlite-shm", "context.sqlite-journal",
		"context-stm.md", "context-ltm.md", "context-pending.jsonl", "context-shadow-traces.jsonl",
		"memory-ranking-traces.jsonl", semanticRuntimeStatusFile, "execution_trace.log", "think-prompt.md",
	})
	for name := range workspaceInternalDirs {
		names = append(names, name)
	}
	return names
}

func observeCheckoutPath(ctx context.Context, root *os.Root, path string, budget int64) (WorkspaceFileState, error) {
	if err := ctx.Err(); err != nil {
		return WorkspaceFileState{}, err
	}
	info, err := root.Lstat(path)
	if os.IsNotExist(err) {
		return WorkspaceFileState{}, nil
	}
	if err != nil {
		return WorkspaceFileState{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(path)
		return WorkspaceFileState{Path: path, SHA256: sha256HexBytes([]byte(target)), Mode: uint32(info.Mode().Type())}, err
	}
	if !info.Mode().IsRegular() {
		return specialFileState(path, info.Mode()), nil
	}
	return hashCheckoutFile(ctx, root, path, info, budget)
}

func hashCheckoutFile(ctx context.Context, root *os.Root, path string, info os.FileInfo, budget int64) (WorkspaceFileState, error) {
	if info.Size() > budget {
		return WorkspaceFileState{}, fmt.Errorf("project checkout exceeds byte verification budget")
	}
	file, err := openGroundedArtifact(root, path)
	if err != nil {
		return WorkspaceFileState{}, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return WorkspaceFileState{}, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return WorkspaceFileState{}, fmt.Errorf("file changed during checkout scan")
	}
	digest := sha256.New()
	size, err := io.Copy(digest, io.LimitReader(contextArtifactReader{ctx: ctx, reader: file}, budget+1))
	if err != nil {
		return WorkspaceFileState{}, err
	}
	after, err := file.Stat()
	if err != nil {
		return WorkspaceFileState{}, err
	}
	if size > budget || size != info.Size() || after.Mode() != info.Mode() || after.Size() != size || !after.ModTime().Equal(info.ModTime()) {
		return WorkspaceFileState{}, fmt.Errorf("file changed or exceeded the byte budget during checkout scan")
	}
	return WorkspaceFileState{Path: path, SHA256: hex.EncodeToString(digest.Sum(nil)), Bytes: size, Mode: uint32(info.Mode().Perm())}, nil
}
