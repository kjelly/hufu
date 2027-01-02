package main

import (
	"context"
	"go/token"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Only declaration syntax is indexed. Diff records are navigation hints;
// a corrected path must still resolve to a declaration in the pinned blob.
var goDeclaration = regexp.MustCompile(`^(func[ \t]+(?:\([^)]*\)[ \t]*)?|type[ \t]+)([\pL_][\pL\p{Nd}_]*)`)

func symbolPrefix(line string) string {
	parts := goDeclaration.FindStringSubmatch(line)
	if len(parts) == 0 {
		return ""
	}
	if strings.HasPrefix(parts[1], "type") {
		return parts[0]
	}
	if strings.HasPrefix(line[len(parts[0]):], "[") {
		return parts[0] + "["
	}
	return parts[0] + "("
}

func symbolRequest(match string) string {
	if name, ok := strings.CutSuffix(match, "("); ok && token.IsIdentifier(name) {
		return "func " + match
	}
	return symbolPrefix(match)
}

type goIndex map[string]map[string]bool

func addSymbol(index goIndex, file, line string) {
	key := symbolPrefix(line)
	if key == "" || !strings.HasSuffix(file, ".go") || !fs.ValidPath(file) || len(file) > 1024 || strings.Contains(file, "\\") || strings.ContainsFunc(file, unicode.IsControl) {
		return
	}
	if index[key] == nil {
		index[key] = map[string]bool{}
	}
	index[key][file] = true
}

func frozenGoIndex(changes []changedFile, side string) goIndex {
	index := goIndex{}
	for _, change := range changes {
		file := change.Path
		if side == "old" && change.PreviousPath != "" {
			file = change.PreviousPath
		}
		if side == "old" && change.Status == "added" || side == "new" && change.Status == "removed" {
			continue
		}
		for _, line := range strings.Split(change.Patch, "\n") {
			switch {
			case strings.HasPrefix(line, "@@ "):
				_, line, _ = strings.Cut(line, " @@ ")
			case strings.HasPrefix(line, " "), side == "new" && strings.HasPrefix(line, "+"), side == "old" && strings.HasPrefix(line, "-"):
				line = line[1:]
			default:
				continue
			}
			addSymbol(index, file, line)
		}
	}
	return index
}

func (reader *contextReader) resolveSymbol(ctx context.Context, loc codeLocation, sha string) (codeLocation, string) {
	if !strings.HasSuffix(loc.Path, ".go") {
		return loc, ""
	}
	symbol := symbolRequest(loc.Match)
	if symbol == "" {
		return loc, ""
	}
	if reader.symbols == nil {
		reader.symbols = map[string]goIndex{}
	}
	index := reader.symbols[loc.Side]
	if index == nil {
		index = frozenGoIndex(reader.changes, loc.Side)
		for _, e := range reader.inherited {
			if e.SHA == sha && e.Location.Side == loc.Side && e.Gap == "" {
				addSymbol(index, e.Location.Path, e.Declaration)
			}
		}
		reader.symbols[loc.Side] = index
	}
	for key, file := range reader.files {
		if key.sha != sha || file.gap != "" {
			continue
		}
		for _, decl := range file.functions {
			if decl.symbol != "" {
				addSymbol(index, key.path, decl.symbol)
			}
		}
	}
	files := index[symbol]
	if len(files) == 0 {
		return loc, ""
	}
	if !files[loc.Path] {
		var candidates []string
		for file := range files {
			if path.Dir(file) == path.Dir(loc.Path) {
				// Skipping an unreadable candidate could make a competing
				// declaration look unique. Stop before probing any of them.
				if maskedLocatorValue(file) {
					return loc, unverifiedGoDeclaration
				}
				candidates = append(candidates, file)
			}
		}
		switch len(candidates) {
		case 0:
			return loc, ""
		case 1:
			loc.Path = candidates[0]
		default:
			resolved, gap := reader.disambiguateGoSymbol(ctx, candidates, loc.Side, sha, symbol)
			if gap != "" {
				return loc, gap
			}
			loc.Path = resolved
		}
	}
	if "func "+loc.Match == symbol {
		loc.Match = symbol
	}
	return loc, ""
}

const unverifiedGoDeclaration = "Indexed Go declaration could not be verified at the frozen revision."

func (reader *contextReader) disambiguateGoSymbol(ctx context.Context, candidates []string, side, sha, symbol string) (string, string) {
	// Request order matters when competing paths share a limited source budget.
	sort.Strings(candidates)
	resolved := ""
	for _, candidate := range candidates {
		found, gap := reader.verifyGoSymbol(ctx, candidate, side, sha, symbol)
		if gap != "" {
			return "", gap
		}
		if found {
			if resolved != "" {
				return "", "Go declaration is ambiguous in the frozen package."
			}
			resolved = candidate
		}
	}
	if resolved == "" {
		return "", unverifiedGoDeclaration
	}
	return resolved, ""
}

func (reader *contextReader) verifyGoSymbol(ctx context.Context, candidate, side, sha, symbol string) (bool, string) {
	for _, prior := range reader.inherited {
		if prior.SHA == sha && prior.Location.Side == side && prior.Location.Path == candidate && prior.Gap == "" && prior.Declaration == symbol {
			return true, ""
		}
	}
	file := reader.readContextFile(ctx, contextFileKey{path: candidate, sha: sha})
	if file.gap != "" {
		return false, file.gap
	}
	for _, decl := range file.functions {
		if decl.symbol == symbol {
			return true, ""
		}
	}
	// A failed parse or masked declaration cannot establish absence.
	if file.functions == nil || len(file.masked) > 0 {
		return false, unverifiedGoDeclaration
	}
	return false, ""
}
