package team

import (
	"github.com/kjelly/hufu/internal/decisionrt/control"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
)

// ResolveDecisionRuntime shares one resolver across startup, execution and recovery.
// Direct API sessions receive the same alias validation as file-loaded sessions.
func (s *TeamSession) ResolveDecisionRuntime() (settings.Config, error) {
	if s == nil {
		return settings.Config{}, nil
	}
	global, err := control.NormalizeTransport(s.GlobalDecisionRuntime, s.GlobalControlDecisions, "global")
	if err != nil {
		return settings.Config{}, err
	}
	local, err := control.NormalizeTransport(s.Config.DecisionRuntime, s.Config.ControlDecisions, "team")
	if err != nil {
		return settings.Config{}, err
	}
	return settings.Merge(global, local), nil
}

// EffectiveControlDecisions merges global and team control-decisions policies
// while preserving per-point transport overrides and provenance.
func (s *TeamSession) EffectiveControlDecisions() control.Config {
	if s == nil {
		return control.Config{}
	}
	return control.Merge(
		s.GlobalControlDecisions.WithDefaultSource("global"),
		s.Config.ControlDecisions.WithDefaultSource("team"),
	).PolicyOnly()
}

func (s *TeamSession) decisionRuntimeFingerprint() (string, error) {
	shared, err := s.ResolveDecisionRuntime()
	if err != nil {
		return "", err
	}
	return shared.Fingerprint("sidecar")
}

// DecisionSidecarModels returns configured sidecar model targets declared by
// per-point control overrides or decision-primitives entries.
func (s *TeamSession) DecisionSidecarModels() []string {
	if s == nil {
		return nil
	}
	shared, err := s.ResolveDecisionRuntime()
	if err != nil {
		return nil
	}
	var models []string
	defaultBackend, _, _ := shared.EffectiveBackend(control.BackendSidecar)
	for _, entry := range s.Config.DecisionPrimitives {
		if entry.Model == "" {
			continue
		}
		backend := entry.Backend
		if backend == "" {
			backend = defaultBackend
		}
		if backend == control.BackendSidecar {
			models = append(models, entry.Model)
		}
	}
	mergedControl := s.EffectiveControlDecisions()
	for _, point := range control.Points() {
		pointCfg := mergedControl.Points[point]
		if pointCfg.Model == "" {
			continue
		}
		if transport, err := mergedControl.ResolvePointTransport(point, shared); err == nil && transport.Backend == control.BackendSidecar {
			models = append(models, pointCfg.Model)
		}
	}
	return models
}
