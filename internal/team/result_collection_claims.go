package team

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

func resultCollectionFailureDiagnostic(item *TodoItem) (string, bool) {
	checkpoint := currentResultCollection(item)
	if checkpoint == nil || item.ExecutionReceipt.RepairProvenance == nil {
		return "", false
	}
	provenance := item.ExecutionReceipt.RepairProvenance
	if !provenance.Attempted || provenance.Success || provenance.RepairAttempts != checkpoint.TurnsUsed || provenance.FailureReason == "" || provenance.Error == "" {
		return "", false
	}
	// Cancellation or storage failure can prevent the blocked checkpoint append.
	// The terminal receipt still records that stop against the current work and
	// consumed turn count. Do not substitute an earlier worker-tool diagnostic.
	if checkpoint.State == ResultCollectionBlocked && provenance.FailureReason != checkpoint.FailureReason {
		return "", false
	}
	return schemaRepairDiagnostic(provenance.Error), true
}

// The published schema permits strings as file entries. Convert only that
// declared shorthand; all other claims retain their strict DTO boundary.
func normalizeCollectionFileRefs(raw []byte) ([]byte, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, name := range []string{"files_read", "files_modified"} {
		value, exists := fields[name]
		if !exists {
			continue
		}
		var entries []jsontext.Value
		if err := json.Unmarshal(value, &entries); err != nil {
			return nil, err
		}
		changed := false
		for i, entry := range entries {
			var path *string
			if err := json.Unmarshal(entry, &path); err != nil || path == nil {
				continue
			}
			encoded, err := json.Marshal(FileRef{Path: *path})
			if err != nil {
				return nil, err
			}
			entries[i], changed = encoded, true
		}
		if changed {
			encoded, err := json.Marshal(entries)
			if err != nil {
				return nil, err
			}
			fields[name] = encoded
		}
	}
	return json.Marshal(fields, json.Deterministic(true))
}
