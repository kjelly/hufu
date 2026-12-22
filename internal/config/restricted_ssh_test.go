package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRestrictedSSHConfigLayerRejectsUnknownNestedField verifies that a typo in
// the operator restricted-ssh section invalidates the layer before its values
// are merged, instead of silently decoding as an unrestricted operator scope.
func TestRestrictedSSHConfigLayerRejectsUnknownNestedField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hufu.yaml")
	body := "restricted-ssh:\n  enabled: true\n  allowed-targets: [host-b]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var diagnostics bytes.Buffer
	cfg := &Config{}
	cfg.mergeFromFileWithDiagnostics(path, &diagnostics)

	if cfg.RestrictedSSH != nil {
		t.Fatalf("malformed restricted-ssh layer must not be merged, got %+v", cfg.RestrictedSSH)
	}
	if !strings.Contains(diagnostics.String(), `unknown field "allowed-targets"`) {
		t.Fatalf("diagnostics = %q, want unknown field", diagnostics.String())
	}
	if _, err := cfg.ResolveDecisionRuntime(); err == nil {
		t.Fatal("invalid configuration layer must surface as an error before the merge")
	}
}

func TestRestrictedSSHConfigLayerAcceptsValidOperatorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hufu.yaml")
	body := "restricted-ssh:\n  enabled: true\n  allowed_targets: [host-b]\n  max_targets: 2\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var diagnostics bytes.Buffer
	cfg := &Config{}
	cfg.mergeFromFileWithDiagnostics(path, &diagnostics)

	if cfg.RestrictedSSH == nil || !cfg.RestrictedSSH.Enabled {
		t.Fatalf("RestrictedSSH = %+v", cfg.RestrictedSSH)
	}
	if len(cfg.RestrictedSSH.AllowedTargets) != 1 || cfg.RestrictedSSH.AllowedTargets[0] != "host-b" {
		t.Fatalf("AllowedTargets = %v", cfg.RestrictedSSH.AllowedTargets)
	}
	if cfg.RestrictedSSH.MaxTargets != 2 {
		t.Fatalf("MaxTargets = %d", cfg.RestrictedSSH.MaxTargets)
	}
	if _, err := cfg.ResolveDecisionRuntime(); err != nil {
		t.Fatalf("valid restricted-ssh layer must stay loadable: %v", err)
	}
}
