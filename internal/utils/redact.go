package utils

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// SecretRedactor is the process-memory redaction boundary used by
// persistence helpers. Implementations must never serialize their exact
// secret values.
type SecretRedactor interface {
	RedactText(string) string
	RedactJSON([]byte) ([]byte, error)
}

var processRedactors struct {
	sync.RWMutex
	items []SecretRedactor
}

// RegisterSecretRedactor adds a process-local redactor. Redactors are
// additive so concurrently active coordinators cannot remove one another's
// protections from shared persistence paths.
func RegisterSecretRedactor(redactor SecretRedactor) {
	if redactor == nil {
		return
	}
	processRedactors.Lock()
	defer processRedactors.Unlock()
	value := reflect.ValueOf(redactor)
	if value.Kind() == reflect.Pointer {
		for _, existing := range processRedactors.items {
			other := reflect.ValueOf(existing)
			if other.Kind() == reflect.Pointer && other.Pointer() == value.Pointer() {
				return
			}
		}
	}
	processRedactors.items = append(processRedactors.items, redactor)
}

const redactedSecret = "[REDACTED]"

var (
	// Matches YAML and JSON key/value pairs for the credential names commonly
	// passed through agent prompts. The value is deliberately limited to one
	// line: multiline configuration bodies are not credentials by themselves.
	secretKeyValueRe      = regexp.MustCompile(`(?im)(\b(?:[a-z0-9_.-]*(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_.-]*)\b\s*[:=]\s*)(\\"(?:\\.|[^"\\])*\\"|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,}\]"']+)`)
	secretJSONRe          = regexp.MustCompile(`(?i)("[a-z0-9_.-]*(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_.-]*"\s*:\s*)("(?:\\.|[^"\\])*")`)
	secretAuthorizationRe = regexp.MustCompile(`(?im)(\bauthorization\s*:\s*(?:bearer|basic)\s+)([^\s]+)`)
	privateKeyBlockRe     = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	// Environment assignments may use all-caps names and optional export.
	secretEnvRe     = regexp.MustCompile(`(?m)(\b(?:export\s+)?[A-Z][A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|CREDENTIAL|API_KEY|ACCESS_KEY|PRIVATE_KEY)[A-Z0-9_]*=)([^\s]+)`)
	secretKeyNameRe = regexp.MustCompile(`(?i)(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)`)
	// Prefix-only credential formats. Each pattern is anchored to a known
	// vendor prefix and a strict character class so it never matches
	// ordinary identifiers, git SHAs, UUIDs, or the [REDACTED] marker.
	// openAISecretRe matches `sk-` followed by exactly 48 alphanumeric
	// characters (total length 51). The body class forbids `-` and `_` so a
	// trailing `sk-proj-…` token is left for openAIProjSecretRe instead.
	openAISecretRe = regexp.MustCompile(`\bsk-[A-Za-z0-9]{48}\b`)
	// openAIProjSecretRe matches `sk-proj-` followed by ≥20 characters drawn
	// from `[A-Za-z0-9_-]`. The first body character must be alphanumeric or
	// `_` so a string of dashes cannot match.
	openAIProjSecretRe = regexp.MustCompile(`\bsk-proj-[A-Za-z0-9_][A-Za-z0-9_-]{19,}`)
	// GitHub classic, OAuth, App and fine-grained credential prefixes.
	githubTokenRe = regexp.MustCompile(`\b(?:ghs_[0-9]+_[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|gh[pousr]_[A-Za-z0-9_]{36,}|github_pat_[A-Za-z0-9_]{36,})`)
	// awsAccessKeyIDRe matches `AKIA` followed by exactly 16 uppercase
	// alphanumeric characters.
	awsAccessKeyIDRe = regexp.MustCompile(`\bAKIA[A-Z0-9]{16}\b`)
	// slackTokenRe matches Slack token prefixes followed by at least two `-`-separated
	// segments; the body-length floor is enforced in code.
	slackTokenRe = regexp.MustCompile(`(?i)\bxox[baprs]-[A-Za-z0-9]+(?:-[A-Za-z0-9]+)+`)
	// urlUserInfoRe matches the userinfo portion of an RFC 3986 absolute
	// URL with a scheme: `scheme://user[:password]@host`. The character
	// class before the closing `@` is the union of unreserved, sub-delims,
	// pct-encoded triplets, and `:` — the minimal userinfo grammar. The
	// capture stops at the first `/`, `?`, `#`, or whitespace, so an `@`
	// that appears only in a path or query never matches.
	urlUserInfoRe = regexp.MustCompile(`(?i)\b([a-zA-Z][a-zA-Z0-9+.\-]*)://([^/\s?#]*@)`)
)

// secretKeyNameLiterals spells out every lowercase string secretKeyNameRe
// accepts. Each credential pattern above requires one of them, so text that
// contains none cannot match and the patterns can be skipped.
var secretKeyNameLiterals = []string{
	"password", "passwd", "secret", "token", "credential",
	"apikey", "api_key", "api-key",
	"accesskey", "access_key", "access-key",
	"privatekey", "private_key", "private-key",
}

// credentialPrefixLiterals spells out every vendor prefix the prefix-only
// credential patterns above are anchored to. None of these literals appears
// in the redactedSecret marker, so text that contains only already-redacted
// content cannot match and the patterns can be skipped.
var credentialPrefixLiterals = []string{
	"sk-",
	"sk-proj-",
	"ghp_",
	"gho_",
	"ghu_",
	"ghs_",
	"ghr_",
	"github_pat_",
	"akia",
	"xox",
}

// mayContainCredentialPrefix is the cheap literal gate that decides whether
// the prefix-only credential patterns need to run. Each pattern above is
// strictly anchored to one of these prefixes; ordinary text that contains
// none cannot match, and running five regexes over multi-megabyte session
// state on every checkpoint would dwarf the cost of a substring scan.
func mayContainCredentialPrefix(content string) bool {
	lower := strings.ToLower(content)
	for _, literal := range credentialPrefixLiterals {
		if strings.Contains(lower, literal) {
			return true
		}
	}
	return false
}

// mayContainURLUserinfo is the cheap literal gate that decides whether the
// URL userinfo pass needs to run. urlUserInfoRe requires both `://` (a
// scheme followed by authority) and an `@` inside the authority, so text
// that contains neither or only one cannot match.
func mayContainURLUserinfo(content string) bool {
	return strings.Contains(content, "://") && strings.Contains(content, "@")
}

// redactSlackTokenLengthGate replaces a Slack token match only when the
// body is at least 16 characters long. The slackTokenRe regex itself
// enforces the multi-segment shape; the body-length floor distinguishes a
// real token from a short, dash-separated identifier that happens to share
// the prefix.
func redactSlackTokenLengthGate(match string) string {
	body := match[len("xoxb-"):]
	if len(body) >= 16 {
		return redactedSecret
	}
	return match
}

// containsSecretKeyName reports whether secretKeyNameRe matches content. The
// case-insensitive alternation has no literal prefix, so RE2 walks it at every
// input position; persisting session state runs it over megabytes of task
// output on every checkpoint. A substring search rejects most text first, and
// the regex decides the rest.
func containsSecretKeyName(content string) bool {
	return mayContainSecretKeyName(content) && secretKeyNameRe.MatchString(content)
}

// mayContainSecretKeyName is false only when secretKeyNameRe cannot match.
// RE2's (?i) folds ASCII case, U+212A KELVIN SIGN (to k), and U+017F LATIN
// SMALL LETTER LONG S (to s) onto the key-name letters. strings.ToLower maps
// the Kelvin sign to k but leaves the long s alone, so input containing it is
// passed on. ToLower also maps a few runes the regex does not fold, such as
// U+0130 to i; those only pass extra input on to the regex.
func mayContainSecretKeyName(content string) bool {
	if strings.ContainsRune(content, 'ſ') {
		return true
	}
	lower := strings.ToLower(content)
	for _, literal := range secretKeyNameLiterals {
		if strings.Contains(lower, literal) {
			return true
		}
	}
	return false
}

// Numeric token counters are telemetry, not credentials. Keep this exception
// explicit, alongside bounded scoped input/output budget metadata: every
// other scalar below a secret-looking key is redacted,
// regardless of its JSON type.
var numericTelemetryKeys = map[string]struct{}{
	"image_token_upper_bound":         {},
	"image-token-upper-bound":         {},
	"image_tokens":                    {},
	"text_tokens":                     {},
	"request_tokens":                  {},
	"max_tokens":                      {},
	"requested_tokens":                {},
	"available_tokens":                {},
	"reserved_tokens":                 {},
	"safety_tokens":                   {},
	"window_tokens":                   {},
	"diagnostic_max_tokens":           {},
	"diagnostic_max_lines":            {},
	"tokens_used":                     {},
	"used_tokens":                     {},
	"used_duration_ms":                {},
	"tokens_since_progress":           {},
	"tokens_since_criterion_progress": {},
	"max_tokens_without_progress":     {},
	"tokens_before":                   {},
	"tokens_after":                    {},
	"last_requested_tokens":           {},
	"last_available_tokens":           {},
	// Execution-event usage counters (team.ExecutionUsage). Debug bundles
	// redact JSONL, so without these entries every usage count became
	// "[REDACTED]" and cost analysis from a bundle was impossible.
	"input_tokens":          {},
	"output_tokens":         {},
	"reasoning_tokens":      {},
	"total_tokens":          {},
	"progress_tokens":       {},
	"cache_read_tokens":     {},
	"cache_creation_tokens": {},
	// Cost reservation bounds are typed numeric telemetry. Keeping these
	// numbers intact is required for durable replay; arbitrary values under
	// other token-named keys remain redacted.
	"estimated_input_tokens": {},
	"reserved_output_tokens": {},
	// token_count is the per-item token estimate in a memory injection
	// manifest. It matches the secret-key regex ("token") but is numeric
	// telemetry, not a credential; redacting it corrupts the session checkpoint and
	// makes the manifest unparseable.
	"token_count": {},
	"tokens":      {},
	// ShadowContextTrace contains only diagnostics; these fields are typed
	// integer counters, not credential values. Nonnumeric values stay masked.
	"legacy_tokens":    {},
	"canonical_tokens": {},
	"budget_tokens":    {},
	// Universal decision-runtime limit frozen into correctness events. This is
	// a numeric budget, not a credential value.
	"total_decision_tokens":      {},
	"total-decision-tokens":      {},
	"max-evidence-input-tokens":  {},
	"per-call-max-output-tokens": {},
	// Controlled experiment allocation limits, never credential strings.
	"per_stage_tokens":    {},
	"pipeline_tokens":     {},
	"spent_tokens":        {},
	"limit_tokens":        {},
	"attributable_tokens": {},
}

// Structured telemetry keys contain a bounded metadata object rather than a
// scalar token count. They are produced by secret-free DTOs and must remain
// structured so durable telemetry can be decoded after redaction.
var structuredTelemetryKeys = map[string]struct{}{
	"max_output_tokens": {},
}

var numericTelemetrySources = map[string]struct{}{
	"operator":          {},
	"provider_runtime":  {},
	"provider_metadata": {},
	"model_config":      {},
	"catalog":           {},
	"provider_observed": {},
	"fallback":          {},
}

var numericTelemetryConfidences = map[string]struct{}{
	"high":      {},
	"medium":    {},
	"estimated": {},
	"observed":  {},
}

// Safe policy metadata describes how a caller handles credentials; it is not
// itself a credential. Keep the exception deliberately narrow and
// value-constrained so a secret placed under one of these keys is still
// redacted. Tool schemas commonly expose this metadata to let an agent choose
// an environment reference instead of a literal value. Redacting the policy
// makes the safety boundary self-defeating.
var safeSecretMetadataValues = map[string]map[string]struct{}{
	"secret_handling": {
		"none":                  {},
		"value_env_recommended": {},
		"value_env_required":    {},
	},
}

// learnedSecrets remembers credential values that were already recognized
// beside their key. The patterns above can only redact a value that still
// carries its key, but an agent legitimately reads a credential and the value
// then travels alone: `grep '^admin_password:' vault | sed 's/.*: //'` returns
// the bare secret, a TUI echoes it a character at a time, a generated script
// embeds it as a positional argument. None of those shapes carry a key, so a
// value recognized once must stay redacted everywhere it appears afterwards.
var learnedSecrets struct {
	sync.RWMutex
	values map[string]credentialMatch
	order  []string
}

const (
	// Short values are far more likely to be a shared word, an enum, or a
	// version than a credential, and redacting one poisons every log that
	// happens to contain it.
	minLearnedSecretLen = 8
	// Bound the set so a long run cannot grow it without limit; the oldest
	// entries are evicted first.
	maxLearnedSecrets = 256
	// Longest value for which prefix matching is built at all. A value this
	// long is not something a human types into an echoing prompt, so only the
	// exact value is matched.
	maxLearnedSecretPrefixLen = 64
	// How many trailing characters a match may be missing. Interactive TUIs
	// echo a typed secret one character at a time, so a log ends up holding
	// near-complete prefixes, and one character short of a password is still
	// effectively the password.
	learnedSecretPrefixSlack = 2
	// Floor on the mandatory part of a prefix match. Without it a credential
	// that happens to begin with an ordinary word rewrites unrelated text:
	// learning "protocol-secret" with an 8-character floor redacted the word
	// "protocol" everywhere it appeared, including out of a run ID. Corrupting
	// evidence is the failure mode this whole file exists to avoid.
	minLearnedSecretPrefixLen = 12
)

// learnedSecretMatch masks near-complete echoes of an already learned value.
// Only the full value must pass the classifier when it is first learned.
func learnedSecretMatch(value string) credentialMatch {
	probe := value
	alternatives := []string{regexp.QuoteMeta(value)}
	runes := []rune(value)
	mandatory := len(runes) - learnedSecretPrefixSlack
	if len(runes) <= maxLearnedSecretPrefixLen && mandatory >= minLearnedSecretPrefixLen {
		for size := len(runes) - 1; size >= mandatory; size-- {
			probe = string(runes[:size])
			alternatives = append(alternatives, regexp.QuoteMeta(probe))
		}
	}
	return credentialMatch{probe: probe, pattern: regexp.MustCompile(strings.Join(alternatives, "|"))}
}

// learnableSecretValue filters candidates for value-based redaction.
// A false positive can rewrite unrelated diagnostics.
func learnableSecretValue(raw string) string {
	value := credentialCandidateValue(raw)
	if !isLearnableSecret(value) {
		return ""
	}
	return value
}

func credentialCandidateValue(raw string) string {
	// Model prose quotes code with Markdown backticks, so a source token can
	// arrive with a backtick on one or both ends.
	return strings.Trim(unquoteSecretValue(raw), "`")
}

func learnSecretValue(raw string) {
	value := learnableSecretValue(raw)
	if value == "" {
		return
	}
	learnedSecrets.Lock()
	defer learnedSecrets.Unlock()
	if _, exists := learnedSecrets.values[value]; exists {
		return
	}
	if learnedSecrets.values == nil {
		learnedSecrets.values = make(map[string]credentialMatch)
	}
	learnedSecrets.values[value] = learnedSecretMatch(value)
	learnedSecrets.order = append(learnedSecrets.order, value)
	for len(learnedSecrets.order) > maxLearnedSecrets {
		delete(learnedSecrets.values, learnedSecrets.order[0])
		learnedSecrets.order = learnedSecrets.order[1:]
	}
}

func unquoteSecretValue(raw string) string {
	value := strings.TrimSpace(raw)
	for _, quote := range []string{`\"`, `"`, `'`, "`"} {
		if len(value) > 2*len(quote) && strings.HasPrefix(value, quote) && strings.HasSuffix(value, quote) {
			return strings.TrimSpace(value[len(quote) : len(value)-len(quote)])
		}
	}
	return value
}

// trimTrailingQuote strips at most ONE trailing single-quote or double-quote
// from value and returns both the trimmed value and the removed quote (empty
// string when nothing was stripped). A quote that is the only character is
// left intact, so a lone "'" never turns into an empty string. The function
// is shared between the Authorization substitution pass and the learner so
// the value recorded for future bare-occurrence matching matches the value
// actually replaced — without the trim, the learner would record
// `FAKEtoken'` and a later bare occurrence `FAKEtoken` would not match.
func trimTrailingQuote(value string) (trimmed, quote string) {
	if len(value) < 2 {
		return value, ""
	}
	last := value[len(value)-1]
	if last != '\'' && last != '"' {
		return value, ""
	}
	return value[:len(value)-1], string(last)
}

func isLearnableSecret(value string) bool {
	if len(value) < minLearnedSecretLen {
		return false
	}
	// Never learn the redaction marker, whole or partial. Redaction has to be
	// idempotent, and re-redacting already-redacted text feeds this function a
	// truncated marker: the key/value pattern excludes "]" from a value, so
	// "api_token=[REDACTED]" yields "[REDACTED" without its bracket. Learning
	// that turned every later redaction into "[REDACTED]]".
	if strings.Contains(value, redactedSecret) || strings.Contains(redactedSecret, value) {
		return false
	}
	// A number under a token-shaped key is a counter, not a credential —
	// `tokens_since_progress: 1048576` is the common case, and source code
	// writes the same thing as `MaxTokensWithoutProgress: 2_000_000`.
	// Redacting that number would rewrite unrelated telemetry.
	if numericLiteralRe.MatchString(value) {
		return false
	}
	// Unresolved references and fill-me markers are not yet secrets, and
	// redacting them would hide the fact that they were never filled in.
	for _, placeholder := range []string{"${", "{{", "<FILL", "CHANGE-ME", "CHANGEME", "changeme", "change-me", "REPLACE_ME", "xxxxx", "*****"} {
		if strings.Contains(value, placeholder) {
			return false
		}
	}
	// A filesystem path or URL names a location, not a credential; redacting
	// one would destroy exactly the evidence a failed run is read for.
	if hasSourcePathPrefix(value) || strings.Contains(value, "://") || fileReferenceRe.MatchString(value) {
		return false
	}
	return !looksLikeSourceText(value)
}

func hasSourcePathPrefix(value string) bool {
	return strings.HasPrefix(value, "/") || strings.HasPrefix(value, "./") ||
		strings.HasPrefix(value, "../") || strings.HasPrefix(value, "~/")
}

var (
	numericLiteralRe = regexp.MustCompile(`^[0-9][0-9_.,]*$`)
	// fileReferenceRe is a file name or relative path ending in a short
	// extension, optionally with a line and column: `team.yaml`,
	// `docs/reference/action-providers.md`, `internal/team/runtime.go:42`.
	fileReferenceRe = regexp.MustCompile(`^[A-Za-z0-9_./-]*[A-Za-z0-9_-]\.[a-z][a-z0-9]{0,4}(?::[0-9]+)*$`)
	// sourceLocationPrefixRe also accepts line ranges and trailing text, so it
	// requires a programming-language source extension. A dotted configuration
	// key such as `auth.token`, `password.db` or `password.sql` has the shape of
	// a file name, so data, config, query and document extensions do not count.
	sourceLocationPrefixRe = regexp.MustCompile(`^[A-Za-z0-9_./-]*[A-Za-z0-9_-]\.(?:c|cc|cjs|cpp|cs|go|h|hpp|java|js|jsx|kt|mjs|php|py|rb|rs|scala|swift|ts|tsx):[0-9]{1,6}(?::[0-9]{1,6})?(?:-[0-9]{1,6}(?::[0-9]{1,6})?)?`)
	// gluedKeyRe matches a credential assignment that starts a string.
	gluedKeyRe = regexp.MustCompile(`(?i)^[a-z0-9_.-]*(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)[a-z0-9_.-]*\s*[:=]`)
	// credentialNamedFileRe matches a reference whose name ends in the
	// credential word itself (`password.go`, `db_password.php`), which is how a
	// property key is spelled. `token_budget.go` names something else.
	credentialNamedFileRe = regexp.MustCompile(`(?i)(?:password|passwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key)s?[0-9_-]*\.[a-z]+:`)
	// callOrIndexRe is a name followed by a call or an index: `ToSlash(`,
	// `append(`, `token[`.
	callOrIndexRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*[(\[]`)
	// selectorChainRe is a dotted chain of names without digits, such as the
	// Go selector `cfg.ProviderAPIKey`. Requiring every segment to be letters
	// keeps a JWT, whose base64 segments carry digits, learnable.
	selectorChainRe = regexp.MustCompile(`^[A-Za-z_]+(?:\.[A-Za-z_]+)+$`)
)

// leadingSourceLocationReference returns the source-location reference that
// starts a key/value match, when boundary punctuation or nothing follows it.
// A match that is wholly `name.ext:line[:col]` counts for any short extension.
// before is the content preceding the match. Without a directory there, the
// name must not be spelled like a property key: no dotted segments
// (`password.prod.go`) and not ending in the credential word. Otherwise the
// match stays a property assignment.
func leadingSourceLocationReference(before, match string) (string, bool) {
	if fileReferenceRe.MatchString(match) {
		return match, true
	}
	loc := sourceLocationPrefixRe.FindStringIndex(match)
	if loc == nil || !isSourceLocationBoundary(match[loc[1]:]) {
		return "", false
	}
	ref := match[:loc[1]]
	name, _, _ := strings.Cut(ref, ":")
	if !strings.HasSuffix(before, "/") && (strings.Count(name, ".") > 1 || credentialNamedFileRe.MatchString(ref)) {
		return "", false
	}
	return ref, true
}

// eachKeyValueMatch visits credential key/value matches in order. A leading
// source-location reference is not visited: the search resumes right after it
// in the full content, so an assignment glued behind its punctuation is matched
// together with its whole value, including a spaced or quoted one.
func eachKeyValueMatch(content string, visit func(start, end int)) {
	for offset := 0; ; {
		loc := secretKeyValueRe.FindStringIndex(content[offset:])
		if loc == nil {
			return
		}
		start, end := offset+loc[0], offset+loc[1]
		if ref, ok := leadingSourceLocationReference(content[:start], content[start:end]); ok {
			offset = start + len(ref)
			continue
		}
		visit(start, end)
		offset = end
	}
}

// isSourceLocationBoundary reports whether rest ends a source reference: it
// opens with closing or sentence punctuation, and no other ASCII text is glued
// behind that punctuation (`108;SummerDemo` is one value, not a line number).
// A following credential assignment is allowed because it is scanned itself.
func isSourceLocationBoundary(rest string) bool {
	if rest == "" {
		return true
	}
	first, _ := utf8.DecodeRuneInString(rest)
	cjkPunct := first > unicode.MaxASCII && unicode.IsPunct(first) && !unicode.Is(unicode.Pd, first)
	if !cjkPunct && !strings.ContainsRune(")]}>`,;.:*?!", first) {
		return false
	}
	tail := strings.TrimLeft(rest, "([{<)]}>`,;.:*?!")
	return tail == "" || tail[0] >= utf8.RuneSelf || gluedKeyRe.MatchString(tail)
}

// isSourceAfterProseLabel recognizes a source token after a weak colon label.
// Markdown code spans are presentation syntax here. Literal quotes and
// assignments already establish a value boundary for their punctuation.
func isSourceAfterProseLabel(prefix, value string) bool {
	if !strings.HasSuffix(strings.TrimSpace(prefix), ":") ||
		unquoteSecretValue(value) != value && !strings.HasPrefix(value, "`") {
		return false
	}
	stem := proseSourceCandidate(value)
	return stem != value && learnableSecretValue(stem) == ""
}

func proseSourceCandidate(value string) string {
	isFraming := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }
	stem := strings.TrimRightFunc(value, isFraming)
	for offset, r := range stem {
		// Once exposed, a path prefix belongs to the source token. Preserve
		// it so the same path rule applies to both bare and wrapped values.
		if !isFraming(r) || hasSourcePathPrefix(stem[offset:]) {
			return stem[offset:]
		}
	}
	return ""
}

// looksLikeSourceText reports a value whose shape says it is a word or a
// piece of code that merely sits beside a credential-named key. Reviewing
// source code feeds this file lines such as `token = filepath.ToSlash(token)`
// and `providerAPIKey: providerConfig.ProviderAPIKey`, and a model reasoning
// about it wrote `secretKeyValueRe: requires key names`. Learning those
// values redacted the word "requires", a document path, and a workset binding
// out of every later durable record, and each rewrite changed the record's
// idempotency key, so unchanged tasks were appended to the event store again.
func looksLikeSourceText(value string) bool {
	// These public policy modes describe credential handling, for example
	// "Missing credential: fail-closed". They are not values to learn and
	// replace in every later record. Keyed values remain masked, and an
	// explicitly registered credential still overrides this learning guard.
	switch strings.ToLower(value) {
	case "fail-closed", "fail-open", "deny-by-default", "allow-by-default":
		return true
	}
	// A value made only of letters and underscores is a word or an identifier,
	// such as `requires`, `requestTokens`, or `SERVICE_API_KEY`. A credential
	// like that is still redacted
	// beside its key; it is only not matched when it later appears alone.
	if strings.IndexFunc(value, func(r rune) bool { return r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') }) < 0 {
		return true
	}
	// The middle of a string concatenation: `"api_token=" + secret + "\n"`.
	if strings.HasPrefix(value, "+ ") || strings.HasSuffix(value, " +") {
		return true
	}
	return callOrIndexRe.MatchString(value) || selectorChainRe.MatchString(value)
}

// redactURLUserinfo replaces an embedded URL password with the redaction
// marker while preserving the username, scheme, host, and path. The match
// argument is the full substring captured by urlUserInfoRe (groups: scheme,
// userinfo-with-trailing-`@`). If the userinfo has no `:`, the URL carries
// only a username and is left unchanged — username-only URLs are explicitly
// out of scope. When record is set, it receives the bare password so any
// later bare re-print is also redacted; isLearnableSecret rejects the full
// `user:pass@host` substring because it contains `://`, so only the bare
// password is passed to the learner.
func redactURLUserinfo(match string, record func(string)) string {
	parts := urlUserInfoRe.FindStringSubmatch(match)
	if len(parts) != 3 {
		return match
	}
	scheme, userinfoWithAt := parts[1], parts[2]
	userinfo := strings.TrimSuffix(userinfoWithAt, "@")
	colon := strings.Index(userinfo, ":")
	if colon < 0 {
		// Username only — out of scope.
		return match
	}
	password := userinfo[colon+1:]
	if password == "" {
		// An empty password carries no secret; leave the URL alone.
		return match
	}
	if record != nil {
		record(password)
	}
	username := userinfo[:colon]
	return scheme + "://" + username + ":" + redactedSecret + "@" + match[len(scheme)+len("://")+len(userinfoWithAt):]
}

// scanTextCredentialValues scans content for key/value credential shapes and records
// their values. The cheap key-name pre-filter keeps this off the hot path for
// the overwhelming majority of content, which mentions no credential at all.
func scanTextCredentialValues(content string, record func(string)) {
	if !mayContainSecretKeyName(content) && !strings.Contains(strings.ToLower(content), "authorization") {
		return
	}
	for _, re := range []*regexp.Regexp{secretKeyValueRe, secretJSONRe, secretEnvRe, secretAuthorizationRe} {
		if re == secretKeyValueRe {
			scanKeyValueCredentialValues(content, record)
			continue
		}
		for _, match := range re.FindAllStringSubmatch(content, -1) {
			if len(match) == 3 {
				if re == secretJSONRe &&
					safeSecretMetadataValue(secretKeyFromPrefix(match[1]), unquoteSecretValue(match[2])) {
					continue
				}
				// Authorization's value group captures the trailing quote
				// when the header is wrapped (`Authorization: Bearer
				// FAKEtoken'`); trim it so the learned value matches the
				// visible redaction and bare re-prints stay redacted.
				value := match[2]
				if re == secretAuthorizationRe {
					value, _ = trimTrailingQuote(value)
				}
				record(value)
			}
		}
	}
}

func scanKeyValueCredentialValues(content string, record func(string)) {
	eachKeyValueMatch(content, func(start, end int) {
		match := secretKeyValueRe.FindStringSubmatch(content[start:end])
		if len(match) != 3 {
			return
		}
		if safeSecretMetadataValue(secretKeyFromPrefix(match[1]), unquoteSecretValue(match[2])) {
			return
		}
		if isSourceAfterProseLabel(match[1], match[2]) {
			return
		}
		record(match[2])
	})
}

// redactKeyValues rewrites credential key/value pairs and leaves source-code
// location references (`secrets.go:123`,
// `internal/team/token_budget.go:108-129`) unchanged: their key word is part of
// a filename and the value is a line number, column, or range.
func redactKeyValues(content string) string {
	var out strings.Builder
	copied := 0
	eachKeyValueMatch(content, func(start, end int) {
		out.WriteString(content[copied:start])
		out.WriteString(redactKeyValue(content[start:end]))
		copied = end
	})
	if copied == 0 {
		return content
	}
	out.WriteString(content[copied:])
	return out.String()
}

// redactLearnedSecrets replaces every remembered credential value, wherever it
// appears and whether or not it still has a key beside it.
func redactLearnedSecrets(content string) string {
	learnedSecrets.RLock()
	matches := make([]credentialMatch, 0, len(learnedSecrets.order))
	for _, value := range learnedSecrets.order {
		matches = append(matches, learnedSecrets.values[value])
	}
	learnedSecrets.RUnlock()
	for _, match := range matches {
		// The literal probe is a cheap reject: scanning for a fixed substring
		// is far cheaper than running the prefix-chain regex over content that
		// cannot contain the secret at all.
		if strings.Contains(content, match.probe) {
			content = match.pattern.ReplaceAllString(content, redactedSecret)
		}
	}
	return content
}

// RedactSecrets removes recognizable credential values before content is
// persisted to workspace logs or session state. It intentionally preserves
// keys and surrounding prose so diagnostics remain useful. JSON documents,
// JSONL records, and fenced JSON are redacted structurally before prose rules
// can rewrite their serialized string delimiters.
func RedactSecrets(content string) string {
	return redactSecretsText(content, true, nil)
}

// redactSecretsText is RedactSecrets with the learning pass optional. The JSON
// walk learns from every string in discoverJSONSecrets before it redacts any,
// so learning again from each string would only repeat that work.
func redactSecretsText(content string, learn bool, scope *SecretRedactionScope) string {
	if redacted, ok := redactStructuredText(content, learn, scope); ok {
		return redacted
	}
	return redactSecretsPlainText(content, learn, scope)
}

func redactSecretsPlainText(content string, learn bool, scope *SecretRedactionScope) string {
	// Every key-based pattern below requires a credential key name, and the
	// authorization pattern requires its header name. Checking for those
	// literals once skips the patterns for the ordinary text that has neither.
	// The replacements only ever insert redactedSecret, so an earlier pass
	// cannot introduce a match for a later one.
	hasKeyName := mayContainSecretKeyName(content)
	hasAuthorization := strings.Contains(strings.ToLower(content), "authorization")
	// Learn before redacting: the passes below destroy the very values that a
	// later bare occurrence has to be matched against.
	if learn && (hasKeyName || hasAuthorization) {
		scanTextCredentialValues(content, learnSecretValue)
	}
	content = scope.mask(content)
	if strings.Contains(content, "PRIVATE KEY-----") {
		content = privateKeyBlockRe.ReplaceAllString(content, redactedSecret)
	}
	// Prefix-only credential formats (OpenAI `sk-`/`sk-proj-`, GitHub `ghp_`,
	// AWS `AKIA`, Slack `xoxb-`) are matched without an adjacent
	// credential-named key. Running this pass after the private-key block
	// pass keeps PEM armor intact, and running it before the
	// authorization/JSON/key/env passes means a value that appears both bare
	// and under a key in the same chunk is redacted on the first occurrence
	// regardless of which form comes first. The marker [REDACTED] does not
	// contain any prefix literal, so the literal gate rejects re-process
	// inputs cheaply.
	if mayContainCredentialPrefix(content) {
		content = openAISecretRe.ReplaceAllString(content, redactedSecret)
		content = openAIProjSecretRe.ReplaceAllString(content, redactedSecret)
		content = githubTokenRe.ReplaceAllString(content, redactedSecret)
		content = awsAccessKeyIDRe.ReplaceAllString(content, redactedSecret)
		content = slackTokenRe.ReplaceAllStringFunc(content, redactSlackTokenLengthGate)
	}
	// URL userinfo pass: rewrites `scheme://user:pass@host` to
	// `scheme://user:[REDACTED]@host`. Lives between the prefix-credential
	// pass (so PEM/prefix credentials are scrubbed first) and the
	// Authorization pass (so an embedded URL inside a Bearer value is
	// already scrubbed before Authorization captures it). The prefilter
	// rejects text without both `://` and `@` cheaply.
	if mayContainURLUserinfo(content) {
		content = urlUserInfoRe.ReplaceAllStringFunc(content, func(match string) string {
			if learn {
				return redactURLUserinfo(match, learnSecretValue)
			}
			return redactURLUserinfo(match, nil)
		})
	}
	if hasAuthorization {
		// ReplaceAllStringFunc preserves a trailing quote (`'` or `"`) the
		// way the Authorization header's value group captured it; the value
		// group itself is greedy, so without the trim the closing quote is
		// silently consumed and the surrounding curl/bash line becomes
		// syntactically broken. trimTrailingQuote is also used by
		// scanTextCredentialValues so the learned value matches the visible one.
		content = secretAuthorizationRe.ReplaceAllStringFunc(content, func(match string) string {
			parts := secretAuthorizationRe.FindStringSubmatch(match)
			if len(parts) != 3 {
				return match
			}
			_, quote := trimTrailingQuote(parts[2])
			return parts[1] + redactedSecret + quote
		})
	}
	if hasKeyName {
		content = secretJSONRe.ReplaceAllStringFunc(content, redactJSONKeyValue)
		content = redactKeyValues(content)
		content = secretEnvRe.ReplaceAllString(content, "${1}"+redactedSecret)
	}
	content = redactLearnedSecrets(content)
	return redactRegisteredSecrets(content)
}

func redactRegisteredSecrets(content string) string {
	processRedactors.RLock()
	redactors := append([]SecretRedactor(nil), processRedactors.items...)
	processRedactors.RUnlock()
	for _, redactor := range redactors {
		content = redactor.RedactText(content)
	}
	return content
}

// RedactJSON redacts secrets in a JSON document without applying text
// substitutions to the JSON syntax itself. String values are redacted as
// prose, while credential-looking object keys have their values replaced.
// The returned document is always freshly marshaled JSON.
func RedactJSON(data []byte) ([]byte, error) {
	value, err := decodeRedactionJSON(data)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(RedactDecodedJSON(value), "", "  ")
}

// RedactDecodedJSON applies the process redaction policy to a JSON value
// decoded with UseNumber. It mutates object and array values in place and
// returns the redacted value, which may replace a top-level scalar.
func RedactDecodedJSON(value any) any {
	discoverJSONSecrets(value, "", learnSecretValue)
	return redactJSONValue(value, "", nil)
}

// RedactJSONCompact is RedactJSON re-marshaled compactly. It is intended for
// JSONL records where MarshalIndent's newlines would break the
// one-record-per-line framing. Like RedactJSON, it decodes the document first
// so escaped string values are unescaped before redaction, which text redaction
// applied to the raw marshaled bytes would miss.
func RedactJSONCompact(data []byte) ([]byte, error) {
	return redactJSONCompact(data, nil)
}

func redactJSONCompact(data []byte, scope *SecretRedactionScope) ([]byte, error) {
	value, err := decodeRedactionJSON(data)
	if err != nil {
		return nil, err
	}
	if scope == nil {
		return json.Marshal(RedactDecodedJSON(value))
	}
	return json.Marshal(redactJSONValue(value, "", scope))
}

func decodeRedactionJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// RedactJSONFileData redacts a single JSON document with JSON-aware redaction.
// It returns the original bytes unchanged when redaction did not change the
// content semantically, so files without secrets are not reformatted.
func RedactJSONFileData(data []byte) []byte {
	redacted, err := RedactJSON(data)
	if err != nil {
		return []byte(RedactSecrets(string(data)))
	}
	if jsonSemanticEqual(data, redacted) {
		return data
	}
	return redacted
}

// RedactJSONLData redacts a JSONL stream line by line with JSON-aware
// redaction. Lines that do not change semantically are preserved verbatim so
// records without secrets keep their original formatting; non-JSON lines fall
// back to text redaction.
func RedactJSONLData(data []byte) []byte {
	lines := bytes.Split(data, []byte{'\n'})
	var out bytes.Buffer
	changed := false
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			r := []byte(RedactSecrets(string(line)))
			if !bytes.Equal(line, r) {
				changed = true
			}
			out.Write(r)
			continue
		}
		redacted, err := RedactJSONCompact(trimmed)
		if err != nil {
			r := []byte(RedactSecrets(string(line)))
			if !bytes.Equal(line, r) {
				changed = true
			}
			out.Write(r)
			continue
		}
		if !jsonSemanticEqual(trimmed, redacted) {
			changed = true
		}
		out.Write(redacted)
	}
	if !changed {
		return data
	}
	return out.Bytes()
}

// jsonSemanticEqual reports whether two JSON byte sequences decode to the same
// value, ignoring whitespace and key-ordering differences introduced by
// re-marshaling.
func jsonSemanticEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// discoverJSONSecrets completes the credential-key discovery pass before any
// string values are redacted. This keeps learned-secret behavior independent
// of the unspecified iteration order of decoded JSON objects.
func discoverJSONSecrets(value any, key string, record func(string)) {
	discoverJSONSecretValues(value, key, false, record)
}

func discoverJSONSecretValues(value any, key string, sensitive bool, record func(string)) {
	if !sensitive && key != "" && containsSecretKeyName(key) {
		if safeSecretMetadataValue(key, value) {
			return
		}
		if IsPublicTokenBudget(key, value) {
			return
		}
		if isNumericTelemetryValue(key, value) {
			return
		}
		_, telemetry := numericTelemetryKeys[strings.ToLower(key)]
		sensitive = !telemetry
		if _, numeric := value.(json.Number); telemetry && !numeric {
			return
		}
	}
	switch v := value.(type) {
	case string:
		if sensitive {
			record(v)
		} else {
			discoverTextSecrets(v, record)
		}
	case []any:
		for _, item := range v {
			discoverJSONSecretValues(item, "", sensitive, record)
		}
	case map[string]any:
		for k, item := range v {
			discoverJSONSecretValues(item, k, sensitive, record)
		}
	}
}

// IsRedactedJSONKey reports whether RedactJSON replaces the value stored
// under key regardless of the value's content. Numeric telemetry keys such
// as max_tokens keep numeric values and are not reported. Callers that must
// keep a JSON document byte-stable across event redaction use it to reject
// such keys up front.
func IsRedactedJSONKey(key string) bool {
	if key == "" || !containsSecretKeyName(key) {
		return false
	}
	_, telemetry := numericTelemetryKeys[strings.ToLower(key)]
	return !telemetry && !isPublicTokenBudgetKey(key)
}

func redactJSONValue(value any, key string, scope *SecretRedactionScope) any {
	if scope != nil && scope.matchesJSONScalar(value) {
		return redactedSecret
	}
	if key != "" && containsSecretKeyName(key) {
		if safeSecretMetadataValue(key, value) {
			return scope.mask(value.(string))
		}
		if IsPublicTokenBudget(key, value) {
			return value
		}
		if isNumericTelemetryValue(key, value) {
			return redactJSONValue(value, "", scope)
		}
		_, telemetry := numericTelemetryKeys[strings.ToLower(key)]
		if !telemetry {
			// A credential recognized by its JSON key must stay redacted when
			// the same value later shows up as bare text in a log or prompt.
			if text, ok := value.(string); ok && scope == nil {
				learnSecretValue(text)
			}
			return redactedSecret
		}
		if _, numeric := value.(json.Number); !numeric {
			return redactedSecret
		}
	}
	switch v := value.(type) {
	case string:
		return redactSecretsText(v, false, scope)
	case []any:
		for i := range v {
			v[i] = redactJSONValue(v[i], "", scope)
		}
	case map[string]any:
		if scope != nil {
			masked := make(map[string]any, len(v))
			for k, item := range v {
				name := scope.mask(k)
				if _, collision := masked[name]; collision {
					masked[name] = redactedSecret
				} else {
					masked[name] = redactJSONValue(item, k, scope)
				}
			}
			return masked
		}
		for k, item := range v {
			v[k] = redactJSONValue(item, k, nil)
		}
	}
	return value
}

// isNumericTelemetryValue accepts only the serialized shape of a numeric
// TelemetryValue. In particular, max_output_tokens must contain an integer
// value and may contain only the string metadata fields emitted by the
// telemetry DTO. Anything else remains a secret-looking value and is handled
// by the generic redaction path above.
func isNumericTelemetryValue(key string, value any) bool {
	if _, structured := structuredTelemetryKeys[strings.ToLower(key)]; !structured {
		return false
	}
	object, ok := value.(map[string]any)
	if !ok {
		return false
	}
	rawValue, ok := object["value"]
	if !ok {
		return false
	}
	number, ok := rawValue.(json.Number)
	if !ok {
		return false
	}
	if _, err := strconv.Atoi(number.String()); err != nil {
		return false
	}
	for field, fieldValue := range object {
		switch field {
		case "value":
			// Validated above.
		case "source", "provenance":
			if !validNumericTelemetryLabel(fieldValue, numericTelemetrySources) {
				return false
			}
		case "confidence":
			if !validNumericTelemetryLabel(fieldValue, numericTelemetryConfidences) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validNumericTelemetryLabel(value any, allowed map[string]struct{}) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return true
	}
	_, ok = allowed[text]
	return ok
}

func redactKeyValue(match string) string {
	parts := secretKeyValueRe.FindStringSubmatch(match)
	if len(parts) != 3 {
		return match
	}
	value := parts[2]
	if safeSecretMetadataValue(secretKeyFromPrefix(parts[1]), unquoteSecretValue(value)) {
		return match
	}
	// Already redacted. Redaction has to be idempotent because redacted text is
	// re-redacted on the way to several surfaces, and the value pattern excludes
	// "]" — so a second pass over "api_token=[REDACTED]" captures "[REDACTED"
	// and re-appending the marker produced "api_token=[REDACTED]]".
	if unquoted := unquoteSecretValue(value); strings.Contains(unquoted, redactedSecret) || strings.Contains(redactedSecret, unquoted) {
		return match
	}
	if strings.HasPrefix(value, `"`) {
		return parts[1] + `"` + redactedSecret + `"`
	}
	if strings.HasPrefix(value, `\"`) {
		return parts[1] + `\"` + redactedSecret + `\"`
	}
	if strings.HasPrefix(value, "'") {
		return parts[1] + "'" + redactedSecret + "'"
	}
	return parts[1] + redactedSecret
}

func redactJSONKeyValue(match string) string {
	parts := secretJSONRe.FindStringSubmatch(match)
	if len(parts) != 3 {
		return match
	}
	value := unquoteSecretValue(parts[2])
	if safeSecretMetadataValue(secretKeyFromPrefix(parts[1]), value) {
		return match
	}
	learnSecretValue(value)
	return parts[1] + `"` + redactedSecret + `"`
}

func secretKeyFromPrefix(prefix string) string {
	if index := strings.IndexAny(prefix, ":="); index >= 0 {
		prefix = prefix[:index]
	}
	return strings.ToLower(strings.Trim(strings.TrimSpace(prefix), "\"'\\"))
}

func safeSecretMetadataValue(key string, value any) bool {
	allowed := safeSecretMetadataValues[strings.ToLower(strings.TrimSpace(key))]
	if len(allowed) == 0 {
		return false
	}
	text, ok := value.(string)
	if !ok {
		return false
	}
	_, ok = allowed[strings.ToLower(strings.TrimSpace(text))]
	return ok
}
