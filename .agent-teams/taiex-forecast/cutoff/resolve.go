package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"time"
)

var (
	timestamp = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?(?:Z|[+-](?:[01][0-9]|2[0-3]):[0-5][0-9])`)
	taipei    = time.FixedZone("Asia/Taipei", 8*60*60)
)

type request struct {
	Type          string          `json:"type"`
	InputName     string          `json:"input_name"`
	Prompt        string          `json:"prompt"`
	ExplicitValue json.RawMessage `json:"explicit_value"`
}

type result struct {
	Status     string `json:"status"`
	Version    string `json:"resolver_version,omitempty"`
	Value      string `json:"value,omitempty"`
	Diagnostic string `json:"diagnostic,omitempty"`
}

func Run(_ context.Context, in io.Reader, out io.Writer) error {
	var req request
	if err := json.NewDecoder(io.LimitReader(in, 512<<10)).Decode(&req); err != nil {
		return fmt.Errorf("decode cutoff resolution request: %w", err)
	}
	if req.Type != "resolve_run_input" || req.InputName != "forecast.cutoff" {
		return fmt.Errorf("unsupported cutoff resolution request")
	}
	return json.NewEncoder(out).Encode(resolve(req))
}

func resolve(req request) result {
	if len(req.ExplicitValue) != 0 {
		var value string
		if err := json.Unmarshal(req.ExplicitValue, &value); err != nil || value == "" || normalize(value) != value {
			return result{Status: "invalid", Diagnostic: "explicit forecast.cutoff must be an ISO 8601 timestamp in canonical Taipei time (+08:00)"}
		}
		return result{Status: "matched", Version: "1", Value: value}
	}
	var cutoff string
	for _, match := range timestamp.FindAllStringIndex(req.Prompt, -1) {
		start, end := match[0], match[1]
		if (start > 0 && timestampContinuation(req.Prompt[start-1])) || (end < len(req.Prompt) && timestampContinuation(req.Prompt[end])) {
			continue
		}
		value := normalize(req.Prompt[start:end])
		if value == "" {
			continue
		}
		if cutoff != "" && cutoff != value {
			return result{Status: "ambiguous", Diagnostic: "more than one distinct cutoff instant"}
		}
		cutoff = value
	}
	if cutoff == "" {
		return result{Status: "no_match"}
	}
	return result{Status: "matched", Version: "1", Value: cutoff}
}

func normalize(text string) string {
	if timestamp.FindString(text) != text {
		return ""
	}
	value, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return ""
	}
	local := value.In(taipei)
	if local.Year() < 1 || local.Year() > 9999 {
		return ""
	}
	return local.Format(time.RFC3339Nano)
}

func timestampContinuation(value byte) bool {
	return value >= '0' && value <= '9' || value == ':' || value == '+' || value == '-'
}
