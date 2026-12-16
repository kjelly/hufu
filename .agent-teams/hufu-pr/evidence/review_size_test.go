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
	"strings"
	"testing"
	"time"
)

var liveSizeProbe = flag.Bool("live-review-size", false, "send nine synthetic reviews to local Ollama ergo:cloud (uses cloud quota)")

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
	tokens    int
	submitted bool
}

func readReviewSample(r io.Reader) (reviewSample, error) {
	var s reviewSample
	var name, args strings.Builder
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
			s.submitted = s.finish == "tool_calls" && name.String() == "submit_result" && json.Valid([]byte(args.String()))
			return s, nil
		}
		var chunk struct {
			Error json.RawMessage
			Usage struct {
				Output int `json:"completion_tokens"`
			}
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct {
					Tools []struct {
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Error) > 0 {
			return s, fmt.Errorf("invalid or failed stream")
		}
		if chunk.Usage.Output > 0 {
			s.tokens = chunk.Usage.Output
		}
		for _, c := range chunk.Choices {
			switch c.Finish {
			case "length", "tool_calls", "stop":
				s.finish = c.Finish
			case "":
			default:
				return s, fmt.Errorf("unexpected finish reason")
			}
			for _, tool := range c.Delta.Tools {
				name.WriteString(tool.Function.Name)
				args.WriteString(tool.Function.Arguments)
			}
		}
	}
	return s, io.ErrUnexpectedEOF
}

func runReviewSample(ctx context.Context, part string) (reviewSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	payload, err := json.Marshal(map[string]any{
		"model": "ergo:cloud", "reasoning_effort": "low", "max_tokens": 16384, "stream": true, "stream_options": map[string]bool{"include_usage": true},
		"messages": []map[string]string{{"role": "user", "content": "Review this assigned fictional Go PR evidence for concrete regressions. Call submit_result immediately after review. Keep report brief. Use empty findings and limitations when appropriate. No prose.\n" + part}},
		"tools":    []json.RawMessage{json.RawMessage(reviewProbeTool)}, "tool_choice": map[string]any{"type": "function", "function": map[string]string{"name": "submit_result"}},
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
		return reviewSample{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return reviewSample{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return readReviewSample(io.LimitReader(resp.Body, 32<<20))
}

func TestReviewEvidenceSizeComparison(t *testing.T) {
	sizes := []int{2 << 10, 16 << 10, maxReviewPartBytes}
	full := syntheticReviewPart(maxReviewPartBytes)
	for _, size := range sizes {
		part := syntheticReviewPart(size)
		if len(part) != size || !strings.HasPrefix(full, part) || !json.Valid([]byte(reviewProbeTool)) {
			t.Fatal("invalid controlled input")
		}
	}
	for _, reason := range []string{"length", "tool_calls"} {
		stream := fmt.Sprintf("data: "+`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"submit_result","arguments":"{}"}}]},"finish_reason":"%s"}],"usage":{"completion_tokens":42}}`+"\n\ndata: [DONE]\n", reason)
		s, err := readReviewSample(strings.NewReader(stream))
		if err != nil || s.finish != reason || s.tokens != 42 || s.submitted != (reason == "tool_calls") {
			t.Fatalf("sample=%+v err=%v", s, err)
		}
	}
	if _, err := readReviewSample(strings.NewReader("data: [DONE]\n")); err == nil {
		t.Fatal("missing observations counted as successful")
	}
	if !*liveSizeProbe {
		return
	}
	// Rotate order to avoid tying a size to the same position in every round.
	for round := range 3 {
		for j := range sizes {
			size := sizes[(round+j)%len(sizes)]
			s, err := runReviewSample(t.Context(), syntheticReviewPart(size))
			if err != nil {
				t.Errorf("round=%d bytes=%d failed: %v", round+1, size, err)
				continue
			}
			t.Logf("round=%d bytes=%d output_tokens=%d finish=%s submitted=%t", round+1, size, s.tokens, s.finish, s.submitted)
		}
	}
}
