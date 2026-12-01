// Package control defines hufu's fixed runtime control decisions and the
// configuration that selects how each one uses a decision backend: systemone
// by default, or the run's sidecar language model
// (docs/architecture/decision-primitive.md §59).
//
// The questions, option mappings, context keys, and safe outcomes are owned
// by this package; configuration only chooses a mode, a confidence threshold,
// and the transport. Modes, durability, and reporting belong to the caller.
package control

import (
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/decisionrt"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
)

// Mode selects how a point uses the decision model.
type Mode string

const (
	// ModeOff uses the unified runtime default; the legacy control service remains inactive.
	ModeOff Mode = "off"
	// ModeShadow is retained for historical event decoding; new configuration rejects it.
	ModeShadow Mode = "shadow"
	// ModeActive selects the configured backend. Failures use the point's safe outcome without a second inference.
	ModeActive Mode = "active"
)

// Point names one fixed runtime decision.
type Point string

const (
	AgentMatcher  Point = "agent-matcher"
	AskUser       Point = "ask-user"
	PathReviewer  Point = "path-reviewer"
	GuardReviewer Point = "guard-reviewer"
)

// defaultMinConfidence is the built-in threshold per point. The matchers keep
// the sidecar's existing 0.60 cut-off; the reviewers gate authorization, so a
// decision that relaxes a check must be more certain.
var defaultMinConfidence = map[Point]float64{
	AgentMatcher:  0.60,
	AskUser:       0.60,
	PathReviewer:  0.90,
	GuardReviewer: 0.90,
}

// Points returns every point in a stable order.
func Points() []Point {
	return []Point{AgentMatcher, AskUser, PathReviewer, GuardReviewer}
}

// PointConfig overrides the block-level mode, threshold, or transport for one point.
type PointConfig struct {
	Backend       string            `yaml:"backend,omitempty" json:"backend,omitempty"`
	Endpoint      string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Model         string            `yaml:"model,omitempty" json:"model,omitempty"`
	APIKeyEnv     string            `yaml:"api-key-env,omitempty" json:"api_key_env,omitempty"`
	Timeout       time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitzero"`
	Mode          Mode              `yaml:"mode,omitempty" json:"mode,omitempty"`
	MinConfidence *float64          `yaml:"min-confidence,omitempty" json:"min_confidence,omitempty"`
	Sources       map[string]string `yaml:"-" json:"-"`
}

// HasTransport reports whether this point explicitly overrides any transport field.
func (p PointConfig) HasTransport() bool {
	return p.Backend != "" || p.Model != "" || p.Endpoint != "" || p.APIKeyEnv != "" || p.Timeout != 0
}

// ExplicitTransport returns the point's explicit transport overrides and provenance.
func (p PointConfig) ExplicitTransport() settings.Transport {
	return settings.Transport{
		Backend:   p.Backend,
		Model:     p.Model,
		Endpoint:  p.Endpoint,
		APIKeyEnv: p.APIKeyEnv,
		Timeout:   p.Timeout,
		Sources:   maps.Clone(p.Sources),
	}
}

func (p PointConfig) withSource(source string, point Point, overwrite bool) PointConfig {
	p.Sources = maps.Clone(p.Sources)
	if !p.HasTransport() || source == "" {
		return p
	}
	if p.Sources == nil {
		p.Sources = make(map[string]string)
	}
	prefix := fmt.Sprintf("%s:control-decisions.points.%s.", source, point)
	for _, field := range []struct {
		set      bool
		key      string
		yamlName string
	}{
		{p.Backend != "", "backend", "backend"},
		{p.Model != "", "model", "model"},
		{p.Endpoint != "", "endpoint", "endpoint"},
		{p.APIKeyEnv != "", "authentication", "api-key-env"},
		{p.Timeout != 0, "timeout", "timeout"},
	} {
		if field.set && (overwrite || p.Sources[field.key] == "") {
			p.Sources[field.key] = prefix + field.yamlName
		}
	}
	return p
}

// WithSource stamps provenance for explicit per-point transport fields.
func (c Config) WithSource(source string) Config {
	cloned := c.clone()
	for point, pointConfig := range cloned.Points {
		cloned.Points[point] = pointConfig.withSource(source, point, true)
	}
	return cloned
}

// WithDefaultSource fills missing provenance labels on per-point transport fields.
func (c Config) WithDefaultSource(source string) Config {
	cloned := c.clone()
	for point, pointConfig := range cloned.Points {
		cloned.Points[point] = pointConfig.withSource(source, point, false)
	}
	return cloned
}

// Config is the control-decisions block accepted in both hufu.yaml and
// team.yaml. Every field is optional; an empty block leaves every point off.
type Config struct {
	// Backend is systemone (the default) or sidecar. Endpoint, Model and
	// APIKeyEnv configure systemone only; sidecar decides with the run's
	// sidecar model, which reports no confidence.
	Backend       string                `yaml:"backend,omitempty" json:"backend,omitempty"`
	Endpoint      string                `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Model         string                `yaml:"model,omitempty" json:"model,omitempty"`
	APIKeyEnv     string                `yaml:"api-key-env,omitempty" json:"api_key_env,omitempty"`
	Timeout       time.Duration         `yaml:"timeout,omitempty" json:"timeout,omitzero"`
	Mode          Mode                  `yaml:"mode,omitempty" json:"mode,omitempty"`
	MinConfidence *float64              `yaml:"min-confidence,omitempty" json:"min_confidence,omitempty"`
	Points        map[Point]PointConfig `yaml:"points,omitempty" json:"points,omitempty"`
}

// Merge resolves each field to override's value when it is set and to base's
// value otherwise. Per-point fields resolve the same way. Neither input is
// modified.
func Merge(base, override Config) Config {
	merged := base.clone()
	if override.Backend != "" {
		merged.Backend = override.Backend
	}
	if override.Endpoint != "" {
		merged.Endpoint = override.Endpoint
	}
	if override.Model != "" {
		merged.Model = override.Model
	}
	if override.APIKeyEnv != "" {
		merged.APIKeyEnv = override.APIKeyEnv
	}
	if override.Timeout != 0 {
		merged.Timeout = override.Timeout
	}
	if override.Mode != "" {
		merged.Mode = override.Mode
	}
	if override.MinConfidence != nil {
		merged.MinConfidence = new(*override.MinConfidence)
	}
	for _, point := range slices.Sorted(maps.Keys(override.Points)) {
		if merged.Points == nil {
			merged.Points = make(map[Point]PointConfig)
		}
		current := merged.Points[point]
		next := override.Points[point]
		if next.Backend != "" {
			if next.Backend != current.Backend && (current.Backend != "" || next.Backend == BackendSidecar) {
				current.Model = ""
				current.Endpoint = ""
				current.APIKeyEnv = ""
				current.MinConfidence = nil
				if next.Timeout == 0 {
					current.Timeout = 0
					delete(current.Sources, "timeout")
				}
				for _, key := range []string{"model", "endpoint", "authentication", "api-key-env"} {
					delete(current.Sources, key)
				}
			}
			current.Backend = next.Backend
			if src := next.Sources["backend"]; src != "" {
				if current.Sources == nil {
					current.Sources = make(map[string]string)
				}
				current.Sources["backend"] = src
			}
		}
		if next.Endpoint != "" {
			current.Endpoint = next.Endpoint
			if src := next.Sources["endpoint"]; src != "" {
				if current.Sources == nil {
					current.Sources = make(map[string]string)
				}
				current.Sources["endpoint"] = src
			}
		}
		if next.Model != "" {
			current.Model = next.Model
			if src := next.Sources["model"]; src != "" {
				if current.Sources == nil {
					current.Sources = make(map[string]string)
				}
				current.Sources["model"] = src
			}
		}
		if next.APIKeyEnv != "" {
			current.APIKeyEnv = next.APIKeyEnv
			src := next.Sources["authentication"]
			if src == "" {
				src = next.Sources["api-key-env"]
			}
			if src != "" {
				if current.Sources == nil {
					current.Sources = make(map[string]string)
				}
				current.Sources["authentication"] = src
			}
		}
		if next.Timeout != 0 {
			current.Timeout = next.Timeout
			if src := next.Sources["timeout"]; src != "" {
				if current.Sources == nil {
					current.Sources = make(map[string]string)
				}
				current.Sources["timeout"] = src
			}
		}
		if next.Mode != "" {
			current.Mode = next.Mode
		}
		if next.MinConfidence != nil {
			current.MinConfidence = new(*next.MinConfidence)
		}
		merged.Points[point] = current
	}
	return merged
}

func (c Config) clone() Config {
	cloned := c
	if c.MinConfidence != nil {
		cloned.MinConfidence = new(*c.MinConfidence)
	}
	if c.Points != nil {
		cloned.Points = make(map[Point]PointConfig, len(c.Points))
		for point, pointConfig := range c.Points {
			if pointConfig.MinConfidence != nil {
				pointConfig.MinConfidence = new(*pointConfig.MinConfidence)
			}
			pointConfig.Sources = maps.Clone(pointConfig.Sources)
			cloned.Points[point] = pointConfig
		}
	}
	return cloned
}

// Clone returns a deep copy of the configuration.
func (c Config) Clone() Config { return c.clone() }

// Validate checks one block on its own: modes, point names, thresholds, the
// timeout range, and the api-key-env name. It does not require a model or
// read the credential, because another file may supply them; New validates
// the merged block completely.
func (c Config) Validate() error {
	if _, err := c.resolvePoints(); err != nil {
		return err
	}
	if _, err := c.backend(); err != nil {
		return err
	}
	if c.Timeout != 0 {
		if _, err := validateTimeout(c.Timeout); err != nil {
			return err
		}
	}
	if c.APIKeyEnv != "" && !envName.MatchString(c.APIKeyEnv) {
		return fmt.Errorf("control-decisions.api-key-env: invalid variable name")
	}
	for point, pointConfig := range c.Points {
		if err := validatePointConfig(point, pointConfig); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) resolvePointsOnlyCheck() error {
	for point, pointConfig := range c.Points {
		if err := validatePointConfig(point, pointConfig); err != nil {
			return err
		}
	}
	return nil
}

func validatePointConfig(point Point, pointConfig PointConfig) error {
	if pointConfig.Backend != "" && pointConfig.Backend != BackendSystemOne && pointConfig.Backend != BackendSidecar {
		return fmt.Errorf("control-decisions.points.%s.backend must be systemone or sidecar", point)
	}
	if pointConfig.Timeout != 0 {
		if limit := decisionrt.MaxAllowedTimeout(); pointConfig.Timeout < 0 || pointConfig.Timeout > limit {
			return fmt.Errorf("control-decisions.points.%s.timeout must be within (0,%s]", point, limit)
		}
	}
	if pointConfig.APIKeyEnv != "" && !envName.MatchString(pointConfig.APIKeyEnv) {
		return fmt.Errorf("control-decisions.points.%s.api-key-env: invalid variable name", point)
	}
	if pointConfig.Endpoint != "" {
		u, err := url.Parse(pointConfig.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("control-decisions.points.%s.endpoint is invalid", point)
		}
	}
	if pointConfig.Backend == BackendSidecar {
		if pointConfig.Endpoint != "" || pointConfig.APIKeyEnv != "" {
			return fmt.Errorf("control-decisions.points.%s: endpoint and api-key-env apply to backend systemone; backend sidecar uses the team's model providers", point)
		}
		if pointConfig.MinConfidence != nil {
			return fmt.Errorf("control-decisions.points.%s: min-confidence requires a backend that reports confidence; backend sidecar does not", point)
		}
	}
	return nil
}

// Backend names.
const (
	BackendSystemOne = "systemone"
	BackendSidecar   = "sidecar"
)

// backend returns the effective backend name.
func (c Config) backend() (string, error) {
	switch c.Backend {
	case "", BackendSystemOne:
		return BackendSystemOne, nil
	case BackendSidecar:
		return BackendSidecar, nil
	default:
		return "", fmt.Errorf("control-decisions.backend must be systemone or sidecar")
	}
}

// resolvedPoint is the effective policy of one point.
type resolvedPoint struct {
	Mode            Mode    `json:"mode"`
	MinConfidence   float64 `json:"min_confidence"`
	CustomThreshold bool    `json:"-"`
}

// resolvePoints validates modes, point names, and thresholds and returns the
// effective policy of every point. It does not look at the transport.
func (c Config) resolvePoints() (map[Point]resolvedPoint, error) {
	for point := range c.Points {
		if _, known := defaultMinConfidence[point]; !known {
			return nil, fmt.Errorf("control-decisions.points: unknown point %q", point)
		}
	}
	if err := validateMode(c.Mode); err != nil {
		return nil, fmt.Errorf("control-decisions.mode: %w", err)
	}
	if err := validateThreshold(c.MinConfidence); err != nil {
		return nil, fmt.Errorf("control-decisions.min-confidence: %w", err)
	}
	resolved := make(map[Point]resolvedPoint, len(defaultMinConfidence))
	for _, point := range Points() {
		pointConfig := c.Points[point]
		if err := validateMode(pointConfig.Mode); err != nil {
			return nil, fmt.Errorf("control-decisions.points.%s.mode: %w", point, err)
		}
		if err := validateThreshold(pointConfig.MinConfidence); err != nil {
			return nil, fmt.Errorf("control-decisions.points.%s.min-confidence: %w", point, err)
		}
		effective := resolvedPoint{Mode: ModeOff, MinConfidence: defaultMinConfidence[point]}
		if c.Mode != "" {
			effective.Mode = c.Mode
		}
		if pointConfig.Mode != "" {
			effective.Mode = pointConfig.Mode
		}
		if c.MinConfidence != nil {
			effective.MinConfidence = *c.MinConfidence
			effective.CustomThreshold = true
		}
		if pointConfig.MinConfidence != nil {
			effective.MinConfidence = *pointConfig.MinConfidence
			effective.CustomThreshold = true
		}
		resolved[point] = effective
	}
	return resolved, nil
}

func validateMode(mode Mode) error {
	switch mode {
	case "", ModeOff, ModeActive:
		return nil
	default:
		return fmt.Errorf("mode must be off or active; shadow is retired, use active (no duplicate inference)")
	}
}

func validateThreshold(threshold *float64) error {
	if threshold == nil {
		return nil
	}
	if math.IsNaN(*threshold) || *threshold < 0 || *threshold > 1 {
		return fmt.Errorf("must be within [0,1]")
	}
	return nil
}

func validateTimeout(timeout time.Duration) (time.Duration, error) {
	if timeout == 0 {
		return decisionrt.DefaultTimeout, nil
	}
	if limit := decisionrt.MaxAllowedTimeout(); timeout < 0 || timeout > limit {
		return 0, fmt.Errorf("control-decisions.timeout must be within (0,%s]", limit)
	}
	return timeout, nil
}
