package team

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
)

const mappingLimitSchemaProperty = `"gap_labels":{"type":"object","maxProperties":8,"propertyNames":{"type":"string"},` +
	`"additionalProperties":{"type":"string","minLength":1,"maxLength":180}},"limitations":`

const mappingStringBounds = `{"type":"string","minLength":1,"maxLength":180}`

var mappingValueShapes = []struct {
	name, schema, value, suffix string
}{
	{"string", mappingStringBounds, `%q`, ""},
	{"object", `{"type":"object","properties":{"label":` + mappingStringBounds + `}}`, `{"label":%q}`, "/label"},
	{"array", `{"type":"array","items":` + mappingStringBounds + `}`, `[%q]`, "/0"},
	{"nested mapping", `{"type":"object","additionalProperties":` + mappingStringBounds + `}`, `{"inner/key~":%q}`, "/inner~1key~0"},
	{"named property wins over mapping", `{"type":"object","properties":{"label":` + mappingStringBounds +
		`},"additionalProperties":{"type":"string","maxLength":3}}`, `{"label":%q}`, "/label"},
	{"mapping beside named property", `{"type":"object","properties":{"label":{"type":"string","maxLength":3}},` +
		`"additionalProperties":` + mappingStringBounds + `}`, `{"other":%q}`, "/other"},
}

func TestResultGuidanceRetainsMappingValueBounds(t *testing.T) {
	t.Parallel()
	for _, shape := range mappingValueShapes {
		t.Run(shape.name, func(t *testing.T) {
			root, err := decodeResultContractJSON([]byte(`{"type":"object","properties":{"gap_labels":{"type":"object",` +
				`"additionalProperties":` + shape.schema + `}}}`))
			if err != nil {
				t.Fatal(err)
			}
			schema := root.(map[string]any)
			guidance := projectResultGuidanceSchema(schema)
			field := candidateSchemaAtPath(guidance, "/gap_labels/key"+shape.suffix, true)
			if field["type"] != "string" || fmt.Sprint(field["minLength"]) != "1" || fmt.Sprint(field["maxLength"]) != "180" {
				t.Fatalf("mapping value bounds lost: %+v", guidance)
			}
			labels := candidateSchemaAt(projectProviderResultSchema(schema), "/gap_labels")
			if labels == nil || labels["additionalProperties"] != nil {
				t.Fatalf("portable schema gained a nonportable mapping schema: %+v", labels)
			}
		})
	}
}

func TestPinnedCandidateMappingValueLimit(t *testing.T) {
	t.Parallel()
	for _, shape := range mappingValueShapes {
		t.Run(shape.name, func(t *testing.T) {
			pointer := "/structured_payload/gap_labels/evidence~1redaction~0" + shape.suffix
			property := strings.Replace(mappingLimitSchemaProperty, mappingStringBounds, shape.schema, 1)
			schema := strings.Replace(candidateTestSchema, `"limitations":`, property, 1)
			testPinnedMappingValueLimit(t, schema, shape.value, pointer)
		})
	}
}

func TestPinnedCandidateMappingTupleDoesNotBlockClaimRepair(t *testing.T) {
	t.Parallel()
	const tuple = `{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"string","maxLength":3}}`
	property := strings.Replace(mappingLimitSchemaProperty, mappingStringBounds, tuple, 1)
	schema := strings.Replace(candidateTestSchema, `"limitations":`, property, 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	const pointer = "/structured_payload/findings/0/claim"
	claim := strings.Repeat("a", 1200)
	raw := fmt.Sprintf(`{"status":"success","summary":"audit","structured_payload":{"summary":"review",`+
		`"gap_labels":{"key":["Display label","tag"]},"findings":[{"claim":%q,"verdict":"supported"}]}}`, claim+" ")
	candidate := pinRejectedCandidate(t, c, item, ctx, raw)
	if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != pointer {
		t.Fatalf("expected only the claim length issue; got %+v", candidate.Issues)
	}
	if _, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair"); err != nil {
		t.Fatal(err)
	}
	repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	patch := fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, claim)
	response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError {
		t.Fatalf("claim trim failed: %s %v", response.Content, err)
	}
	result := c.GetTaskResult(item.ID)
	if result == nil || result.StructuredPayload == nil ||
		!strings.Contains(string(result.StructuredPayload.Value), `["Display label","tag"]`) {
		t.Fatal("repair did not admit the result with its tuple intact")
	}
}

// The items schema starts after the positional prefix. Even an open
// header that would accept an extra field does not declare its ownership.
func TestContractDataflowPinnedTupleMove(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, header, rows string
		tail               bool
	}{
		{"oversized prefix", strings.Repeat("{},", maxDynamicSchemaNodes-1) + "{}", `[{"name":"header"}]`, false},
		{"open header", `{"type":"object","properties":{"name":{"type":"string"}}}`, `[{"name":"header"}]`, false},
		{"closed header", `{"type":"object","additionalProperties":false,"properties":{"name":{"type":"string"}}}`, `[{"name":"header"}]`, false},
		{"declared tail", `{"type":"object","additionalProperties":false,"properties":{"name":{"type":"string"}}}`, `[{"name":"header"},{"name":"row"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := strings.Replace(repairRulesSchema, `"items":`, `"prefixItems":[`+tc.header+`],"items":`, 1)
			c, item, ctx, journal := resultCandidateFixtureWithSchema(t, schema)
			raw := `{"status":"success","summary":"done","structured_payload":{"title":"t","owner":"Ada","rows":` + tc.rows + `}}`
			pin := rejectCandidate(t, c, item, ctx, raw)
			view := submissionSchema((&submitResultTool{coordinator: c, todoID: item.ID}).candidateValidationInfo())
			if candidateSchemaAt(view, "/structured_payload/rows/0/owner") != nil {
				t.Error("tail schema leaked into the header")
			}
			tool, err := c.newResultSubmissionTool(ctx, item.ID, true)
			if !tc.tail && (err == nil || !strings.Contains(err.Error(), candidateReviewMarker)) {
				t.Errorf("offered a move into the header: %v", err)
			}
			const patch = `{"edits":[{"operation":"move","from":"/structured_payload/owner","path":"/structured_payload/rows/0/owner"}]}`
			direct := &submitResultTool{coordinator: c, todoID: item.ID, candidate: pin}
			response, runErr := direct.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if runErr != nil || !response.IsError || c.GetTaskResult(item.ID) != nil || ReduceToTodoList(journal.events)[0].ResultCandidate.SHA256 != pin.SHA256 {
				t.Fatalf("header edit advanced the pin: %v %s", runErr, response.Content)
			}
			if !tc.tail {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			response, err = tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: strings.Replace(patch, "/0/", "/1/", 1)})
			got := c.GetTaskResult(item.ID)
			if err != nil || response.IsError || got == nil || got.StructuredPayload == nil ||
				!strings.Contains(string(got.StructuredPayload.Value), `[{"name":"header"},{"name":"row","owner":"Ada"}]`) {
				t.Fatalf("declared tail move: %v %s", err, response.Content)
			}
		})
	}
}

func TestPinnedCandidateDeclaredTupleTailRepair(t *testing.T) {
	t.Parallel()
	const tuple = `"tags":{"type":"array","prefixItems":[{"type":"string"}],"items":{"type":"string","maxLength":3}},`
	schema := strings.Replace(candidateTestSchema, `"limitations":`, tuple+`"limitations":`, 1)
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	tags := candidateSchemaAt(submissionSchema(tool.Info()), "/structured_payload/tags")
	if tags["prefixItems"] != nil || strings.Contains(fmt.Sprint(tags["items"]), "at most 3 characters") {
		t.Errorf("portable tool applied a tail constraint to the whole tuple: %v", tags)
	}
	const pointer = "/structured_payload/tags/1"
	const raw = `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
		`"tags":["Display label","tag "],"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
	guidance, err := collectionGuidanceInfo(c, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	issues, truncated, err := resultSubmissionIssues(raw, guidance)
	if err != nil || truncated || len(issues) != 1 || issues[0].Pointer != pointer || issues[0].Code != "invalid_schema" {
		t.Fatalf("expected only a tail length issue from collector: %v %v", issues, err)
	}
	candidate := pinRejectedCandidate(t, c, item, ctx, raw)
	if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "max_length" || candidate.Issues[0].Pointer != pointer {
		t.Fatalf("expected only the tuple tail length issue; got %+v", candidate.Issues)
	}
	if _, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair"); err != nil {
		t.Fatal(err)
	}
	repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	const patch = `{"edits":[{"operation":"replace","path":"` + pointer + `","value":"tag"}]}`
	response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || response.IsError {
		t.Fatalf("tuple tail trim failed: %s %v", response.Content, err)
	}
	result := c.GetTaskResult(item.ID)
	if result == nil || result.StructuredPayload == nil ||
		!strings.Contains(string(result.StructuredPayload.Value), `["Display label","tag"]`) {
		t.Fatal("repair did not admit the tuple with its tail trimmed")
	}
}

func testPinnedMappingValueLimit(t *testing.T, schema, valueFormat, pointer string) {
	t.Helper()
	exact := strings.Repeat("界", 180)
	tests := []struct {
		name, value string
		code        string // expected issue code; empty means no issue
		review      string // expected review text when no safe edit exists
		fixed       string // expected value after a permitted trim
	}{
		{name: "boundary value is accepted", value: exact},
		{name: "one over the limit requires review", value: exact + "界", code: "max_length", review: "cannot be shortened"},
		{name: "padding trims to the boundary", value: "  " + exact + "\n", code: "max_length", fixed: exact},
		{name: "still too long after trimming", value: " " + exact + "界 ", code: "max_length", review: "cannot be shortened"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The parent already runs in parallel. Queueing each small case
			// again makes every shape wait for unrelated package tests.
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			tool := &submitResultTool{coordinator: c, todoID: item.ID}
			raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
				`"gap_labels":{"evidence/redaction~":` + fmt.Sprintf(valueFormat, tt.value) + `},` +
				`"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
			issues, truncated, err := tool.candidateIssues(ctx, raw)
			if err != nil || truncated {
				t.Fatalf("candidate issues: %v %t", err, truncated)
			}
			found := slices.ContainsFunc(issues, func(issue ResultSubmissionIssue) bool {
				return issue.Code == "max_length" && issue.Pointer == pointer && slices.Equal(issue.Expected, []string{"180"})
			})
			if found != (tt.code != "") {
				t.Fatalf("max_length issue at %s = %t, issues %+v", pointer, found, issues)
			}
			if tt.code == "" {
				response, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
				if err != nil || response.IsError || c.GetTaskResult(item.ID) == nil {
					t.Fatalf("boundary value rejected: %s %v", response.Content, err)
				}
				return
			}
			candidate := pinRejectedCandidate(t, c, item, ctx, raw)
			_, err = c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			if tt.review != "" {
				if err == nil || !strings.Contains(err.Error(), "candidate_requires_review: "+pointer) || !strings.Contains(err.Error(), tt.review) {
					t.Fatalf("review diagnostic = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			patch := fmt.Sprintf(`{"edits":[{"operation":"replace","path":%q,"value":%q}]}`, pointer, tt.fixed)
			response, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil || response.IsError {
				t.Fatalf("trim edit failed: %s %v", response.Content, err)
			}
			result := c.GetTaskResult(item.ID)
			if result == nil || result.StructuredPayload == nil || !strings.Contains(string(result.StructuredPayload.Value), `"`+tt.fixed+`"`) ||
				!strings.Contains(string(result.StructuredPayload.Value), "keep this finding") {
				t.Fatal("trim edit did not admit the preserved result")
			}
		})
	}
}

func TestPinnedCandidateRuntimeInputConditionalMissingProperty(t *testing.T) {
	t.Parallel()
	const schema = `{
		"type": "object",
		"additionalProperties": false,
		"required": ["bound", "summary", "findings"],
		"if": {"properties": {"bound": {"required": ["require_labels"], "properties": {"require_labels": {"const": true}}}}},
		"then": {"required": ["gap_labels"]},
		"properties": {
			"bound": {"type": "object", "const": {"require_labels": true}},
			"summary": {"type": "string"},
			"gap_labels": {"type": "object", "additionalProperties": {"type": "string", "minLength": 1}},
			"findings": {"type": "array", "maxItems": 1, "items": {"type": "string"}}
		},
		"x-hufu-pinned-candidate-repair": true,
		"x-hufu-runtime-inputs": [{"target": "/bound", "source_kind": "const"}]
	}`
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}

	// Missing conditional field surfaces as a repairable missing_property.
	missingRaw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review","findings":["ok"]}}`
	issues, truncated, err := tool.candidateIssues(ctx, missingRaw)
	if err != nil || truncated || len(issues) != 1 || issues[0].Code != "missing_property" || issues[0].Pointer != "/structured_payload/gap_labels" {
		t.Fatalf("missing conditional field issues = %+v, truncated=%t, err=%v", issues, truncated, err)
	}
	candidate := rejectCandidate(t, c, item, ctx, missingRaw)
	repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
	resp, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: `{"edits":[{"operation":"add","path":"/structured_payload/gap_labels","value":{"patch_redaction":"已遮蔽"}}]}`})
	if err != nil || resp.IsError || c.GetTaskResult(item.ID) == nil {
		t.Fatalf("field-specific repair failed: %s %v", resp.Content, err)
	}

	// Model-authored runtime input override and non-repairable canonical limits stay unpinnable.
	for _, tc := range []struct {
		name         string
		raw          string
		wantIssues   int
		wantReviewAt string
	}{
		{
			name:         "model override",
			raw:          `{"status":"success","summary":"audit","structured_payload":{"bound":{"require_labels":true},"summary":"review","findings":["ok"]}}`,
			wantIssues:   1,
			wantReviewAt: "/structured_payload/bound",
		},
		{
			name: "canonical maxItems limit",
			raw:  `{"status":"success","summary":"audit","structured_payload":{"summary":"review","gap_labels":{"patch_redaction":"ok"},"findings":["a","b"]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c2, item2, ctx2, _ := resultCandidateFixtureWithSchema(t, schema)
			tool2 := &submitResultTool{coordinator: c2, todoID: item2.ID}
			issues2, truncated2, err2 := tool2.candidateIssues(ctx2, tc.raw)
			if err2 != nil || truncated2 || len(issues2) != tc.wantIssues {
				t.Fatalf("unexpected issues for %s: %+v (truncated=%t, err=%v)", tc.name, issues2, truncated2, err2)
			}
			if slices.ContainsFunc(issues2, func(issue ResultSubmissionIssue) bool { return issue.Code == "missing_property" }) {
				t.Fatalf("%s unexpectedly synthesized missing_property: %+v", tc.name, issues2)
			}
			if tc.wantReviewAt != "" {
				rejectCandidate(t, c2, item2, ctx2, tc.raw)
				_, promptErr := c2.resultCandidateRepairPrompt(context.WithValue(ctx2, todoIDKey{}, item2.ID), "repair")
				if promptErr == nil || !strings.Contains(promptErr.Error(), "candidate_requires_review: "+tc.wantReviewAt) {
					t.Fatalf("expected review stop at %s, got %v", tc.wantReviewAt, promptErr)
				}
			}
		})
	}
}

func TestPinnedCandidateUnboundedNamedPropertyShieldedFromNestedMapping(t *testing.T) {
	t.Parallel()
	const nested = `{"type":"object","properties":{"label":{"type":"string"}},"additionalProperties":{"type":"string","minLength":1,"maxLength":3}}`
	property := strings.Replace(mappingLimitSchemaProperty, mappingStringBounds, nested, 1)
	schema := strings.Replace(candidateTestSchema, `"limitations":`, property, 1)

	t.Run("unbounded named property accepts values longer than nested mapping limit", func(t *testing.T) {
		c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
		tool := &submitResultTool{coordinator: c, todoID: item.ID}
		raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
			`"gap_labels":{"evidence/redaction~":{"label":"longer than three","other":"ok"}},` +
			`"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
		issues, truncated, err := tool.candidateIssues(ctx, raw)
		if err != nil || truncated || len(issues) != 0 {
			t.Fatalf("unexpected issues for unbounded named property: %+v (truncated=%t, err=%v)", issues, truncated, err)
		}
		resp, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: raw})
		if err != nil || resp.IsError || c.GetTaskResult(item.ID) == nil {
			t.Fatalf("unbounded named property rejected: %s %v", resp.Content, err)
		}
	})

	t.Run("additional key still enforces nested mapping bound", func(t *testing.T) {
		c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
		tool := &submitResultTool{coordinator: c, todoID: item.ID}
		raw := `{"status":"success","summary":"audit","structured_payload":{"summary":"review",` +
			`"gap_labels":{"evidence/redaction~":{"label":"longer than three","other":"1234"}},` +
			`"findings":[{"claim":"keep this finding","verdict":"supported"}]}}`
		issues, truncated, err := tool.candidateIssues(ctx, raw)
		if err != nil || truncated {
			t.Fatalf("candidate issues: %v %t", err, truncated)
		}
		const wantPointer = "/structured_payload/gap_labels/evidence~1redaction~0/other"
		if len(issues) != 1 || issues[0].Code != "max_length" || issues[0].Pointer != wantPointer || !slices.Equal(issues[0].Expected, []string{"3"}) {
			t.Fatalf("expected single max_length issue at %s, got %+v", wantPointer, issues)
		}
	})
}

func TestPinnedCandidateEmptyArray(t *testing.T) {
	t.Parallel()
	const schema = `{
		"type":"object","additionalProperties":false,
		"required":["bound","selection","sources","notes"],
		"properties":{
			"bound":{"type":"boolean","const":true},
			"selection":{"type":"string","enum":["cite","skip"]},
			"sources":{"type":"array","items":{"type":"string"}},
			"notes":{"type":"array","items":{"type":"string"}}
		},
		"allOf":[{"if":{"properties":{"selection":{"const":"cite"}}},
		"then":{"properties":{"sources":{"minItems":2}}},
		"else":{"properties":{"sources":{"maxItems":0}}}}],
		"x-hufu-pinned-candidate-repair":true,
		"x-hufu-runtime-inputs":[{"target":"/bound","source_kind":"const"}]
	}`
	const raw = `{"status":"success","summary":"audit","structured_payload":{"selection":"cite","sources":[],"notes":[]}}`
	for _, tc := range []struct {
		name, field, value string
		accept             bool
	}{
		{"correct choice", "selection", `"skip"`, true},
		{"unoffered choice", "selection", `"other"`, false},
		{"fill missing entries", "sources", `["a","b"]`, true},
		{"empty", "sources", `[]`, false},
		{"wrong item type", "sources", `["a",2]`, false},
		{"below minimum", "sources", `["a"]`, false},
		{"unrelated empty array", "notes", `["a","b"]`, false},
		{"runtime input", "bound", `["a","b"]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
			candidate := rejectCandidate(t, c, item, ctx, raw)
			if len(candidate.Issues) != 2 || candidate.Issues[0].Code != "array_choice" || candidate.Issues[1].Code != "empty_array" || candidate.Issues[1].Pointer != "/structured_payload/sources" {
				t.Fatalf("issues = %+v", candidate.Issues)
			}
			repair := &submitResultTool{coordinator: c, todoID: item.ID, candidate: candidate}
			patch := fmt.Sprintf(`{"edits":[{"operation":"replace","path":"/structured_payload/%s","value":%s}]}`, tc.field, tc.value)
			resp, err := repair.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
			if err != nil || resp.IsError == tc.accept || (c.GetTaskResult(item.ID) != nil) != tc.accept {
				t.Fatalf("accept=%t, response=%s err=%v", tc.accept, resp.Content, err)
			}
		})
	}
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	issues, truncated, err := tool.candidateIssues(ctx, strings.Replace(raw, `"sources":[]`, `"sources":["keep"]`, 1))
	if err != nil || truncated || len(issues) != 0 {
		t.Fatalf("nonempty array offered for replacement: %v %v", issues, err)
	}
}

func TestPinnedCandidateMalformedObjectText(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`{"findings":[],}`, `{"summary":"unfinished`} {
		c, item, ctx, _ := resultCandidateFixture(t)
		raw := fmt.Sprintf(`{"status":"success","summary":"audit","structured_payload":%q}`, text)
		candidate := rejectCandidate(t, c, item, ctx, raw)
		if len(candidate.Issues) != 1 || candidate.Issues[0].Pointer != "/structured_payload" {
			t.Fatalf("unexpected issues: %+v", candidate.Issues)
		}
		_, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
		if err == nil || !strings.Contains(err.Error(), "candidate_requires_review") {
			t.Fatalf("offered reconstruction of malformed object: %v", err)
		}
	}
}

func TestPinnedCandidateConditionalFields(t *testing.T) {
	t.Parallel()
	const schema = `{
		"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,
		"required":["mode"],"properties":{"mode":{"type":"string"},"left":{"type":"string"},"right":{"type":"string"}},
		"if":{"properties":{"mode":{"const":"both"}}},
		"then":{"required":["left","right"]},
		"else":{"anyOf":[{"required":["left"]},{"required":["right"]}]}
	}`
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	const raw = `{"status":"success","summary":"audit","structured_payload":{"mode":%q}}`
	issues, truncated, err := tool.candidateIssues(ctx, fmt.Sprintf(raw, "either"))
	if err != nil || truncated || len(issues) != 0 {
		t.Fatalf("ambiguous alternatives offered for repair: %+v %v", issues, err)
	}
	candidate := rejectCandidate(t, c, item, ctx, fmt.Sprintf(raw, "both"))
	if len(candidate.Issues) != 2 || candidate.Issues[0].Pointer != "/structured_payload/left" || candidate.Issues[1].Pointer != "/structured_payload/right" {
		t.Fatalf("missing conditional fields: %+v", candidate.Issues)
	}
}

func TestPinnedCandidateConditionalArrayAppend(t *testing.T) {
	const schema = `{
		"type":"object","additionalProperties":false,"x-hufu-pinned-candidate-repair":true,
		"required":["mode","events"],
		"properties":{"mode":{"type":"string"},"events":{"type":"array","maxItems":2,
			"items":{"type":"object","additionalProperties":false,"required":["type","note"],
				"properties":{"type":{"type":"string"},"note":{"type":"string"}}}}},
		"allOf":[{"if":{"properties":{"mode":{"const":"audit"}}},
			"then":{"properties":{"events":{"contains":{"properties":{"type":{"const":"start"}}}}}}}]
	}`
	const raw = `{"status":"success","summary":"audit","structured_payload":{"mode":"audit","events":[{"type":"end","note":"done"}]}}`
	c, item, ctx, _ := resultCandidateFixtureWithSchema(t, schema)
	tool := &submitResultTool{coordinator: c, todoID: item.ID}
	for _, input := range []string{
		strings.Replace(raw, ":\"audit\",\"events\"", ":\"other\",\"events\"", 1),
		strings.Replace(raw, "[{", `[{"type":"extra","note":"other"},{`, 1),
	} {
		issues, truncated, err := tool.candidateIssues(ctx, input)
		if err != nil || truncated || len(issues) != 0 {
			t.Fatalf("unexpected append: %+v %v", issues, err)
		}
	}
	absent := strings.Replace(raw, `"mode":"audit",`, "", 1)
	issues, truncated, err := tool.candidateIssues(ctx, absent)
	if err != nil || truncated || len(issues) != 1 || issues[0].Pointer != "/structured_payload/mode" {
		t.Fatalf("speculative append: %+v %v", issues, err)
	}
	original := rejectCandidate(t, c, item, ctx, raw)
	tool.candidate = original
	const patch = `{"edits":[{"operation":"add","path":"/structured_payload/events/-","value":{"type":"start","note":"began"}}]}`
	bad := strings.Replace(patch, `,"note":"began"`, "", 1)
	resp, err := tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: bad})
	if err != nil || !resp.IsError || c.GetTaskResult(item.ID) != nil || c.todoItemByID(item.ID).ResultCandidate.SHA256 != original.SHA256 {
		t.Fatalf("stored incomplete event: %+v %v", resp, err)
	}
	resp, err = tool.Run(ctx, fantasy.ToolCall{Name: submitResultToolName, Input: patch})
	if err != nil || resp.IsError || c.GetTaskResult(item.ID) == nil {
		t.Fatalf("append rejected: %+v %v", resp, err)
	}
}
