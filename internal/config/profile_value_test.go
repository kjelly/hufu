package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestProfileValueUnmarshalScalarAndList(t *testing.T) {
	tests := []struct {
		name       string
		yamlInput  string
		wantIsList bool
		wantScalar string
		wantValues []string
	}{
		{
			name:       "scalar string",
			yamlInput:  "val: ~/base.yaml\n",
			wantScalar: "~/base.yaml",
			wantValues: []string{"~/base.yaml"},
		},
		{
			name:       "scalar integer",
			yamlInput:  "val: 600\n",
			wantScalar: "600",
			wantValues: []string{"600"},
		},
		{
			name:       "scalar boolean",
			yamlInput:  "val: true\n",
			wantScalar: "true",
			wantValues: []string{"true"},
		},
		{
			name:       "scalar null",
			yamlInput:  "val: null\n",
			wantScalar: "",
			wantValues: []string{""},
		},
		{
			name:       "scalar tilde null",
			yamlInput:  "val: ~\n",
			wantScalar: "",
			wantValues: []string{""},
		},
		{
			name:       "scalar blank",
			yamlInput:  "val:\n",
			wantScalar: "",
			wantValues: []string{""},
		},
		{
			name:       "scalar quoted empty",
			yamlInput:  "val: \"\"\n",
			wantScalar: "",
			wantValues: []string{""},
		},
		{
			name:       "flow list preserves order spaces and commas",
			yamlInput:  `val: ["~/base.yaml", "${CFG_DIR}/extra inputs,v2.yaml"]` + "\n",
			wantIsList: true,
			wantValues: []string{"~/base.yaml", "${CFG_DIR}/extra inputs,v2.yaml"},
		},
		{
			name:       "list preserves trailing null at index 2",
			yamlInput:  "val: [base.yaml, null]\n",
			wantIsList: true,
			wantValues: []string{"base.yaml", ""},
		},
		{
			name:       "list preserves leading tilde null",
			yamlInput:  "val: [~, override.yaml]\n",
			wantIsList: true,
			wantValues: []string{"", "override.yaml"},
		},
		{
			name: "block list preserves blank dash at exact position",
			yamlInput: `val:
  - base.yaml
  -
  - override.yaml
`,
			wantIsList: true,
			wantValues: []string{"base.yaml", "", "override.yaml"},
		},
		{
			name:       "list preserves quoted empty and whitespace-only entries",
			yamlInput:  "val: [\"\", \"   \"]\n",
			wantIsList: true,
			wantValues: []string{"", "   "},
		},
		{
			name:       "empty list stays empty list",
			yamlInput:  "val: []\n",
			wantIsList: true,
			wantValues: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc struct {
				Val ProfileValue `yaml:"val"`
			}
			if err := yaml.Unmarshal([]byte(tt.yamlInput), &doc); err != nil {
				t.Fatalf("yaml.Unmarshal(%q): %v", tt.yamlInput, err)
			}
			if doc.Val.IsList() != tt.wantIsList {
				t.Fatalf("IsList() = %v, want %v", doc.Val.IsList(), tt.wantIsList)
			}
			if doc.Val.Scalar() != tt.wantScalar {
				t.Fatalf("Scalar() = %q, want %q", doc.Val.Scalar(), tt.wantScalar)
			}
			if !slices.Equal(doc.Val.Values(), tt.wantValues) {
				t.Fatalf("Values() = %q, want %q", doc.Val.Values(), tt.wantValues)
			}
		})
	}
}

func TestProfileValueUnmarshalRejectsNonScalar(t *testing.T) {
	tests := []struct {
		name      string
		yamlInput string
		wantMsg   string
	}{
		{
			name:      "mapping value reports line",
			yamlInput: "profiles:\n  p:\n    model:\n      nested: true\n",
			wantMsg:   "line 4",
		},
		{
			name:      "nested sequence element reports line and item",
			yamlInput: "profiles:\n  p:\n    input-file:\n      - base.yaml\n      - [nested]\n",
			wantMsg:   "line 5: profile flag list item 2 must be a scalar string",
		},
		{
			name:      "mapping element inside list reports line and item",
			yamlInput: "profiles:\n  p:\n    var-file:\n      - base.env\n      - key: val\n",
			wantMsg:   "line 5: profile flag list item 2 must be a scalar string",
		},
		{
			name:      "alias to mapping rejected with anchor line",
			yamlInput: "base: &b\n  k: v\nprofiles:\n  p:\n    input-file: *b\n",
			wantMsg:   "line 1: profile flag value must be a scalar string or list of strings",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			err := yaml.Unmarshal([]byte(tt.yamlInput), &cfg)
			if err == nil {
				t.Fatalf("expected unmarshal error for %s, got nil", tt.name)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantMsg)
			}
		})
	}
}

func TestProfileValueMarshalYAMLAndJSONPreservesTypes(t *testing.T) {
	profile := map[string]ProfileValue{
		"model":      ProfileScalar("qwen3"),
		"input-file": ProfileList("a.yaml", "b.yaml"),
		"empty-list": ProfileList(),
	}

	yamlBytes, err := yaml.Marshal(profile)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	var roundTrip map[string]ProfileValue
	if err := yaml.Unmarshal(yamlBytes, &roundTrip); err != nil {
		t.Fatalf("yaml.Unmarshal roundTrip: %v", err)
	}
	if roundTrip["model"].IsList() || roundTrip["model"].Scalar() != "qwen3" {
		t.Fatalf("roundTrip model = %#v", roundTrip["model"])
	}
	if !roundTrip["input-file"].IsList() || !slices.Equal(roundTrip["input-file"].Values(), []string{"a.yaml", "b.yaml"}) {
		t.Fatalf("roundTrip input-file = %#v", roundTrip["input-file"])
	}
	if !roundTrip["empty-list"].IsList() || len(roundTrip["empty-list"].Values()) != 0 {
		t.Fatalf("roundTrip empty-list = %#v", roundTrip["empty-list"])
	}

	jsonBytes, err := json.Marshal(profile)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["model"] != "qwen3" {
		t.Fatalf("json model = %#v, want string", decoded["model"])
	}
	arr, ok := decoded["input-file"].([]any)
	if !ok || len(arr) != 2 || arr[0] != "a.yaml" || arr[1] != "b.yaml" {
		t.Fatalf("json input-file = %#v", decoded["input-file"])
	}
	emptyArr, ok := decoded["empty-list"].([]any)
	if !ok || len(emptyArr) != 0 {
		t.Fatalf("json empty-list = %#v, want []", decoded["empty-list"])
	}
}
