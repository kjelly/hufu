package utils

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContainsSecretKeyNameMatchesRegex(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "empty", content: ""},
		{name: "plain prose", content: "review the latest commit for regressions"},
		{name: "lowercase token", content: "max token budget"},
		{name: "uppercase env", content: "export GITHUB_TOKEN=abc"},
		{name: "mixed case", content: "PassWord: hunter2"},
		{name: "passwd", content: "/etc/passwd"},
		{name: "credential", content: "Credentials rotated"},
		{name: "api key underscore", content: "API_KEY=1"},
		{name: "api key hyphen", content: "x-api-key: 1"},
		{name: "api key joined", content: "apikey"},
		{name: "api key spaced", content: "api key"},
		{name: "access key", content: "Access-Key"},
		{name: "private key", content: "private_key"},
		{name: "private key spaced", content: "BEGIN PRIVATE KEY"},
		{name: "kelvin sign", content: "toKen=1"},
		{name: "long s", content: "ſecret: 1"},
		{name: "long s without keyword", content: "ſome text"},
		{name: "non-ascii prose", content: "檢查硬碟效能"},
		{name: "non-ascii with keyword", content: "秘密 secret 值"},
		{name: "dotless i", content: "credentıal"},
		{name: "dotted capital i", content: "credentİal"},
		{name: "near miss", content: "tok en sec ret pass word"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := secretKeyNameRe.MatchString(tc.content)
			if got := containsSecretKeyName(tc.content); got != want {
				t.Fatalf("containsSecretKeyName(%q) = %v, regex = %v", tc.content, got, want)
			}
		})
	}
}

func TestRedactSecretsPrefilterKeepsRedaction(t *testing.T) {
	cases := []struct {
		name    string
		content string
		secret  string
	}{
		{name: "key value", content: "api_token=abcdef123456", secret: "abcdef123456"},
		{name: "json key", content: `{"client_secret":"s3cr3t-value"}`, secret: "s3cr3t-value"},
		{name: "env uppercase", content: "export DB_PASSWORD=Sup3rS3cret", secret: "Sup3rS3cret"},
		{name: "authorization header", content: "Authorization: Bearer abc.def.ghi", secret: "abc.def.ghi"},
		{name: "private key block", content: "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----", secret: "MIIE"},
		{name: "kelvin sign key", content: "toKen=kelvin-secret-value", secret: "kelvin-secret-value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			got := RedactSecrets(tc.content)
			if strings.Contains(got, tc.secret) || !strings.Contains(got, redactedSecret) {
				t.Fatalf("RedactSecrets(%q) = %q, want %q redacted", tc.content, got, tc.secret)
			}
		})
	}
}

func TestRedactSecretsLeavesTextWithoutKeyNamesUnchanged(t *testing.T) {
	resetLearnedSecrets(t)
	const content = "internal/team/coordinator_session.go:759 saveCheckpoint rewrites session.json"
	if got := RedactSecrets(content); got != content {
		t.Fatalf("RedactSecrets changed text without credential key names: %q", got)
	}
}

// TestRedactSecretsKeepsSourceCodeLocationReferences is the regression for
// treating `secrets.go:123`, `token_budget.go:108-129, next`,
// `(internal/team/token_budget.go:108) next`, or
// `internal/teampkg/secrets.go:123:45` as a credential. The key word in the
// filename is a credential name and the value is just a line/column/range, so
// rewriting it loses the evidence a failed run or review records.
func TestRedactSecretsKeepsSourceCodeLocationReferences(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		// Issue #295 exact cases and controls
		{name: "issue 295 line range with comma", content: "token_budget.go:108-129, next"},
		{name: "issue 295 parenthesized line", content: "(internal/team/token_budget.go:108) next"},
		{name: "issue 295 line only", content: "token_budget.go:108"},
		{name: "issue 295 line and column", content: "token_budget.go:108:129"},
		{name: "issue 295 non-keyword filename control", content: "budget_manager.go:108-129, next"},

		// Account identifiers in code do not imply a credential setting.
		{name: "Go declaration before citation", content: "username := config.User\ntoken_budget.go:108-129, next"},
		{name: "Go declaration after citation", content: "token_budget.go:108-129\nusername:=config.User"},
		{name: "Go declaration on same line", content: "username := config.User // token_budget.go:108-129"},
		{name: "Go comparison before citation", content: "if login == account {\n  token_budget.go:108-129\n}"},
		{name: "Go fenced declaration", content: "```go\nusername := config.User\ntoken_budget.go:108-129, next\n```"},
		{name: "Go fenced assignment", content: "~~~go\nusername = config.User\ntoken_budget.go:108-129, next\n~~~"},
		{name: "Go fenced reverse assignment", content: "```go\ntoken_budget.go:108-129\nusername = config.User\n```"},
		{name: "path account file before path citation", content: "internal/auth/login.go:45 calls internal/auth/token_store.go:108 without a check."},
		{name: "path account file beside path citation", content: "internal/auth/login.go:45 and internal/auth/token.go:12 disagree."},
		{name: "path user test before path citation", content: "internal/auth/user_test.go:45 covers internal/auth/token.go:12 only."},
		{name: "login label before path citation", content: "Login: internal/auth/token.go:12 never checks expiry"},
		{name: "login label before bare citation on next line", content: "Login: internal/auth/token.go:12 never checks expiry\ntoken_budget.go:108"},
		{name: "path account file before bare citation", content: "internal/auth/login.go:45呼叫 the check\ntoken_store.go:108"},
		{name: "two exact locations", content: "`user.go:45`\ntoken_budget.go:108"},
		{name: "two exact locations reversed", content: "token_budget.go:108\n(login.go:45)"},
		{name: "two exact locations inline", content: "user.go:45 `token_budget.go:108`"},
		{name: "terminal punctuation on account citation", content: "src/user.go:45;\ntoken_budget.go:108"},
		{name: "multiple references after account citation", content: "(user.go:45); login.go:12:7, token_budget.go:108-129"},
		{name: "relative path after account citation", content: "user.go:45; internal/team/token_budget.go:108"},
		{name: "absolute path after account citation", content: "user.go:45; (/src/internal/token_budget.go:108-129)"},
		{name: "framed paths after account citation", content: "`user.go:45`、`../src/token_budget.go:108:12`"},
		{name: "Markdown punctuation after account citation", content: "(`user.go:45`).\ntoken_budget.go:108"},
		{name: "two exact locations fenced", content: "```go\nuser.go:45\ntoken_budget.go:108\n```"},
		{name: "source citations on adjacent lines", content: "(user.go:45)\ntoken_budget.go:108-129, next"},
		{name: "account and citation in prose", content: "username=demo\nSee token_budget.go:108-129, next"},

		// Existing cases
		{name: "secrets line", content: "secrets.go:123"},
		{name: "token store line", content: "token_store.go:45"},
		{name: "path line and column", content: "internal/teampkg/secrets.go:123:45"},
		{name: "prose around path line", content: "see internal/team/secrets.go:99 for the leak"},
		{name: "trace credential store", content: "trace ends at credential_store.go:7:42"},

		// Other credential-word filenames, ranges, columns, parens, Markdown, punctuation
		{name: "path to credential-named file range", content: "internal/utils/secrets.go:10-20"},
		{name: "path to dotted file range", content: "internal/pb/token_store.pb.go:10-20"},
		{name: "credential store line col range", content: "credential_store.go:7:4-7:42"},
		{name: "password policy line col to line", content: "password_policy.py:12:3-45"},
		{name: "api key loader line to line col", content: "api_key_loader.ts:12-45:8"},
		{name: "four digit line range", content: "token_budget.go:1080-1290"},
		{name: "ascii parenthesized range", content: "(internal/team/token_budget.go:108-129)"},
		{name: "cjk parenthesized range", content: "（internal/team/token_budget.go:108-129）說明"},
		{name: "markdown inline code range", content: "`token_budget.go:108-129`"},
		{name: "parenthesized inline code with period", content: "(`internal/team/token_budget.go:108-129`)."},
		{name: "inline code separated by cjk comma", content: "`token_budget.go:108`、`token_budget.go:108:129`"},
		{name: "bold markdown range", content: "**token_budget.go:108-129**"},
		{name: "adjacent ascii punctuation", content: "refs: token_budget.go:108-129. token_budget.go:108; token_budget.go:108: token_budget.go:108, token_budget.go:108? token_budget.go:108!"},
		{name: "adjacent cjk punctuation", content: "見 token_budget.go:108-129，token_budget.go:108。token_budget.go:108:129、下一個"},
		{name: "square bracketed range", content: "[internal/team/token_budget.go:108-129]"},
		{name: "paired CJK after prose", content: "見（internal/team/token_budget.go:108）的BudgetManager"},
		{name: "inline CJK after prose", content: "見 `token_budget.go:108-129`的說明"},
		{name: "cjk prose glued after parenthesis", content: "（internal/team/token_budget.go:108）的BudgetManager"},
		{name: "adjacent references", content: "token_budget.go:108)(token_store.go:9)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			got := RedactSecrets(tc.content)
			if got != tc.content {
				t.Errorf("RedactSecrets rewrote source-code location reference %q -> %q", tc.content, got)
			}
			if twice := RedactSecrets(got); twice != got {
				t.Errorf("redaction of %q was not idempotent: got %q then %q", tc.content, got, twice)
			}

			resetLearnedSecrets(t)
			rawJSON, err := json.Marshal(map[string]any{
				"report":      tc.content,
				"limitations": []map[string]string{{"kind": "missing_context", "impact": tc.content}},
			})
			if err != nil {
				t.Fatal(err)
			}
			redactedJSON, err := RedactJSON(rawJSON)
			if err != nil {
				t.Fatalf("RedactJSON(%q) error: %v", tc.content, err)
			}
			var decoded struct {
				Report      string `json:"report"`
				Limitations []struct {
					Impact string `json:"impact"`
				} `json:"limitations"`
			}
			if err := json.Unmarshal(redactedJSON, &decoded); err != nil {
				t.Fatalf("unmarshal redacted JSON: %v", err)
			}
			if decoded.Report != tc.content || len(decoded.Limitations) != 1 || decoded.Limitations[0].Impact != tc.content {
				t.Errorf("RedactJSON rewrote %q -> report=%q impact=%q", tc.content, decoded.Report, decoded.Limitations[0].Impact)
			}
			twiceJSON, err := RedactJSON(redactedJSON)
			if err != nil {
				t.Fatalf("second RedactJSON error: %v", err)
			}
			if string(twiceJSON) != string(redactedJSON) {
				t.Errorf("RedactJSON of %q was not idempotent", tc.content)
			}
		})
	}

	t.Run("four digit line range is not learned", func(t *testing.T) {
		resetLearnedSecrets(t)
		const content = "see token_budget.go:1080-1290 then count 1080-1290"
		if got := RedactSecrets(content); got != content {
			t.Fatalf("RedactSecrets learned line range: %q -> %q", content, got)
		}
	})
}

// TestRedactSecretsStillRedactsRealCredentials pins the other half of the
// regression: even though file references with credential words must survive,
// a real key/value pair under the same kind of key still has to be redacted.
func TestRedactSecretsStillRedactsRealCredentials(t *testing.T) {
	cases := []struct {
		name    string
		content string
		secret  string
	}{
		{name: "api_token assignment", content: "api_token=abcd1234efgh", secret: "abcd1234efgh"},
		{name: "password colon space", content: "password: hunter2", secret: "hunter2"},
		{name: "env db password", content: "DB_PASSWORD=xyz", secret: "xyz"},
		{name: "filename colon space secret", content: "token_budget.go: s3cr3tValue123", secret: "s3cr3tValue123"},
		{name: "filename equals range", content: "token_budget.go=108-129", secret: "108-129"},
		{name: "filename line dash secret", content: "token_budget.go:108-s3cr3tValue123", secret: "s3cr3tValue123"},
		{name: "filename triple range", content: "token_budget.go:108-129-345", secret: "108-129-345"},
		{name: "filename line dot secret", content: "token_budget.go:108.s3cr3tValue123", secret: "s3cr3tValue123"},
		{name: "filename line colon secret", content: "token_budget.go:108:s3cr3tValue123", secret: "s3cr3tValue123"},
		{name: "filename line star secret", content: "token_budget.go:108*s3cr3tValue123", secret: "s3cr3tValue123"},
		{name: "filename quoted range", content: `token_budget.go:"108-129"`, secret: "108-129"},
		{name: "paired go properties punctuation", content: "username.go:app\npassword.go:75395128!", secret: "75395128"},
		{name: "paired go properties punctuation beside reference", content: "token_budget.go:108-129, next\nusername.go:app\npassword.go:75395128!", secret: "75395128"},
		{name: "paired go properties semicolon", content: "username.go:app\npassword.go:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "paired go properties semicolon beside reference", content: "token_budget.go:108-129, next\nusername.go:app\npassword.go:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "paired go properties range", content: "username.go:app\npassword.go:4839-7251", secret: "4839-7251"},
		{name: "paired go properties range beside reference", content: "token_budget.go:108-129, next\nusername.go:app\npassword.go:4839-7251", secret: "4839-7251"},
		{name: "paired php properties punctuation", content: "username.php:app\npassword.php:75395128!", secret: "75395128"},
		{name: "paired php properties punctuation beside reference", content: "token_budget.go:108-129, next\nusername.php:app\npassword.php:75395128!", secret: "75395128"},
		{name: "paired php properties semicolon", content: "username.php:app\npassword.php:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "paired php properties semicolon beside reference", content: "token_budget.go:108-129, next\nusername.php:app\npassword.php:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "paired php properties range", content: "username.php:app\npassword.php:4839-7251", secret: "4839-7251"},
		{name: "paired php properties range beside reference", content: "token_budget.go:108-129, next\nusername.php:app\npassword.php:4839-7251", secret: "4839-7251"},
		{name: "qualified go properties punctuation", content: "username.prod.go:app\npassword.prod.go:75395128!", secret: "75395128"},
		{name: "qualified go properties punctuation beside reference", content: "token_budget.go:108-129, next\nusername.prod.go:app\npassword.prod.go:75395128!", secret: "75395128"},
		{name: "qualified go properties semicolon", content: "username.prod.go:app\npassword.prod.go:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "qualified go properties semicolon beside reference", content: "token_budget.go:108-129, next\nusername.prod.go:app\npassword.prod.go:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "qualified go properties range", content: "username.prod.go:app\npassword.prod.go:4839-7251", secret: "4839-7251"},
		{name: "qualified go properties range beside reference", content: "token_budget.go:108-129, next\nusername.prod.go:app\npassword.prod.go:4839-7251", secret: "4839-7251"},
		{name: "qualified php properties punctuation", content: "username.prod.php:app\npassword.prod.php:75395128!", secret: "75395128"},
		{name: "qualified php properties punctuation beside reference", content: "token_budget.go:108-129, next\nusername.prod.php:app\npassword.prod.php:75395128!", secret: "75395128"},
		{name: "qualified php properties semicolon", content: "username.prod.php:app\npassword.prod.php:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "qualified php properties semicolon beside reference", content: "token_budget.go:108-129, next\nusername.prod.php:app\npassword.prod.php:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "qualified php properties range", content: "username.prod.php:app\npassword.prod.php:4839-7251", secret: "4839-7251"},
		{name: "qualified php properties range beside reference", content: "token_budget.go:108-129, next\nusername.prod.php:app\npassword.prod.php:4839-7251", secret: "4839-7251"},
		{name: "fenced compound properties semicolon", content: "```properties\nusername_prod.php:app\npassword_prod.php:2026;SummerDemo!\n```", secret: "SummerDemo"},
		{name: "compound properties semicolon beside reference", content: "token_budget.go:108-129, next\nusername_prod.php:app\npassword_prod.php:2026;SummerDemo!", secret: "SummerDemo"},
		{name: "fenced compound properties fullwidth separator", content: "```properties\nusername_prod.php:app\npassword_prod.php:2026；SummerDemo!\n```", secret: "2026；SummerDemo!"},
		{name: "unicode sentence separator", content: "token_loader.go:2026。SummerDemo!", secret: "2026。SummerDemo!"},
		{name: "mixed script after punctuation", content: "token_loader.go:2026;夏日Demo!", secret: "2026;夏日Demo!"},
		{name: "unicode suffix after mixed separators", content: "password_prod.php:2026；。夏天", secret: "2026；。夏天"},
		{name: "unframed Han suffix after prose", content: "見 token_loader.go:2026；夏天", secret: "2026；夏天"},
		{name: "unframed Han after path", content: "src/token_loader.go:2026。夏天", secret: "2026。夏天"},
		{name: "unpaired closing punctuation", content: "（earlier） token_loader.go:2026）夏日Demo!", secret: "2026）夏日Demo!"},
		{name: "nonletter unicode suffix", content: "token_loader.go:2026;🔒Demo", secret: "2026;🔒Demo"},
		{name: "standalone password range", content: "password_prod.php:4839-7251", secret: "4839-7251"},
		{name: "standalone password with punctuation", content: "password_prod.php:2026!", secret: "2026"},
		{name: "properties override exact line and column", content: "```properties\nmode=dev\ntoken_loader.go:123:456\n```", secret: "123:456"},
		{name: "account after Go declaration", content: "user := cfg.User; login=demo token_loader.go:4839-7251", secret: "4839-7251"},
		{name: "settings after source fence", content: "```go\nusername := config.User\n```\nusername=demo\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "equals pair inside source fence", content: "```go\nusername=demo\ntoken_loader.go:4839-7251\n```", secret: "4839-7251"},
		{name: "same line settings after comparison", content: "login == cfg.User; username=demo token_loader.go:4839-7251", secret: "4839-7251"},
		{name: "explicit properties in source fence", content: "```go\nusername_prod.php:demo\ntoken_loader.go:4839-7251\n```", secret: "4839-7251"},
		{name: "account and commented setting", content: "username=demo\ntoken_loader.go:4839-7251 # temporary", secret: "4839-7251"},
		{name: "source operator inside settings fence", content: "```properties\nusername := demo\ntoken_loader.go:4839-7251\n```", secret: "4839-7251"},
		{name: "paired settings followed by comma", content: "username=demo\ntoken_loader.go:4839-7251, next", secret: "4839-7251"},
		// Bare coordinate pairs are also valid settings. Keep them masked
		// unless the citation has independent structural evidence.
		{name: "ambiguous inline numeric pair", content: "username.go:45 token_loader.go:4839-7251", secret: "4839-7251"},
		{name: "ambiguous multiline numeric pair", content: "username.go:45\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "ambiguous reversed numeric pair", content: "token_loader.go:4839-7251\nusername.go:45", secret: "4839-7251"},
		{name: "bare single line coordinates", content: "user.go:45\ntoken_budget.go:108", secret: "108"},
		{name: "bare reverse coordinates", content: "token_budget.go:108\nlogin.go:45", secret: "108"},
		{name: "bare inline coordinates", content: "user.go:45 token_budget.go:108", secret: "108"},
		{name: "terminal punctuation alone", content: "user.go:45;\ntoken_budget.go:108", secret: "108"},
		{name: "bare coordinates before path", content: "user.go:45 token_loader.go:4839-7251 src/other.go:2", secret: "4839-7251"},
		{name: "unmatched wrapper on numeric account", content: "(username.go:45 token_loader.go:4839-7251", secret: "4839-7251"},
		{name: "account value after space", content: "username.go:45 demo\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "account value after punctuation", content: "username.go:45)demo\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "account value after unicode punctuation", content: "username.go:45。測試\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "account value after path", content: "username.go:45 src/user.go:12 demo\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "partial path in account value", content: "username.go:45 /other/value\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "account value after second coordinate", content: "username.go:45 login.go:12 extra\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "reverse account value after space", content: "token_loader.go:4839-7251\nusername.go:45 demo", secret: "4839-7251"},
		{name: "account value with numeric prefix", content: "username.go:45demo\ntoken_loader.go:4839-7251", secret: "4839-7251"},
		{name: "numeric account inside settings fence", content: "```ini\nuser.go:45\ntoken_loader.go:4839-7251\n```", secret: "4839-7251"},
		{name: "paired exact line", content: "USER_NAME=demo\r\n  token_loader.go:1234", secret: "1234"},
		{name: "paired range", content: "username_prod.php:app\npassword_prod.php:4839-7251", secret: "4839-7251"},
		{name: "reverse paired range", content: "token_loader.go:4839-7251\nusername_prod.php:app", secret: "4839-7251"},
		{name: "same line paired range", content: "username_prod.php:app token_loader.go:4839-7251", secret: "4839-7251"},
		{name: "second assignment after numeric property", content: "```properties\ntoken_loader.go:1234，api_token = secondSecret77\n```", secret: "secondSecret77"},
		{name: "non-source numeric property", content: "password.db:1234", secret: "1234"},
		{name: "oversized exact line", content: "token_loader.go:12345678", secret: "12345678"},
		{name: "compound property eight digits", content: "password_prod.php:75395128!", secret: "75395128"},
		{name: "glued text after closing paren", content: "token_budget.go:108)SummerDemo99", secret: "SummerDemo99"},
		{name: "compound credential-named key range", content: "db_password.go:4839-7251", secret: "4839-7251"},
		{name: "non-file api_token range", content: "api_token:108-129", secret: "108-129"},
		{name: "dotted token key range", content: "auth.token:4839-7251", secret: "4839-7251"},
		{name: "dotted password key punctuation", content: "password.db:75395128!", secret: "75395128"},
		{name: "sql password property punctuation", content: "password.sql:75395128!", secret: "75395128"},
		{name: "data file key range", content: "secret.json:4839-7251", secret: "4839-7251"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			got := RedactSecrets(tc.content)
			if strings.Contains(got, tc.secret) || !strings.Contains(got, redactedSecret) {
				t.Fatalf("RedactSecrets(%q) = %q, want %q redacted", tc.content, got, tc.secret)
			}
			if twice := RedactSecrets(got); twice != got {
				t.Fatalf("redaction of %q was not idempotent: got %q then %q", tc.content, got, twice)
			}

			resetLearnedSecrets(t)
			rawJSON, err := json.Marshal(map[string]string{"report": tc.content})
			if err != nil {
				t.Fatal(err)
			}
			redactedJSON, err := RedactJSON(rawJSON)
			if err != nil {
				t.Fatalf("RedactJSON(%q) error: %v", tc.content, err)
			}
			var decoded struct {
				Report string `json:"report"`
			}
			if err := json.Unmarshal(redactedJSON, &decoded); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(decoded.Report, tc.secret) || !strings.Contains(decoded.Report, redactedSecret) {
				t.Fatalf("RedactJSON(%q) = %q, want %q redacted", tc.content, decoded.Report, tc.secret)
			}
			twiceJSON, err := RedactJSON(redactedJSON)
			if err != nil {
				t.Fatal(err)
			}
			if string(twiceJSON) != string(redactedJSON) {
				t.Fatalf("RedactJSON of %q was not idempotent", tc.content)
			}
		})
	}
}

func TestRedactSecretsMixedSourceReferenceAndCredential(t *testing.T) {
	cases := []struct {
		name           string
		content        string
		wantPreserved  string
		secretToRedact string
		wantLearned    bool
	}{
		{
			name:           "ascii parenthesized ref and credential",
			content:        "See (internal/team/token_budget.go:108-129) next; api_token=mixSecretValue99",
			wantPreserved:  "See (internal/team/token_budget.go:108-129) next; ",
			secretToRedact: "mixSecretValue99",
			wantLearned:    true,
		},
		{
			name:           "cjk comma glued credential",
			content:        "見 token_budget.go:108-129，api_token=cjkMixSecret99",
			wantPreserved:  "見 token_budget.go:108-129，",
			secretToRedact: "cjkMixSecret99",
			wantLearned:    true,
		},
		{
			name:           "glued key with spaced value",
			content:        `見 token_budget.go:108，api_token: gluedSpaced99`,
			wantPreserved:  `見 token_budget.go:108，api_token: `,
			secretToRedact: "gluedSpaced99",
			wantLearned:    true,
		},
		{
			name:           "glued key with quoted value",
			content:        `token_budget.go:108，api_token="gluedQuoted99"`,
			wantPreserved:  `token_budget.go:108，api_token="`,
			secretToRedact: "gluedQuoted99",
			wantLearned:    true,
		},
		{
			name:           "glued key after semicolon",
			content:        `token_budget.go:108;password= gluedSemi99`,
			wantPreserved:  `token_budget.go:108;password= `,
			secretToRedact: "gluedSemi99",
			wantLearned:    true,
		},
		{
			name:           "credential with spaces around separator after unicode punctuation",
			content:        "token_budget.go:108，api_token = quotedDemo55",
			wantPreserved:  "token_budget.go:108，api_token = ",
			secretToRedact: "quotedDemo55",
			wantLearned:    true,
		},
		{
			name:           "configuration fence ends before source reference",
			content:        "~~~INI\ntoken_loader.go:9182-7654\n~~~\ntoken_loader.go:108-129, next",
			wantPreserved:  "~~~\ntoken_loader.go:108-129, next",
			secretToRedact: "9182-7654",
			wantLearned:    true,
		},
		{
			name:           "source and paired credentials on one line",
			content:        "See token_budget.go:108-129, next username=demo token_loader.go:4839-7251",
			wantPreserved:  "See token_budget.go:108-129, next username=demo ",
			secretToRedact: "4839-7251",
			wantLearned:    true,
		},
		{
			name:           "source citation before paired numeric properties",
			content:        "token_budget.go:108-129, next\nusername_prod.php:app\ntoken_loader.go:4839-7251",
			wantPreserved:  "token_budget.go:108-129, next\nusername_prod.php:app\n",
			secretToRedact: "4839-7251",
			wantLearned:    true,
		},
		{
			name:           "source citation before mixed script credential",
			content:        "見 token_budget.go:108-129，password_prod.php:2026；夏日Demo!",
			wantPreserved:  "見 token_budget.go:108-129，",
			secretToRedact: "2026；夏日Demo!",
			wantLearned:    true,
		},
		{
			name:           "dotted token key beside reference",
			content:        "See token_budget.go:108-129, next\nauth.token:4839-7251",
			wantPreserved:  "token_budget.go:108-129, next\n",
			secretToRedact: "4839-7251",
			wantLearned:    false,
		},
		{
			name:           "dotted password key beside reference",
			content:        "See token_budget.go:108-129, next\npassword.db:75395128!",
			wantPreserved:  "token_budget.go:108-129, next\n",
			secretToRedact: "75395128",
			wantLearned:    false,
		},
		{
			name:           "sql properties beside reference",
			content:        "See token_budget.go:108-129, next\nusername.sql:app\npassword.sql:75395128!",
			wantPreserved:  "token_budget.go:108-129, next\nusername.sql:app\n",
			secretToRedact: "75395128",
			wantLearned:    false,
		},
		{
			name:           "inline code ref and trailing dash secret",
			content:        "參考 `internal/team/token_budget.go:108` 與 token_budget.go:108-s3cr3tValue123",
			wantPreserved:  "參考 `internal/team/token_budget.go:108` 與 ",
			secretToRedact: "108-s3cr3tValue123",
			wantLearned:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetLearnedSecrets(t)
			got := RedactSecrets(tc.content)
			if !strings.Contains(got, tc.wantPreserved) {
				t.Fatalf("RedactSecrets(%q) = %q, lost %q", tc.content, got, tc.wantPreserved)
			}
			if strings.Contains(got, tc.secretToRedact) || !strings.Contains(got, redactedSecret) {
				t.Fatalf("RedactSecrets(%q) = %q, want %q redacted", tc.content, got, tc.secretToRedact)
			}
			if tc.wantLearned {
				if bare := RedactSecrets("repeat " + tc.secretToRedact); strings.Contains(bare, tc.secretToRedact) {
					t.Fatalf("expected %q to be learned after mixed redaction, got %q", tc.secretToRedact, bare)
				}
			}
			if twice := RedactSecrets(got); twice != got {
				t.Fatalf("redaction of %q was not idempotent: got %q then %q", tc.content, got, twice)
			}

			resetLearnedSecrets(t)
			rawJSON, err := json.Marshal(map[string]string{"report": tc.content})
			if err != nil {
				t.Fatal(err)
			}
			redactedJSON, err := RedactJSON(rawJSON)
			if err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Report string `json:"report"`
			}
			if err := json.Unmarshal(redactedJSON, &decoded); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(decoded.Report, tc.wantPreserved) {
				t.Fatalf("RedactJSON(%q) = %q, lost %q", tc.content, decoded.Report, tc.wantPreserved)
			}
			if strings.Contains(decoded.Report, tc.secretToRedact) || !strings.Contains(decoded.Report, redactedSecret) {
				t.Fatalf("RedactJSON(%q) = %q, want %q redacted", tc.content, decoded.Report, tc.secretToRedact)
			}
		})
	}
}
