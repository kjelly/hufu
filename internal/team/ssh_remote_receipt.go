package team

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"time"
)

// The guard looks up an immutable operation record under its service lock.
// Current health is a separate observation, never evidence of completion.
type sshRemoteReceipt struct {
	Request string `json:"request_id"`
	Status  string `json:"status"`
	Before  string `json:"before_id,omitempty"`
	After   string `json:"after_id,omitempty"`
}

func (x *sshChangeAttempt) bindSSHGrant(ctx context.Context) {
	p, _ := ctx.Value(sshBatchAccess{}).(sshBatchPermit)
	if p.grant != nil && x.Probe != "" {
		x.grant = p.grant
		x.Request = p.requestID(x.Position)
	}
}

func (x sshChangeAttempt) guardParams() map[string]any {
	params := maps.Clone(x.Params)
	if x.Request != "" {
		params["request_id"] = x.Request
	}
	return params
}

func (x sshChangeAttempt) authorizeChange(intent *sshIntent, window time.Duration) error {
	rule := x.grant.Changes[x.Target]
	if intent.Before.Instance != rule.Instance || intent.Before.Healthy != *rule.Healthy || !intent.Before.Running {
		return fmt.Errorf("SSH instance differs from authorized preconditions")
	}
	if window > time.Duration(rule.Seconds)*time.Second || !time.Now().Add(window).Before(x.grant.End) {
		return fmt.Errorf("insufficient authorized SSH verification window")
	}
	intent.Expires = x.grant.End
	return nil
}

func decodeSSHGuard(output string, truncated bool, request string, observation map[string]any) error {
	var reply struct {
		State   json.RawMessage  `json:"state"`
		Receipt sshRemoteReceipt `json:"receipt"`
	}
	if truncated || jsonv2.Unmarshal([]byte(output), &reply, jsonv2.RejectUnknownMembers(true)) != nil || reply.Receipt.Request != request {
		return fmt.Errorf("missing or mismatched SSH guard receipt")
	}
	if err := decodeSSHState(string(reply.State), false, observation); err != nil {
		return err
	}
	observation["remote_receipt"] = reply.Receipt
	return nil
}

func (r sshRemoteReceipt) completed(request string, before, after sshInstance) bool {
	return request != "" && r.Request == request && r.Status == "completed" && r.Before == before.Instance && r.After == after.Instance && r.Before != r.After
}
