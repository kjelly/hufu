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
	sourceLocationPrefixRe = regexp.MustCompile(`^/?(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]+\.(?:c|cc|cjs|cpp|cs|go|h|hpp|java|js|jsx|kt|mjs|php|py|rb|rs|scala|swift|ts|tsx):[1-9][0-9]{0,5}(?::[0-9]{1,6})?(?:-[1-9][0-9]{0,5}(?::[0-9]{1,6})?)?`)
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
	sourceFence                  bool
	lastCitationEnd              int
	previousAccount, nextAccount bool
}

func (c *sourceLineContext) advance(content string, start int) {
	for c.next <= start {
		c.start = c.next
		line, rest, _ := strings.Cut(content[c.start:], "\n")
		c.next = c.start + len(line) + 1
		c.updateFence(strings.TrimSpace(line))
		c.previousAccount = c.account != nil
		c.account = c.accountAssignment(line)
		next, _, _ := strings.Cut(rest, "\n")
		c.nextAccount = c.accountAssignment(next) != nil
	}
}

// A Go short declaration or comparison cannot establish a settings pair.
// Within source fences, also recognize an assignment from a selector such as
// username = config.User. A fence alone must never exempt an account pair.
func (c *sourceLineContext) accountAssignment(line string) []int {
	for offset := 0; offset < len(line); {
		loc := accountAssignmentRe.FindStringIndex(line[offset:])
		if loc == nil {
			return nil
		}
		loc[0] += offset
		loc[1] += offset
		offset = loc[1]
		rhs := line[offset:]
		switch line[offset-1] {
		case ':':
			if strings.HasPrefix(rhs, "=") || strings.HasPrefix(rhs, ":") || pathCitation(line, loc[0]) || citesPath(rhs) {
				continue
			}
			if c.accountCitationList(line, loc[0]) {
				return nil
			}
		case '=':
			if strings.HasPrefix(rhs, "=") || strings.HasPrefix(rhs, ">") {
				continue
			}
			if c.sourceFence && selectorChainRe.MatchString(strings.TrimSpace(rhs)) {
				continue
			}
		}
		return loc
	}
	return nil
}

// A path with bounded coordinates cites a source file, whatever prose follows
// it. It cannot be the account half of a settings pair.
func pathCitation(line string, start int) bool {
	if !strings.HasSuffix(line[:start], "/") {
		return false
	}
	ref := sourceLocationPrefixRe.FindString(line[start:])
	if ref == "" {
		return false
	}
	r, size := utf8.DecodeRuneInString(line[start+len(ref):])
	return size == 0 || unicode.IsSpace(r) || unicode.Is(unicode.Han, r) || sourcePunctuation(r)
}

// A label such as "Login:" whose value is a path citation introduces prose.
func citesPath(value string) bool {
	value = strings.TrimLeft(value, " \t`(")
	ref := sourceLocationPrefixRe.FindString(value)
	slash := strings.LastIndexByte(ref, '/')
	return slash >= 0 && pathCitation(value, slash+1)
}

// An unframed pair like username.go:45 token_loader.go:4839-7251
// is also a valid setting. Require evidence on the account citation itself
// or on every following reference. Check each reference as we go so a third
// path cannot excuse two bare names. Reject arbitrary trailing text.
func (c *sourceLineContext) accountCitationList(line string, start int) bool {
	offset := start
	accountFramed := c.sourceFence
	for {
		text := line[offset:]
		ref := sourceLocationPrefixRe.FindString(text)
		if ref == "" {
			return false
		}
		rest := text[len(ref):]
		framed := strings.Contains(ref, "/") || pairedCitation(line[:offset], rest)
		if offset == start {
			accountFramed = accountFramed || framed
		} else if !accountFramed && !framed {
			return false
		}
		next := strings.TrimLeftFunc(rest, func(r rune) bool {
			return unicode.IsSpace(r) || sourcePunctuation(r)
		})
		if next == "" {
			return accountFramed || offset != start
		}
		if len(next) == len(rest) {
			return false
		}
		offset = len(line) - len(next)
	}
}

func pairedCitation(before, after string) bool {
	return strings.HasSuffix(before, "(") && strings.HasPrefix(after, ")") ||
		strings.HasSuffix(before, "（") && strings.HasPrefix(after, "）") ||
		strings.HasSuffix(before, "`") && strings.HasPrefix(after, "`")
}

func (c *sourceLineContext) updateFence(text string) {
	if c.fence != "" {
		if strings.HasPrefix(text, c.fence) && strings.Trim(text, c.fence[:1]) == "" {
			c.fence = ""
			c.sourceFence = false
		}
		return
	}
	if strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~") {
		info := strings.TrimLeft(text, text[:1])
		switch strings.ToLower(strings.TrimSpace(info)) {
		case "properties", "ini", "env", "dotenv", "yaml", "yml", "toml", "conf", "config":
			c.sourceFence = false
		case "go", "golang", "python", "rust", "java", "kotlin", "javascript", "typescript", "c", "cpp", "csharp", "ruby", "php", "swift", "scala":
			c.sourceFence = true
		default:
			return
		}
		c.fence = text[:len(text)-len(info)]
	}
}

func (c *sourceLineContext) inSettings(content string, start, end int) bool {
	c.advance(content, start)
	if c.fence != "" && !c.sourceFence {
		return true
	}
	// A path before the key is evidence of a source file, so neighboring
	// account text cannot turn it into a property name.
	if strings.HasSuffix(content[:start], "/") {
		return false
	}
	if !c.previousAccount && !c.nextAccount && c.account == nil {
		return false
	}
	if c.account != nil && c.start+c.account[0] < start {
		return true
	}
	if strings.TrimSpace(content[c.start:start]) != "" {
		return false
	}
	if c.previousAccount || c.account != nil {
		return true
	}
	// A citation followed by prose can precede a separate account pair.
	after := content[end : c.next-1]
	return !strings.HasPrefix(after, ", ") && !strings.HasPrefix(after, ",\t")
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
	if !sourceNameAndPosition(before, ref, rest) || !c.sourceLocationBoundary(content, start, rest, tail) {
		return end, false
	}
	c.lastCitationEnd = refEnd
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
func (c *sourceLineContext) sourceLocationBoundary(content string, start int, rest, tail string) bool {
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
	// Han text alone is ambiguous. Require a paired wrapper around the
	// citation or a list of adjacent citations from this same scan.
	before := content[c.start:start]
	wrapper := strings.TrimRightFunc(before, func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_./-", r)
	})
	if pairedCitation(wrapper, rest) {
		return true
	}
	return c.lastCitationEnd > c.start && c.lastCitationEnd < start &&
		strings.TrimFunc(content[c.lastCitationEnd:start], sourcePunctuation) == "" &&
		strings.TrimFunc(tail, func(r rune) bool {
			return unicode.Is(unicode.Han, r) || sourcePunctuation(r)
		}) == ""
}
