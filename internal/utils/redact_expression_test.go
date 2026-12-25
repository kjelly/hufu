package utils

import (
	"encoding/json"
	"strings"
	"testing"
)

// redactedReportFields runs text through RedactJSON as the `report` and the
// `limitations[].impact` of a result, which is where issue #327 was observed.
func redactedReportFields(t *testing.T, text string) (report, impact string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"report":      text,
		"limitations": []map[string]string{{"kind": "missing_context", "impact": text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	redacted, err := RedactJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Report      string `json:"report"`
		Limitations []struct {
			Impact string `json:"impact"`
		} `json:"limitations"`
	}
	if err := json.Unmarshal(redacted, &decoded); err != nil || len(decoded.Limitations) != 1 {
		t.Fatalf("decode redacted document: %v (%s)", err, redacted)
	}
	return decoded.Report, decoded.Limitations[0].Impact
}

// Issue #327: a spaced `==` lost its second character to the value pattern,
// and the first word of a sentence after an identifier and a colon was taken
// for a value. Each text must survive as plain text, as JSON fields and when
// redacted again.
func TestRedactionPreservesComparisonsAndProseAfterIdentifiers(t *testing.T) {
	cases := []struct{ name, text string }{
		{"observed comparison", "The u.TotalTokens == 0 comparison is masked."},
		{"observed neighbour without operator", "The u.TotalTokens check is masked."},
		{"observed identifier before colon", "The run uses tokenStepAdmission: the next stage checks usage."},
		{"observed neighbour with full stop", "The run uses tokenStepAdmission. The next stage checks usage."},
		{"comparison in a condition", "\tif s.finish == \"\" || s.tokens == 0 {"},
		{"comparison closing a sentence", "The guard is resp.Usage.OutputTokens == 0."},
		{"comparison in a code span", "`budget.maxTokens == limit` decides admission."},
		{"comparison with a selector", "if cfg.APIKey == other.Value) {"},
		{"comparison with a call", "ok := item.SecretRef == strings.TrimSpace(ref)"},
		{"comparison with nil", "if store.credential == nil {"},
		{"comparison with an empty string", "if req.Password == \"\" {"},
		{"comparison with a negative number", "passwordIndex == -1"},
		{"other identifier before colon", "secretKeyValueRe: requires key names to match."},
		{"pascal case identifier before colon", "PasswordPolicyCheck: it rejects short input."},
		{"snake case identifier before colon", "token_step_admission: the next stage checks usage"},
		{"source ranges of issue 295", "token_budget.go:108-129, next and (internal/team/token_budget.go:108) next"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			got := RedactSecrets(tc.text)
			if got != tc.text {
				t.Errorf("plain text = %q, want %q", got, tc.text)
			}
			if again := RedactSecrets(got); again != tc.text {
				t.Errorf("repeated redaction = %q, want %q", again, tc.text)
			}
			report, impact := redactedReportFields(t, tc.text)
			if report != tc.text || impact != tc.text {
				t.Errorf("JSON report = %q, impact = %q, want %q", report, impact, tc.text)
			}
			if again := RedactSecrets("unrelated " + tc.text); again != "unrelated "+tc.text {
				t.Errorf("text was rewritten after discovery: %q", again)
			}
		})
	}
}

// The counterexamples of issue #327: a value beside a credential key stays
// masked in every form, also when the same sentence holds a preserved
// expression, and a learned value stays masked when it later stands alone.
func TestRedactionStillMasksCredentialsBesideComparisonsAndProse(t *testing.T) {
	const secret = "Synth3ticFixture-9d41"
	cases := []struct {
		name, text string
		keep       []string
	}{
		{name: "assignment", text: "api_token = " + secret},
		{name: "tight assignment", text: "api_token=" + secret},
		{name: "colon assignment", text: "tokenStepAdmission: " + secret + " next stage"},
		{name: "similar key ending in a credential name", text: "tokenStepAdmissionSecret: " + secret},
		{name: "compared string literal", text: "if password == \"" + secret + "\" {"},
		{name: "compared single-quoted literal", text: "if cfg.token == '" + secret + "':"},
		{name: "compared raw literal", text: "if apiKey == `" + secret + "` {"},
		{name: "compared bare value", text: "password == " + secret},
		{name: "comparison then assignment", text: "The u.TotalTokens == 0 check runs before api_token=" + secret,
			keep: []string{"u.TotalTokens == 0 check"}},
		{name: "prose label then assignment", text: "tokenStepAdmission: the next stage reads password: " + secret,
			keep: []string{"tokenStepAdmission: the next stage reads"}},
		{name: "comparison and literal on one line", text: "if u.TotalTokens == 0 && token == \"" + secret + "\" {",
			keep: []string{"u.TotalTokens == 0 &&"}},
		{name: "tight comparison with colon", text: "tokens==api_token: " + secret},
		{name: "tight comparison with assignment", text: "tokens==password=" + secret},
		{name: "tight comparison with quoted assignment", text: "tokens==password=\"" + secret + "\""},
		{name: "tight comparison with call", text: "tokens==check(password=\"" + secret + "\")"},
		{name: "operand is another key", text: "tokens == api_token: " + secret,
			keep: []string{"tokens == api_token: "}},
		{name: "operand is another assigned key", text: "tokens == password=" + secret},
		{name: "operand selector is another key", text: "tokens == cfg.password = \"" + secret + "\""},
		{name: "operand call holds a pair", text: "tokens == check(password=\"" + secret + "\")",
			keep: []string{"tokens == check(password="}},
		{name: "operand literal holds a pair", text: "token == \"password=" + secret + "\""},
		{name: "operand is followed by a pair", text: "tokens == 0;api_token=" + secret,
			keep: []string{"tokens == 0;api_token="}},
		{name: "chained comparison", text: "tokens == api_token == \"" + secret + "\"",
			keep: []string{"tokens == api_token == "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			report, impact := redactedReportFields(t, tc.text)
			resetLearnedSecrets(t)
			plain := RedactSecrets(tc.text)
			for form, got := range map[string]string{"plain": plain, "repeated": RedactSecrets(plain), "report": report, "impact": impact} {
				if strings.Contains(got, secret) || !strings.Contains(got, redactedSecret) {
					t.Errorf("%s form kept the synthetic credential: %q", form, got)
				}
				for _, keep := range tc.keep {
					if !strings.Contains(got, keep) {
						t.Errorf("%s form %q lost %q", form, got, keep)
					}
				}
			}
			if got := RedactSecrets("echo " + secret + " end"); got != "echo [REDACTED] end" {
				t.Errorf("bare value after discovery = %q", got)
			}
		})
	}
}

// Where a sentence cannot be told from a value, masking wins. These inputs
// are the known limitations of the #327 rules and are rewritten on purpose.
func TestRedactionKeepsMaskingAmbiguousLabelsAndOperands(t *testing.T) {
	for _, text := range []string{
		"password: the next stage",
		"api_token: the next stage checks usage.",
		"u.TotalTokens: the sum of both counters.",
		"tokenStepAdmission: disabled.",
		"tokenStepAdmission: Stage two checks usage.",
		"tokenStepAdmission:the next stage",
		"tokenStepAdmission = the next stage",
		"token := strings.ReplaceAll(part, \"~\", \"~0\")",
		"u.TotalTokens == 0x1F",
		"token === 0",
		"password==Synth3ticFixture",
	} {
		t.Run(text, func(t *testing.T) {
			resetLearnedSecrets(t)
			if got := RedactSecrets(text); got == text || !strings.Contains(got, redactedSecret) {
				t.Errorf("RedactSecrets(%q) = %q, want it masked", text, got)
			}
		})
	}
}

func TestRedactionMasksCredentialKeyLabels(t *testing.T) {
	for _, key := range []string{"secret_key", "token_key", "password_key", "client_secret_key", "client-secret-key", "clientSecretKey"} {
		t.Run(key, func(t *testing.T) {
			resetLearnedSecrets(t)
			text := key + ": supersecretvalue the next stage checks usage."
			want := key + ": [REDACTED] the next stage checks usage."
			report, impact := redactedReportFields(t, text)
			if plain := RedactSecrets(text); plain != want || RedactSecrets(plain) != want || report != want || impact != want {
				t.Errorf("plain = %q, report = %q, impact = %q, want %q", plain, report, impact, want)
			}
			if got := RedactSecrets("echo supersecretvalue"); got != "echo supersecretvalue" {
				t.Errorf("learned an ordinary word: %q", got)
			}
		})
	}
}

func TestRedactionMasksOverlappingCredentialValues(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"tokens==api_token: SECRET", "tokens=[REDACTED]"},
		{"password: =Synth3ticFixture-9d41/api_token=other", "password: [REDACTED]"},
		{"password==Synth3ticFixture-9d41/api_token=other", "password=[REDACTED]"},
		{"password = =Synth3ticFixture-9d41/api_token=other", "password = [REDACTED]"},
		{"password==Synth3ticFixture-9d41/api_token: other", "password=[REDACTED]"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			resetLearnedSecrets(t)
			text, want := tc.text+" next", tc.want+" next"
			report, impact := redactedReportFields(t, text)
			resetLearnedSecrets(t)
			plain := RedactSecrets(text)
			for _, got := range []string{plain, RedactSecrets(plain), report, impact} {
				if got != want {
					t.Errorf("incomplete outer mask: %q", got)
				}
			}
		})
	}
}

func TestRedactionSkipsIntermediateTightComparisons(t *testing.T) {
	resetLearnedSecrets(t)
	const secret = "Synth3ticFixture-9d41"
	text := strings.Repeat("token==", 1024) + "api_token: " + secret + " next"
	// Each complete match consumes the remaining unquoted operand. Retaining
	// a full match per intermediate key would scan quadratically many bytes.
	if matches := secretKeyValueMatches(text); len(matches) != 2 {
		t.Fatalf("got %d matches, want only the outer comparison and final pair", len(matches))
	}
	if got := RedactSecrets(text); got != "token=[REDACTED] next" {
		t.Errorf("unexpected chain redaction: %q", got)
	}
	if got := RedactSecrets("echo " + secret); got != "echo [REDACTED]" {
		t.Errorf("nested value not learned: %q", got)
	}
}

func TestRedactionMasksFinalCredentialInMixedComparison(t *testing.T) {
	const secret = "Synth3ticFixture-9d41"
	for _, operand := range []string{"password=ignored/api_token: ", "password:ignored/api_token = ", "token==password=ignored/api_token : "} {
		t.Run(operand, func(t *testing.T) {
			resetLearnedSecrets(t)
			text := "tokens==" + operand + secret + " next"
			report, impact := redactedReportFields(t, text)
			resetLearnedSecrets(t)
			plain := RedactSecrets(text)
			for _, got := range []string{plain, RedactSecrets(plain), report, impact} {
				if got != "tokens=[REDACTED] next" {
					t.Errorf("incomplete mixed comparison mask: %q", got)
				}
			}
			if got := RedactSecrets("echo " + secret); got != "echo [REDACTED]" {
				t.Errorf("final value not learned: %q", got)
			}
		})
	}
}
