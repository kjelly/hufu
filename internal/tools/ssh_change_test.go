//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/sshpolicy"
)

func TestSSHChangeBinding(t *testing.T) {
	const input = `{"target_id":"target-a","operation_id":"apply_change","params":{"revision":"rev-1"}}`
	for _, tc := range []struct{ name, task, args string }{
		{"correct", "task-1", input},
		{"cross task", "task-2", input},
		{"substitute target", "task-1", strings.Replace(input, "target-a", "target-b", 1)},
		{"substitute parameter", "task-1", strings.Replace(input, "rev-1", "rev-2", 1)},
		{"substitute operation", "task-1", `{"target_id":"target-a","operation_id":"read_status","params":{}}`},
		{"revoked at launch", "task-1", input},
		{"expired", "task-1", input},
		{"policy drift", "task-1", input},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestrictedSSHFixture(t, "")
			hash, err := sshpolicy.CanonicalParamsHash(map[string]any{"revision": "rev-1"})
			if err != nil {
				t.Fatal(err)
			}
			grant := sshpolicy.MutationApproval{ApprovalID: "single", TaskID: "task-1", TargetID: "target-a", OperationID: "apply_change", ParamsHash: hash, ExpiresAt: time.Now().Add(time.Minute)}
			if tc.name == "expired" {
				grant.ExpiresAt = time.Now().Add(-time.Minute)
			}
			version := f.snapA.PolicyVersion
			if tc.name == "policy drift" {
				version = "another"
			}
			ctx, change, err := BindSSHChange(f.ctx(tc.task, 1), input, version, grant)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "revoked at launch" {
				ctx = WithSSHPreflight(ctx, func(context.Context) error { return errors.New("grant revoked") })
			}
			tool := f.tool("")
			call := fantasy.ToolCall{ID: "call", Input: tc.args}
			for i := range 2 {
				response, err := tool.Run(ctx, call)
				allowed := tc.name == "correct" && i == 0
				if err != nil || response.IsError == allowed {
					t.Fatalf("attempt %d: %v %v", i, err, response)
				}
			}
			want := 0
			if tc.name == "correct" {
				want = 1
				if change.Outcome() != sshpolicy.OutcomeExecutedSuccess {
					t.Fatal(change.Outcome())
				}
			}
			if tc.name == "revoked at launch" {
				if change.Outcome() == sshpolicy.OutcomeExecutedSuccess {
					t.Fatal("revoked command ran")
				}
			}
			if len(*f.calls) != want {
				t.Fatalf("started %d commands", len(*f.calls))
			}
		})
	}
}
