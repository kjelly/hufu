package team

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
)

const checkoutEvidenceLimit = 64 << 10

func (b *runInputCheckout) loadVerifierEvidence(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkoutFingerprintTimeout)
	defer cancel()
	current, err := observeProjectCheckout(ctx, b.dir, b.workspace, b.team)
	if err != nil {
		return err
	}
	if current.fingerprint != b.fingerprint {
		return fmt.Errorf("project checkout changed after the recorded repair observation")
	}
	evidence, err := current.verifierEvidence(ctx, b.dir, b.addedPaths)
	if err != nil {
		return err
	}
	b.evidence = evidence
	return nil
}

type checkoutEvidenceFile struct {
	Path     string  `json:"path"`
	Text     string  `json:"text"`
	HeadText *string `json:"head_text,omitempty"`
}

func (o projectCheckoutObservation) verifierEvidence(ctx context.Context, project string, paths []string) (string, error) {
	remaining := checkoutEvidenceLimit - len(o.patch)
	if remaining < 0 {
		return "", fmt.Errorf("tracked patch exceeds the verifier's text evidence budget")
	}
	if !isReadableCheckoutText(o.patch) {
		return "", fmt.Errorf("tracked patch cannot be presented as text")
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	additions, err := readCheckoutEvidenceFiles(ctx, root, o.untracked, paths, &remaining)
	if err != nil {
		return "", err
	}
	var rawTracked []checkoutEvidenceFile
	if o.patch != "" {
		rawTracked, err = o.rawTrackedEvidence(ctx, root, project, &remaining)
		if err != nil {
			return "", err
		}
	}
	evidence, err := json.Marshal(struct {
		Patch      string                 `json:"tracked_patch"`
		Additions  []checkoutEvidenceFile `json:"additions"`
		RawTracked []checkoutEvidenceFile `json:"raw_tracked_files,omitempty"`
	}{o.patch, additions, rawTracked})
	if err != nil {
		return "", err
	}
	value := utils.RedactSecrets(string(evidence))
	if len(value) > checkoutEvidenceLimit {
		return "", fmt.Errorf("candidate exceeds the verifier's text evidence budget")
	}
	return "## Candidate contents observed by Git\n\nUse the tracked patch, additions and any raw tracked text omitted from the readable Git patch as evidence. Compare head_text with text when both are supplied.\n\n" + value, nil
}

func (o projectCheckoutObservation) rawTrackedEvidence(ctx context.Context, root *os.Root, project string, remaining *int) ([]checkoutEvidenceFile, error) {
	entries, err := o.trackedPathsRequiringRawText(ctx, project)
	if err != nil {
		return nil, err
	}
	files := make([]checkoutEvidenceFile, 0, len(entries))
	for _, entry := range entries {
		file, err := readBoundedCheckoutEvidenceFile(ctx, root, o.tracked, entry.path, remaining)
		if err != nil {
			return nil, err
		}
		if entry.binary {
			// The ordinary patch provides no preimage for a binary-classified
			// path. Read the blob at the observed immutable commit.
			before, err := checkoutGitOutputUpTo(ctx, project, *remaining, "cat-file", "blob", o.head+":"+entry.path)
			if err != nil {
				return nil, fmt.Errorf("cannot bind original text for %q: %w", entry.path, err)
			}
			if !isReadableCheckoutText(before) {
				return nil, fmt.Errorf("original file %q cannot be presented as text", entry.path)
			}
			*remaining -= len(before)
			file.HeadText = &before
		}
		files = append(files, file)
	}
	return files, nil
}

// Preserve text that Git would otherwise hide behind a binary patch or change
// through filters such as line ending normalization.
func (o projectCheckoutObservation) trackedPathsRequiringRawText(ctx context.Context, project string) ([]checkoutPatchEntry, error) {
	visible, err := gitCheckoutPatchEntries(ctx, project)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(visible))
	operands := make([]string, 0, len(visible))
	var rawPaths []checkoutPatchEntry
	operandBytes := 0
	for _, entry := range visible {
		path := entry.path
		state, exists := o.tracked[path]
		if !exists || !os.FileMode(state.Mode).IsRegular() {
			if entry.binary {
				return nil, fmt.Errorf("cannot bind readable verifier evidence for binary patch %q", path)
			}
			continue
		}
		if !filepath.IsLocal(path) || !utf8.ValidString(path) {
			return nil, fmt.Errorf("cannot bind verifier evidence for tracked path %q", path)
		}
		if entry.binary {
			rawPaths = append(rawPaths, entry)
			continue
		}
		operand := checkoutFileOperand(path)
		operandBytes += len(operand) + 1
		if operandBytes > checkoutEvidenceLimit {
			return nil, fmt.Errorf("tracked paths exceed the verifier's evidence budget")
		}
		paths = append(paths, path)
		operands = append(operands, operand)
	}
	if len(paths) == 0 {
		return rawPaths, nil
	}
	cleaned, err := checkoutGitOutput(ctx, project, append([]string{"hash-object", "--"}, operands...)...)
	if err != nil {
		return nil, err
	}
	actual, err := checkoutGitOutput(ctx, project, append([]string{"hash-object", "--no-filters", "--"}, operands...)...)
	if err != nil {
		return nil, err
	}
	cleanedHashes, actualHashes := strings.Fields(cleaned), strings.Fields(actual)
	if len(cleanedHashes) != len(paths) || len(actualHashes) != len(paths) {
		return nil, fmt.Errorf("unexpected number of Git evidence hashes for tracked paths")
	}
	for index, path := range paths {
		if actualHashes[index] != cleanedHashes[index] {
			rawPaths = append(rawPaths, checkoutPatchEntry{path: path})
		}
	}
	return rawPaths, nil
}

func readCheckoutEvidenceFiles(ctx context.Context, root *os.Root, states map[string]WorkspaceFileState, paths []string, remaining *int) ([]checkoutEvidenceFile, error) {
	files := make([]checkoutEvidenceFile, 0, len(paths))
	for _, path := range paths {
		file, err := readBoundedCheckoutEvidenceFile(ctx, root, states, path, remaining)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

func readBoundedCheckoutEvidenceFile(ctx context.Context, root *os.Root, states map[string]WorkspaceFileState, path string, remaining *int) (checkoutEvidenceFile, error) {
	state, exists := states[path]
	if !exists || !os.FileMode(state.Mode).IsRegular() || state.Bytes > int64(*remaining) {
		return checkoutEvidenceFile{}, fmt.Errorf("cannot bind verifier evidence for candidate file %q", path)
	}
	file, err := readCheckoutEvidenceFile(ctx, root, state)
	if err != nil {
		return checkoutEvidenceFile{}, err
	}
	*remaining -= len(file.Text)
	return file, nil
}

func readCheckoutEvidenceFile(ctx context.Context, root *os.Root, state WorkspaceFileState) (checkoutEvidenceFile, error) {
	file, err := openGroundedArtifact(root, state.Path)
	if err != nil {
		return checkoutEvidenceFile{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != state.Bytes {
		return checkoutEvidenceFile{}, fmt.Errorf("candidate file %q changed during verifier evidence collection", state.Path)
	}
	body, err := io.ReadAll(io.LimitReader(contextArtifactReader{ctx: ctx, reader: file}, state.Bytes+1))
	text := string(body)
	if err != nil || len(body) != int(state.Bytes) || !isReadableCheckoutText(text) || sha256HexBytes(body) != state.SHA256 {
		return checkoutEvidenceFile{}, fmt.Errorf("candidate file %q changed or cannot be presented as text", state.Path)
	}
	return checkoutEvidenceFile{Path: state.Path, Text: text}, nil
}

func isReadableCheckoutText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, '\x00')
}
