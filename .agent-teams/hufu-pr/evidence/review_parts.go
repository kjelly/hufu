package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
)

const (
	maxReviewPartBytes = 32 << 10
	maxReviewParts     = 16
	reviewDiffHeading  = "Changed files and unified patches\n"
	missingPatch       = "Patch unavailable.\n"
	oversizeLineGap    = "Individual diff lines in %d patches exceeded the per-part budget. Affected paths are recorded in the scope receipt."
)

type reviewFile struct {
	path   string
	header string
	patch  string
}

func prepareReviewEvidence(scope *prScope, metadata pullRequest, pages [][]changedFile) ([]byte, []reviewFile, []changedFile, error) {
	// Later files can declare a credential that occurs bare in an earlier
	// patch. Discover across the whole snapshot before sizing any record.
	var secrets utils.SecretRedactionScope
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := secrets.DiscoverJSON(metadataJSON); err != nil {
		return nil, nil, nil, err
	}
	for _, page := range pages {
		for _, file := range page {
			secrets.DiscoverText(file.Path)
			secrets.DiscoverText(file.PreviousPath)
			secrets.DiscoverText(file.Status)
			secrets.DiscoverText(file.Patch)
		}
	}
	if !secrets.Complete() {
		return nil, nil, nil, fmt.Errorf("PR evidence exceeds the credential discovery budget")
	}
	masked := false
	redact := func(value string) string {
		safe := secrets.RedactText(value)
		masked = masked || safe != value
		return safe
	}
	header, err := evidenceHeader(scope, metadata, redact)
	if err != nil {
		return nil, nil, nil, err
	}
	// renderDiff records its own patch-specific counts. Keep a separate
	// general notice only for masking outside those patches.
	files, changes, err := renderDiff(scope, pages, maxEvidenceBytes-len(header), redact, func(value string) string { return secrets.RedactText(value) })
	if masked {
		addEvidenceGap(scope, "evidence_redaction", "Recognizable credentials were masked in PR metadata or file headers.")
	}
	return header, files, changes, err
}

func writeReviewEvidence(workspace string, scope prScope, header string, files []reviewFile, changes []changedFile, models []string) (result, error) {
	identity := evidenceIdentity(scope)
	metadata := strings.TrimPrefix(header, identity)
	// Account for the identity and numbering on every part, plus the diff
	// heading on parts with patches. The acquisition budget still applies to
	// the original inventory and patches before headings are repeated.
	// Reserve room for the oversized-line gap, which is added after the parts are cut.
	reserved := scope
	reserved.Gaps = append(append([]string(nil), scope.Gaps...), fmt.Sprintf(oversizeLineGap, maxFiles))
	reserved.GapFacts = append(append([]evidenceGap(nil), scope.GapFacts...), evidenceGap{Kind: "oversized_diff_line", Counts: []int{maxFiles}})
	gapBytes := len(evidenceGapNotes(scope)) + len(evidenceGapNotes(reserved))
	budget := maxReviewPartBytes - len(identity) - len(reviewPartLabel(maxReviewParts, maxReviewParts)) - len(reviewDiffHeading) - gapBytes
	var parts []string
	var body strings.Builder
	flush := func() {
		parts = append(parts, body.String())
		body.Reset()
	}
	for _, line := range strings.SplitAfter(metadata, "\n") {
		if len(line) > budget {
			return result{}, fmt.Errorf("PR metadata record exceeds the review part budget")
		}
		if body.Len()+len(line) > budget {
			flush()
		}
		body.WriteString(line)
	}
	body.WriteString(reviewDiffHeading)

	omitted := 0
	for _, file := range files {
		maxPatch := budget - len(file.header)
		if maxPatch < len(missingPatch) {
			return result{}, fmt.Errorf("PR file inventory entry exceeds the review part budget")
		}
		patches, skipped, err := reviewPatchParts(file.patch, maxPatch)
		if err != nil {
			return result{}, err
		}
		if skipped {
			omitted++
			scope.UnavailableFiles = append(scope.UnavailableFiles, file.path)
		}
		for _, patch := range patches {
			if body.Len()+len(file.header)+len(patch) > budget+len(reviewDiffHeading) {
				flush()
				body.WriteString(reviewDiffHeading)
			}
			body.WriteString(file.header)
			body.WriteString(patch)
		}
	}
	flush()
	if len(parts) > maxReviewParts {
		return result{}, fmt.Errorf("PR review requires more than %d bounded evidence parts", maxReviewParts)
	}
	if omitted > 0 {
		addEvidenceGap(&scope, "oversized_diff_line", fmt.Sprintf(oversizeLineGap, omitted), omitted)
	}
	index := crossFileIndex(changes)
	for i, part := range parts {
		prefix := identity
		if len(parts) > 1 {
			prefix += reviewPartLabel(i+1, len(parts))
			if len(prefix)+len(index)+len(part)+len(evidenceGapNotes(scope)) <= maxReviewPartBytes {
				prefix += index
			}
		}
		spare := maxReviewPartBytes - len(prefix) - len(part) - len(evidenceGapNotes(scope))
		parts[i] = prefix + numberReviewLines(part, spare)
	}
	return writeEvidence(workspace, scope, parts, models, changes)
}

// Add coordinates only to the reviewer view after splitting. A local @@
// header starts each fragment. Metadata is quoted and cannot start a hunk.
// Keep the original diff markers and never spend bytes reserved for source.
func numberReviewLines(part string, spare int) string {
	var out strings.Builder
	var oldLine, newLine int
	inHunk := false
	for part != "" && spare > 0 {
		row, rest, _ := strings.Cut(part, "\n")
		label := ""
		switch {
		case strings.HasPrefix(row, "@@ "):
			inHunk = false
			if m := hunkHeader.FindStringSubmatch(row); m != nil {
				oldLine, _ = strconv.Atoi(m[1])
				newLine, _ = strconv.Atoi(m[3])
				oldCount, newCount := hunkCount(m[2]), hunkCount(m[4])
				inHunk = (oldLine > 0 || oldCount == 0) && (newLine > 0 || newCount == 0) &&
					oldLine <= math.MaxInt32-oldCount+1 && newLine <= math.MaxInt32-newCount+1
			}
		case inHunk && strings.HasPrefix(row, "+"):
			label = fmt.Sprintf("[new %d] ", newLine)
			newLine++
		case inHunk && strings.HasPrefix(row, "-"):
			label = fmt.Sprintf("[old %d] ", oldLine)
			oldLine++
		case inHunk && strings.HasPrefix(row, " "):
			label = fmt.Sprintf("[old %d new %d] ", oldLine, newLine)
			oldLine++
			newLine++
		case !strings.HasPrefix(row, "\\"):
			inHunk = false
		}
		if len(label) <= spare && !strings.Contains(row, "[REDACTED]") && !strings.Contains(row, "[diff line omitted:") {
			out.WriteString(label)
			spare -= len(label)
		}
		out.WriteString(part[:len(part)-len(rest)])
		part = rest
	}
	out.WriteString(part)
	return out.String()
}

func reviewPartLabel(index, total int) string {
	return "Evidence part " + evidencePartBinding(index, total) + "\n"
}

func evidencePartBinding(index, total int) string {
	return fmt.Sprintf("%d of %d", index, total)
}

// Keep even heavily escaped metadata as complete, independently readable records.
func appendReviewMetadata(data []byte, label, value string) []byte {
	const excerptBytes = 4 << 10
	if len(strconv.Quote(value)) <= maxCheckDetail {
		return fmt.Appendf(data, "%s: %q\n", label, value)
	}
	for index := 1; value != ""; index++ {
		cut := len(value)
		if cut > excerptBytes {
			cut = excerptBytes
		}
		for cut < len(value) && !utf8.RuneStart(value[cut]) {
			cut--
		}
		data = fmt.Appendf(data, "%s (excerpt %d): %q\n", label, index, value[:cut])
		value = value[cut:]
	}
	return data
}

func reviewPatchParts(patch string, budget int) ([]string, bool, error) {
	if len(patch) <= budget {
		return []string{patch}, false, nil
	}
	var parts []string
	var part strings.Builder
	appendHunk := func(hunk string) {
		if part.Len()+len(hunk) > budget {
			parts = append(parts, part.String())
			part.Reset()
		}
		part.WriteString(hunk)
	}
	omitted := false
	// Only validated unified patches reach this path. Hunk body lines always
	// start with a diff marker, so a bare @@ line starts a new hunk.
	for patch != "" {
		end := len(patch)
		if next := strings.Index(patch, "\n@@ "); next >= 0 {
			end = next + 1
		}
		hunk := patch[:end]
		patch = patch[end:]
		if len(hunk) <= budget {
			appendHunk(hunk)
			continue
		}
		fragments, skipped, err := splitReviewHunk(hunk, budget)
		if err != nil {
			return nil, false, err
		}
		for _, fragment := range fragments {
			appendHunk(fragment)
		}
		omitted = omitted || skipped
	}
	return append(parts, part.String()), omitted, nil
}

func splitReviewHunk(hunk string, budget int) ([]string, bool, error) {
	const noNewline = "\\ No newline at end of file\n"
	const omission = "[diff line omitted: exceeds evidence part budget]\n"
	header, rest, _ := strings.Cut(hunk, "\n")
	match := hunkHeader.FindStringSubmatch(header)
	if len(match) != 5 {
		return nil, false, fmt.Errorf("invalid PR hunk header in review evidence")
	}
	oldStart, oldErr := strconv.Atoi(match[1])
	newStart, newErr := strconv.Atoi(match[3])
	oldLength, newLength := hunkCount(match[2]), hunkCount(match[4])
	if oldErr != nil || newErr != nil || oldLength < 0 || newLength < 0 || oldStart >= math.MaxInt-oldLength || newStart >= math.MaxInt-newLength {
		return nil, false, fmt.Errorf("PR hunk coordinates exceed the supported range")
	}
	// A zero-count range is anchored on the line before the insertion or
	// deletion. Track the next line on each side while consuming the diff.
	if oldLength == 0 {
		oldStart++
	}
	if newLength == 0 {
		newStart++
	}
	var parts []string
	var body strings.Builder
	oldCount, newCount := 0, 0
	fragmentHeader := func(oldCount, newCount int) string {
		oldRange, newRange := oldStart, newStart
		if oldCount == 0 {
			oldRange--
		}
		if newCount == 0 {
			newRange--
		}
		return fmt.Sprintf("Fragment of %s\n@@ -%d,%d +%d,%d @@\n", header, oldRange, oldCount, newRange, newCount)
	}
	flush := func() {
		parts = append(parts, fragmentHeader(oldCount, newCount)+body.String())
		oldStart, newStart = oldStart+oldCount, newStart+newCount
		oldCount, newCount = 0, 0
		body.Reset()
	}
	omitted := false
	for rest != "" {
		line, remaining, _ := strings.Cut(rest, "\n")
		line += "\n"
		rest = remaining
		marker := ""
		if strings.HasPrefix(rest, noNewline) {
			marker = noNewline
			rest = strings.TrimPrefix(rest, noNewline)
		}
		prefix := line[0]
		oldDelta, newDelta := 0, 0
		if prefix == '-' || prefix == ' ' {
			oldDelta = 1
		}
		if prefix == '+' || prefix == ' ' {
			newDelta = 1
		}
		fits := func() bool {
			return len(fragmentHeader(oldCount+oldDelta, newCount+newDelta))+body.Len()+len(line)+len(marker) <= budget
		}
		if body.Len() > 0 && !fits() {
			flush()
		}
		if !fits() {
			line = string(prefix) + omission
			omitted = true
			if !fits() {
				return nil, false, fmt.Errorf("PR hunk heading leaves no room for bounded patch lines")
			}
		}
		body.WriteString(line)
		body.WriteString(marker)
		oldCount += oldDelta
		newCount += newDelta
	}
	flush()
	return parts, omitted, nil
}
