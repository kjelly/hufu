// Package toolpolicy describes final tool operations for offline policy evaluation.
// It installs no runtime hooks and grants no tool permissions.
package toolpolicy

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
)

// Trace identifies an invocation, independent of what it would do.
type Trace struct {
	TaskID, AttemptID, CallID string
}

// Effects are additive. Unknown can coexist with known effects when only
// part of the operation is understood.
type Effects struct {
	Read, Write, Execute, Send, Unknown, Sensitive bool
}

// Scope comes from the trusted adapter after argument replacement and
// normalization. Resource IDs and capabilities are sets.
type Scope struct {
	Subject, LogicalTool, Destination, PolicyVersion string
	Reads, Writes, Capabilities                      []string
	Effects                                          Effects
}

// Operation owns a snapshot. Accessors never share mutable state with callers.
type Operation struct {
	trace       Trace
	scope       Scope
	arguments   string
	fingerprint [sha256.Size]byte
}

// New takes normalized JSON values. Only the trusted adapter supplies scope.
// External metadata can add effects but cannot establish that an effect is known.
// Invalid UTF-8 is an error: replacing it would merge distinct targets.
func New(trace Trace, scope Scope, arguments map[string]any, external Effects) (Operation, error) {
	args, err := json.Marshal(arguments, json.Deterministic(true))
	if err != nil {
		return Operation{}, fmt.Errorf("encoding operation arguments: %w", err)
	}
	scope.Reads = sortedSet(scope.Reads)
	scope.Writes = sortedSet(scope.Writes)
	scope.Capabilities = sortedSet(scope.Capabilities)
	e := scope.Effects
	e.Read = e.Read || len(scope.Reads) > 0
	e.Write = e.Write || len(scope.Writes) > 0
	scope.Effects = Effects{
		Read:      e.Read || external.Read,
		Write:     e.Write || external.Write,
		Execute:   e.Execute || external.Execute,
		Send:      e.Send || external.Send,
		Unknown:   e.Unknown || external.Unknown || (!e.Read && !e.Write && !e.Send && !e.Execute),
		Sensitive: e.Sensitive || external.Sensitive,
	}
	identity, err := json.Marshal(struct {
		Scope     Scope
		Arguments jsontext.Value
	}{scope, args})
	if err != nil {
		return Operation{}, fmt.Errorf("encoding operation identity: %w", err)
	}
	return Operation{trace: trace, scope: scope, arguments: string(args), fingerprint: sha256.Sum256(identity)}, nil
}

func sortedSet(values []string) []string {
	out := append([]string(nil), values...)
	slices.Sort(out)
	return slices.Compact(out)
}

func (o Operation) Trace() Trace                   { return o.trace }
func (o Operation) Fingerprint() [sha256.Size]byte { return o.fingerprint }

// Arguments returns potentially sensitive JSON for evaluation only.
func (o Operation) Arguments() string { return o.arguments }
func (o Operation) Scope() Scope {
	s := o.scope
	s.Reads = slices.Clone(s.Reads)
	s.Writes = slices.Clone(s.Writes)
	s.Capabilities = slices.Clone(s.Capabilities)
	return s
}
