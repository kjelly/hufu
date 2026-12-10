package main

import (
	"bytes"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/tools"
)

const (
	defaultMaxSourceSnapshotBytes  = 384 * 1024
	defaultMaxReviewInputTokens    = 16_000
	reviewInputFramingTokens       = 256
	maxRelatedSnapshotContentBytes = 64 * 1024
)

type batchPart struct {
	path  string
	diff  []byte
	lines int
}

// Budget one token per UTF-8 byte, including text that falls back to byte
// tokens. Per-item framing is budgeted separately.
func estimateReviewInputTokens(byteCount int) int {
	return byteCount
}

func estimateReviewItemTokens(diff, source, inventory int) int {
	return reviewInputFramingTokens + estimateReviewInputTokens(diff+source+inventory)
}

func boundReviewBatches(artifactRoot, outputDir string, batches []*batch, snapshot *reviewSourceSnapshot, config Config, route string, verification *documentationVerification) ([]*batch, error) {
	var result []*batch
	next := func() (int, error) {
		if config.MaxWorksetItems > 0 && len(result) >= config.MaxWorksetItems {
			return 0, fmt.Errorf("scope_too_large: source partitioning exceeds max_workset_items=%d; remediation: narrow review.scope or split the review run", config.MaxWorksetItems)
		}
		return len(result), nil
	}
	accept := func(current *batch, _ []sourceEvidence) error {
		result = append(result, current)
		return nil
	}
	for _, current := range batches {
		if err := visitBoundReviewBatch(current, artifactRoot, outputDir, snapshot, config, route, verification, next, accept); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func visitBoundReviewBatch(current *batch, artifactRoot, outputDir string, snapshot *reviewSourceSnapshot, config Config, route string, verification *documentationVerification, next func() (int, error), accept func(*batch, []sourceEvidence) error) error {
	index, err := next()
	if err != nil {
		return err
	}
	key := fmt.Sprintf("unit-%04d", index)
	partition := filepath.Join(route, "batches", key)
	if snapshot.identity == nil {
		directory := filepath.Join(outputDir, "batches", key)
		partition, err = filepath.Rel(artifactRoot, directory)
		if err != nil {
			return fmt.Errorf("identify source snapshot partition: %w", err)
		}
	}
	// Keep caller/test content in every partition, while leaving most of each
	// finite item budget for primary source, inventory, and diff evidence.
	relatedBudget := maxRelatedSnapshotContentBytes
	if cap := config.MaxSourceSnapshotBytes / 8; cap < relatedBudget {
		relatedBudget = cap
	}
	if cap := config.MaxReviewInputTokens / 8; cap < relatedBudget {
		relatedBudget = cap
	}
	var primary []sourceEvidence
	source, inventory, err := snapshot.bundleDataWithPrimary(filepath.ToSlash(partition), current.paths, current.sourceScopes, relatedBudget, &primary)
	if err != nil {
		return err
	}
	reportTokens, reportBytes := 0, 0
	if verification != nil {
		entry := &item{Key: key, TouchedPaths: current.paths, Bindings: make(map[string]string)}
		report, reportErr := itemReferenceReportData(route, entry, *verification)
		if reportErr != nil {
			return reportErr
		}
		reportBytes = len(report)
		reportTokens = estimateReviewInputTokens(reportBytes)
	}
	tokens := estimateReviewItemTokens(current.diff.Len(), len(source), len(inventory)) + reportTokens
	excess := tokens - config.MaxReviewInputTokens
	if sourceExcess := len(source) - config.MaxSourceSnapshotBytes; sourceExcess > excess {
		excess = sourceExcess
	}
	if excess > 0 && relatedBudget > 0 {
		// Related source needs section framing as well as content bytes.
		// Recover space from optional content before partitioning primary
		// source. The inventory still identifies omitted candidates.
		reduced := relatedBudget - excess
		if reduced < 0 {
			reduced = 0
		}
		compactSource, compactInventory, compactErr := snapshot.bundleDataWithPrimary(filepath.ToSlash(partition), current.paths, current.sourceScopes, reduced, &primary)
		if compactErr != nil {
			return compactErr
		}
		compactTokens := estimateReviewItemTokens(current.diff.Len(), len(compactSource), len(compactInventory)) + reportTokens
		if len(compactSource) < len(source) || compactTokens < tokens {
			source, inventory, tokens, relatedBudget = compactSource, compactInventory, compactTokens, reduced
		}
	}
	if len(source) <= config.MaxSourceSnapshotBytes && tokens <= config.MaxReviewInputTokens {
		current.sourceBundle = source
		current.evidenceInventory = inventory
		current.relatedBudget = relatedBudget
		return accept(current, primary)
	}
	var left, right *batch
	if len(current.paths) > 1 {
		left, right = splitReviewBatch(current)
	}
	diffTokens := estimateReviewInputTokens(current.diff.Len())
	// A line that alone nearly fills the item is cut through; smaller lines
	// are handled by dividing their source first.
	cutLines := diffTokens > config.MaxReviewInputTokens*3/4
	if left == nil && len(current.paths) == 1 && diffTokens > config.MaxReviewInputTokens/4 {
		first, second := splitReviewBatch(current)
		if first == nil {
			first, second = splitDiffFragmentAt(current, cutLines)
		}
		if first != nil && (partitionAlignedHunkSource(current, first, second, snapshot) || alignFragmentSource(current, first, second, snapshot)) {
			left = first
			right = second
		}
	}
	// For a single file with a small patch and a large head snapshot, divide
	// the snapshot first. Splitting its hunks first would allocate a full
	// copy of that same snapshot for every small hunk.
	if left == nil && diffTokens > config.MaxReviewInputTokens/2 {
		left, right = splitReviewBatch(current)
		if left == nil {
			left, right = splitDiffFragmentAt(current, cutLines)
		}
	}
	if left == nil {
		left, right, err = splitPrimarySource(current, snapshot)
		if err != nil {
			return err
		}
	}
	if left == nil {
		left, right = splitReviewBatch(current)
	}
	if left == nil {
		left, right = splitDiffFragment(current)
	}
	if left == nil {
		return oversizedReviewInputError(current, source, inventory, reportBytes, tokens, config)
	}
	if err := visitBoundReviewBatch(left, artifactRoot, outputDir, snapshot, config, route, verification, next, accept); err != nil {
		return err
	}
	return visitBoundReviewBatch(right, artifactRoot, outputDir, snapshot, config, route, verification, next, accept)
}

func cloneReviewBatch(current *batch) *batch {
	result := &batch{lens: current.lens, paths: append([]string(nil), current.paths...), pathSeen: make(map[string]struct{}), lines: current.lines, parts: append([]batchPart(nil), current.parts...), preamble: current.preamble, sourceScopes: make(map[string][]tools.ArtifactByteRange)}
	result.diff.Write(current.diff.Bytes())
	for _, path := range current.paths {
		result.pathSeen[path] = struct{}{}
	}
	for path, spans := range current.sourceScopes {
		result.sourceScopes[path] = append([]tools.ArtifactByteRange{}, spans...)
	}
	return result
}

// Split by path or, for a patch that needs its own budget, by diff hunk.
func splitReviewBatch(current *batch) (*batch, *batch) {
	if len(current.parts) < 2 {
		return nil, nil
	}
	left := &batch{lens: current.lens, pathSeen: make(map[string]struct{}), preamble: current.preamble, sourceScopes: make(map[string][]tools.ArtifactByteRange)}
	right := &batch{lens: current.lens, pathSeen: make(map[string]struct{}), preamble: current.preamble, sourceScopes: make(map[string][]tools.ArtifactByteRange)}
	for _, target := range []*batch{left, right} {
		target.diff.WriteString(current.preamble)
		target.lines = bytes.Count([]byte(current.preamble), []byte("\n"))
	}
	leftPaths := make(map[string]struct{})
	for _, path := range current.paths[:len(current.paths)/2] {
		leftPaths[path] = struct{}{}
	}
	for index, part := range current.parts {
		_, onLeft := leftPaths[part.path]
		if len(current.paths) == 1 {
			onLeft = index < len(current.parts)/2
		}
		target := right
		if onLeft {
			target = left
		}
		target.add(part.path, part.diff, part.lines)
		if scopes, ok := current.sourceScopes[part.path]; ok {
			target.sourceScopes[part.path] = append([]tools.ArtifactByteRange{}, scopes...)
		}
	}
	return left, right
}

// When both children are adjacent hunks of one head-aligned patch, split the
// primary interval at their boundary. Each range keeps its changed lines
// and surrounding context; together the ranges retain the original interval.
// Incompatible patch revisions and unverified coordinates keep full context.
func partitionAlignedHunkSource(current, left, right *batch, snapshot *reviewSourceSnapshot) bool {
	if len(left.parts) == 0 || len(right.parts) == 0 {
		return false
	}
	path := current.paths[0]
	data, err := snapshot.readRegularFile(path)
	if err != nil || len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	span := tools.ArtifactByteRange{Start: 0, End: int64(len(data))}
	if assigned, ok := current.sourceScopes[path]; ok {
		if len(assigned) != 1 {
			return false
		}
		span = assigned[0]
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	offsets := make([]int64, len(lines)+1)
	for index, line := range lines {
		offsets[index+1] = offsets[index] + int64(len(line))
	}
	var patchHeader []byte
	var leftEnd, rightStart, lastEnd int
	parts := append(append([]batchPart{}, left.parts...), right.parts...)
	for index, part := range parts {
		header, hunk, ok := bytes.Cut(part.diff, []byte("\n@@ "))
		if !ok || (index > 0 && !bytes.Equal(header, patchHeader)) {
			return false
		}
		patchHeader = header
		start, end, matches := headHunkLines(hunk, lines)
		if !matches || offsets[start] < span.Start || offsets[end] > span.End || start < lastEnd {
			return false
		}
		if index == len(left.parts)-1 {
			leftEnd = end
		}
		if index == len(left.parts) {
			rightStart = start
		}
		lastEnd = end
	}
	boundary := (leftEnd + rightStart) / 2
	if offsets[boundary] <= span.Start || offsets[boundary] >= span.End {
		return false
	}
	leftLimit := offsets[boundary]
	if boundary+3 < len(offsets) && offsets[boundary+3] < span.End {
		leftLimit = offsets[boundary+3]
	}
	rightLimit := offsets[boundary]
	if boundary >= 3 && offsets[boundary-3] > span.Start {
		rightLimit = offsets[boundary-3]
	}
	left.sourceScopes[path] = []tools.ArtifactByteRange{{Start: span.Start, End: leftLimit}}
	right.sourceScopes[path] = []tools.ArtifactByteRange{{Start: rightLimit, End: span.End}}
	return true
}

func headHunkLines(hunk []byte, source [][]byte) (start, end int, matches bool) {
	header, body, ok := bytes.Cut(hunk, []byte("\n"))
	fields := strings.Fields(string(header))
	if !ok || len(fields) < 3 || fields[2] != "@@" {
		return 0, 0, false
	}
	line, count := diffFragmentRange(fields[1], "+")
	if count < 0 {
		return 0, 0, false
	}
	start = line
	if count > 0 {
		start--
	}
	end = start + count
	if end > len(source) {
		return 0, 0, false
	}
	index := start
	for _, line := range bytes.SplitAfter(body, []byte("\n")) {
		if len(line) == 0 || line[0] == '-' || bytes.HasPrefix(line, []byte(`\ No newline at end of file`)) {
			continue
		}
		if (line[0] != '+' && line[0] != ' ') || index >= end || !bytes.Equal(bytes.TrimSuffix(line[1:], []byte("\n")), bytes.TrimSuffix(source[index], []byte("\n"))) {
			return 0, 0, false
		}
		index++
	}
	return start, end, index == end
}

// Partition the largest primary interval. Go declaration starts within the
// middle half are preferred; a large declaration falls back to original line
// boundaries. A source line with no usable boundary can be split at a UTF-8
// rune. Overlap supplies adjacent context but always makes progress.
func splitPrimarySource(current *batch, snapshot *reviewSourceSnapshot) (*batch, *batch, error) {
	var chosen string
	var chosenData []byte
	var chosenSpans []tools.ArtifactByteRange
	chosenIndex := -1
	largest := int64(0)
	for _, path := range current.paths {
		data, err := snapshot.readRegularFile(path)
		if err != nil {
			continue
		} // unavailable/nonregular evidence is inventoried, not fabricated.
		spans, ok := current.sourceScopes[path]
		if !ok && len(data) > 0 {
			spans = []tools.ArtifactByteRange{{Start: 0, End: int64(len(data))}}
		}
		for index, span := range spans {
			if span.End-span.Start > largest {
				chosen, chosenData, chosenSpans, chosenIndex, largest = path, data, spans, index, span.End-span.Start
			}
		}
	}
	if chosenIndex < 0 {
		return nil, nil, nil
	}
	span := chosenSpans[chosenIndex]
	middle := span.Start + (span.End-span.Start)/2
	lower, upper := span.Start+(span.End-span.Start)/4, span.End-(span.End-span.Start)/4
	boundary := int64(-1)
	if strings.HasSuffix(chosen, ".go") {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, chosen, chosenData, parser.SkipObjectResolution)
		if err == nil {
			for _, declaration := range file.Decls {
				candidate := int64(fset.Position(declaration.Pos()).Offset)
				if candidate > lower && candidate < upper && (boundary < 0 || absSourceOffset(candidate-middle) < absSourceOffset(boundary-middle)) {
					boundary = candidate
				}
			}
		}
	}
	if boundary < 0 {
		for index := int(middle); index < int(span.End)-1; index++ {
			if chosenData[index] == '\n' {
				boundary = int64(index + 1)
				break
			}
		}
	}
	if boundary < 0 && utf8.Valid(chosenData) && bytes.IndexByte(chosenData, 0) < 0 {
		boundary = middle
		for boundary < span.End && !utf8.RuneStart(chosenData[boundary]) {
			boundary++
		}
	}
	if boundary <= span.Start || boundary >= span.End {
		return nil, nil, nil
	}
	// Three source lines of overlap, limited to a quarter of this interval so
	// pathological long lines cannot reproduce the unchanged parent interval.
	leftEnd, rightStart := boundary, boundary
	for lines, index := 0, int(boundary); index < int(upper) && lines < 3; index++ {
		if chosenData[index] == '\n' {
			leftEnd = int64(index + 1)
			lines++
		}
	}
	for lines, index := 0, int(boundary)-2; index >= int(lower) && lines < 3; index-- {
		if chosenData[index] == '\n' {
			rightStart = int64(index + 1)
			lines++
		}
	}
	left, right := cloneReviewBatch(current), cloneReviewBatch(current)
	leftSpans := append([]tools.ArtifactByteRange{}, chosenSpans[:chosenIndex]...)
	leftSpans = append(leftSpans, tools.ArtifactByteRange{Start: span.Start, End: leftEnd})
	rightSpans := []tools.ArtifactByteRange{{Start: rightStart, End: span.End}}
	rightSpans = append(rightSpans, chosenSpans[chosenIndex+1:]...)
	left.sourceScopes[chosen], right.sourceScopes[chosen] = leftSpans, rightSpans
	return left, right, nil
}

func absSourceOffset(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

// A very large new-file hunk also needs bounded diff evidence. Fragments retain
// the original patch header and hunk header, and explicitly identify their
// original patch byte interval; they are evidence, not executable patches.
func splitDiffFragment(current *batch) (*batch, *batch) {
	return splitDiffFragmentAt(current, true)
}

// A cut through one physical line is allowed only when the caller has no
// better option; line-aligned cuts are always preferred.
func splitDiffFragmentAt(current *batch, allowMidLine bool) (*batch, *batch) {
	data := current.diff.Bytes()
	if len(data) < 256 {
		return nil, nil
	}
	start := bytes.Index(data, []byte("\n@@ ")) + 1
	headerEnd := 0
	if start > 0 {
		if end := bytes.IndexByte(data[start:], '\n'); end >= 0 {
			headerEnd = start + end + 1
		}
	}
	body := data[headerEnd:]
	state, stripped, tracked := diffFragmentState{}, body, false
	if headerEnd > 0 {
		state, stripped, tracked = parseDiffFragmentMarker(string(data[start:headerEnd]), body)
	}
	markerLen := len(body) - len(stripped)
	body = stripped
	cut := diffFragmentCut(body)
	midLine := false
	if cut == 0 && tracked && allowMidLine {
		// A single physical line is larger than any line-aligned fragment.
		cut = diffMidLineCut(body)
		midLine = cut > 0
	}
	if cut == 0 {
		return nil, nil
	}
	leftHeader, rightHeader, splitHunk := "", "", false
	if !midLine && markerLen == 0 {
		leftHeader, rightHeader, splitHunk = splitDiffHunkHeader(string(data[start:headerEnd]), body[:cut])
	}
	left, right := cloneReviewBatch(current), cloneReviewBatch(current)
	for index, target := range []*batch{left, right} {
		target.diff.Reset()
		from := 0
		to := cut
		fragment := state
		if index == 1 {
			from = cut
			to = len(body)
			fragment = state.advance(body[:cut])
			fragment.bodyStart = state.bodyStart + cut
		}
		if splitHunk {
			target.diff.Write(data[:start])
			if index == 0 {
				target.diff.WriteString(leftHeader)
			} else {
				target.diff.WriteString(rightHeader)
			}
		} else {
			target.diff.Write(data[:headerEnd])
			offset := headerEnd + markerLen
			if tracked {
				endsMid := !bytes.HasSuffix(body[from:to], []byte("\n"))
				target.diff.WriteString(fragment.marker(offset+from, offset+to, state.bodyStart+to, endsMid))
			} else {
				fmt.Fprintf(&target.diff, "# review_diff_fragment original_parent_bytes=[%d,%d)\n", offset+from, offset+to)
			}
		}
		target.diff.Write(body[from:to])
		target.lines = bytes.Count(target.diff.Bytes(), []byte("\n"))
		target.parts = nil
		if splitHunk && len(current.paths) == 1 {
			target.parts = []batchPart{{path: current.paths[0], diff: target.diff.Bytes(), lines: target.lines}}
		}
	}
	if left.diff.Len() >= len(data) || right.diff.Len() >= len(data) {
		return nil, nil
	}
	return left, right
}

func diffFragmentCut(body []byte) int {
	middle := len(body) / 2
	marker := []byte(`\ No newline at end of file`)
	// Keep a missing-newline marker in the fragment that contains its line.
	for cursor := middle; cursor < len(body); {
		newline := bytes.IndexByte(body[cursor:], '\n')
		if newline < 0 {
			break
		}
		cursor += newline + 1
		if cursor < len(body) && !bytes.HasPrefix(body[cursor:], marker) {
			return cursor
		}
	}
	// A long final line can occupy the entire second half of the diff.
	for cursor := middle; cursor > 0; {
		newline := bytes.LastIndexByte(body[:cursor], '\n')
		if newline < 0 {
			break
		}
		if !bytes.HasPrefix(body[newline+1:], marker) {
			return newline + 1
		}
		cursor = newline
	}
	return 0
}

// Write a valid header for each fragment so original line coordinates remain
// available when a single Git hunk exceeds the review item budget.
func splitDiffHunkHeader(header string, first []byte) (string, string, bool) {
	fields := strings.Fields(header)
	if len(fields) < 4 || fields[0] != "@@" || fields[3] != "@@" {
		return "", "", false
	}
	oldStart, oldCount := diffFragmentRange(fields[1], "-")
	newStart, newCount := diffFragmentRange(fields[2], "+")
	leftOld, leftNew := 0, 0
	for _, line := range bytes.Split(first, []byte("\n")) {
		if len(line) == 0 || line[0] == '\\' {
			continue
		}
		switch line[0] {
		case '-':
			leftOld++
		case '+':
			leftNew++
		case ' ':
			leftOld++
			leftNew++
		default:
			return "", "", false
		}
	}
	if leftOld > oldCount || leftNew > newCount || (leftOld == oldCount && leftNew == newCount) {
		return "", "", false
	}
	// An empty range names the preceding line rather than the first line.
	splitRange := func(start, count, left int) (int, int) {
		if count == 0 {
			return start, start
		}
		if left == 0 {
			return start - 1, start
		}
		if left == count {
			return start, start + left - 1
		}
		return start, start + left
	}
	leftOldStart, rightOldStart := splitRange(oldStart, oldCount, leftOld)
	leftNewStart, rightNewStart := splitRange(newStart, newCount, leftNew)
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", leftOldStart, leftOld, leftNewStart, leftNew),
		fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", rightOldStart, oldCount-leftOld, rightNewStart, newCount-leftNew), true
}

func diffFragmentRange(field, sign string) (int, int) {
	if !strings.HasPrefix(field, sign) {
		return 0, -1
	}
	start, count, hasCount := strings.Cut(field[len(sign):], ",")
	if !hasCount {
		count = "1"
	}
	line, lineErr := strconv.Atoi(start)
	n, countErr := strconv.Atoi(count)
	if lineErr != nil || countErr != nil || line < 0 || n < 0 || (n > 0 && line == 0) || line+n < line {
		return 0, -1
	}
	return line, n
}
