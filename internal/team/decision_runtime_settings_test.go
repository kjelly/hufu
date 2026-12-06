package team

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
)

func TestDecisionRuntimeMergesTeamOverGlobalAliases(t *testing.T) {
	t.Parallel()
	session := &TeamSession{
		GlobalControlDecisions: control.Config{Model: "global", Endpoint: "http://127.0.0.1:11434/v1/systemone", Timeout: time.Minute},
		Config:                 agent.TeamConfig{DecisionRuntime: settings.Config{SystemOne: settings.SystemOne{Model: "team"}}.WithSource("team")},
	}
	got, err := session.ResolveDecisionRuntime()
	if err != nil || got.Backend != "systemone" || got.SystemOne.Model != "team" || got.SystemOne.Timeout != time.Minute || got.Sources["systemone.model"] != "team" || !strings.Contains(got.Sources["systemone.endpoint"], "global:control-decisions") {
		t.Fatalf("shared=%+v err=%v", got, err)
	}
	session.Config.ControlDecisions.Model = "conflicting-team"
	if _, err := session.ResolveDecisionRuntime(); err == nil {
		t.Fatal("same-layer team conflict accepted")
	}
}

func TestDecisionRuntimeLegacyPolicyResume(t *testing.T) {
	t.Parallel()
	for _, changed := range []bool{false, true} {
		name := "unchanged"
		if changed {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			session := loadControlDecisionTeam(t, "control-decisions:\n  model: legacy-frozen\n  endpoint: http://127.0.0.1:1\n", control.Config{})
			first, err := newControlDecisionCoordinator(t, session)
			if err != nil {
				t.Fatal(err)
			}
			first.initEventStore()
			if err := first.checkRunAdmission(); err != nil {
				t.Fatal(err)
			}
			original := first.ExecutionPolicySnapshot()
			if original == nil || original.DecisionRuntimeHash == "" {
				t.Fatal("legacy shared transport not pinned")
			}
			if err := first.eventStore.Close(); err != nil {
				t.Fatal(err)
			}
			first.eventStore = nil
			checkpoint := LoadSession(session.Workspace)
			if checkpoint == nil || checkpoint.ExecutionPolicySnapshot == nil {
				t.Fatal("snapshot not persisted")
			}
			resumedSession := cloneSession(session, session.Workspace)
			if changed {
				resumedSession.Config.DecisionRuntime.SystemOne.Model = "changed-model"
			}
			second, err := newControlDecisionCoordinator(t, resumedSession)
			if err != nil {
				t.Fatal(err)
			}
			second.SetSessionData(checkpoint)
			second.initEventStore()
			err = second.checkRunAdmission()
			if changed {
				if err == nil || !strings.Contains(err.Error(), "drift") {
					t.Fatalf("changed resume accepted: %v", err)
				}
			} else if err != nil {
				t.Fatalf("identical resume rejected: %v", err)
			}
			historical, err := second.canonicalExecutionPolicySnapshot()
			if err != nil || historical == nil || historical.ConfigurationHash != original.ConfigurationHash {
				t.Fatalf("historical snapshot changed: %v", err)
			}
		})
	}
}

func TestDecisionRuntimePerPointPolicyResumeAndDryRunParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*TeamSession)
		drift  bool
	}{
		{name: "identical"},
		{name: "point threshold changed", mutate: func(s *TeamSession) {
			p := s.Config.ControlDecisions.Points[control.GuardReviewer]
			p.MinConfidence = new(0.85)
			s.Config.ControlDecisions.Points[control.GuardReviewer] = p
		}, drift: true},
		{name: "point model changed", mutate: func(s *TeamSession) {
			p := s.Config.ControlDecisions.Points[control.GuardReviewer]
			p.Model = "other-guard"
			s.Config.ControlDecisions.Points[control.GuardReviewer] = p
		}, drift: true},
		{name: "point backend changed", mutate: func(s *TeamSession) {
			p := s.Config.ControlDecisions.Points[control.GuardReviewer]
			p.Backend = control.BackendSidecar
			p.Model = "sidecar-guard"
			p.Endpoint = ""
			p.MinConfidence = nil
			s.Config.ControlDecisions.Points[control.GuardReviewer] = p
		}, drift: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := loadControlDecisionTeam(t, "decision-runtime:\n  backend: systemone\n  systemone:\n    model: shared-clef\n    endpoint: http://127.0.0.1:1\ncontrol-decisions:\n  points:\n    guard-reviewer:\n      model: point-clef\n      min-confidence: 0.99\n    agent-matcher:\n      backend: sidecar\n      model: ollama/point-sidecar\n", control.Config{})
			dryCoord, err := NewDryRunCoordinator(DryRunCoordinatorParams{Session: cloneSession(session, session.Workspace)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dryCoord.Close() })

			first, err := newControlDecisionCoordinator(t, session)
			if err != nil {
				t.Fatal(err)
			}
			first.initEventStore()
			if err := first.checkRunAdmission(); err != nil {
				t.Fatal(err)
			}
			original := first.ExecutionPolicySnapshot()
			if original == nil || original.ControlDecisionHash == "" || dryCoord.ExecutionPolicySnapshot().ControlDecisionHash != original.ControlDecisionHash {
				t.Fatalf("dry-run hash %q != runtime hash %v", dryCoord.ExecutionPolicySnapshot().ControlDecisionHash, original)
			}
			if !slices.ContainsFunc(original.ModelRoutes, func(r ExecutionModelRouteSnapshot) bool { return r.Model == "ollama/point-sidecar" }) {
				t.Fatalf("execution policy ModelRoutes missing per-point sidecar model: %+v", original.ModelRoutes)
			}
			if err := first.eventStore.Close(); err != nil {
				t.Fatal(err)
			}
			first.eventStore = nil
			checkpoint := LoadSession(session.Workspace)
			resumed := cloneSession(session, session.Workspace)
			if tc.mutate != nil {
				tc.mutate(resumed)
			}
			second, err := newControlDecisionCoordinator(t, resumed)
			if err != nil {
				t.Fatal(err)
			}
			second.SetSessionData(checkpoint)
			second.initEventStore()
			err = second.checkRunAdmission()
			if tc.drift {
				if err == nil || !strings.Contains(err.Error(), "drift") {
					t.Fatalf("drifted per-point policy accepted: %v", err)
				}
			} else if err != nil {
				t.Fatalf("identical per-point policy rejected: %v", err)
			}
		})
	}

	// Guard sidecar model must match across startup, dry-run, and prepareRecoveryValidation.
	guardSession := loadControlDecisionTeam(t, "sidecar-model: sidecar-m\nguard-model: guard-m\ncontrol-decisions:\n  points:\n    guard-reviewer:\n      mode: active\n      backend: sidecar\n", control.Config{})
	startupCoord, err := NewCoordinator(guardSession, "", "", nil, nil, RoleModels{Sidecar: "sidecar-m", Guard: "guard-m"}, 0, false, false, false, nil, nil, nil, false, "", false, false, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := startupCoord.Close(); closeErr != nil {
			t.Errorf("close guard startup coordinator: %v", closeErr)
		}
	})
	dryGuardCoord, err := NewDryRunCoordinator(DryRunCoordinatorParams{
		Session:    cloneSession(guardSession, guardSession.Workspace),
		RoleModels: RoleModels{Sidecar: "sidecar-m", Guard: "guard-m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dryGuardCoord.Close() })
	recoveryCoord, err := NewDryRunCoordinator(DryRunCoordinatorParams{
		Session:    cloneSession(guardSession, guardSession.Workspace),
		RoleModels: RoleModels{Sidecar: "sidecar-m", Guard: "guard-m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recoveryCoord.Close() })
	if err := recoveryCoord.prepareRecoveryValidation(nil); err != nil {
		t.Fatalf("prepareRecoveryValidation: %v", err)
	}
	wantHash := startupCoord.ExecutionPolicySnapshot().ControlDecisionHash
	if wantHash == "" || dryGuardCoord.ExecutionPolicySnapshot().ControlDecisionHash != wantHash || recoveryCoord.ExecutionPolicySnapshot().ControlDecisionHash != wantHash {
		t.Fatalf("guard sidecar hash mismatch: startup=%q dry=%q recovery=%q",
			wantHash,
			dryGuardCoord.ExecutionPolicySnapshot().ControlDecisionHash,
			recoveryCoord.ExecutionPolicySnapshot().ControlDecisionHash)
	}
}
