package utils

import (
	"regexp"
	"strings"
)

// sourceCitationRe matches the citation forms that fileReferenceRe does not: a
// line range, and punctuation that closes a citation in prose. A closing bracket
// may run into Han text, which is written without spaces. The file name has one
// dot, so a property such as `password.prod.go` or `auth.token` never qualifies.
var sourceCitationRe = regexp.MustCompile(`^([A-Za-z0-9_-]+)\.(?:c|cc|cjs|cpp|cs|go|h|hpp|java|js|jsx|kt|mjs|php|py|rb|rs|scala|swift|ts|tsx)` +
	`:[0-9]{1,6}(?::[0-9]{1,6})?(?:-[0-9]{1,6}(?::[0-9]{1,6})?)?` +
	"(?:[)\\]>`.;:?。，；：）」』】》、]*|[)\\]）」』】》]\\p{Han}+[。，；：、）]*)$")

// isSourceLocation reports whether a whole key/value match cites a place in a
// file. The key's word is then part of the file name, not a credential name.
//
// The decision uses only the match itself. Guessing from the surrounding text
// whether it is a settings block masked ordinary review prose (#295).
func isSourceLocation(match string) bool {
	if fileReferenceRe.MatchString(match) {
		return true
	}
	parts := sourceCitationRe.FindStringSubmatch(match)
	if parts == nil {
		return false
	}
	name := strings.ToLower(parts[1])
	return !strings.Contains(name, "password") && !strings.Contains(name, "passwd")
}
