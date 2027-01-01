package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/lineage"
	"github.com/kjelly/hufu/internal/toolpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

const (
	operationLogOnly = "log_only"
	operationEnforce = "enforce"
	operationVersion = "v2"
)

// An omitted field is the canonical off policy, including in historical hashes.
func normalizeOperationMode(mode string) (string, error) {
	switch mode {
	case "", "off":
		return "", nil
	case operationLogOnly, operationEnforce:
		return mode, nil
	default:
		return "", errors.New("operation-policy must be off, log_only or enforce")
	}
}

// Pin the local rule inputs without adding tool names or guard text to the journal.
func freezeOperationPolicy(s *ExecutionPolicySnapshot, session *TeamSession) error {
	mode, err := normalizeOperationMode(session.Config.OperationPolicy)
	if err != nil || mode == "" {
		return err
	}
	guards := map[string][]string{}
	for name, def := range session.Agents {
		if def != nil && len(def.Guard) != 0 {
			guards[name] = def.Guard
		}
	}
	raw, err := json.Marshal(struct {
		Version string
		Denied  []string
		Guards  map[string][]string
	}{operationVersion, session.Config.ToolsDenied, guards})
	if err != nil {
		return err
	}
	s.OperationPolicy = mode
	s.OperationPolicyHash = sha256HexBytes(raw)
	return nil
}

type deniedOperations []string

func (d deniedOperations) Evaluate(op toolpolicy.Operation) toolpolicy.Decision {
	if slices.Contains(d, strings.TrimSpace(op.Scope().LogicalTool)) {
		return toolpolicy.Deny
	}
	return toolpolicy.Allow
}

func (c *Coordinator) operationMode() string {
	if c.executionPolicy == nil || c.executionPolicy.snapshot == nil {
		return ""
	}
	return c.executionPolicy.snapshot.OperationPolicy
}

func (c *Coordinator) withOperationMode(ctx context.Context) context.Context {
	mode := c.operationMode()
	if mode == "" {
		return ctx
	}
	denied := slices.Clone(c.session.Config.ToolsDenied)
	for i, name := range denied {
		denied[i] = strings.TrimSpace(name)
	}
	policy := tools.OperationPolicy{
		Version: c.executionPolicy.snapshot.OperationPolicyHash,
		Rules:   func(bool) toolpolicy.Evaluator { return deniedOperations(denied) },
	}
	return tools.WithOperationMonitoring(ctx, policy, mode == operationEnforce, func(o tools.OperationObservation) {
		// A status observation has no event-store or authorization effect. All labels
		// are runtime constants. Do not attach operation, subject or call identifiers.
		data := map[string]any{
			"mode": mode, "version": operationVersion, "layer": o.Layer,
			"reason": o.Reason, "count": 1, "elapsed_ns": o.Elapsed.Nanoseconds(),
			"model_calls": o.ModelCalls, "cost_micros": o.CostMicros,
		}
		message, _ := json.Marshal(data)
		c.report(c.newEvent("operation_policy").withData(data).withMessage(string(message)))
	})
}

// Only an attested, committed generation can become an input to later writes.
func recordCompactionLineage(ctx context.Context, generation CompactionGeneration) error {
	if !tools.OperationPolicyEnabled(ctx) {
		return nil
	}
	digest, err := hex.DecodeString(generation.SummaryDigest)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("operation_lineage_error")
	}
	return tools.RecordManagedResult(ctx, lineage.Summary, generation.ID, [sha256.Size]byte(digest), lineage.Confirmed)
}
