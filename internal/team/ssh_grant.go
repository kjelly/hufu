package team

import (
	"context"
	"crypto/sha256"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// Only the operator's private configuration directory supplies grants. Neither
// the task input, team provider nor the model can select a grant or its path.
type sshBatchGrant struct {
	ID          string                    `json:"id"`
	UID         *int                      `json:"approver_uid"`
	Start       time.Time                 `json:"start"`
	End         time.Time                 `json:"end"`
	Environment string                    `json:"environment"`
	Version     string                    `json:"policy_version"`
	Digest      string                    `json:"inventory_sha256"`
	Batch       []sshBatchEntry           `json:"batch"`
	MaxHosts    int                       `json:"max_hosts"`
	MaxChanges  *int                      `json:"max_changes"`
	Changes     map[string]sshChangeGrant `json:"changes,omitempty"`
}

type sshChangeGrant struct {
	Instance string `json:"expected_instance_id"`
	Healthy  *bool  `json:"expected_healthy"`
	Verify   string `json:"verify"`
	Seconds  int    `json:"within_seconds"`
}

func privateSSHPath(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("missing or revoked unattended SSH authorization: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0077 != 0 || (dir && !info.IsDir()) || (!dir && (!info.Mode().IsRegular() || info.Size() > 65536)) {
		return fmt.Errorf("untrusted unattended SSH authorization path")
	}
	return nil
}

func readSSHGrant() (sshBatchGrant, string, error) {
	var g sshBatchGrant
	root, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(root) {
		return g, "", fmt.Errorf("missing SSH operator configuration")
	}
	dir := filepath.Join(root, "hufu", "ssh-grants")
	if err := privateSSHPath(dir, true); err != nil {
		return g, "", err
	}
	path := filepath.Join(dir, "active.json")
	if err := privateSSHPath(path, false); err != nil {
		return g, "", err
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &g, json.RejectUnknownMembers(true)) != nil || !sshInstanceID.MatchString(g.ID) || g.UID == nil || *g.UID != os.Geteuid() {
		return g, "", fmt.Errorf("invalid unattended SSH grant or approver")
	}
	return g, filepath.Join(dir, g.ID+".spent"), nil
}

func (g sshBatchGrant) validate(now time.Time, policy *sshpolicy.PolicySnapshot, b sshBatch) error {
	if g.Start.IsZero() || now.Before(g.Start) || !now.Before(g.End) {
		return fmt.Errorf("outside unattended SSH grant window")
	}
	if g.Environment == "" || g.Environment != policy.Targets[b.Entries[0].Target].Environment || g.Version == "" || g.Version != policy.InventoryVersion || g.Digest != policy.InventoryDigest || !equalJSONValues(g.Batch, b.Entries) {
		return fmt.Errorf("unattended SSH grant differs from ordered scope or policy")
	}
	if len(g.Batch) > g.MaxHosts || g.MaxChanges == nil || len(g.Changes) > *g.MaxChanges {
		return fmt.Errorf("unattended SSH host or change budget exceeded")
	}
	changes := 0
	for i, e := range b.Entries {
		if b.Stages[i].Probe == "" {
			continue
		}
		changes++
		change := g.Changes[e.Target]
		if !b.Stages[i].Receipted || !sshInstanceID.MatchString(change.Instance) || change.Healthy == nil || change.Verify != "new_running_healthy" || change.Seconds < 1 || change.Seconds > 300 {
			return fmt.Errorf("missing unattended SSH change authorization at position %d", i+1)
		}
	}
	if changes != len(g.Changes) {
		return fmt.Errorf("SSH grant contains unrelated change permissions")
	}
	return nil
}

// A claim lives beside the grant, outside any workspace or branch. Only scope
// admission may create it. Partial writes fail closed, even after a crash.
func claimSSHGrant(path, binding string, create bool) error {
	if create {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return fmt.Errorf("cannot consume one-use SSH grant: %w", err)
		}
		_, err = f.WriteString(binding)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return fmt.Errorf("cannot persist SSH grant claim")
		}
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		return dir.Sync()
	}
	if err := privateSSHPath(path, false); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != binding {
		return fmt.Errorf("SSH grant is not bound to this invocation")
	}
	return nil
}

type sshBatchPermit struct {
	batch   sshBatch
	binding string
	grant   *sshBatchGrant
}

func (c *Coordinator) authorizeSSHBatch(ctx context.Context, b sshBatch, policy *sshpolicy.PolicySnapshot, binding string, create bool) (sshBatchPermit, error) {
	permit := sshBatchPermit{batch: b, binding: binding}
	if !c.unattended {
		if tools.IsUnattended(ctx) {
			return permit, fmt.Errorf("inconsistent SSH unattended mode")
		}
		return permit, nil
	}
	g, path, err := readSSHGrant()
	if err != nil {
		return permit, err
	}
	if err := g.validate(c.restrictedSSH.EffectiveNow(), policy, b); err != nil {
		return permit, err
	}
	if ctx.Err() != nil || budgetExceededNow(c) {
		return permit, fmt.Errorf("SSH batch cancelled or out of time")
	}
	permit.grant = &g
	permit.binding, err = hashCanonicalAssertionValue([]any{binding, g, c.RunInputSnapshot().SnapshotHash, c.activeBranchID(), c.session.Workspace})
	if err != nil {
		return permit, err
	}
	return permit, claimSSHGrant(path, permit.binding, create)
}

func (c *Coordinator) withSSHBatchPermit(ctx context.Context, permit sshBatchPermit) (context.Context, context.CancelFunc) {
	ctx = context.WithValue(ctx, sshBatchAccess{}, permit)
	if permit.grant == nil {
		return ctx, func() {}
	}
	ctx = tools.WithSSHPreflight(ctx, c.checkSSHBatchAccess)
	end := permit.grant.End
	if limit := c.Budget().Limits().MaxWallClock; limit > 0 {
		if runEnd := time.Now().Add(limit - c.runBudgetElapsed()); runEnd.Before(end) {
			end = runEnd
		}
	}
	return context.WithDeadline(ctx, end)
}

func (p sshBatchPermit) requestID(position int) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s/%d", p.binding, position)))
}
