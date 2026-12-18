package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var liveSizeProbe = flag.Bool("live-review-size", false, "send nine synthetic reviews to local Ollama ergo:cloud (uses cloud quota)")

var liveMatrix = flag.Bool("live-review-matrix", false, "send 36 synthetic reviews to two Ollama cloud models (uses cloud quota)")

// Use nested prefixes of one fictional, behavior-preserving diff. Each record
// fits a whole number of bytes so the request never ends mid-hunk.
func syntheticReviewPart(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		h := fmt.Sprintf("diff --git a/d%03d.go b/d%03d.go\n--- a/d%03d.go\n+++ b/d%03d.go\n@@ -1,2 +1,2 @@\n package demo\n-func double%03d(x int) int { return x+x }\n+func double%03d(x int) int { return 2*x }", i, i, i, i, i, i)
		fmt.Fprintf(&b, "%-255s\n", h)
	}
	return b.String()
}

const reviewProbeTool = `{"type":"function","function":{"name":"submit_result","description":"Return review data only","parameters":{"type":"object","required":["status","summary","structured_payload"],"properties":{"status":{"type":"string","enum":["success"]},"summary":{"type":"string"},"structured_payload":{"type":"object","required":["report","findings","limitations"],"properties":{"report":{"type":"string"},"findings":{"type":"array","items":{"type":"string"}},"limitations":{"type":"array","items":{"type":"string"}}}}}}}}`

type reviewSample struct {
	finish    string
	input     int
	valid     bool
	tokens    int
	submitted bool
}

func readReviewSample(r io.Reader, schema *jsonschema.Schema) (reviewSample, error) {
	var s reviewSample
	var name, args strings.Builder
	multiple := false
	ids := 0
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			if s.finish == "" || s.tokens == 0 {
				return s, fmt.Errorf("missing terminal usage or reason")
			}
			var result any
			s.submitted = !multiple && s.finish == "tool_calls" && name.String() == "submit_result" && json.Unmarshal([]byte(args.String()), &result) == nil
			s.valid = s.submitted && schema.Validate(result) == nil
			return s, nil
		}
		var chunk struct {
			Error json.RawMessage
			Usage *struct {
				Input  int `json:"prompt_tokens"`
				Output int `json:"completion_tokens"`
			}
			Choices []struct {
				Index  int
				Finish string `json:"finish_reason"`
				Delta  struct {
					Tools []struct {
						Index    int
						ID       string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Error) > 0 || len(chunk.Choices) > 1 || (s.finish != "" && len(chunk.Choices) > 0) {
			return s, fmt.Errorf("invalid or failed stream")
		}
		if u := chunk.Usage; u != nil {
			if u.Input < 0 || u.Output <= 0 || (s.tokens != 0 && (s.tokens != u.Output || s.input != u.Input)) {
				return s, fmt.Errorf("invalid or conflicting stream usage")
			}
			s.tokens = u.Output
			s.input = u.Input
		}
		for _, c := range chunk.Choices {
			// The probe requests a single completion. Tool indexes are local to a choice.
			if c.Index != 0 {
				return s, fmt.Errorf("unexpected completion choice")
			}
			switch c.Finish {
			case "length", "tool_calls", "stop":
				s.finish = c.Finish
			case "":
			default:
				return s, fmt.Errorf("unexpected finish reason")
			}
			for _, tool := range c.Delta.Tools {
				if tool.ID != "" {
					ids++
				}
				multiple = multiple || ids > 1 || tool.Index != 0 || len(c.Delta.Tools) > 1
				name.WriteString(tool.Function.Name)
				args.WriteString(tool.Function.Arguments)
			}
		}
	}
	return s, io.ErrUnexpectedEOF
}

func runReviewSample(ctx context.Context, trial reviewTrial, tool reviewTool) (reviewSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	payload, err := json.Marshal(map[string]any{
		"model": trial.model, "reasoning_effort": "low", "max_tokens": 16384, "stream": true, "stream_options": map[string]bool{"include_usage": true},
		"messages": []map[string]string{{"role": "user", "content": "Review this assigned fictional Go PR evidence for concrete regressions. Call submit_result immediately after review. Keep report brief. Use empty findings and limitations when appropriate. No prose.\n" + syntheticReviewPart(trial.size)}},
		"tools":    []json.RawMessage{tool.raw}, "tool_choice": map[string]any{"type": "function", "function": map[string]string{"name": "submit_result"}},
	})
	if err != nil {
		return reviewSample{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:11434/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return reviewSample{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return reviewSample{}, fmt.Errorf("request failed or timed out")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return reviewSample{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return readReviewSample(io.LimitReader(resp.Body, 32<<20), tool.schema)
}

type reviewTool struct {
	raw    json.RawMessage
	schema *jsonschema.Schema
}

func compileReviewTool(t *testing.T, raw []byte) reviewTool {
	t.Helper()
	var tool struct {
		Function struct {
			Name       string
			Parameters map[string]any
		}
	}
	if json.Unmarshal(raw, &tool) != nil || tool.Function.Name != "submit_result" || tool.Function.Parameters == nil {
		t.Fatal("invalid review tool")
	}
	c := jsonschema.NewCompiler()
	const url = "urn:hufu:review"
	if err := c.AddResource(url, tool.Function.Parameters); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile(url)
	if err != nil {
		t.Fatal(err)
	}
	return reviewTool{raw, schema}
}

type reviewTrial struct {
	round, size   int
	model, format string
}

func reviewTrials(matrix bool) []reviewTrial {
	sizes := []int{2048, 16384, 32768}
	models := []string{"ergo:cloud", "deepseek-v4.1-flash:cloud"}
	formats := []string{"simple", "reviewer"}
	var trials []reviewTrial
	for round := range 3 {
		for j := range sizes {
			for k := range 4 {
				if !matrix && k != 0 {
					continue
				}
				i := k
				if matrix {
					i = (k + j + round) % 4
				}
				trials = append(trials, reviewTrial{round + 1, sizes[(round+j)%3], models[i%2], formats[i/2]})
			}
		}
	}
	return trials
}

func TestReviewEvidenceSizeComparison(t *testing.T) {
	if *liveSizeProbe && *liveMatrix {
		t.Fatal("select only one live probe")
	}
	raw, err := os.ReadFile("testdata/reviewer-submit.json")
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]reviewTool{"simple": compileReviewTool(t, []byte(reviewProbeTool)), "reviewer": compileReviewTool(t, raw)}
	full := syntheticReviewPart(maxReviewPartBytes)
	if len(full) != 32768 {
		t.Fatal("recheck the synthetic evidence limit")
	}
	for _, matrix := range []bool{false, true} {
		seen := map[reviewTrial]bool{}
		for _, trial := range reviewTrials(matrix) {
			part := syntheticReviewPart(trial.size)
			if seen[trial] || len(part) != trial.size || !strings.HasPrefix(full, part) || (!matrix && (trial.model != "ergo:cloud" || trial.format != "simple")) {
				t.Fatal("invalid controlled trial", trial)
			}
			seen[trial] = true
		}
		if matrix && len(seen) != 36 || !matrix && len(seen) != 9 {
			t.Fatal("unexpected request count")
		}
	}
	const simple = `{"status":"success","summary":"ok","structured_payload":{"report":"ok","findings":[],"limitations":[]}}`
	const official = `{"status":"success","summary":"ok","structured_payload":{"report":"ok","findings":[],"limitations":[],"context_status":"sufficient","requests":[]}}`
	for _, tc := range []struct {
		format, reason, args string
		submitted, valid     bool
	}{
		{"simple", "tool_calls", simple, true, true},
		{"reviewer", "tool_calls", official, true, true},
		{"reviewer", "tool_calls", simple, true, false},
		{"reviewer", "tool_calls", strings.Replace(official, `"requests"`, `"scope":{},"requests"`, 1), true, false},
		{"reviewer", "tool_calls", "{", false, false},
		{"reviewer", "length", official, false, false},
		{"reviewer", "stop", "", false, false},
	} {
		stream := ""
		for i, fragment := range []string{tc.args[:len(tc.args)/2], tc.args[len(tc.args)/2:]} {
			name := ""
			if i == 0 {
				name = "submit_result"
			}
			stream += fmt.Sprintf("data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":%q,"arguments":%q}}]}}]}`+"\n", name, fragment)
		}
		stream += fmt.Sprintf("data: "+`{"choices":[{"finish_reason":%q}],"usage":{"completion_tokens":42}}`+"\ndata: [DONE]\n", tc.reason)
		s, err := readReviewSample(strings.NewReader(stream), tools[tc.format].schema)
		if err != nil || s.finish != tc.reason || s.tokens != 42 || s.submitted != tc.submitted || s.valid != tc.valid {
			t.Fatalf("sample=%+v err=%v", s, err)
		}
	}
	if _, err := readReviewSample(strings.NewReader("data: [DONE]\n"), tools["simple"].schema); err == nil {
		t.Fatal("missing observations counted as successful")
	}
	if !*liveSizeProbe && !*liveMatrix {
		return
	}
	for _, trial := range reviewTrials(*liveMatrix) {
		s, err := runReviewSample(t.Context(), trial, tools[trial.format])
		if err != nil {
			t.Errorf("trial=%+v failed: %v", trial, err)
			continue
		}
		t.Logf("round=%d model=%s schema=%s bytes=%d input_tokens=%d output_tokens=%d finish=%s submitted=%t schema_valid=%t", trial.round, trial.model, trial.format, trial.size, s.input, s.tokens, s.finish, s.submitted, s.valid)
	}
}

func TestReviewSampleRejectsAmbiguousStreams(t *testing.T) {
	schema := compileReviewTool(t, []byte(reviewProbeTool)).schema
	const tool = `{"index":0,"function":{"name":"submit_result","arguments":"{}"}}`
	const terminal = `data: {"choices":[{"finish_reason":"tool_calls"}],"usage":{"completion_tokens":42}}` + "\n"
	const done = "data: [DONE]\n"
	for _, calls := range []string{tool + ",{}", strings.Replace(tool, `"index":0`, `"index":1`, 1)} {
		stream := `data: {"choices":[{"delta":{"tool_calls":[` + calls + `]}}]}` + "\n" + terminal + done
		if s, err := readReviewSample(strings.NewReader(stream), schema); err != nil || s.submitted || s.valid {
			t.Fatalf("ambiguous calls: %+v err=%v", s, err)
		}
	}
	for _, stream := range []string{terminal, terminal + terminal + done, `data: {"choices":[{"finish_reason":"stop"}]}` + "\n" + done} {
		if _, err := readReviewSample(strings.NewReader(stream), schema); err == nil {
			t.Fatal("accepted an incomplete or conflicting terminal stream")
		}
	}
}

func TestReviewSampleStreamIdentityAndUsage(t *testing.T) {
	const args = `{"status":"success","summary":"ok","structured_payload":{"report":"ok","findings":[],"limitations":[],"context_status":"sufficient","requests":[]}}`
	const usage = `"usage":{"prompt_tokens":18,"completion_tokens":42}`
	raw, err := os.ReadFile("testdata/reviewer-submit.json")
	if err != nil {
		t.Fatal(err)
	}
	for name, tool := range map[string]reviewTool{"simple": compileReviewTool(t, []byte(reviewProbeTool)), "reviewer": compileReviewTool(t, raw)} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name                         string
				secondChoice                 int
				terminalUsage, trailingUsage string
				valid                        bool
			}{
				{"terminal usage", 0, usage, "", true},
				{"separate usage", 0, "", usage, true},
				{"identical usage", 0, usage, usage, true},
				{"mixed choices", 1, usage, "", false},
				{"conflicting output", 0, usage, `"usage":{"prompt_tokens":18,"completion_tokens":777}`, false},
				{"conflicting input", 0, usage, `"usage":{"prompt_tokens":19,"completion_tokens":42}`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					const split = 31
					stream := fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"submit_result","arguments":%q}}]}}]}
`, args[:split])
					terminal := ""
					if tc.terminalUsage != "" {
						terminal = "," + tc.terminalUsage
					}
					stream += fmt.Sprintf(`data: {"choices":[{"index":%d,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":"tool_calls"}]%s}
`, tc.secondChoice, args[split:], terminal)
					if tc.trailingUsage != "" {
						stream += "data: {\"choices\":[]," + tc.trailingUsage + "}\n"
					}
					s, err := readReviewSample(strings.NewReader(stream+"data: [DONE]\n"), tool.schema)
					if !tc.valid {
						if err == nil || s.submitted || s.valid {
							t.Fatalf("ambiguous sample = %+v, err = %v", s, err)
						}
						return
					}
					if err != nil || !s.submitted || !s.valid || s.tokens != 42 || s.input != 18 {
						t.Fatalf("valid sample = %+v, err = %v", s, err)
					}
				})
			}
		})
	}
}
