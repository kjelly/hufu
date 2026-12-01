package control

import (
	"fmt"
	"maps"

	"github.com/kjelly/hufu/internal/decisionrt/settings"
)

func resolveTransport(config Config, defaults settings.Config) (settings.Transport, error) {
	explicit := settings.Transport{Backend: config.Backend, Model: config.Model, Endpoint: config.Endpoint, APIKeyEnv: config.APIKeyEnv, Timeout: config.Timeout}
	// Legacy sidecar control settings never used System One fields. Keep them
	// inert even when an older configuration contains both sets of values.
	backend := explicit.Backend
	if backend == "" {
		var err error
		backend, _, err = defaults.EffectiveBackend("systemone")
		if err != nil {
			return settings.Transport{}, err
		}
	}
	if backend == "sidecar" {
		explicit.Model, explicit.Endpoint, explicit.APIKeyEnv = "", "", ""
	}
	return settings.Resolve(defaults, explicit, "systemone")
}

// ResolvePointTransport resolves the effective transport for point under
// defaults, applying explicit per-point overrides before shared defaults and
// preserving active control-point systemone fallback semantics.
func (c Config) ResolvePointTransport(point Point, defaults settings.Config) (settings.Transport, error) {
	if err := c.Validate(); err != nil {
		return settings.Transport{}, err
	}
	points, err := c.resolvePoints()
	if err != nil {
		return settings.Transport{}, err
	}
	resolved := points[point]
	defaultBackend := BackendSidecar
	if resolved.Mode == ModeActive {
		defaultBackend = BackendSystemOne
	}
	pointCfg := c.Points[point]
	explicit := c.pointExplicitTransport(pointCfg)
	transport, err := settings.Resolve(defaults, explicit, defaultBackend)
	if err != nil {
		return settings.Transport{}, err
	}
	if transport.Backend == BackendSidecar {
		if pointCfg.Endpoint != "" || pointCfg.APIKeyEnv != "" {
			return settings.Transport{}, fmt.Errorf("control-decisions.points.%s: endpoint and api-key-env apply to backend systemone; backend sidecar uses the team's model providers", point)
		}
		if pointCfg.MinConfidence != nil {
			return settings.Transport{}, fmt.Errorf("control-decisions.points.%s: min-confidence requires a backend that reports confidence; backend sidecar does not", point)
		}
	}
	return transport, nil
}

func (c Config) pointExplicitTransport(pointCfg PointConfig) settings.Transport {
	explicit := settings.Transport{
		Backend:   c.Backend,
		Model:     c.Model,
		Endpoint:  c.Endpoint,
		APIKeyEnv: c.APIKeyEnv,
		Timeout:   c.Timeout,
	}
	if explicit.Backend == BackendSidecar {
		explicit.Model, explicit.Endpoint, explicit.APIKeyEnv = "", "", ""
	}
	if !pointCfg.HasTransport() {
		return explicit
	}
	if pointCfg.Backend != "" {
		explicit.Backend = pointCfg.Backend
		if pointCfg.Backend == BackendSidecar {
			explicit.Model, explicit.Endpoint, explicit.APIKeyEnv = "", "", ""
			if c.Backend != BackendSidecar && pointCfg.Timeout == 0 {
				explicit.Timeout = 0
			}
		}
	}
	if pointCfg.Model != "" {
		explicit.Model = pointCfg.Model
	}
	if pointCfg.Endpoint != "" {
		explicit.Endpoint = pointCfg.Endpoint
	}
	if pointCfg.APIKeyEnv != "" {
		explicit.APIKeyEnv = pointCfg.APIKeyEnv
	}
	if pointCfg.Timeout != 0 {
		explicit.Timeout = pointCfg.Timeout
	}
	explicit.Sources = maps.Clone(pointCfg.Sources)
	return explicit
}
