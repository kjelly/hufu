package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/kjelly/hufu/internal/decisionrt"
	"github.com/kjelly/hufu/internal/decisionrt/backend"
	"github.com/kjelly/hufu/internal/decisionrt/backend/systemone"
	"github.com/kjelly/hufu/internal/decisionrt/catalog"
	"github.com/kjelly/hufu/internal/decisionrt/settings"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Service decides the enabled points against one decision backend. A nil or
// empty Service reports every point as off. It is safe for concurrent use.
type Service struct {
	runtime       decisionrt.Runtime
	points        map[Point]resolvedPoint
	allPoints     map[Point]resolvedPoint
	pointBackends map[Point]string
	pointRuntimes map[Point]decisionrt.Runtime
	pointModels   map[Point]string
	backend       string
	model         string
	redact        func(string) string
	hash          string
}

// ServiceOption configures New.
type ServiceOption func(*options)

type options struct {
	generator          catalog.GeneratorFactory
	defaults           settings.Config
	pointSidecarModels map[Point]string
}

func WithRuntimeConfig(config settings.Config) ServiceOption {
	return func(o *options) { o.defaults = config.Clone() }
}

// WithPointSidecarModel configures the default sidecar model name for a specific
// control point (for example guard-model for guard-reviewer) when that point
// uses backend sidecar without an explicit per-point model override.
func WithPointSidecarModel(point Point, model string) ServiceOption {
	return func(o *options) {
		if model == "" {
			return
		}
		if o.pointSidecarModels == nil {
			o.pointSidecarModels = make(map[Point]string)
		}
		o.pointSidecarModels[point] = model
	}
}

// WithSidecarGenerator supplies the language-model generator for backend
// sidecar. The team runtime owns provider selection, credentials and request
// admission; the generator decides with the run's sidecar model.
func WithSidecarGenerator(factory catalog.GeneratorFactory) ServiceOption {
	return func(o *options) { o.generator = factory }
}

// New validates config and binds the decision backend without network I/O.
// redact is applied to every context string before it leaves the process.
// When every point is off and no per-point transport or threshold policy
// applies, New does not validate or bind the transport.
func New(config Config, redact func(string) string, opts ...ServiceOption) (*Service, error) {
	if redact == nil {
		return nil, fmt.Errorf("control-decisions: a redactor is required")
	}
	opt := options{}
	for _, fn := range opts {
		fn(&opt)
	}
	if err := config.resolvePointsOnlyCheck(); err != nil {
		return nil, err
	}
	points, err := config.resolvePoints()
	if err != nil {
		return nil, err
	}
	backendName, err := config.backend()
	if err != nil {
		return nil, err
	}
	service := &Service{
		points:        make(map[Point]resolvedPoint),
		allPoints:     points,
		pointBackends: make(map[Point]string),
		pointRuntimes: make(map[Point]decisionrt.Runtime),
		pointModels:   make(map[Point]string),
		backend:       backendName,
		redact:        redact,
	}
	hasPointTransport := false
	for point, resolved := range points {
		if resolved.Mode != ModeOff {
			service.points[point] = resolved
		}
		if config.Points[point].HasTransport() {
			hasPointTransport = true
		}
	}
	hasCustomSystemOneThreshold := false
	defaultOffBackend, _, err := opt.defaults.EffectiveBackend("")
	if err != nil {
		return nil, err
	}
	if len(service.points) == 0 && !hasPointTransport {
		for _, point := range Points() {
			customThreshold, err := service.recordInactivePoint(point, config.Points[point], points[point], defaultOffBackend, config.HasTransport())
			if err != nil {
				return nil, err
			}
			hasCustomSystemOneThreshold = hasCustomSystemOneThreshold || customThreshold
		}
		if !hasCustomSystemOneThreshold {
			return service, nil
		}
		if err := service.bindSharedDefault(config, opt); err != nil {
			return nil, err
		}
		service.hash, err = service.computePolicyHash(config, opt, false, true)
		return service, err
	}
	if len(service.points) > 0 && !hasPointTransport {
		if err := service.bindSharedDefault(config, opt); err != nil {
			return nil, err
		}
	} else if config.Backend == "" && defaultOffBackend != "" {
		service.backend = defaultOffBackend
	}
	hasPointSidecarModel := false
	for _, point := range Points() {
		pointCfg := config.Points[point]
		resolved := points[point]
		if resolved.Mode == ModeOff && !pointCfg.HasTransport() {
			customThreshold, err := service.recordInactivePoint(point, pointCfg, resolved, defaultOffBackend, config.HasTransport())
			if err != nil {
				return nil, err
			}
			hasCustomSystemOneThreshold = hasCustomSystemOneThreshold || customThreshold
			continue
		}
		transport, err := config.ResolvePointTransport(point, opt.defaults)
		if err != nil {
			return nil, err
		}
		sidecarOverride := pointCfg.Model
		if sidecarOverride == "" && transport.Backend == BackendSidecar {
			sidecarOverride = opt.pointSidecarModels[point]
			if sidecarOverride != "" && sidecarOverride != service.model {
				hasPointSidecarModel = true
			}
		}
		runtime, model, _, err := buildRuntimeForTransport(transport, sidecarOverride, opt)
		if err != nil {
			return nil, err
		}
		service.pointBackends[point] = transport.Backend
		service.pointRuntimes[point] = runtime
		service.pointModels[point] = model
	}
	service.hash, err = service.computePolicyHash(config, opt, hasPointTransport || hasPointSidecarModel, hasCustomSystemOneThreshold)
	return service, err
}

func (s *Service) recordInactivePoint(point Point, pointCfg PointConfig, resolved resolvedPoint, defaultOffBackend string, hasSharedTransport bool) (bool, error) {
	if (defaultOffBackend == BackendSidecar || (defaultOffBackend == "" && !hasSharedTransport)) && pointCfg.MinConfidence != nil {
		return false, fmt.Errorf("control-decisions.points.%s: min-confidence requires a backend that reports confidence; backend sidecar does not", point)
	}
	s.pointBackends[point] = defaultOffBackend
	return resolved.CustomThreshold && defaultOffBackend == BackendSystemOne, nil
}

func (s *Service) bindSharedDefault(config Config, opt options) error {
	transport, err := resolveTransport(config, opt.defaults)
	if err != nil {
		return err
	}
	runtime, model, _, err := buildRuntimeForTransport(transport, "", opt)
	if err != nil {
		return err
	}
	s.backend = transport.Backend
	s.runtime = runtime
	s.model = model
	return nil
}

type pointPolicyHashEntry struct {
	Point          Point   `json:"point"`
	Mode           Mode    `json:"mode"`
	MinConfidence  float64 `json:"min_confidence"`
	Backend        string  `json:"backend"`
	Endpoint       string  `json:"endpoint,omitempty"`
	Model          string  `json:"model,omitempty"`
	APIKeyEnv      string  `json:"api_key_env,omitempty"`
	CredentialHash string  `json:"credential_hash,omitempty"`
	TimeoutNS      int64   `json:"timeout_ns"`
}

func (s *Service) computePolicyHash(config Config, opt options, hasPointTransport, hasCustomSystemOneThreshold bool) (string, error) {
	baseHash := ""
	if !hasPointTransport && len(s.points) > 0 {
		transport, err := resolveTransport(config, opt.defaults)
		if err != nil {
			return "", err
		}
		endpoint := transport.Endpoint
		if transport.Backend == BackendSystemOne && endpoint == "" {
			endpoint = catalog.DefaultEndpoint
		}
		timeout, err := validateTimeout(transport.Timeout)
		if err != nil {
			return "", err
		}
		key := ""
		if transport.Backend == BackendSystemOne && transport.APIKeyEnv != "" {
			var present bool
			key, present = os.LookupEnv(transport.APIKeyEnv)
			if !present || key == "" {
				return "", fmt.Errorf("control-decisions.api-key-env: credential environment unavailable")
			}
		}
		model := transport.Model
		if transport.Backend == BackendSidecar {
			endpoint, transport.APIKeyEnv, key = "", "", ""
			model = s.model
		}
		baseHash, err = activeHash(transport.Backend, endpoint, model, transport.APIKeyEnv, key, timeout, s.points)
		if err != nil {
			return "", err
		}
	}
	if !hasPointTransport && !hasCustomSystemOneThreshold {
		return baseHash, nil
	}
	var entries []pointPolicyHashEntry
	for _, point := range Points() {
		pointCfg := config.Points[point]
		resolved := s.allPoints[point]
		backendName := s.pointBackends[point]
		if resolved.Mode == ModeOff && !pointCfg.HasTransport() && (!resolved.CustomThreshold || backendName != BackendSystemOne) {
			continue
		}
		transport, err := config.ResolvePointTransport(point, opt.defaults)
		if err != nil {
			return "", err
		}
		timeout, err := validateTimeout(transport.Timeout)
		if err != nil {
			return "", err
		}
		entry := pointPolicyHashEntry{
			Point:     point,
			Mode:      resolved.Mode,
			Backend:   transport.Backend,
			TimeoutNS: int64(timeout),
		}
		if transport.Backend == BackendSystemOne {
			endpoint := transport.Endpoint
			if endpoint == "" {
				endpoint = catalog.DefaultEndpoint
			}
			key := ""
			if transport.APIKeyEnv != "" {
				var present bool
				key, present = os.LookupEnv(transport.APIKeyEnv)
				if !present || key == "" {
					return "", fmt.Errorf("control-decisions.api-key-env: credential environment unavailable")
				}
			}
			sum := sha256.Sum256([]byte(key))
			entry.Endpoint = endpoint
			entry.Model = transport.Model
			entry.APIKeyEnv = transport.APIKeyEnv
			entry.CredentialHash = hex.EncodeToString(sum[:])
			entry.MinConfidence = resolved.MinConfidence
		} else {
			entry.Model = s.pointModels[point]
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return baseHash, nil
	}
	encoded, err := json.Marshal(struct {
		Version  int                    `json:"version"`
		BaseHash string                 `json:"base_hash,omitempty"`
		Points   []pointPolicyHashEntry `json:"points"`
	}{Version: 2, BaseHash: baseHash, Points: entries})
	if err != nil {
		return "", fmt.Errorf("control-decisions: hash policy: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func buildRuntimeForTransport(transport settings.Transport, sidecarModelOverride string, opt options) (decisionrt.Runtime, string, string, error) {
	timeout, err := validateTimeout(transport.Timeout)
	if err != nil {
		return nil, "", "", err
	}
	if transport.Backend == BackendSidecar {
		if opt.generator == nil {
			return nil, "", "", fmt.Errorf("control-decisions: backend sidecar needs the team's model runtime")
		}
		generator, err := opt.generator(sidecarModelOverride)
		if err != nil {
			return nil, "", "", fmt.Errorf("control-decisions: %w", err)
		}
		if generator == nil {
			return nil, "", "", fmt.Errorf("control-decisions: backend sidecar needs the team's model runtime")
		}
		primary, err := backend.New(backend.Config{Name: BackendSidecar, Generator: generator})
		if err != nil {
			return nil, "", "", fmt.Errorf("control-decisions: %w", err)
		}
		runtime, err := decisionrt.NewRuntime(decisionrt.RuntimeConfig{Primary: primary, Timeout: timeout})
		if err != nil {
			return nil, "", "", fmt.Errorf("control-decisions: %w", err)
		}
		return runtime, generator.ModelID(), "", nil
	}
	endpoint := transport.Endpoint
	if endpoint == "" {
		endpoint = catalog.DefaultEndpoint
	}
	key := ""
	if transport.APIKeyEnv != "" {
		if !envName.MatchString(transport.APIKeyEnv) {
			return nil, "", "", fmt.Errorf("control-decisions.api-key-env: invalid variable name")
		}
		var present bool
		key, present = os.LookupEnv(transport.APIKeyEnv)
		if !present || key == "" {
			return nil, "", "", fmt.Errorf("control-decisions.api-key-env: credential environment unavailable")
		}
	}
	primary, err := backend.New(backend.Config{Name: BackendSystemOne, Endpoint: endpoint, Model: transport.Model, APIKey: key})
	if err != nil {
		return nil, "", "", fmt.Errorf("control-decisions: %s: %w", transportProblem(err), err)
	}
	runtime, err := decisionrt.NewRuntime(decisionrt.RuntimeConfig{Primary: primary, Timeout: timeout})
	if err != nil {
		return nil, "", "", fmt.Errorf("control-decisions: %w", err)
	}
	credSum := sha256.Sum256([]byte(key))
	return runtime, transport.Model, hex.EncodeToString(credSum[:]), nil
}

// transportProblem names the configuration field a systemone constructor
// error is about, without repeating the configured value.
func transportProblem(err error) string {
	switch {
	case errors.Is(err, systemone.ErrMissingModel):
		return "model is required"
	case errors.Is(err, systemone.ErrInvalidModel):
		return "invalid model"
	case errors.Is(err, systemone.ErrInvalidEndpoint):
		return "invalid endpoint"
	case errors.Is(err, systemone.ErrInvalidAPIKey):
		return "invalid API key"
	default:
		return "invalid systemone configuration"
	}
}

// activeHash pins the policy that can change behavior: the transport, the
// credential revision, and every active point. It is empty when no point is
// active, so shadow-only configuration never affects resume admission.
func activeHash(backendName, endpoint, model, keyEnv, key string, timeout time.Duration, points map[Point]resolvedPoint) (string, error) {
	active := make(map[Point]resolvedPoint)
	for point, resolved := range points {
		if resolved.Mode == ModeActive {
			active[point] = resolved
		}
	}
	if len(active) == 0 {
		return "", nil
	}
	credential := sha256.Sum256([]byte(key))
	encoded, err := json.Marshal(struct {
		Backend        string                  `json:"backend,omitempty"`
		Endpoint       string                  `json:"endpoint"`
		Model          string                  `json:"model"`
		APIKeyEnv      string                  `json:"api_key_env"`
		CredentialHash string                  `json:"credential_hash"`
		TimeoutNS      int64                   `json:"timeout_ns"`
		Points         map[Point]resolvedPoint `json:"points"`
	}{backendNameForHash(backendName), endpoint, model, keyEnv, hex.EncodeToString(credential[:]), int64(timeout), active})
	if err != nil {
		return "", fmt.Errorf("control-decisions: hash policy: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// backendNameForHash leaves systemone out of the hashed policy, so a
// systemone configuration keeps the hash it had before backends were
// selectable.
func backendNameForHash(name string) string {
	if name == BackendSystemOne {
		return ""
	}
	return name
}

// Backend returns the decision backend name.
func (s *Service) Backend() string {
	if s == nil || s.backend == "" {
		return BackendSystemOne
	}
	return s.backend
}

// Mode returns the effective mode of point.
func (s *Service) Mode(point Point) Mode {
	if s == nil {
		return ModeOff
	}
	if resolved, ok := s.points[point]; ok {
		return resolved.Mode
	}
	return ModeOff
}

// Enabled reports whether any point is shadow or active.
func (s *Service) Enabled() bool { return s != nil && len(s.points) > 0 }

// Hash pins the active policy; it is empty when no point is active.
func (s *Service) Hash() string {
	if s == nil {
		return ""
	}
	return s.hash
}

// MinConfidence returns the effective threshold of point, or 0 on backend
// sidecar, which reports no confidence to compare.
func (s *Service) MinConfidence(point Point) float64 {
	if s == nil {
		return defaultMinConfidence[point]
	}
	backendName := s.pointBackends[point]
	if backendName == "" {
		backendName = s.Backend()
	}
	if backendName == BackendSidecar {
		return 0
	}
	if resolved, ok := s.allPoints[point]; ok {
		return resolved.MinConfidence
	}
	return defaultMinConfidence[point]
}

// EnabledPoints returns the shadow and active points in a stable order.
func (s *Service) EnabledPoints() []Point {
	if s == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(s.points))
}

// Status is the outcome class of one control decision.
type Status string

const (
	StatusDecided   Status = "decided"
	StatusAbstained Status = "abstained"
	StatusError     Status = "error"
)

// Outcome is the content-free result of one decision. Value encodes a
// boolean as "true"/"false" and a choice as its 0-based option index.
type Outcome struct {
	Status     Status
	Value      string
	Confidence float64
	// Accepted reports a decided answer that meets the point's threshold.
	Accepted   bool
	ReasonCode string
	ErrorCode  string
	Model      string
	Duration   time.Duration
}

// Bool returns a decided boolean value.
func (o Outcome) Bool() (bool, bool) {
	if o.Status != StatusDecided {
		return false, false
	}
	value, err := strconv.ParseBool(o.Value)
	return value, err == nil
}

// Index returns a decided choice index.
func (o Outcome) Index() (int, bool) {
	if o.Status != StatusDecided {
		return 0, false
	}
	index, err := strconv.Atoi(o.Value)
	return index, err == nil && index >= 0
}

// Decide asks the decision model for point. It never returns an error: a
// technical failure is an Outcome with StatusError, which callers treat as
// "run the existing path".
func (s *Service) Decide(ctx context.Context, point Point, request decisionrt.Request) Outcome {
	started := time.Now()
	if s == nil || s.Mode(point) == ModeOff {
		return Outcome{Status: StatusError, ErrorCode: "point_off"}
	}
	runtime := s.pointRuntimes[point]
	hasRuntime := runtime != nil
	model := s.pointModels[point]
	backendName := s.pointBackends[point]
	if !hasRuntime {
		runtime = s.runtime
		model = s.model
		backendName = s.backend
	}
	if runtime == nil {
		return Outcome{Status: StatusError, ErrorCode: "point_off"}
	}
	redacted := request
	redacted.Context = make(map[string]any, len(request.Context))
	for key, value := range request.Context {
		if text, ok := value.(string); ok {
			value = s.redact(text)
		}
		redacted.Context[key] = value
	}
	result, _, err := runtime.Decide(ctx, redacted)
	outcome := Outcome{Model: model, Duration: time.Since(started)}
	if err != nil {
		outcome.Status, outcome.ErrorCode = StatusError, errorCode(err)
		return outcome
	}
	if result.Status != decisionrt.StatusDecided {
		outcome.Status, outcome.ReasonCode = StatusAbstained, result.ReasonCode
		return outcome
	}
	value, ok := encodeValue(request.Spec, result.Value)
	if !ok {
		outcome.Status, outcome.ErrorCode = StatusError, "invalid_backend_output"
		return outcome
	}
	outcome.Status, outcome.Value, outcome.Confidence = StatusDecided, value, result.Confidence
	if backendName == BackendSidecar {
		// A language model names one answer without a confidence, so there
		// is no threshold to apply; choosing this backend accepts that.
		outcome.Accepted = result.ConfidenceSemantics == decisionrt.ConfidenceNone
	} else {
		outcome.Accepted = result.ConfidenceSemantics != decisionrt.ConfidenceNone && result.Confidence >= s.MinConfidence(point)
	}
	return outcome
}

func encodeValue(spec decisionrt.Spec, value decisionrt.Value) (string, bool) {
	switch spec.Kind {
	case decisionrt.KindBoolean:
		if value.Boolean == nil {
			return "", false
		}
		return strconv.FormatBool(*value.Boolean), true
	case decisionrt.KindChoice:
		for index, option := range spec.Options {
			if option.ID == value.Choice {
				return strconv.Itoa(index), true
			}
		}
	}
	return "", false
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	if typed, ok := errors.AsType[*decisionrt.RuntimeError](err); ok {
		return string(typed.Kind)
	}
	return "backend_failure"
}
