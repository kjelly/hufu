package settings

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

func TestTransportResolution(t *testing.T) {
	global := Config{Backend: "systemone", SystemOne: SystemOne{Model: "global", Endpoint: "http://localhost:11434/v1/systemone", Timeout: time.Minute, APIKeyEnv: "DECISION_KEY"}}.WithSource("global")
	project := Config{SystemOne: SystemOne{Model: "project"}}.WithSource("project")
	team := Config{SystemOne: SystemOne{Timeout: 30 * time.Second}}.WithSource("team")
	merged := Merge(Merge(global, project), team)
	got, err := Resolve(merged, Transport{}, "sidecar")
	if err != nil {
		t.Fatal(err)
	}
	if got.Backend != "systemone" || got.Model != "project" || got.Timeout != 30*time.Second || got.APIKeyEnv != "DECISION_KEY" || got.Sources["model"] != "project" || got.Sources["timeout"] != "team" {
		t.Fatalf("resolution = %#v", got)
	}
	got, err = Resolve(merged, Transport{Model: "entry", Timeout: 5 * time.Second}, "sidecar")
	if err != nil || got.Model != "entry" || got.Timeout != 5*time.Second {
		t.Fatalf("entry override = %#v, %v", got, err)
	}
	got, err = Resolve(merged, Transport{Backend: "sidecar"}, "sidecar")
	if err != nil || got.Model != "" || got.Endpoint != "" || got.APIKeyEnv != "" || got.Timeout == 30*time.Second {
		t.Fatalf("backend leaked: %#v, %v", got, err)
	}
	got.Sources["model"] = "changed"
	if merged.Sources["systemone.model"] != "project" {
		t.Fatal("mutated configuration")
	}
}

func TestTransportMissingModelAndLegacyDefault(t *testing.T) {
	if _, err := Resolve(Config{Backend: "systemone"}, Transport{}, "sidecar"); err == nil {
		t.Fatal("missing model accepted")
	}
	got, err := Resolve(Config{}, Transport{}, "sidecar")
	if err != nil || got.Backend != "sidecar" {
		t.Fatalf("default = %#v, %v", got, err)
	}
	for _, cfg := range []Config{{Backend: "openai"}, {SystemOne: SystemOne{Timeout: -1}}, {SystemOne: SystemOne{APIKeyEnv: "bad-key"}}, {SystemOne: SystemOne{Endpoint: "http://secret:password@localhost/systemone"}}} {
		if cfg.Validate() == nil {
			t.Fatalf("accepted invalid configuration %#v", cfg)
		}
	}
}

func TestSidecarTimeoutIsBackendScoped(t *testing.T) {
	global := Config{Backend: "sidecar", Sidecar: Sidecar{Timeout: time.Minute}, SystemOne: SystemOne{Model: "inactive", APIKeyEnv: "UNUSED_DECISION_KEY", Timeout: 30 * time.Second}}.WithSource("global")
	local := Config{Sidecar: Sidecar{Timeout: time.Second}}.WithSource("team")
	merged := Merge(global, local)
	got, err := Resolve(merged, Transport{}, "sidecar")
	if err != nil || got.Timeout != time.Second || got.Sources["timeout"] != "team" || got.APIKeyEnv != "" || got.Model != "" {
		t.Fatalf("transport=%+v err=%v", got, err)
	}
	before, err := merged.Fingerprint("sidecar")
	if err != nil {
		t.Fatal(err)
	}
	merged.SystemOne.Model = "another-inactive-model"
	after, err := merged.Fingerprint("sidecar")
	if err != nil || before != after {
		t.Fatalf("inactive model changed fingerprint: %v", err)
	}
	merged.Sidecar.Timeout = 2 * time.Second
	after, err = merged.Fingerprint("sidecar")
	if err != nil || before == after {
		t.Fatalf("active timeout did not change fingerprint: %v", err)
	}
	merged.Sidecar.Timeout = -time.Second
	if merged.Validate() == nil {
		t.Fatal("negative sidecar timeout accepted")
	}
}

func TestTransportProvenanceSurvivesRedaction(t *testing.T) {
	cfg := Config{Backend: "systemone", SystemOne: SystemOne{Model: "fixture-model", APIKeyEnv: "DECISION_TEST_KEY"}}.WithSource("global")
	transport, err := Resolve(cfg, Transport{}, "sidecar")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(transport)
	if err != nil {
		t.Fatal(err)
	}
	redacted, err := utils.RedactJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var persisted Transport
	if err := json.Unmarshal(redacted, &persisted); err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(persisted)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoded, canonical) {
		t.Fatal("transport provenance changed during journal redaction")
	}
}

func TestEffectiveBackendImplicitSubblocksAndExplicitSources(t *testing.T) {
	tests := []struct {
		name        string
		cfg         Config
		explicit    Transport
		wantBackend string
		wantModel   string
		wantSource  string
		wantErr     bool
	}{
		{
			name:        "implicit systemone model without backend",
			cfg:         Config{SystemOne: SystemOne{Model: "clef"}}.WithSource("project"),
			wantBackend: "systemone",
			wantModel:   "clef",
			wantSource:  "project",
		},
		{
			name:    "implicit systemone timeout without model fails closed",
			cfg:     Config{SystemOne: SystemOne{Timeout: 20 * time.Second}}.WithSource("project"),
			wantErr: true,
		},
		{
			name:        "implicit sidecar timeout without backend",
			cfg:         Config{Sidecar: Sidecar{Timeout: 10 * time.Second}}.WithSource("team"),
			wantBackend: "sidecar",
			wantSource:  "team",
		},
		{
			name:    "both systemone and sidecar without backend fails closed",
			cfg:     Config{SystemOne: SystemOne{Model: "clef"}, Sidecar: Sidecar{Timeout: 10 * time.Second}},
			wantErr: true,
		},
		{
			name: "explicit transport preserves custom source labels",
			cfg:  Config{Backend: "systemone", SystemOne: SystemOne{Model: "shared"}}.WithSource("global"),
			explicit: Transport{
				Backend: "sidecar",
				Model:   "point-sidecar",
				Timeout: 7 * time.Second,
				Sources: map[string]string{
					"backend": "team:control-decisions.points.agent-matcher.backend",
					"model":   "team:control-decisions.points.agent-matcher.model",
					"timeout": "team:control-decisions.points.agent-matcher.timeout",
				},
			},
			wantBackend: "sidecar",
			wantModel:   "point-sidecar",
			wantSource:  "team:control-decisions.points.agent-matcher.backend",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(tc.cfg, tc.explicit, "sidecar")
			if (err != nil) != tc.wantErr {
				t.Fatalf("got=%+v err=%v wantErr=%v", got, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if got.Backend != tc.wantBackend || got.Model != tc.wantModel || got.Sources["backend"] != tc.wantSource {
				t.Fatalf("got=%+v want backend=%q model=%q source=%q", got, tc.wantBackend, tc.wantModel, tc.wantSource)
			}
		})
	}
}
