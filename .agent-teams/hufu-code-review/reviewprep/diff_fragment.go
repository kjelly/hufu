package main

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/tools"
)

const diffFragmentMarkerPrefix = "# review_diff_fragment "

var noNewlineMarker = []byte(`\ No newline at end of file`)

// diffFragmentState describes where a fragment sits inside the original hunk
// body. Offsets are bytes of that body; lines are original file coordinates of
// the line that contains the fragment's first byte.
type diffFragmentState struct {
	bodyStart int
	oldLine   int
	newLine   int
	origin    byte
	midLine   bool
	// lineOffset counts content bytes of the continued line, after its
	// diff prefix, that precede this fragment.
	lineOffset int
}

// Remove a leading fragment marker and return the state it records. A diff
// without a marker is an original hunk whose state comes from its hunk header.
func parseDiffFragmentMarker(hunkHeader string, body []byte) (diffFragmentState, []byte, bool) {
	fields := strings.Fields(hunkHeader)
	var state diffFragmentState
	if len(fields) < 4 || fields[0] != "@@" || fields[3] != "@@" {
		return state, body, false
	}
	oldStart, oldCount := diffFragmentRange(fields[1], "-")
	newStart, newCount := diffFragmentRange(fields[2], "+")
	if oldCount < 0 || newCount < 0 {
		return state, body, false
	}
	state.oldLine, state.newLine = oldStart, newStart
	if oldCount == 0 {
		state.oldLine++
	}
	if newCount == 0 {
		state.newLine++
	}
	if !bytes.HasPrefix(body, []byte(diffFragmentMarkerPrefix)) {
		return state, body, true
	}
	end := bytes.IndexByte(body, '\n')
	if end < 0 {
		return state, body, false
	}
	seen := 0
	for _, field := range strings.Fields(string(body[len(diffFragmentMarkerPrefix):end])) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "hunk_body_bytes":
			start, _, _ := strings.Cut(strings.TrimPrefix(value, "["), ",")
			if n, err := strconv.Atoi(start); err == nil {
				state.bodyStart = n
				seen++
			}
		case "old_line":
			if n, err := strconv.Atoi(value); err == nil {
				state.oldLine = n
				seen++
			}
		case "new_line":
			if n, err := strconv.Atoi(value); err == nil {
				state.newLine = n
				seen++
			}
		case "line_origin":
			origin, ok := map[string]byte{"none": 0, "+": '+', "-": '-', "context": ' '}[value]
			if ok {
				state.origin = origin
				seen++
			}
		case "line_offset":
			if n, err := strconv.Atoi(value); err == nil {
				state.lineOffset = n
				seen++
			}
		case "starts_mid_line":
			state.midLine = value == "true"
			seen++
		}
	}
	if seen != 6 {
		// A marker from an older revision does not carry coordinates.
		return state, body, false
	}
	return state, body[end+1:], true
}

// Advance the original coordinates over data, which begins in state.
func (s diffFragmentState) advance(data []byte) diffFragmentState {
	for len(data) > 0 {
		line := data
		complete := false
		if end := bytes.IndexByte(data, '\n'); end >= 0 {
			line, complete = data[:end+1], true
		}
		data = data[len(line):]
		origin := line[0]
		if s.midLine {
			origin = s.origin
		}
		if !complete {
			if s.midLine {
				s.lineOffset += len(line)
			} else {
				s.lineOffset = len(line) - 1
			}
			s.origin, s.midLine = origin, true
			return s
		}
		switch origin {
		case '-':
			s.oldLine++
		case '+':
			s.newLine++
		case ' ':
			s.oldLine++
			s.newLine++
		}
		s.midLine, s.origin, s.lineOffset = false, 0, 0
	}
	return s
}

// With no usable line boundary, cut one physical line at a UTF-8 rune start.
// The trailing missing-newline marker stays with the final fragment.
func diffMidLineCut(body []byte) int {
	end := len(body)
	if end < 2 {
		return 0
	}
	if tail := bytes.LastIndexByte(body[:end-1], '\n'); end > 0 && tail >= 0 && bytes.HasPrefix(body[tail+1:], noNewlineMarker) {
		end = tail + 1
	}
	cut := end / 2
	for cut < end && !utf8.RuneStart(body[cut]) {
		cut++
	}
	if cut <= 1 || cut >= end {
		return 0
	}
	return cut
}

func (s diffFragmentState) marker(parentFrom, parentTo, bodyTo int, midEnd bool) string {
	origin := "none"
	if s.midLine {
		origin = map[byte]string{'+': "+", '-': "-", ' ': "context"}[s.origin]
	}
	return fmt.Sprintf("%soriginal_parent_bytes=[%d,%d) hunk_body_bytes=[%d,%d) old_line=%d new_line=%d line_origin=%s line_offset=%d starts_mid_line=%t ends_mid_line=%t\n",
		diffFragmentMarkerPrefix, parentFrom, parentTo, s.bodyStart, bodyTo, s.oldLine, s.newLine, origin, s.lineOffset, s.midLine, midEnd)
}

// Return the head-source byte range that a fragment's new-side lines (added or
// context) occupy. A fragment with no new-side bytes needs no head source and
// returns an empty, non-nil range list. ok is false when coordinates cannot be
// verified against the frozen source; callers then keep the full interval.
func fragmentSourceScope(diff []byte, data []byte, lineStarts []int64) ([]tools.ArtifactByteRange, bool) {
	start := bytes.Index(diff, []byte("\n@@ ")) + 1
	if start == 0 {
		return nil, false
	}
	end := bytes.IndexByte(diff[start:], '\n')
	if end < 0 {
		return nil, false
	}
	state, body, ok := parseDiffFragmentMarker(string(diff[start:start+end+1]), diff[start+end+1:])
	if !ok {
		return nil, false
	}
	first, last := int64(-1), int64(0)
	for len(body) > 0 {
		line, complete := body, false
		if newline := bytes.IndexByte(body, '\n'); newline >= 0 {
			line, complete = body[:newline+1], true
		}
		body = body[len(line):]
		origin, content := line[0], line[1:]
		if state.midLine {
			origin, content = state.origin, line
		}
		if origin == '\\' {
			continue
		}
		if origin == '+' || origin == ' ' {
			offset := int64(state.lineOffset)
			if state.newLine < 1 || state.newLine > len(lineStarts) {
				return nil, false
			}
			from := lineStarts[state.newLine-1] + offset
			text := bytes.TrimSuffix(content, []byte("\n"))
			to := from + int64(len(text))
			if to > int64(len(data)) || !bytes.Equal(data[from:to], text) {
				return nil, false
			}
			if complete && to < int64(len(data)) && data[to] == '\n' {
				to++
			}
			if first < 0 {
				first = from
			}
			last = to
		}
		state = state.advance(line)
	}
	if first < 0 {
		return []tools.ArtifactByteRange{}, true
	}
	if first >= last {
		return nil, false
	}
	return []tools.ArtifactByteRange{{Start: first, End: last}}, true
}

// Give each fragment of one long line only the head-source bytes it shows.
// Without this, every fragment would carry (and re-split) the entire line.
func alignFragmentSource(current, left, right *batch, snapshot *reviewSourceSnapshot) bool {
	if left == nil || right == nil || len(current.paths) != 1 || !fragmentContinuesLine(right.diff.Bytes()) {
		return false
	}
	path := current.paths[0]
	data, err := snapshot.readRegularFile(path)
	if err != nil || len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	parent := tools.ArtifactByteRange{Start: 0, End: int64(len(data))}
	if assigned, ok := current.sourceScopes[path]; ok {
		if len(assigned) != 1 {
			return false
		}
		parent = assigned[0]
	}
	lineStarts := []int64{0}
	for index, value := range data {
		if value == '\n' && index+1 < len(data) {
			lineStarts = append(lineStarts, int64(index+1))
		}
	}
	var scopes [2][]tools.ArtifactByteRange
	for index, child := range []*batch{left, right} {
		scope, ok := fragmentSourceScope(child.diff.Bytes(), data, lineStarts)
		if !ok {
			return false
		}
		scopes[index] = scope
	}
	// The children must together keep the whole parent interval, including
	// unchanged source outside the displayed hunk. Cut it at the displayed
	// boundary: the left child keeps everything before it, the right child
	// everything after it.
	var boundary int64
	switch {
	case len(scopes[0]) > 0:
		boundary = scopes[0][0].End
	case len(scopes[1]) > 0:
		boundary = scopes[1][0].Start
	default:
		// Neither child displays head source (deleted-line fragments): the
		// whole parent interval travels with the later child.
		boundary = parent.Start
	}
	if boundary < parent.Start || boundary > parent.End {
		return false
	}
	// A child that ends up with no bytes (for example deleted-line fragments
	// before the first added byte) keeps an empty, non-nil scope.
	left.sourceScopes[path] = []tools.ArtifactByteRange{}
	right.sourceScopes[path] = []tools.ArtifactByteRange{}
	if boundary > parent.Start {
		left.sourceScopes[path] = []tools.ArtifactByteRange{{Start: parent.Start, End: boundary}}
	}
	if boundary < parent.End {
		right.sourceScopes[path] = []tools.ArtifactByteRange{{Start: boundary, End: parent.End}}
	}
	return true
}

// Only a cut through one physical line needs per-fragment source ranges; line
// aligned cuts keep their established partitioning.
func fragmentContinuesLine(diff []byte) bool {
	start := bytes.Index(diff, []byte("\n@@ ")) + 1
	if start == 0 {
		return false
	}
	end := bytes.IndexByte(diff[start:], '\n')
	if end < 0 {
		return false
	}
	state, _, ok := parseDiffFragmentMarker(string(diff[start:start+end+1]), diff[start+end+1:])
	return ok && state.midLine
}
