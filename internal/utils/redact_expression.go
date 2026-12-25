package utils

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	secretKeyPrefixRe = regexp.MustCompile(secretKeyPrefixPattern)

	// credentialKeyTailRe matches a key whose last word is a credential name,
	// such as `api_token`, `clientSecret` or `u.TotalTokens`. What follows such
	// a key may be the credential itself.
	credentialKeyTailRe = regexp.MustCompile(`(?i)(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)(?:[_-]?key)?(?:s|es)?[0-9_.-]*$`)
	lowercaseWordRe     = regexp.MustCompile(`^[a-z]+$`)
	// proseContinuationRe requires two more lowercase words on the same line.
	proseContinuationRe = regexp.MustCompile(`^(?:[ \t]+[a-z]+){2}(?:[\s.,;:!?)]|$)`)
)

// secretKeyValueMatches returns the submatch indexes of every secretKeyValueRe
// match. The right operand of a comparison is searched again for a pair of its
// own, as in `tokens == api_token: value` or `tokens == check(password=value)`.
// A spaced comparison yields to the inner pair. For an ambiguous tight
// comparison keep both matches for discovery and mask their union.
func secretKeyValueMatches(content string) [][]int {
	var matches [][]int
	offset := 0
	replaceOuter := false
	for {
		m := secretKeyValueRe.FindStringSubmatchIndex(content[offset:])
		if m == nil {
			return matches
		}
		for i := range m {
			m[i] += offset
		}
		if last := len(matches) - 1; replaceOuter && m[0] < matches[last][1] {
			matches = matches[:last]
		}
		matches = append(matches, m)
		offset = m[1]
		prefix := content[m[2]:m[3]]
		replaceOuter = isComparisonPrefix(prefix)
		if replaceOuter {
			offset = m[4]
		} else if strings.HasSuffix(prefix, "=") && content[m[4]] == '=' {
			// The single '=' separator left the second '=' in the value.
			offset = lastNestedKey(content, m[4]+1, m[1])
		}
	}
}

// lastNestedKey finds the final key beginning inside a tight comparison's
// already masked operand. Scan only prefixes so a chain like token==token==...
// does not consume the remaining line once per key. The final separator and
// value can extend past end, as in tokens==password=x/api_token : value.
func lastNestedKey(content string, start, end int) int {
	last := start
	for cursor := start; cursor < end; {
		pair := secretKeyPrefixRe.FindStringIndex(content[cursor:])
		if pair == nil || cursor+pair[0] >= end {
			break
		}
		last = cursor + pair[0]
		cursor += pair[1]
	}
	return last
}

// redactKeyValues applies redactKeyValue to every key/value match. It walks
// the matches by position because the prose rule reads the text after a match.
func redactKeyValues(content string) string {
	matches := secretKeyValueMatches(content)
	if len(matches) == 0 {
		return content
	}
	var out strings.Builder
	position := 0
	for _, m := range matches {
		if m[0] < position {
			// An inner key may follow a sensitive prefix inside a tight
			// comparison. Extend the existing mask through its value.
			position = max(position, m[1])
			continue
		}
		out.WriteString(content[position:m[0]])
		out.WriteString(redactKeyValue(content[m[2]:m[3]], content[m[4]:m[5]], content[m[1]:]))
		position = m[1]
	}
	out.WriteString(content[position:])
	return out.String()
}

func isComparisonPrefix(prefix string) bool {
	return strings.HasSuffix(strings.TrimSpace(prefix), "==")
}

// isComparisonOperand reports whether value is the right operand of a spaced
// `==` and is a number, a name, a call or an empty string. Reviewed Go such as
// `u.TotalTokens == 0` compares a counter; it assigns nothing (#327). A
// non-empty string literal may be a hard-coded credential and stays masked.
func isComparisonOperand(prefix, value string) bool {
	if !isComparisonPrefix(prefix) {
		return false
	}
	if value == `""` || value == `''` || value == `\"\"` {
		return true
	}
	if strings.HasPrefix(value, `"`) || strings.HasPrefix(value, `'`) || strings.HasPrefix(value, `\"`) || strings.HasPrefix(value, "`") {
		return false
	}
	// Prose and code close an expression with punctuation: `0.`, `limit)`.
	stem := strings.TrimRightFunc(value, func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) })
	stem = strings.TrimLeft(stem, "(&*!-")
	return stem != "" && (numericLiteralRe.MatchString(stem) || looksLikeSourceText(stem))
}

// isProseAfterIdentifierLabel reports whether a colon label is followed by a
// sentence and not by a value: `tokenStepAdmission: the next stage checks
// usage.` (#327). The key must end in a word that is not a credential name,
// and the value must be a lowercase word followed by two more on its line.
// Anything else, including `password: the next stage`, stays masked.
func isProseAfterIdentifierLabel(prefix, value, rest string) bool {
	label := strings.TrimRight(prefix, " \t")
	if label == prefix || !strings.HasSuffix(label, ":") {
		return false
	}
	key := strings.TrimSpace(strings.TrimSuffix(label, ":"))
	return !credentialKeyTailRe.MatchString(key) && lowercaseWordRe.MatchString(value) && proseContinuationRe.MatchString(rest)
}
