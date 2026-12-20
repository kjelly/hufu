package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/llmtimeout"
)

func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

// TestLoadConfig tests the LoadConfig function
func TestLoadConfig(t *testing.T) {
	// Temporarily set HOME to a temp dir so the home config file is not found.
	isolateHome(t)

	// Test with no config files - should return default config
	cfg := LoadConfig()
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil")
	}

	// ProviderURL should be empty when no config files exist
	if cfg.ProviderURL != "" {
		t.Errorf("LoadConfig() ProviderURL = %q, want empty string", cfg.ProviderURL)
	}
}

// TestLoadConfigWithProviderURL tests LoadConfig with provider-url set
func TestLoadConfigProfiles(t *testing.T) {
	isolateHome(t) // isolate from a real ~/.config/hufu
	tmpDir := t.TempDir()
	configContent := `profiles:
  batch:
    unattended: "true"
    max-duration: "600"
  safe:
    no-net: "true"
`
	if err := os.WriteFile(filepath.Join(tmpDir, "hufu.yaml"), []byte(configContent), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}
	originalDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer func() { _ = os.Chdir(originalDir) }()

	cfg := LoadConfig()
	if len(cfg.Profiles) != 2 {
		t.Fatalf("expected 2 profiles, got %d (%v)", len(cfg.Profiles), cfg.Profiles)
	}
	if cfg.Profiles["batch"]["unattended"].String() != "true" {
		t.Errorf("batch.unattended = %q, want true", cfg.Profiles["batch"]["unattended"].String())
	}
	if cfg.Profiles["batch"]["max-duration"].String() != "600" {
		t.Errorf("batch.max-duration = %q, want 600", cfg.Profiles["batch"]["max-duration"].String())
	}
	if cfg.Profiles["safe"]["no-net"].String() != "true" {
		t.Errorf("safe.no-net = %q, want true", cfg.Profiles["safe"]["no-net"].String())
	}
}

func TestLoadConfigProfileListsAndSources(t *testing.T) {
	home := isolateHome(t)
	userDir := filepath.Join(home, ".config", "hufu")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userConfigPath := filepath.Join(userDir, "hufu.yaml")
	if err := os.WriteFile(userConfigPath, []byte(`profiles:
  user-only:
    input-file: ~/user.yaml
  shared:
    input-file: ~/old.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	projectDir := t.TempDir()
	t.Chdir(projectDir)
	if err := os.WriteFile("hufu.yaml", []byte(`profiles:
  shared:
    model: project-model
    input-file:
      - ${HOME}/first.yaml
      - ./second.yaml
    var-file:
      - ~/a.env
      - $VARS_DIR/b.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig()
	if got := cfg.ProfileSource("user-only"); got != userConfigPath {
		t.Fatalf("ProfileSource(user-only) = %q, want %q", got, userConfigPath)
	}
	if got := cfg.ProfileSource("shared"); got != "hufu.yaml" {
		t.Fatalf("ProfileSource(shared) = %q, want hufu.yaml", got)
	}
	shared := cfg.Profiles["shared"]
	if shared["model"].IsList() || shared["model"].String() != "project-model" {
		t.Fatalf("shared.model = %#v", shared["model"])
	}
	if !shared["input-file"].IsList() || !slices.Equal(shared["input-file"].Values(), []string{"${HOME}/first.yaml", "./second.yaml"}) {
		t.Fatalf("shared.input-file = %#v", shared["input-file"])
	}
	if !shared["var-file"].IsList() || !slices.Equal(shared["var-file"].Values(), []string{"~/a.env", "$VARS_DIR/b.yaml"}) {
		t.Fatalf("shared.var-file = %#v", shared["var-file"])
	}

	jsonBytes, err := json.Marshal(shared)
	if err != nil {
		t.Fatalf("json.Marshal(shared): %v", err)
	}
	var decodedJSON map[string]any
	if err := json.Unmarshal(jsonBytes, &decodedJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decodedJSON["model"] != "project-model" {
		t.Fatalf("JSON scalar = %#v, want string", decodedJSON["model"])
	}
	listAny, ok := decodedJSON["input-file"].([]any)
	if !ok || len(listAny) != 2 {
		t.Fatalf("JSON list = %#v, want 2-element array", decodedJSON["input-file"])
	}

	yamlBytes, err := yaml.Marshal(shared)
	if err != nil {
		t.Fatalf("yaml.Marshal(shared): %v", err)
	}
	var roundTrip map[string]ProfileValue
	if err := yaml.Unmarshal(yamlBytes, &roundTrip); err != nil {
		t.Fatalf("yaml.Unmarshal round-trip: %v", err)
	}
	if roundTrip["model"].IsList() || roundTrip["model"].String() != "project-model" {
		t.Fatalf("YAML round-trip scalar = %#v", roundTrip["model"])
	}
	if !roundTrip["input-file"].IsList() || !slices.Equal(roundTrip["input-file"].Values(), []string{"${HOME}/first.yaml", "./second.yaml"}) {
		t.Fatalf("YAML round-trip list = %#v", roundTrip["input-file"])
	}
}

// The YAML decoder skips unmarshalers for null scalars and leaves the zero
// ProfileValue, which must still report the single empty string it decodes to.
func TestLoadConfigProfileNullScalarDecodesToEmptyString(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "blank", value: "dry-run:"},
		{name: "null", value: "dry-run: null"},
		{name: "tilde", value: "dry-run: ~"},
		{name: "quoted empty", value: `dry-run: ""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHome(t)
			t.Chdir(t.TempDir())
			if err := os.WriteFile("hufu.yaml", []byte("profiles:\n  p:\n    "+tt.value+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got := LoadConfig().Profiles["p"]["dry-run"]
			if got.IsList() || got.String() != "" || !slices.Equal(got.Values(), []string{""}) {
				t.Fatalf("dry-run = %#v, want one empty value", got)
			}
		})
	}
}

func TestLoadConfigProfileNullListItemsDecodeToEmptyString(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		key     string
		want    []string
		wantErr string
	}{
		{
			name: "inline null item",
			yaml: "profiles:\n  p:\n    input-file: [base.yaml, null]\n",
			key:  "input-file",
			want: []string{"base.yaml", ""},
		},
		{
			name: "block trailing blank dash",
			yaml: "profiles:\n  p:\n    var-file:\n      - base.env\n      -\n",
			key:  "var-file",
			want: []string{"base.env", ""},
		},
		{
			name: "inline tilde null item",
			yaml: "profiles:\n  p:\n    var-file: [base.env, ~]\n",
			key:  "var-file",
			want: []string{"base.env", ""},
		},
		{
			name: "quoted empty item",
			yaml: "profiles:\n  p:\n    input-file: [base.yaml, \"\"]\n",
			key:  "input-file",
			want: []string{"base.yaml", ""},
		},
		{
			name:    "non-scalar list item reports line",
			yaml:    "profiles:\n  p:\n    input-file:\n      - base.yaml\n      - nested: 1\n",
			wantErr: "failed to parse hufu.yaml: line 5: profile flag list item must be a string",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHome(t)
			t.Chdir(t.TempDir())
			if err := os.WriteFile("hufu.yaml", []byte(tt.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			var diagnostics bytes.Buffer
			cfg := LoadConfigWithDiagnostics(&diagnostics)
			if tt.wantErr != "" {
				if got := diagnostics.String(); !strings.Contains(got, tt.wantErr) {
					t.Fatalf("diagnostics = %q, want %q", got, tt.wantErr)
				}
				return
			}
			if diagnostics.Len() != 0 {
				t.Fatalf("unexpected diagnostics: %s", diagnostics.String())
			}
			got := cfg.Profiles["p"][tt.key]
			if !got.IsList() || !slices.Equal(got.Values(), tt.want) {
				t.Fatalf("%s = %#v, want list %q", tt.key, got, tt.want)
			}
		})
	}
}
func TestLoadConfigRejectsNonScalarProfileValuesWithLine(t *testing.T) {
	isolateHome(t)
	t.Chdir(t.TempDir())
	if err := os.WriteFile("hufu.yaml", []byte(`profiles:
  broken:
    model:
      nested: 1
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var diagnostics bytes.Buffer
	LoadConfigWithDiagnostics(&diagnostics)
	if got := diagnostics.String(); !strings.Contains(got, "failed to parse hufu.yaml: line 4: profile flag value must be a string or list of strings") {
		t.Fatalf("diagnostics = %q, want the line of the mapping-valued profile flag", got)
	}
}

func TestLoadConfigDefaultProfileIsProjectLocal(t *testing.T) {
	home := isolateHome(t)
	userDir := filepath.Join(home, ".config", "hufu")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userConfig := "default-profile: global\nprofiles:\n  global:\n    model: user-model\n"
	if err := os.WriteFile(filepath.Join(userDir, "hufu.yaml"), []byte(userConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	t.Chdir(project)

	if cfg := LoadConfig(); cfg.DefaultProfile != "" || cfg.Profiles["global"]["model"].String() != "user-model" {
		t.Fatalf("user config changed project default: %+v", cfg)
	}
	projectConfig := "default-profile: coding\nprofiles:\n  coding:\n    team: dev-team\n"
	if err := os.WriteFile("hufu.yaml", []byte(projectConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if cfg := LoadConfig(); cfg.DefaultProfile != "coding" || cfg.Profiles["coding"]["team"].String() != "dev-team" {
		t.Fatalf("project default profile not loaded: %+v", cfg)
	}
}

func TestLoadConfigPresentationPreferences(t *testing.T) {
	isolateHome(t)
	tmpDir := t.TempDir()
	configContent := "presentation:\n  theme: light\n  display-preset: epaper\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "hufu.yaml"), []byte(configContent), 0o644); err != nil {
		t.Fatal(err)
	}
	originalDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(originalDir) })

	cfg := LoadConfig()
	if cfg.Presentation.Theme != "light" || cfg.Presentation.DisplayPreset != "epaper" {
		t.Fatalf("presentation = %#v", cfg.Presentation)
	}
}

func TestLoadConfigWithProviderURL(t *testing.T) {
	isolateHome(t)
	// Create a temporary directory for testing
	tmpDir := t.TempDir()

	// Create a config file with provider-url
	configContent := `provider-url: http://custom-provider:11434/v1
`
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	// Change to the temp directory
	originalDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer func() {
		_ = os.Chdir(originalDir)
	}()

	cfg := LoadConfig()
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil")
	}

	if cfg.ProviderURL != "http://custom-provider:11434/v1" {
		t.Errorf("LoadConfig() ProviderURL = %q, want %q", cfg.ProviderURL, "http://custom-provider:11434/v1")
	}
}

// TestConfigMergeFromFile tests the mergeFromFile method
func TestConfigMergeFromFile(t *testing.T) {
	tests := []struct {
		name       string
		configYAML string
		wantURL    string
	}{
		{
			name:       "merge valid provider-url",
			configYAML: "provider-url: http://test:11434/v1",
			wantURL:    "http://test:11434/v1",
		},
		{
			name:       "empty config does not change provider-url",
			configYAML: "",
			wantURL:    "http://original:11434/v1",
		},
		{
			name:       "invalid yaml is ignored",
			configYAML: "invalid: yaml: content: [",
			wantURL:    "http://original:11434/v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "hufu.yaml")
			if err := os.WriteFile(configPath, []byte(tt.configYAML), 0644); err != nil {
				t.Fatalf("Failed to write config file: %v", err)
			}

			cfg := &Config{ProviderURL: "http://original:11434/v1"}
			cfg.mergeFromFile(configPath)

			if cfg.ProviderURL != tt.wantURL {
				t.Errorf("mergeFromFile() ProviderURL = %q, want %q", cfg.ProviderURL, tt.wantURL)
			}
		})
	}
}

// TestResolveProviderURL tests the ResolveProviderURL function
func TestResolveProviderURL(t *testing.T) {
	tests := []struct {
		name               string
		cliFlag            string
		teamCfgProviderURL string
		agentProviderURL   string
		configProviderURL  string
		want               string
	}{
		{
			name:               "CLI flag takes precedence",
			cliFlag:            "http://cli:11434/v1",
			teamCfgProviderURL: "http://team:11434/v1",
			agentProviderURL:   "http://agent:11434/v1",
			configProviderURL:  "http://config:11434/v1",
			want:               "http://cli:11434/v1",
		},
		{
			name:               "team config takes precedence over agent",
			cliFlag:            "",
			teamCfgProviderURL: "http://team:11434/v1",
			agentProviderURL:   "http://agent:11434/v1",
			configProviderURL:  "http://config:11434/v1",
			want:               "http://team:11434/v1",
		},
		{
			name:               "agent provider URL takes precedence over config",
			cliFlag:            "",
			teamCfgProviderURL: "",
			agentProviderURL:   "http://agent:11434/v1",
			configProviderURL:  "http://config:11434/v1",
			want:               "http://agent:11434/v1",
		},
		{
			name:               "config file takes precedence over default",
			cliFlag:            "",
			teamCfgProviderURL: "",
			agentProviderURL:   "",
			configProviderURL:  "http://config:11434/v1",
			want:               "http://config:11434/v1",
		},
		{
			name:               "default provider URL when all empty",
			cliFlag:            "",
			teamCfgProviderURL: "",
			agentProviderURL:   "",
			configProviderURL:  "",
			want:               DefaultProviderURL,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateHome(t)

			// Create a temporary directory for testing
			tmpDir := t.TempDir()

			// Create a config file if needed
			if tt.configProviderURL != "" {
				configContent := "provider-url: " + tt.configProviderURL + "\n"
				configPath := filepath.Join(tmpDir, "hufu.yaml")
				if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
					t.Fatalf("Failed to write config file: %v", err)
				}

				// Change to the temp directory
				originalDir, _ := os.Getwd()
				if err := os.Chdir(tmpDir); err != nil {
					t.Fatalf("failed to chdir: %v", err)
				}
				defer func() {
					_ = os.Chdir(originalDir)
				}()
			} else {
				// When no config file is provided, override HOME to prevent
				// the real home config (~/.config/hufu/hufu.yaml) from being read.
				isolateHome(t)
			}

			got := ResolveProviderURL(tt.cliFlag, tt.teamCfgProviderURL, tt.agentProviderURL)
			if got != tt.want {
				t.Errorf("ResolveProviderURL(%q, %q, %q) = %q, want %q",
					tt.cliFlag, tt.teamCfgProviderURL, tt.agentProviderURL, got, tt.want)
			}
		})
	}
}

// TestDefaultProviderURL tests that DefaultProviderURL is correctly defined
func TestDefaultProviderURL(t *testing.T) {
	expected := "http://127.0.0.1:11434/v1"
	if DefaultProviderURL != expected {
		t.Errorf("DefaultProviderURL = %q, want %q", DefaultProviderURL, expected)
	}
}

// TestConfigFields tests that Config has all expected fields
func TestConfigFields(t *testing.T) {
	cfg := &Config{
		ProviderURL: "http://test:11434/v1",
	}

	if cfg.ProviderURL != "http://test:11434/v1" {
		t.Errorf("ProviderURL = %q, want %q", cfg.ProviderURL, "http://test:11434/v1")
	}
}

// TestLoadConfigNonExistentFile tests LoadConfig with non-existent file
func TestLoadConfigNonExistentFile(t *testing.T) {
	isolateHome(t)

	// Change to a directory where no config file exists
	tmpDir := t.TempDir()
	originalDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer func() {
		_ = os.Chdir(originalDir)
	}()

	// Also override HOME to prevent the real home config from being read.
	isolateHome(t)

	cfg := LoadConfig()
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil")
	}

	// Should return default config with empty ProviderURL
	if cfg.ProviderURL != "" {
		t.Errorf("LoadConfig() ProviderURL = %q, want empty string", cfg.ProviderURL)
	}
}

// TestResolveProviderURLWithEmptyStrings tests ResolveProviderURL with all empty strings
func TestResolveProviderURLWithEmptyStrings(t *testing.T) {
	isolateHome(t)

	// Create a temporary directory for testing
	tmpDir := t.TempDir()

	// Change to the temp directory
	originalDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer func() {
		_ = os.Chdir(originalDir)
	}()

	// Override HOME to prevent the real home config from being read.
	isolateHome(t)

	got := ResolveProviderURL("", "", "")
	if got != DefaultProviderURL {
		t.Errorf("ResolveProviderURL(\"\", \"\", \"\") = %q, want %q", got, DefaultProviderURL)
	}
}

// TestResolveProviderURLWithOnlyCLIFlag tests ResolveProviderURL with only CLI flag
func TestResolveProviderURLWithOnlyCLIFlag(t *testing.T) {
	got := ResolveProviderURL("http://cli:11434/v1", "", "")
	if got != "http://cli:11434/v1" {
		t.Errorf("ResolveProviderURL(\"http://cli:11434/v1\", \"\", \"\") = %q, want %q", got, "http://cli:11434/v1")
	}
}

// TestResolveProviderURLWithOnlyTeamConfig tests ResolveProviderURL with only team config
func TestResolveProviderURLWithOnlyTeamConfig(t *testing.T) {
	got := ResolveProviderURL("", "http://team:11434/v1", "")
	if got != "http://team:11434/v1" {
		t.Errorf("ResolveProviderURL(\"\", \"http://team:11434/v1\", \"\") = %q, want %q", got, "http://team:11434/v1")
	}
}

// TestResolveProviderURLWithOnlyAgentConfig tests ResolveProviderURL with only agent config
func TestResolveProviderURLWithOnlyAgentConfig(t *testing.T) {
	got := ResolveProviderURL("", "", "http://agent:11434/v1")
	if got != "http://agent:11434/v1" {
		t.Errorf("ResolveProviderURL(\"\", \"\", \"http://agent:11434/v1\") = %q, want %q", got, "http://agent:11434/v1")
	}
}

// TestConfigMergeFromFileNonExistent tests mergeFromFile with non-existent file
func TestConfigMergeFromFileNonExistent(t *testing.T) {
	cfg := &Config{ProviderURL: "http://original:11434/v1"}
	cfg.mergeFromFile("/nonexistent/path/hufu.yaml")

	// Should not change the ProviderURL
	if cfg.ProviderURL != "http://original:11434/v1" {
		t.Errorf("mergeFromFile() changed ProviderURL to %q, want %q", cfg.ProviderURL, "http://original:11434/v1")
	}
}

// TestConfigMergeFromFileInvalidYAML tests mergeFromFile with invalid YAML
func TestConfigMergeFromFileInvalidYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte("invalid: yaml: content: ["), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	cfg := &Config{ProviderURL: "http://original:11434/v1"}
	cfg.mergeFromFile(configPath)

	// Should not change the ProviderURL
	if cfg.ProviderURL != "http://original:11434/v1" {
		t.Errorf("mergeFromFile() changed ProviderURL to %q, want %q", cfg.ProviderURL, "http://original:11434/v1")
	}
}

// TestConfigMergeFromFileEmptyYAML tests mergeFromFile with empty YAML
func TestConfigMergeFromFileEmptyYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(""), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	cfg := &Config{ProviderURL: "http://original:11434/v1"}
	cfg.mergeFromFile(configPath)

	// Should not change the ProviderURL
	if cfg.ProviderURL != "http://original:11434/v1" {
		t.Errorf("mergeFromFile() changed ProviderURL to %q, want %q", cfg.ProviderURL, "http://original:11434/v1")
	}
}

// TestConfigMergeFromFileWhitespaceYAML tests mergeFromFile with whitespace-only YAML
func TestConfigMergeFromFileWhitespaceYAML(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte("   \n  \n  "), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	cfg := &Config{ProviderURL: "http://original:11434/v1"}
	cfg.mergeFromFile(configPath)

	// Should not change the ProviderURL
	if cfg.ProviderURL != "http://original:11434/v1" {
		t.Errorf("mergeFromFile() changed ProviderURL to %q, want %q", cfg.ProviderURL, "http://original:11434/v1")
	}
}

func TestResolveModelList(t *testing.T) {
	tests := []struct {
		name      string
		cfgList   []ModelEntry
		teamList  []ModelEntry
		wantLen   int
		wantFirst string
	}{
		{
			name:      "team list takes precedence",
			cfgList:   []ModelEntry{{ID: "cfg-model", Details: "config"}},
			teamList:  []ModelEntry{{ID: "team-model", Details: "team"}},
			wantLen:   1,
			wantFirst: "team-model",
		},
		{
			name:      "cfg list used when team list empty",
			cfgList:   []ModelEntry{{ID: "cfg-model", Details: "config"}},
			teamList:  nil,
			wantLen:   1,
			wantFirst: "cfg-model",
		},
		{
			name:      "both empty returns nil",
			cfgList:   nil,
			teamList:  nil,
			wantLen:   0,
			wantFirst: "",
		},
		{
			name:      "empty team list falls back to cfg",
			cfgList:   []ModelEntry{{ID: "a", Details: "A"}, {ID: "b", Details: "B"}},
			teamList:  []ModelEntry{},
			wantLen:   2,
			wantFirst: "a",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{ModelList: tt.cfgList}
			got := cfg.ResolveModelList(tt.teamList)
			if len(got) != tt.wantLen {
				t.Errorf("ResolveModelList() returned %d entries, want %d", len(got), tt.wantLen)
			}
			if tt.wantLen > 0 && got[0].ID != tt.wantFirst {
				t.Errorf("ResolveModelList() first entry ID = %q, want %q", got[0].ID, tt.wantFirst)
			}
		})
	}
}

func TestModelListMergeFromFile(t *testing.T) {
	tmpDir := t.TempDir()
	configContent := `provider-url: http://test:11434/v1
model-list:
  - id: ollama/model-a
    details: Model A details
  - id: ollama/model-b
    details: Model B details
`
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	cfg := &Config{}
	cfg.mergeFromFile(configPath)

	if cfg.ProviderURL != "http://test:11434/v1" {
		t.Errorf("ProviderURL = %q, want %q", cfg.ProviderURL, "http://test:11434/v1")
	}
	if len(cfg.ModelList) != 2 {
		t.Fatalf("ModelList has %d entries, want 2", len(cfg.ModelList))
	}
	if cfg.ModelList[0].ID != "ollama/model-a" {
		t.Errorf("ModelList[0].ID = %q, want %q", cfg.ModelList[0].ID, "ollama/model-a")
	}
	if cfg.ModelList[1].ID != "ollama/model-b" {
		t.Errorf("ModelList[1].ID = %q, want %q", cfg.ModelList[1].ID, "ollama/model-b")
	}
}

func TestResolveModel(t *testing.T) {
	cases := []struct {
		name      string
		cfgModel  string
		teamModel string
		want      string
	}{
		{name: "team model takes precedence", cfgModel: "ollama/global", teamModel: "ollama/team", want: "ollama/team"},
		{name: "falls back to cfg model when team empty", cfgModel: "ollama/global", teamModel: "", want: "ollama/global"},
		{name: "both empty returns empty", cfgModel: "", teamModel: "", want: ""},
		{name: "only team model set", cfgModel: "", teamModel: "ollama/team", want: "ollama/team"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Model: tc.cfgModel}
			got := cfg.ResolveModel(tc.teamModel)
			if got != tc.want {
				t.Errorf("ResolveModel(%q) with cfg.Model=%q = %q, want %q", tc.teamModel, tc.cfgModel, got, tc.want)
			}
		})
	}
}

func TestResolvePlanReviewerModel(t *testing.T) {
	cases := []struct {
		name             string
		cfgPlanReviewer  string
		cfgModel         string
		teamPlanReviewer string
		teamModel        string
		want             string
	}{
		{name: "team plan-reviewer model takes precedence", cfgPlanReviewer: "cfg-reviewer", cfgModel: "cfg-model", teamPlanReviewer: "team-reviewer", teamModel: "team-model", want: "team-reviewer"},
		{name: "falls back to cfg plan-reviewer model", cfgPlanReviewer: "cfg-reviewer", cfgModel: "cfg-model", teamPlanReviewer: "", teamModel: "team-model", want: "cfg-reviewer"},
		{name: "falls back to team model", cfgPlanReviewer: "", cfgModel: "cfg-model", teamPlanReviewer: "", teamModel: "team-model", want: "team-model"},
		{name: "falls back to cfg model", cfgPlanReviewer: "", cfgModel: "cfg-model", teamPlanReviewer: "", teamModel: "", want: "cfg-model"},
		{name: "all empty returns empty", cfgPlanReviewer: "", cfgModel: "", teamPlanReviewer: "", teamModel: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{PlanReviewerModel: tc.cfgPlanReviewer, Model: tc.cfgModel}
			got := cfg.ResolvePlanReviewerModel(tc.teamPlanReviewer, tc.teamModel)
			if got != tc.want {
				t.Errorf("ResolvePlanReviewerModel(%q, %q) with cfg.PlanReviewerModel=%q cfg.Model=%q = %q, want %q", tc.teamPlanReviewer, tc.teamModel, tc.cfgPlanReviewer, tc.cfgModel, got, tc.want)
			}
		})
	}
}

func TestModelMergeFromFile(t *testing.T) {
	tmpDir := t.TempDir()
	content := "model: ollama/qwen3:8b\n"
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	cfg := &Config{}
	cfg.mergeFromFile(configPath)
	if cfg.Model != "ollama/qwen3:8b" {
		t.Errorf("Model = %q, want %q", cfg.Model, "ollama/qwen3:8b")
	}
}

func TestGetVarsEmpty(t *testing.T) {
	cfg := &Config{}
	vars := cfg.GetVars()
	if vars != nil {
		t.Errorf("GetVars() = %v, want nil for empty config", vars)
	}
}

func TestGetVarsFlat(t *testing.T) {
	tmpDir := t.TempDir()
	content := `provider-url: http://test:11434/v1
vars:
  model: qwen3:8b
  temperature: "0.7"
  debug: true
`
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	cfg := &Config{}
	cfg.mergeFromFile(configPath)
	vars := cfg.GetVars()
	if vars == nil {
		t.Fatal("GetVars() returned nil")
	}
	if vars["model"] != "qwen3:8b" {
		t.Errorf("vars[model] = %q, want %q", vars["model"], "qwen3:8b")
	}
	if vars["temperature"] != "0.7" {
		t.Errorf("vars[temperature] = %q, want %q", vars["temperature"], "0.7")
	}
	if vars["debug"] != "true" {
		t.Errorf("vars[debug] = %q, want %q", vars["debug"], "true")
	}
}

func TestGetVarsNested(t *testing.T) {
	tmpDir := t.TempDir()
	content := `vars:
  project:
    name: myapp
    env: staging
`
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	cfg := &Config{}
	cfg.mergeFromFile(configPath)
	vars := cfg.GetVars()
	if vars == nil {
		t.Fatal("GetVars() returned nil")
	}
	if vars["project.name"] != "myapp" {
		t.Errorf("vars[project.name] = %q, want %q", vars["project.name"], "myapp")
	}
	if vars["project.env"] != "staging" {
		t.Errorf("vars[project.env] = %q, want %q", vars["project.env"], "staging")
	}
}

func TestMergeFromFileVarsMerge(t *testing.T) {
	tmpDir := t.TempDir()
	baseContent := `vars:
  model: qwen3:8b
  region: us-east
`
	overrideContent := `vars:
  model: deepseek:14b
  timeout: "300"
`
	basePath := filepath.Join(tmpDir, "base.yaml")
	overridePath := filepath.Join(tmpDir, "override.yaml")
	if err := os.WriteFile(basePath, []byte(baseContent), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, []byte(overrideContent), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{}
	cfg.mergeFromFile(basePath)
	cfg.mergeFromFile(overridePath)
	vars := cfg.GetVars()
	if vars["model"] != "deepseek:14b" {
		t.Errorf("vars[model] = %q, want %q (overridden)", vars["model"], "deepseek:14b")
	}
	if vars["region"] != "us-east" {
		t.Errorf("vars[region] = %q, want %q (preserved)", vars["region"], "us-east")
	}
	if vars["timeout"] != "300" {
		t.Errorf("vars[timeout] = %q, want %q", vars["timeout"], "300")
	}
}

func TestResolveStallThreshold(t *testing.T) {
	tests := []struct {
		name      string
		cfgStall  string
		teamStall string
		want      time.Duration
	}{
		{
			name:      "team config takes precedence",
			cfgStall:  "30m",
			teamStall: "15m",
			want:      15 * time.Minute,
		},
		{
			name:      "falls back to config file duration string",
			cfgStall:  "30m",
			teamStall: "",
			want:      30 * time.Minute,
		},
		{
			name:      "supports seconds as integer string",
			cfgStall:  "1800",
			teamStall: "",
			want:      30 * time.Minute,
		},
		{
			name:      "both empty returns 0",
			cfgStall:  "",
			teamStall: "",
			want:      0,
		},
		{
			name:      "invalid format returns 0",
			cfgStall:  "not-a-duration",
			teamStall: "",
			want:      0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{StallThreshold: tt.cfgStall}
			got := cfg.ResolveStallThreshold(tt.teamStall)
			if got != tt.want {
				t.Errorf("ResolveStallThreshold(%q) with cfg.StallThreshold=%q = %v, want %v",
					tt.teamStall, tt.cfgStall, got, tt.want)
			}
		})
	}
}

func TestStallThresholdMergeFromFile(t *testing.T) {
	tmpDir := t.TempDir()
	configContent := `provider-url: http://test:11434/v1
stall-threshold: 30m
`
	configPath := filepath.Join(tmpDir, "hufu.yaml")
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		t.Fatalf("Failed to write config file: %v", err)
	}

	cfg := &Config{}
	cfg.mergeFromFile(configPath)

	if cfg.StallThreshold != "30m" {
		t.Errorf("StallThreshold = %q, want %q", cfg.StallThreshold, "30m")
	}
}

func TestGracefulWrapUpTimeoutMergeFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hufu.yaml")
	if err := os.WriteFile(path, []byte("graceful-wrap-up-timeout: 45m\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{}
	cfg.mergeFromFile(path)
	if cfg.GracefulWrapUpTimeout != "45m" {
		t.Fatalf("GracefulWrapUpTimeout = %q, want %q", cfg.GracefulWrapUpTimeout, "45m")
	}
}

func TestResolveProviderAPIKeyReadsConfigFiles(t *testing.T) {
	tests := []struct {
		name        string
		homeYAML    string
		projectYAML string
		cliFlag     string
		teamKey     string
		envKey      string
		want        string
	}{
		{name: "home config", homeYAML: "provider-api-key: sk-home\n", envKey: "sk-env", want: "sk-home"},
		{name: "project config overrides home", homeYAML: "provider-api-key: sk-home\n", projectYAML: "provider-api-key: sk-project\n", want: "sk-project"},
		{name: "env when no file sets a key", projectYAML: "provider-url: http://test:11434/v1\n", envKey: "sk-env", want: "sk-env"},
		{name: "team config wins over files", projectYAML: "provider-api-key: sk-project\n", teamKey: "sk-team", want: "sk-team"},
		{name: "CLI flag wins over everything", projectYAML: "provider-api-key: sk-project\n", cliFlag: "sk-cli", teamKey: "sk-team", want: "sk-cli"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := isolateHome(t)
			if tt.homeYAML != "" {
				homeConfig := filepath.Join(home, ".config", "hufu", "hufu.yaml")
				if err := os.MkdirAll(filepath.Dir(homeConfig), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(homeConfig, []byte(tt.homeYAML), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			project := t.TempDir()
			if tt.projectYAML != "" {
				if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte(tt.projectYAML), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(project)
			t.Setenv("HUFU_PROVIDER_API_KEY", tt.envKey)
			if got := ResolveProviderAPIKey(tt.cliFlag, tt.teamKey); got != tt.want {
				t.Fatalf("ResolveProviderAPIKey = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestControlDecisionsMergeFieldByField(t *testing.T) {
	home := isolateHome(t)
	homeConfig := filepath.Join(home, ".config", "hufu", "hufu.yaml")
	if err := os.MkdirAll(filepath.Dir(homeConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeConfig, []byte("control-decisions:\n  endpoint: http://gpu:11434/v1/systemone\n  model: nimble\n  mode: active\n  points:\n    guard-reviewer: {mode: off}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte("control-decisions:\n  points:\n    path-reviewer: {mode: active, min-confidence: 0.95}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	cfg := LoadConfig()
	got := cfg.ControlDecisions
	if got.HasTransport() || cfg.DecisionRuntime.SystemOne.Endpoint != "http://gpu:11434/v1/systemone" || cfg.DecisionRuntime.SystemOne.Model != "nimble" || got.Mode != "active" {
		t.Fatalf("control-decisions = %#v", got)
	}
	if got.Points["guard-reviewer"].Mode != "off" || got.Points["path-reviewer"].Mode != "active" || *got.Points["path-reviewer"].MinConfidence != 0.95 {
		t.Fatalf("points = %#v", got.Points)
	}
}

func TestSemanticRetrievalMergeFieldByField(t *testing.T) {
	home := isolateHome(t)
	homeConfig := filepath.Join(home, ".config", "hufu", "hufu.yaml")
	if err := os.MkdirAll(filepath.Dir(homeConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeConfig, []byte("semantic-retrieval:\n  endpoint: http://192.168.11.117:11434\n  allow-remote-endpoint: true\n  query-timeout: 2s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte("semantic-retrieval:\n  mode: shadow\n  query-max-tokens: 256\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	settings, err := LoadConfig().SemanticRetrieval.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if settings.Mode != "shadow" || settings.Endpoint != "http://192.168.11.117:11434" || !settings.AllowRemoteEndpoint ||
		settings.QueryTimeout != 2*time.Second || settings.QueryMaxTokens != 256 || settings.Model != "embeddinggemma:latest" {
		t.Fatalf("semantic-retrieval = %#v", settings)
	}
}

func TestConfigMergesTimeoutCategoriesFieldByField(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home.yaml")
	project := filepath.Join(dir, "project.yaml")
	if err := os.WriteFile(home, []byte("timeouts:\n  decision: 45s\n  review: 2m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, []byte("timeouts:\n  review: 5m\n  provider: 20s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	cfg.mergeFromFile(home)
	cfg.mergeFromFile(project)
	want := llmtimeout.Settings{Decision: 45 * time.Second, Review: 5 * time.Minute, Provider: 20 * time.Second}
	if cfg.Timeouts != want {
		t.Fatalf("timeouts = %+v, want %+v", cfg.Timeouts, want)
	}
}

func TestDecisionRuntimeMergesFieldsAndSources(t *testing.T) {
	home := isolateHome(t)
	homeConfig := filepath.Join(home, ".config", "hufu", "hufu.yaml")
	if err := os.MkdirAll(filepath.Dir(homeConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeConfig, []byte("decision-runtime:\n  backend: systemone\n  systemone:\n    model: global-model\n    endpoint: http://localhost:11434/v1/systemone\n    timeout: 60s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "hufu.yaml"), []byte("decision-runtime:\n  systemone:\n    model: project-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	got := LoadConfig().DecisionRuntime
	if got.Backend != "systemone" || got.SystemOne.Model != "project-model" || got.SystemOne.Timeout != time.Minute || got.Sources["systemone.model"] != "hufu.yaml" || got.Sources["systemone.endpoint"] != homeConfig {
		t.Fatalf("decision-runtime = %#v", got)
	}
}
