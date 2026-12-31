//go:build linux || darwin

package tools

import (
	"context"
	"fmt"

	"github.com/kjelly/hufu/internal/sshpolicy"
)

type sshChangeKey struct{}

// SSHChange confines the one-shot grant to the exact native dispatch. It is
// never installed in the runtime's shared (model-accessible) approval store.
type SSHChange struct {
	input, policy string
	approvals     *sshpolicy.ApprovalStore
	outcome       sshpolicy.ExecutionOutcome
}

func BindSSHChange(ctx context.Context, input, policy string, approval sshpolicy.MutationApproval) (context.Context, *SSHChange, error) {
	change := &SSHChange{input: input, policy: policy, approvals: sshpolicy.NewApprovalStore()}
	if approval.ExpiresAt.IsZero() || policy == "" {
		return ctx, nil, fmt.Errorf("missing SSH change expiry or policy")
	}
	if err := change.approvals.Grant(approval); err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, sshChangeKey{}, change), change, nil
}

func (c *SSHChange) Outcome() sshpolicy.ExecutionOutcome { return c.outcome }

func (c *SSHChange) approvalStore(rt *sshpolicy.Runtime, snap *sshpolicy.PolicySnapshot, op sshpolicy.OperationSpec, input, digest string) (*sshpolicy.ApprovalStore, error) {
	if c == nil {
		return rt.Approvals, nil
	}
	if op.Mode != sshpolicy.OperationModeMutating || c.input != input || c.policy != snap.PolicyVersion || digest != snap.InventoryDigest {
		return nil, fmt.Errorf("SSH change differs from approved intent")
	}
	return c.approvals, nil
}

func (c *SSHChange) expired(rt *sshpolicy.Runtime, approval sshpolicy.MutationApproval) bool {
	return c != nil && !rt.EffectiveNow().Before(approval.ExpiresAt)
}

type sshPreflightKey struct{}

// WithSSHPreflight rechecks revocable native authorization after tool hooks
// and credential preparation, immediately before starting the SSH client.
func WithSSHPreflight(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, sshPreflightKey{}, check)
}

func checkSSHPreflight(ctx context.Context) error {
	if check, ok := ctx.Value(sshPreflightKey{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return nil
}
