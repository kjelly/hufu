package utils

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// A data or configuration suffix is not evidence of a source location.
	// Match only a bounded line[:column][-line[:column]] after a source name.
	sourceLocationPrefixRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.(?:c|cc|cjs|cpp|cs|go|h|hpp|java|js|jsx|kt|mjs|php|py|rb|rs|scala|swift|ts|tsx):[1-9][0-9]{0,5}(?::[0-9]{1,6})?(?:-[1-9][0-9]{0,5}(?::[0-9]{1,6})?)?`)
	credentialNamedFileRe  = regexp.MustCompile(`(?i)` + secretNamePattern + `s?[0-9_-]*\.[a-z]+$`)
	passwordNameRe         = regexp.MustCompile(`(?i)password|passwd`)
	gluedKeyValueRe        = regexp.MustCompile(`\A` + secretKeyValueRe.String())
	accountAssignmentRe    = regexp.MustCompile(`(?i)\b(?:[a-z0-9_.-]+[_.-])?(?:user(?:[_-]?name)?|login)(?:[_.-][a-z0-9_.-]+)?[ \t]*[:=]`)
)

// sourceLineContext advances with the credential scanner, so checking a long
// block of properties does not rescan the entire prefix for each assignment.
type sourceLineContext struct {
	start, next                  int
	fence                        string
	account                      []int
	previousAccount, nextAccount bool
}

func (c *sourceLineContext) advance(content string, start int) {
	for c.next <= start {
		c.start = c.next
		line, rest, _ := strings.Cut(content[c.start:], "\n")
		c.next = c.start + len(line) + 1
		c.previousAccount = c.account != nil
		c.account = accountAssignmentRe.FindStringIndex(line)
		next, _, _ := strings.Cut(rest, "\n")
		c.nextAccount = accountAssignmentRe.MatchString(next)
		c.updateFence(strings.TrimSpace(line))
	}
}

func (c *sourceLineContext) updateFence(text string) {
	if c.fence != "" {
		if strings.HasPrefix(text, c.fence) && strings.Trim(text, c.fence[:1]) == "" {
			c.fence = ""
		}
		return
	}
	if strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~") {
		info := strings.TrimLeft(text, text[:1])
		switch strings.ToLower(strings.TrimSpace(info)) {
		case "properties", "ini", "env", "dotenv", "yaml", "yml", "toml", "conf", "config":
			c.fence = text[:len(text)-len(info)]
		}
	}
}

func (c *sourceLineContext) inSettings(content string, start, end int) bool {
	c.advance(content, start)
	if c.fence != "" || c.account != nil && c.start+c.account[0] < start {
		return true
	}
	// A citation in surrounding prose can precede or follow an account pair.
	// A property at the start of a line can also carry a trailing comment.
	if !c.previousAccount && !c.nextAccount && c.account == nil {
		return false
	}
	if strings.TrimSpace(content[c.start:start]) != "" {
		return false
	}
	if c.previousAccount || c.account != nil {
		return true
	}
	after := strings.TrimSpace(content[end : c.next-1])
	return after == "" || strings.HasPrefix(after, "#")
}

// classify separates a following assignment before deciding whether the first
// one is a citation. Even when both are credentials, the second key must remain
// visible to the scanner so that it consumes a quoted or space-separated value.
func (c *sourceLineContext) classify(content string, start, end int) (next int, citation bool) {
	ref := sourceLocationPrefixRe.FindString(content[start:end])
	if ref == "" {
		return end, false
	}
	refEnd := start + len(ref)
	rest := content[refEnd:end]
	tail := strings.TrimLeftFunc(rest, sourcePunctuation)
	if len(tail) < len(rest) && tail != "" {
		keyStart := end - len(tail)
		if gluedKeyValueRe.MatchString(content[keyStart:]) {
			end, rest = keyStart, rest[:len(rest)-len(tail)]
			tail = ""
		}
	}
	if c.inSettings(content, start, end) {
		return end, false
	}
	before := content[c.start:start]
	if !sourceNameAndPosition(before, ref, rest) || !sourceLocationBoundary(before, rest, tail) {
		return end, false
	}
	return refEnd, true
}

func sourceNameAndPosition(before, ref, rest string) bool {
	if strings.HasSuffix(before, "/") {
		return true
	}
	name, coordinates, _ := strings.Cut(ref, ":")
	// A password key needs evidence beyond an extension and a numeric value.
	inline := strings.HasSuffix(before, "`") && strings.HasPrefix(rest, "`")
	if passwordNameRe.MatchString(name) && !strings.Contains(coordinates, ":") && !inline {
		return false
	}
	if rest == "" && !strings.Contains(coordinates, "-") {
		return true
	}
	return strings.Count(name, ".") == 1 && !credentialNamedFileRe.MatchString(name)
}

func sourcePunctuation(r rune) bool {
	return strings.ContainsRune("([{<)]}>`,;.:*?!", r) ||
		(r > unicode.MaxASCII && unicode.IsPunct(r) && !unicode.Is(unicode.Pd, r))
}

// Consume the entire separator before examining the suffix. A Unicode byte
// alone says nothing about whether the rest is prose or a credential value.
func sourceLocationBoundary(before, rest, tail string) bool {
	if rest == "" {
		return true
	}
	first, _ := utf8.DecodeRuneInString(rest)
	if strings.ContainsRune("([{<", first) || len(tail) == len(rest) {
		return false
	}
	if tail == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(tail)
	if !unicode.Is(unicode.Han, r) {
		return false
	}
	path := before[strings.LastIndexAny(before, " \t")+1:]
	if first == '）' && strings.HasPrefix(path, "（") || first == ')' && strings.HasPrefix(path, "(") {
		return true
	}
	return strings.TrimSpace(before) != "" && strings.TrimFunc(tail, func(r rune) bool {
		return unicode.Is(unicode.Han, r) || sourcePunctuation(r)
	}) == ""
}
