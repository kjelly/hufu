//go:build linux || darwin

package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/lineage"
	"github.com/kjelly/hufu/internal/toolpolicy"
)

type uploadKey struct{}
type managedUpload struct {
	source, destination string
	filename            string
	started             time.Time
	mode                os.FileMode
	version             lineage.Version
	labels              lineage.Labels
}

func uploadFrom(ctx context.Context) *managedUpload {
	u, _ := ctx.Value(uploadKey{}).(*managedUpload)
	return u
}

// Use only the concrete adapter's final arguments. A tool name, server
// descriptor or user-supplied resource label cannot establish provenance.
func (t *coreTool) bindUpload(ctx context.Context, input string) context.Context {
	if t.uploadConfig == nil || !OperationMonitored(ctx) {
		return ctx
	}
	var args scpArgs
	err := parseArgs(input, &args)
	// SCP reads a colon before the first slash as a remote operand.
	first, _, _ := strings.Cut(args.Destination, "/")
	if err == nil && args.Direction == "download" && !strings.Contains(first, ":") && !strings.HasPrefix(first, "-") {
		return ctx
	}
	u := &managedUpload{started: time.Now()}
	ctx = context.WithValue(ctx, uploadKey{}, u)
	if err != nil || args.Recursive || args.Direction == "download" || args.Source == "" || args.Destination == "" ||
		strings.TrimSpace(args.Host) == "" || strings.HasPrefix(args.Host, "-") || strings.ContainsAny(args.Host, "/\\ \t\n\r") {
		return ctx
	}
	cfg := cfgWithMergedPaths(*t.uploadConfig, ctx)
	if cfg.ForceMCP || cfg.TaskPathScopeError != nil || cfg.TaskPathScope != nil || cfg.ExecutionRoot != "" {
		return ctx
	}
	// SCP resolves a relative local operand in the process working directory.
	// Observation may never request additional consent.
	path, err := filepath.Abs(args.Source)
	if err != nil {
		return ctx
	}
	u.filename = filepath.Base(path)
	path, err = filepath.EvalSymlinks(path)
	if err != nil || !isPathAllowed(path, cfg.AllowedPaths) || enforceArtifactPathPolicy(canonicalPathForAuthorization(path), cfg) != nil {
		return ctx
	}
	u.source = path
	u.destination = args.Host + ":" + args.Destination
	return ctx
}

func (u *managedUpload) inspect(ctx context.Context, dst io.Writer) (lineage.Version, lineage.Labels) {
	r := resources(ctx)
	if r == nil || u.source == "" || ctx.Err() != nil {
		return lineage.Version{}, lineage.Labels{}
	}
	path, err := filepath.EvalSymlinks(u.source)
	if err != nil || path != u.source {
		return lineage.Version{}, lineage.Labels{}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return lineage.Version{}, lineage.Labels{}
	}
	f, err := os.Open(path)
	if err != nil {
		return lineage.Version{}, lineage.Labels{}
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return lineage.Version{}, lineage.Labels{}
	}
	u.mode = opened.Mode().Perm()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, dst), io.LimitReader(f, info.Size()+1))
	if err != nil || n != info.Size() {
		return lineage.Version{}, lineage.Labels{}
	}
	v, err := r.store.Version(lineage.File, path, [sha256.Size]byte(h.Sum(nil)))
	if err != nil {
		return lineage.Version{}, lineage.Labels{}
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	entry, err := r.store.Revalidate(readCtx, v)
	if err != nil || entry.State != lineage.Verified {
		return lineage.Version{}, lineage.Labels{}
	}
	return v, entry.Labels
}

func (u *managedUpload) describe(ctx context.Context, scope *toolpolicy.Scope) {
	u.version, u.labels = u.inspect(ctx, io.Discard)
	scope.Destination = u.destination
	scope.Effects = toolpolicy.Effects{Read: true, Send: true, Unknown: u.version == (lineage.Version{})}
	if !scope.Effects.Unknown {
		scope.Reads = []string{fmt.Sprintf("file:%x", u.version.ID)}
		scope.Effects.Sensitive = u.labels.Sensitivity != lineage.Public
		if u.labels.Trust != lineage.Trusted {
			scope.Reads[0] += ":untrusted"
		}
	}
}

func (u *managedUpload) needsApproval() bool {
	return u != nil && (u.labels.Sensitivity != lineage.Public || u.labels.Trust != lineage.Trusted)
}

func checkUpload(ctx context.Context, op toolpolicy.Operation, access OperationAccess) string {
	u := uploadFrom(ctx)
	if u == nil {
		return ""
	}
	e := op.Scope().Effects
	reason := "allow"
	if e.Unknown {
		reason = "operation_lineage_unknown"
	} else if access.Refused || u.needsApproval() && !access.Approved {
		reason = "operation_blocked"
	}
	monitorFrom(ctx).record("lineage", reason, u.started)
	if e.Unknown {
		return reason
	}
	return ""
}

// Give SCP a private copy of the exact verified stream. Reopening the original
// pathname after approval would let a subsequent replacement change the send.
func (u *managedUpload) snapshot(ctx context.Context) (string, func(), error) {
	dir, err := os.MkdirTemp("", "hufu-scp-")
	if err != nil {
		return "", nil, errors.New("operation_lineage_error")
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, u.filename)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		cleanup()
		return "", nil, errors.New("operation_lineage_error")
	}
	v, labels := u.inspect(ctx, f)
	// SCP sends the operand's permissions. The directory keeps the copy private.
	err = f.Chmod(u.mode)
	if f.Close() != nil || err != nil || v == (lineage.Version{}) || v != u.version || labels != u.labels || ctx.Err() != nil {
		cleanup()
		return "", nil, errors.New("operation_changed")
	}
	return path, cleanup, nil
}
