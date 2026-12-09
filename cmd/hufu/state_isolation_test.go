package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspacepkg "github.com/kjelly/hufu/internal/workspace"
)

// isolatedStateRoot is the process-wide state root installed by TestMain. Tests
// that exercise project resolution without choosing their own HUFU_STATE_HOME
// would otherwise register projects in the operator's real registry.
var isolatedStateRoot string

// isolateStateRoot points HUFU_STATE_HOME at a disposable directory and returns
// a cleanup function. Individual tests may still override it with t.Setenv.
func isolateStateRoot() (func(), error) {
	root, err := os.MkdirTemp("", "hufu-cmd-state-")
	if err != nil {
		return nil, fmt.Errorf("create isolated state root: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
		root = resolved
	}
	if err = os.Setenv("HUFU_STATE_HOME", root); err != nil {
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("set HUFU_STATE_HOME: %w", err)
	}
	isolatedStateRoot = root
	return func() { _ = os.RemoveAll(root) }, nil
}

// TestDefaultStateRootIsIsolatedFromOperatorRegistry guards the TestMain
// isolation: if it is removed or an init unsets it, the default state root
// would fall back to the user's real registry.
func TestDefaultStateRootIsIsolatedFromOperatorRegistry(t *testing.T) {
	if isolatedStateRoot == "" {
		t.Fatal("TestMain did not isolate the state root")
	}
	got, err := workspacepkg.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if got != isolatedStateRoot {
		t.Fatalf("default state root = %q, want isolated %q", got, isolatedStateRoot)
	}
	if home, homeErr := os.UserHomeDir(); homeErr == nil && strings.HasPrefix(got, filepath.Join(home, ".local")) {
		t.Fatalf("default state root %q points into the operator's home", got)
	}
}
