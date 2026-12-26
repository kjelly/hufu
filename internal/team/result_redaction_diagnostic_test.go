package team

import (
	"encoding/json"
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
  },
  "x-hufu-submission-fields": ["status", "summary", "structured_payload"],
  "x-hufu-runtime-inputs": [{"target": "/sources", "source_task": "fetch", "output": "sources"}]
}`

func TestRedactionInstabilityDiagnosticRootString(t *testing.T) {
	t.Parallel()
	compiled, err := compileResultContractDocument("schemas/string.json", []byte(`{"type":"string"}`))
	if err != nil {
		t.Fatal(err)
	}
	ref := compiled.ref(true)
	if _, err := validateStructuredResultPayload(compiled, ref, []byte(`"ordinary"`)); err != nil {
		t.Fatalf("ordinary root string rejected: %v", err)
	}

	payload, err := json.Marshal(redactionSecretText)
	if err != nil {
		t.Fatal(err)
	}
	_, err = validateStructuredResultPayload(compiled, ref, payload)
	if err == nil || !strings.Contains(err.Error(), structuredPayloadInvalidCode) {
		t.Fatal("expected invalid structured payload for a secret at the root")
	}
	if strings.Contains(err.Error(), "sk-live") || strings.Contains(err.Error(), "abcdef123456") {
		t.Fatal("root diagnostic leaked credential text")
	}
	if !strings.Contains(err.Error(), "locations=<root>") {
		t.Fatalf("missing root location: %v", err)
	}
}

func TestRedactionInstabilityDiagnosticNamesSafeLocation(t *testing.T) {
	t.Parallel()
	compiled, err := compileResultContractDocument("schemas/diagnostic.json", []byte(redactionDiagnosticSchema))
	if err != nil {
		t.Fatal(err)
	}
	ref := compiled.ref(true)

	tests := []struct {
		name        string
		payload     string
		attribution string
		location    string
	}{
		{name: "model field", payload: `{"verdict":"approve","findings":[{"summary":"` + redactionSecretText + `"}]}`, attribution: redactionModelField, location: "/findings/0/summary"},
		{name: "runtime bound source", payload: `{"verdict":"approve","sources":[{"quote":"ok"},{"quote":"` + redactionSecretText + `"}]}`, attribution: redactionRuntimeSource, location: "/sources/1/quote"},
		{name: "mixed model and runtime bound source", payload: `{"verdict":"approve","findings":[{"summary":"` + redactionSecretText + `"}],"sources":[{"quote":"` + redactionSecretText + `"}]}`, attribution: redactionUnattributed, location: "/findings/0/summary"},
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
			if tt.attribution == redactionRuntimeSource && strings.Contains(message, "remove credentials") {
				t.Fatalf("runtime-bound error tells worker to edit submission: %q", message)
			}
			if tt.attribution == redactionModelField && !strings.Contains(message, "remove credentials") {
				t.Fatalf("model-field error lacks removal guidance: %q", message)
			}
			for _, leaked := range []string{"sk-live", "abcdef123456", "customer-key-name", "other-key-name"} {
				if strings.Contains(message, leaked) {
					t.Fatalf("error leaks %q: %q", leaked, message)
				}
			}
		})
	}

	t.Run("evidence inputs runtime owned", func(t *testing.T) {
		schema := `{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"type": "object",
			"required": ["audited", "inputs"],
			"properties": {
				"audited": {"type": "boolean", "const": true},
				"details": {"type": "string"},
				"inputs": {"type": "array", "items": {"type": "object", "additionalProperties": false, "required": ["task", "sha", "note"], "properties": {"task": {"type": "string"}, "sha": {"type": "string"}, "note": {"type": "string"}}}}
			},
			"x-hufu-evidence-inputs": {"runtime_owned": true, "runtime_complete": true, "items_pointer": "/inputs", "complete_pointer": "/audited", "task_id_pointer": "/task", "hash_pointer": "/sha", "value_bindings": {"/note": "/note"}}
		}`
		evidenceCompiled, err := compileResultContractDocument("schemas/evidence.json", []byte(schema))
		if err != nil {
			t.Fatal(err)
		}
		evidenceRef := evidenceCompiled.ref(true)

		_, err = validateStructuredResultPayload(evidenceCompiled, evidenceRef, []byte(`{"audited":true,"inputs":[{"task":"t1","sha":"abc","note":"`+redactionSecretText+`"}]}`))
		if err == nil || !strings.Contains(err.Error(), "attribution="+redactionRuntimeSource) || !strings.Contains(err.Error(), "locations=/inputs/0/note") {
			t.Fatalf("runtime-owned evidence error = %v", err)
		}
		if strings.Contains(err.Error(), "remove credentials") {
			t.Fatalf("runtime-owned evidence error tells worker to edit submission: %q", err.Error())
		}

		_, err = validateStructuredResultPayload(evidenceCompiled, evidenceRef, []byte(`{"audited":true,"details":"`+redactionSecretText+`","inputs":[{"task":"t1","sha":"abc","note":"ok"}]}`))
		if err == nil || !strings.Contains(err.Error(), "attribution="+redactionModelField) || !strings.Contains(err.Error(), "locations=/details") {
			t.Fatalf("model-field evidence error = %v", err)
		}
	})

	t.Run("fixed collections fixed vs choice fields", func(t *testing.T) {
		fixedCompiled, err := compileResultContractDocument("schemas/fixed.json", []byte(fixedCollectionTestSchema))
		if err != nil {
			t.Fatal(err)
		}
		fixedRef := fixedCompiled.ref(true)

		_, err = validateStructuredResultPayload(fixedCompiled, fixedRef, []byte(`{"decisions":[{"origin":"t1","position":0,"asset":"`+redactionSecretText+`","state":"accept","reason":"ok"}]}`))
		if err == nil || !strings.Contains(err.Error(), "attribution="+redactionRuntimeSource) || !strings.Contains(err.Error(), "locations=/decisions/0/asset") {
			t.Fatalf("fixed field error = %v", err)
		}

		_, err = validateStructuredResultPayload(fixedCompiled, fixedRef, []byte(`{"decisions":[{"origin":"t1","position":0,"asset":"a1","state":"accept","reason":"`+redactionSecretText+`"}]}`))
		if err == nil || !strings.Contains(err.Error(), "attribution="+redactionModelField) || !strings.Contains(err.Error(), "locations=/decisions/0/reason") {
			t.Fatalf("choice/model field error = %v", err)
		}
	})

	t.Run("stable control", func(t *testing.T) {
		if _, err := validateStructuredResultPayload(compiled, ref, []byte(`{"verdict":"approve","findings":[{"summary":"ok"}],"sources":[{"quote":"ok"}]}`)); err != nil {
			t.Fatalf("stable payload rejected: %v", err)
		}
	})
	t.Run("source location references remain stable", func(t *testing.T) {
		const payload = `{"verdict":"approve","findings":[{"summary":"token_budget.go:108-129, next; (internal/team/token_budget.go:108) next; ` + "`token_budget.go:108-129`" + `"}],"sources":[{"quote":"ok"}]}`
		if _, err := validateStructuredResultPayload(compiled, ref, []byte(payload)); err != nil {
			t.Fatalf("source location references rejected: %v", err)
		}
	})
	t.Run("mixed source location and credential is still rejected without leaking", func(t *testing.T) {
		cases := []struct {
			name    string
			summary string
			secret  string
		}{
			{
				name:    "line dash secret",
				summary: "See token_budget.go:108-129, next and token_budget.go:108-s3cr3tValue123",
				secret:  "s3cr3tValue123",
			},
			{
				name:    "api_token assignment",
				summary: "See (internal/team/token_budget.go:108) next; api_token=mixSecretValue99",
				secret:  "mixSecretValue99",
			},
			{
				name:    "glued key with spaced value",
				summary: "See token_budget.go:108，api_token: gluedSpaced99",
				secret:  "gluedSpaced99",
			},
			{
				name:    "dotted configuration key beside reference",
				summary: "See token_budget.go:108-129, next and auth.token:4839-7251",
				secret:  "4839-7251",
			},
			{
				name:    "sql password property beside reference",
				summary: "See token_budget.go:108-129, next and password.sql:75395128!",
				secret:  "75395128",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				payload := `{"verdict":"approve","findings":[{"summary":"` + tc.summary + `"}],"sources":[{"quote":"ok"}]}`
				_, err := validateStructuredResultPayload(compiled, ref, []byte(payload))
				if err == nil || !strings.Contains(err.Error(), structuredPayloadInvalidCode) {
					t.Fatalf("error = %v, want %s", err, structuredPayloadInvalidCode)
				}
				message := err.Error()
				if !strings.Contains(message, "attribution="+redactionModelField) || !strings.Contains(message, "locations=/findings/0/summary") {
					t.Fatalf("error %q missing expected attribution/location", message)
				}
				if strings.Contains(message, tc.secret) {
					t.Fatalf("error leaks secret %q: %q", tc.secret, message)
				}
			})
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
