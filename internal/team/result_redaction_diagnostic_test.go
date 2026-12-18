package team

import (
	"strings"
	"testing"
)

const redactionSecretText = "Authorization: Bearer sk-live-abcdef123456"

const redactionDiagnosticSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "properties": {
    "verdict": {"type": "string"},
    "findings": {"type": "array", "items": {"type": "object", "properties": {"summary": {"type": "string"}}}},
    "sources": {"type": "array", "items": {"type": "object", "properties": {"quote": {"type": "string"}}}},
    "notes": {"type": "object", "additionalProperties": {"type": "string"}}
  }
}`

func TestRedactionInstabilityDiagnosticNamesSafeLocation(t *testing.T) {
	t.Parallel()
	compiled, err := compileResultContractDocument("schemas/diagnostic.json", []byte(redactionDiagnosticSchema))
	if err != nil {
		t.Fatal(err)
	}
	// "sources" stands for a field the runtime binds from a protected source.
	compiled.submissionFields = []string{"verdict", "findings", "notes"}
	ref := compiled.ref(true)

	tests := []struct {
		name        string
		payload     string
		attribution string
		location    string
	}{
		{name: "model field", payload: `{"verdict":"approve","findings":[{"summary":"` + redactionSecretText + `"}]}`, attribution: redactionModelField, location: "/findings/0/summary"},
		{name: "runtime bound source", payload: `{"verdict":"approve","sources":[{"quote":"ok"},{"quote":"` + redactionSecretText + `"}]}`, attribution: redactionRuntimeSource, location: "/sources/1/quote"},
		{name: "undeclared key is not echoed", payload: `{"verdict":"approve","notes":{"customer-key-name":"` + redactionSecretText + `"}}`, attribution: redactionModelField, location: "/notes/*"},
		{name: "undeclared top level cannot be attributed", payload: `{"verdict":"approve","other-key-name":"` + redactionSecretText + `"}`, attribution: redactionUnattributed, location: "/*"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validateStructuredResultPayload(compiled, ref, []byte(tt.payload))
			if err == nil || !strings.Contains(err.Error(), structuredPayloadInvalidCode) {
				t.Fatalf("error = %v, want %s", err, structuredPayloadInvalidCode)
			}
			message := err.Error()
			for _, want := range []string{"attribution=" + tt.attribution, "locations=" + tt.location} {
				if !strings.Contains(message, want) {
					t.Fatalf("error %q lacks %q", message, want)
				}
			}
			for _, leaked := range []string{"sk-live", "abcdef123456", "customer-key-name", "other-key-name"} {
				if strings.Contains(message, leaked) {
					t.Fatalf("error leaks %q: %q", leaked, message)
				}
			}
		})
	}

	t.Run("stable control", func(t *testing.T) {
		if _, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","findings":[{"summary":"ok"}],"sources":[{"quote":"ok"}]}`)); err != nil {
			t.Fatalf("stable payload rejected: %v", err)
		}
	})
	t.Run("locations are bounded", func(t *testing.T) {
		items := strings.Repeat(`{"summary":"`+redactionSecretText+`"},`, 6)
		_, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","findings":[`+strings.TrimSuffix(items, ",")+`]}`))
		if err == nil || !strings.Contains(err.Error(), "(+3 more)") {
			t.Fatalf("error = %v, want bounded locations", err)
		}
	})
}
