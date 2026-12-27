// Package execution owns dependency-light execution identity values.
package execution

// BackendKind identifies the type of engine that executes an admitted worker
// attempt. It deliberately says nothing about Hufu authorization.
type BackendKind string

const (
	BackendKindLLM   BackendKind = "llm"
	BackendKindAgent BackendKind = "agent"
)

// BackendCapabilities describe an execution engine. They do not grant a task
// permission to use the corresponding capability.
type BackendCapabilities struct {
	DirectLanguageModel bool
	// InterceptsToolCalls means the host can authorize each final tool input.
	InterceptsToolCalls bool `json:"-"`
	// NativeImageInput describes backend transport support only. The current
	// model, concrete adapter and occurrence policy need independent admission.
	NativeImageInput bool
	StructuredResult bool
	WorkspaceRead    bool
	WorkspaceWrite   bool
	Shell            bool
	Resume           bool
}

// TargetDefaults supplies trusted defaults used only while admitting a bare
// selector as new work.
type TargetDefaults struct {
	DefaultLLMBackend string
}
