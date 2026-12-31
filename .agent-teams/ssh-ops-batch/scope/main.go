// Package main maps an explicit list of logical operations to static contracts.
// It has no SSH credentials or execution authority.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var logicalID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")

type entry struct {
	Target    string         `json:"target_id"`
	Operation string         `json:"operation_id"`
	Params    map[string]any `json:"params"`
}

func (e entry) valid() bool {
	if !logicalID.MatchString(e.Target) || e.Params == nil {
		return false
	}
	switch e.Operation {
	case "cpu", "memory", "disk":
		return len(e.Params) == 0
	case "service_status", "restart_service":
		service, _ := e.Params["service_id"].(string)
		return len(e.Params) == 1 && logicalID.MatchString(service)
	case "recent_logs":
		log, _ := e.Params["log_id"].(string)
		lines, _ := e.Params["lines"].(float64)
		return len(e.Params) == 2 && logicalID.MatchString(log) && lines >= 1 && lines <= 100 && float64(int(lines)) == lines
	}
	return false
}

func Run(_ context.Context, in io.Reader, out io.Writer) error {
	var r struct {
		Type    string `json:"type"`
		Payload string `json:"payload"`
	}
	if err := json.NewDecoder(in).Decode(&r); err != nil {
		return err
	}
	var p struct {
		Batch []entry `json:"batch"`
	}
	dec := json.NewDecoder(strings.NewReader(r.Payload))
	dec.DisallowUnknownFields()
	if r.Type != "prepare_ssh_batch" || dec.Decode(&p) != nil || len(p.Batch) < 1 || len(p.Batch) > 3 {
		return errors.New("supply one to three ordered SSH operations")
	}
	seen := map[string]bool{}
	var stages []map[string]any
	for i, e := range p.Batch {
		if !e.valid() || seen[e.Target] {
			return fmt.Errorf("invalid operation, parameters or duplicate target at position %d", i+1)
		}
		seen[e.Target] = true
		suffix := fmt.Sprintf("-%d", i+1)
		stage := map[string]any{"baseline_contract": "baseline" + suffix, "max_lines": 100}
		if e.Operation == "recent_logs" {
			stage["max_lines"] = e.Params["lines"]
		}
		if e.Operation == "restart_service" {
			stage["receipted_change"] = true
			stage["probe"] = "service_status"
			stage["plan_contract"] = "plan" + suffix
			stage["review_contract"] = "review" + suffix
			stage["dispatch_contract"] = "dispatch" + suffix
			stage["check_contract"] = "check" + suffix
		}
		stages = append(stages, stage)
	}
	return json.NewEncoder(out).Encode(map[string]any{"outputs": map[string]any{"batch": p.Batch, "stages": stages, "scope_contract": "scope", "complete_contract": "complete", "report_contract": "report"}})
}
