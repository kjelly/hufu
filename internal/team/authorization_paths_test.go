package team

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadTeamConfiguredPaths(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("ROOT", "relative $NESTED")
	t.Setenv("NESTED", "wrong")
	t.Setenv("EMPTY", "")
	dir := filepath.Join(root, "team")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, field, agent, wantErr string }{
		{"single pass", "allowed-paths: ['~/one', '$ROOT/a,b']", "allowed-paths: '$ROOT,~otheruser'", ""},
		{"team", "allowed-paths: [safe, '$ROOT/$EMPTY']", "", "allowed-paths[2]"},
		{"agent", "", "restricted-path: '$ROOT/$EMPTY'", "restricted-path"},
		{"blank grant", "", "allowed-paths: [safe, null]", "allowed-paths[2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := "apiVersion: hufu.io/v1alpha1\nkind: AgentTeam\nmetadata:\n  name: sample\nspec:\n  workspace: '$ROOT/work'\n  restricted-path: '~/bin/$$cash'\n  " + tc.field + "\n"
			if err := os.WriteFile(filepath.Join(dir, "team.yaml"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "reader.md"), []byte("---\nrole: worker\n"+tc.agent+"\n---\nRead $ROOT.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			session, err := LoadTeam(dir, nil, nil, DefaultProviderRegistry)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "relative $NESTED") {
					t.Fatalf("want safe field diagnostic, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			base := filepath.Join(root, "relative $NESTED")
			if session.Workspace != base+"/work" || session.Config.RestrictedPath != root+"/bin/$cash" || !slices.Equal(session.Config.AllowedPaths, []string{root + "/one", base + "/a,b"}) {
				t.Fatal("team paths expanded incorrectly")
			}
			reader := session.Agents["reader"]
			if reader == nil || !slices.Equal(reader.AllowedPaths, []string{base, root + "/~otheruser"}) || reader.System != "Read $ROOT." {
				t.Fatal("incorrect agent paths or prompt")
			}
		})
	}
}

func TestConfiguredPathsPreserveOmittedAgentGrants(t *testing.T) {
	// A colon in an unquoted description selects the legacy frontmatter reader.
	def, err := ValidateAgentContent([]byte("---\nrole: worker\ndescription: Read: files\n---\nRead.\n"), "reader.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(def.AllowedPaths) != 0 {
		t.Fatalf("unexpected grants: %q", def.AllowedPaths)
	}
}
