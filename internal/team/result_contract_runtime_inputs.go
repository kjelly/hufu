package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Runtime inputs copy receipt-verified native outputs into a canonical result.
// The schema owns the source and target; workers must omit these fields.
type resultRuntimeInputSpec struct {
	Target      string `json:"target"`
	SourceTask  string `json:"source_task"`
	Output      string `json:"output,omitempty"`
	constant    any
	SourceKind  string `json:"source_kind,omitempty"`
	valueSchema *jsonschema.Schema
}

func compileResultRuntimeInputs(root map[string]any) ([]resultRuntimeInputSpec, error) {
	raw, present := root["x-hufu-runtime-inputs"]
	if !present {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var specs []resultRuntimeInputSpec
	if err := json.Unmarshal(encoded, &specs, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("x-hufu-runtime-inputs: %w", err)
	}
	if len(specs) == 0 || len(specs) > maxActionInputBindings {
		return nil, fmt.Errorf("x-hufu-runtime-inputs requires a bounded nonempty list")
	}
	for i := range specs {
		spec := &specs[i]
		spec.SourceTask = strings.TrimSpace(spec.SourceTask)
		spec.Output = strings.TrimSpace(spec.Output)
		if len(spec.SourceTask) > maxTaskResultPointerBytes || len(spec.Output) > maxTaskResultPointerBytes {
			return nil, fmt.Errorf("runtime input %d requires bounded source_task and output names", i)
		}
		if spec.SourceKind != "workset_binding" && spec.SourceKind != "const" && spec.SourceKind != workDeclarationSourceKind && spec.SourceTask == "" {
			return nil, fmt.Errorf("runtime input %d requires source_task", i)
		}
		switch spec.SourceKind {
		case "", "runtime_output":
			if spec.SourceTask == "" || spec.Output == "" {
				return nil, fmt.Errorf("runtime input %d requires an output name", i)
			}
		case "runtime_media":
			if spec.SourceTask == "" || spec.Output != "" {
				return nil, fmt.Errorf("runtime media input %d must omit output", i)
			}
		case "const":
			if spec.SourceTask != "" || spec.Output != "" {
				return nil, fmt.Errorf("constant runtime input %d must omit source_task and output", i)
			}
		case "workset_binding":
			if spec.SourceTask != "" || spec.Output == "" || len(spec.Output) > maxWorksetKeyBytes {
				return nil, fmt.Errorf("workset runtime input %d requires output and must omit source_task", i)
			}
		case workDeclarationSourceKind:
			if spec.SourceTask != "" || spec.Output == "" {
				return nil, fmt.Errorf("work declaration runtime input %d requires output and must omit source_task", i)
			}
		default:
			return nil, fmt.Errorf("runtime input %d has an unsupported source_kind", i)
		}
		if spec.Target == "" || len(spec.Target) > maxTaskResultPointerBytes {
			return nil, fmt.Errorf("runtime input %d requires a bounded nonempty target pointer", i)
		}
		if err := validateJSONPointer(spec.Target); err != nil {
			return nil, fmt.Errorf("runtime input %d: %w", i, err)
		}
		node, err := runtimeInputSchemaAt(root, spec.Target)
		if err != nil {
			return nil, fmt.Errorf("runtime input %d target must select declared object properties: %w", i, err)
		}
		if spec.SourceKind == "const" {
			var present bool
			spec.constant, present = node["const"]
			if !present {
				return nil, fmt.Errorf("constant runtime input %d requires a const on the target schema", i)
			}
		}
		for _, previous := range specs[:i] {
			if resultPointersOverlap(previous.Target, spec.Target) {
				return nil, fmt.Errorf("runtime input targets must not overlap")
			}
		}
	}
	return specs, nil
}

func bindRuntimeInputSchemas(specs []resultRuntimeInputSpec, schema *jsonschema.Schema) {
	for i := range specs {
		node := schema
		for _, token := range fixedCollectionPointerTokens(specs[i].Target) {
			for hops := 0; node != nil && node.Ref != nil && hops < 64; hops++ {
				node = node.Ref
			}
			if node == nil {
				break
			}
			node = node.Properties[token]
		}
		specs[i].valueSchema = node
	}
}

func validateRuntimeInputSources(session *TeamSession, contracts map[string]*CompiledResultContract, agents map[string]ResultContractRef) error {
	sources := make(map[string]TaskDef)
	for _, task := range session.ContractTasks {
		sources[strings.ToLower(task.ID)] = task
	}
	for id, compiled := range contracts {
		for _, spec := range compiled.runtimeInputs {
			if spec.SourceKind == "workset_binding" || spec.SourceKind == "const" || spec.SourceKind == workDeclarationSourceKind {
				continue
			}
			source, exists := sources[strings.ToLower(spec.SourceTask)]
			if !exists || source.Action == nil {
				return fmt.Errorf("schema %q runtime input requires a declared native source task %q", id, spec.SourceTask)
			}
		}
	}
	for _, task := range session.ContractTasks {
		ref := task.ResultContract
		if ref == nil {
			if value, ok := agents[strings.ToLower(task.Agent)]; ok {
				ref = new(value)
			}
		}
		if ref == nil || contracts[ref.ID] == nil || len(contracts[ref.ID].runtimeInputs) == 0 {
			continue
		}
		if task.Action != nil {
			return fmt.Errorf("runtime result inputs require a model-submitted result, not action task %q", task.ID)
		}
		if hasWorkDeclarationInputs(contracts[ref.ID]) {
			if err := staticWorkDeclarationTransportError(session, task.Agent, &task); err != nil {
				return fmt.Errorf("schema %q: %w", ref.ID, err)
			}
		}
	}
	for name, ref := range agents {
		if hasWorkDeclarationInputs(contracts[ref.ID]) {
			if err := staticWorkDeclarationTransportError(session, name, nil); err != nil {
				return fmt.Errorf("schema %q: %w", ref.ID, err)
			}
		}
	}
	return nil
}

func (c *Coordinator) resultRuntimeInputValues(compiled *CompiledResultContract, taskID string) (map[string]any, error) {
	return c.resultRuntimeInputValuesWithContext(context.Background(), compiled, taskID)
}

func (c *Coordinator) resultRuntimeInputValuesWithContext(ctx context.Context, compiled *CompiledResultContract, taskID string) (map[string]any, error) {
	if compiled == nil || len(compiled.runtimeInputs) == 0 {
		return nil, nil
	}
	values := make(map[string]any, len(compiled.runtimeInputs))
	owner := c.dependencyViewOwner(taskID)
	var worksetBindings map[string]string
	for _, spec := range compiled.runtimeInputs {
		var value any
		var err error
		switch spec.SourceKind {
		case "const":
			value = spec.constant
		case "workset_binding":
			if taskID == "" {
				return nil, fmt.Errorf("workset runtime input requires its owning task")
			}
			if worksetBindings == nil {
				worksetBindings, err = c.resultWorksetBindingValues(ctx, taskID)
			}
			if err == nil {
				binding, ok := worksetBindings[spec.Output]
				if !ok || len(binding) > maxWorksetValueBytes {
					err = fmt.Errorf("workset runtime input %q is missing or oversized", spec.Output)
				} else {
					value = binding
				}
			}
		case workDeclarationSourceKind:
			if taskID == "" {
				return nil, fmt.Errorf("work declaration runtime input requires its owning task")
			}
			value, err = c.workDeclarationValue(ctx, taskID, spec.Output)
		case "runtime_media":
			value, err = owner.resolveRuntimeMediaValue(ctx, spec.SourceTask)
		default:
			value, err = owner.resolveRuntimeOutputValue(ctx, FactRef{Name: spec.Target, TaskID: spec.SourceTask, RuntimeOutput: spec.Output}, spec.Output)
		}
		if err != nil {
			return nil, fmt.Errorf("runtime input %s: %w", spec.Target, err)
		}
		// Detach without redacting again or rounding JSON numbers. A bound
		// value is already canonical and must not be changed by model coercion.
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode runtime input %s: %w", spec.Target, err)
		}
		value, err = decodeUniqueJSON(encoded)
		if err != nil {
			return nil, fmt.Errorf("decode runtime input %s: %w", spec.Target, err)
		}
		if spec.valueSchema == nil || spec.valueSchema.Validate(value) != nil {
			return nil, fmt.Errorf("runtime input %s does not satisfy its declared schema", spec.Target)
		}
		values[spec.Target] = value
	}
	return values, nil
}

func assembleResultRuntimeInputs(raw []byte, specs []resultRuntimeInputSpec, values map[string]any) ([]byte, error) {
	if len(specs) == 0 {
		return raw, nil
	}
	if len(raw) > resultPayloadMaxBytes {
		return nil, fmt.Errorf("runtime input payload exceeds the byte limit")
	}
	value, err := decodeUniqueJSON(raw)
	if err != nil {
		return nil, err
	}
	for _, spec := range specs {
		if _, err := resolveJSONPointer(value, spec.Target); err == nil {
			return nil, &resultBindingShapeError{fmt.Errorf("%s is runtime-owned; omit it and submit decisions only", spec.Target)}
		}
		source, exists := values[spec.Target]
		if !exists {
			return nil, fmt.Errorf("runtime input %s is unavailable", spec.Target)
		}
		if err := setRuntimeInputValue(value, spec.Target, source); err != nil {
			return nil, &resultBindingShapeError{err}
		}
	}
	encoded, err := json.Marshal(value)
	if err == nil && len(encoded) > resultPayloadMaxBytes {
		return nil, fmt.Errorf("runtime-bound payload exceeds the %d byte limit", resultPayloadMaxBytes)
	}
	return encoded, err
}

func setRuntimeInputValue(value any, pointer string, source any) error {
	tokens := fixedCollectionPointerTokens(pointer)
	for i, token := range tokens {
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("runtime input target must traverse objects")
		}
		if i == len(tokens)-1 {
			object[token] = source
			return nil
		}
		next, exists := object[token]
		if !exists {
			next = make(map[string]any)
			object[token] = next
		}
		value = next
	}
	return fmt.Errorf("runtime input cannot replace the root")
}

func validateResultRuntimeInputs(value any, specs []resultRuntimeInputSpec, values map[string]any) error {
	for _, spec := range specs {
		expected, exists := values[spec.Target]
		actual, err := resolveJSONPointer(value, spec.Target)
		if !exists || err != nil || !reflect.DeepEqual(actual, expected) {
			return fmt.Errorf("runtime input %s differs from its receipt-verified source", spec.Target)
		}
	}
	return nil
}

func omitRuntimeResultInputs(root map[string]any, specs []resultRuntimeInputSpec) error {
	for _, spec := range specs {
		if err := materializeRuntimeInputParents(root, spec.Target); err != nil {
			return err
		}
		omitRuntimeEvidenceInputs(root, &resultEvidenceInputsSpec{RuntimeBind: true, ItemsPointer: spec.Target})
	}
	delete(root, "x-hufu-runtime-inputs")
	return nil
}
