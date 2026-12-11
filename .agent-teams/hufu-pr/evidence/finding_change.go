package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const frozenChangesKind = "github_pr_frozen_changes"
const maxFrozenChangesBytes = 1 << 20

type frozenChanges struct {
	HeadSHA string        `json:"head_sha"`
	BaseSHA string        `json:"base_sha"`
	Files   []changedFile `json:"files"`
}

func writeFrozenChanges(workspace string, scope prScope, changes []changedFile) (artifact, error) {
	data, err := json.Marshal(frozenChanges{HeadSHA: scope.HeadSHA, BaseSHA: scope.BaseSHA, Files: changes})
	if err != nil || len(data) > maxFrozenChangesBytes {
		return artifact{}, fmt.Errorf("frozen PR changes exceed their artifact budget or cannot be encoded")
	}
	return writeArtifact(workspace, "github-pr-frozen-changes.json", frozenChangesKind, "Frozen PR changes", data)
}

func readFrozenChanges(directory string, raw json.RawMessage, scope prScope) ([]changedFile, error) {
	var ref artifact
	if json.Unmarshal(raw, &ref) != nil || directory == "" || ref.Kind != frozenChangesKind ||
		ref.ID != "sha256-"+ref.SHA256 || len(ref.SHA256) != 64 || ref.Bytes < 1 || ref.Bytes > maxFrozenChangesBytes {
		return nil, fmt.Errorf("invalid receipt reference for frozen PR changes")
	}
	if _, err := hex.DecodeString(ref.SHA256); err != nil {
		return nil, fmt.Errorf("invalid digest for frozen PR changes")
	}
	name := filepath.Join(directory, ref.ID)
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(ref.Bytes) {
		return nil, fmt.Errorf("frozen PR changes artifact is missing or has an invalid size")
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open frozen PR changes: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(ref.Bytes)+1))
	digest := sha256.Sum256(data)
	var content frozenChanges
	if err != nil || len(data) != ref.Bytes || hex.EncodeToString(digest[:]) != ref.SHA256 ||
		json.Unmarshal(data, &content) != nil || content.BaseSHA != scope.BaseSHA || content.HeadSHA != scope.HeadSHA {
		return nil, fmt.Errorf("frozen PR changes differ from their receipt or PR snapshot")
	}
	return content.Files, nil
}

type findingChange struct {
	Status string `json:"status,omitempty"`
	Line   int    `json:"line,omitempty"`
	Patch  string `json:"patch,omitempty"`
	Gap    string `json:"gap,omitempty"`
	// GapKind tells a missing patch apart from a patch that does not match.
	GapKind string `json:"gap_kind,omitempty"`
}

const (
	gapGitHubPatch    = "github_patch_gaps"
	gapPatchBudget    = "patch_budget"
	gapPatchRedaction = "patch_redaction"
	gapPatchMissing   = "patch_unavailable"
	gapAnchorSource   = "anchor_source"
	gapNoAnchorPatch  = "no_patch_for_anchor"
	gapNoMatchingLine = "no_matching_changed_line"
)

func missingPatchGap(kind string) string {
	switch kind {
	case gapGitHubPatch:
		return "GitHub omitted or truncated this file's patch, so the anchor could not be checked against the frozen change."
	case gapPatchBudget:
		return "This file's complete patch exceeded the review evidence budget, so the anchor could not be checked against the frozen change."
	case gapPatchRedaction:
		return "This file's patch was withheld because masking a recognizable credential invalidated its line ranges, so the anchor could not be checked against the frozen change."
	default:
		return "The frozen change has no usable patch for this file, so the anchor could not be checked against it."
	}
}

func relevantChange(files []changedFile, anchor sourceExcerpt) findingChange {
	old := anchor.Location.Side == "old"
	missing, compared := "", false
	for _, file := range files {
		// GitHub reports a renamed file under its new name with a previous path.
		path := file.Path
		if old && file.PreviousPath != "" {
			path = file.PreviousPath
		}
		if path != anchor.Location.Path || (old && file.Status == "added") || (!old && file.Status == "removed") {
			continue
		}
		if file.Patch == "" {
			if missing == "" {
				missing = file.PatchGap
				if missing == "" {
					missing = gapPatchMissing
				}
			}
			continue
		}
		// A recorded missing patch is reported even when the anchor source has a gap.
		if anchor.Gap != "" {
			continue
		}
		compared = true
		if patch, line := matchingChange(file.Patch, anchor, old); patch != "" {
			return findingChange{Status: file.Status, Line: line, Patch: patch}
		}
	}
	switch {
	case missing != "":
		return findingChange{GapKind: missing, Gap: missingPatchGap(missing)}
	case anchor.Gap != "":
		return findingChange{GapKind: gapAnchorSource, Gap: "The anchor source could not be checked against the frozen change."}
	case compared:
		return findingChange{GapKind: gapNoMatchingLine,
			Gap: "The frozen patch for this file is available, but no changed line in it matches the anchor source and side."}
	default:
		return findingChange{GapKind: gapNoAnchorPatch, Gap: "The frozen change records no patch for the anchor path and side."}
	}
}

var changeHunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

// Check exact changed lines against the pinned blob. A file-level anchor uses
// the first matching changed line in its complete, bounded file excerpt.
func matchingChange(patch string, anchor sourceExcerpt, old bool) (string, int) {
	if anchor.First <= 0 || anchor.Last < anchor.First {
		return "", 0
	}
	requestedLine, valid := sourceLine(anchor.Location.Line)
	if !valid {
		return "", 0
	}
	text := anchor.Text
	if expected := anchor.Last - anchor.First + 1; strings.HasSuffix(text, "\n") && strings.Count(text, "\n")+1 > expected {
		text = strings.TrimSuffix(text, "\n")
	}
	source := strings.Split(text, "\n")
	var oldLine, newLine int
	for i, line := range strings.Split(patch, "\n") {
		if match := changeHunkHeader.FindStringSubmatch(line); match != nil {
			oldLine, _ = strconv.Atoi(match[1])
			newLine, _ = strconv.Atoi(match[2])
			continue
		}
		number, prefix := newLine, "+"
		if old {
			number, prefix = oldLine, "-"
		}
		if strings.HasPrefix(line, prefix) && (requestedLine == 0 || requestedLine == number) &&
			number >= anchor.First && number-anchor.First < len(source) && source[number-anchor.First] == line[1:] {
			text, _, _ := boundedSource(patch, i+1)
			return text, number
		}
		switch {
		case strings.HasPrefix(line, " "):
			oldLine++
			newLine++
		case strings.HasPrefix(line, "-"):
			oldLine++
		case strings.HasPrefix(line, "+"):
			newLine++
		}
	}
	return "", 0
}
