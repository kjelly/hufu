// Package main validates typed candidates and prepares data for declared steps.
// It has no SSH, filesystem, subprocess or network access requirements.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

type request struct {
	Type      string            `json:"type"`
	Candidate json.RawMessage   `json:"candidate_value"`
	Explicit  json.RawMessage   `json:"explicit_value"`
	Context   map[string]string `json:"context_inputs"`
	Payload   string            `json:"payload"`
}

type scope struct {
	Target  string   `json:"target_id"`
	Checks  []string `json:"checks"`
	Service string   `json:"service_id"`
	Log     string   `json:"log_id"`
	Lines   int      `json:"lines"`
}

var logicalID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")

func operations(selected string, s scope) (map[string]any, error) {
	if !logicalID.MatchString(selected) || selected != s.Target {
		return nil, errors.New("select one target explicitly and name the same target ID in the request")
	}
	ops := map[string]any{}
	for _, id := range s.Checks {
		if ops[id] != nil {
			return nil, errors.New("request each check only once")
		}
		switch id {
		case "cpu", "memory", "disk":
			ops[id] = map[string]any{}
		case "service_status":
			if !logicalID.MatchString(s.Service) {
				return nil, errors.New("service_status requires one approved service ID")
			}
			ops[id] = map[string]any{"service_id": s.Service}
		case "recent_logs":
			if !logicalID.MatchString(s.Log) || s.Lines < 1 || s.Lines > 100 {
				return nil, errors.New("recent_logs requires an approved log ID and 1 to 100 lines")
			}
			ops[id] = map[string]any{"log_id": s.Log, "lines": s.Lines}
		default:
			return nil, errors.New("unsupported read-only check")
		}
	}
	if len(ops) == 0 || (ops["service_status"] == nil && s.Service != "") || (ops["recent_logs"] == nil && (s.Log != "" || s.Lines != 0)) {
		return nil, errors.New("supply checks with only their required parameters")
	}
	return ops, nil
}

func Run(_ context.Context, in io.Reader, out io.Writer) error {
	var r request
	if err := json.NewDecoder(in).Decode(&r); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	if r.Type == "resolve_run_input" {
		var candidate scope
		if (len(r.Explicit) > 0 && string(r.Explicit) != "null") || len(r.Candidate) == 0 || string(r.Candidate) == "null" {
			return enc.Encode(map[string]any{"status": "ambiguous", "diagnostic": "Name one host and read-only checks without changes. Set only target explicitly."})
		}
		if err := json.Unmarshal(r.Candidate, &candidate); err != nil {
			return err
		}
		if _, err := operations(r.Context["target"], candidate); err != nil {
			return enc.Encode(map[string]any{"status": "ambiguous", "diagnostic": err.Error()})
		}
		return enc.Encode(map[string]any{"status": "matched", "value": r.Candidate, "resolver_version": "1"})
	}
	if r.Type != "prepare_ssh_reads" {
		return errors.New("unsupported action")
	}
	var p struct {
		Selected string `json:"target_id"`
		Request  scope  `json:"request"`
	}
	dec := json.NewDecoder(strings.NewReader(r.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return err
	}
	ops, err := operations(p.Selected, p.Request)
	if err != nil {
		return err
	}
	for name, params := range ops {
		limit := 100
		if name == "recent_logs" {
			limit = p.Request.Lines
		}
		ops[name] = map[string]any{"params": params, "max_lines": limit}
	}
	return enc.Encode(map[string]any{"outputs": map[string]any{"target_id": p.Selected, "operations": ops}})
}
