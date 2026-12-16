package main

import (
	"go/token"
	"io/fs"
	"path"
	"regexp"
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

func (reader *contextReader) resolveSymbol(loc codeLocation, sha string) (codeLocation, string) {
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
		var resolved string
		for file := range files {
			if path.Dir(file) != path.Dir(loc.Path) {
				continue
			}
			if resolved != "" {
				return loc, "Go declaration is ambiguous in the frozen package."
			}
			resolved = file
		}
		if resolved == "" {
			return loc, ""
		}
		loc.Path = resolved
	}
	if "func "+loc.Match == symbol {
		loc.Match = symbol
	}
	return loc, ""
}
