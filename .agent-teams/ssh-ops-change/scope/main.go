// Package main prepares a closed, typed restart request. It has no SSH access.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

type scope struct {
	Target    string `json:"target_id"`
	Operation string `json:"operation_id"`
	Service   string `json:"service_id"`
}

var logicalID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")

func (s scope) valid(target string) bool {
	return logicalID.MatchString(target) && target == s.Target && s.Operation == "restart_service" && logicalID.MatchString(s.Service)
}

func Run(_ context.Context, in io.Reader, out io.Writer) error {
	var r struct {
		Type      string            `json:"type"`
		Candidate json.RawMessage   `json:"candidate_value"`
		Explicit  json.RawMessage   `json:"explicit_value"`
		Context   map[string]string `json:"context_inputs"`
		Payload   string            `json:"payload"`
	}
	if err := json.NewDecoder(in).Decode(&r); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	if r.Type == "resolve_run_input" {
		var s scope
		dec := json.NewDecoder(strings.NewReader(string(r.Candidate)))
		dec.DisallowUnknownFields()
		if (len(r.Explicit) > 0 && string(r.Explicit) != "null") || dec.Decode(&s) != nil || !s.valid(r.Context["target"]) {
			return enc.Encode(map[string]any{"status": "ambiguous", "diagnostic": "Name one selected target and one approved logical service to restart. Supply no commands or request object."})
		}
		return enc.Encode(map[string]any{"status": "matched", "value": r.Candidate, "resolver_version": "1"})
	}
	var p struct {
		Target  string `json:"target_id"`
		Request scope  `json:"request"`
		Mode    string `json:"mode"`
	}
	dec := json.NewDecoder(strings.NewReader(r.Payload))
	dec.DisallowUnknownFields()
	if r.Type != "prepare_ssh_change" || dec.Decode(&p) != nil || !p.Request.valid(p.Target) || (p.Mode != "preview" && p.Mode != "apply") {
		return errors.New("invalid restart scope")
	}
	return enc.Encode(map[string]any{"outputs": map[string]any{
		"target_id": p.Target, "operation_id": p.Request.Operation, "params": map[string]any{"service_id": p.Request.Service},
		"probe": "service_status", "preview": p.Mode == "preview", "baseline_contract": "baseline", "plan_contract": "plan", "review_contract": "review", "dispatch_contract": "dispatch",
	}})
}
