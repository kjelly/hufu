package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"time"
)

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func cloneInvocationRuleSnapshot(src *InvocationRuleSnapshot) *InvocationRuleSnapshot {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Bindings = slices.Clone(src.Bindings)
	cp.ConfirmedAt = cloneTimePtr(src.ConfirmedAt)
	return &cp
}

func cloneInvocationRuleSnapshots(src []InvocationRuleSnapshot) []InvocationRuleSnapshot {
	if len(src) == 0 {
		return nil
	}
	out := make([]InvocationRuleSnapshot, len(src))
	for i := range src {
		out[i] = *cloneInvocationRuleSnapshot(&src[i])
	}
	return out
}

func cloneRuleRevisionNotification(src *RuleRevisionNotification) *RuleRevisionNotification {
	if src == nil {
		return nil
	}
	cp := *src
	cp.TargetBindings = slices.Clone(src.TargetBindings)
	cp.Diffs = slices.Clone(src.Diffs)
	cp.DecidedAt = cloneTimePtr(src.DecidedAt)
	cp.AppliedAt = cloneTimePtr(src.AppliedAt)
	return &cp
}

func cloneRuleRevisionNotifications(src []RuleRevisionNotification) []RuleRevisionNotification {
	if len(src) == 0 {
		return nil
	}
	out := make([]RuleRevisionNotification, len(src))
	for i := range src {
		out[i] = *cloneRuleRevisionNotification(&src[i])
	}
	return out
}

func decodeStrictRulePayload(raw []byte, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err == nil {
		return errors.New("trailing JSON value")
	} else if err != io.EOF {
		return err
	}
	return nil
}

func validateRuleRevisionEventPayload(event RunEvent) error {
	switch EventType(event.Type) {
	case EventRuleRevisionSnapshotBound:
		var snap InvocationRuleSnapshot
		if err := decodeStrictRulePayload(event.Payload, &snap); err != nil {
			return fmt.Errorf("decode %s payload: %w", event.Type, err)
		}
		if snap.SnapshotID == "" || snap.ProjectID == "" || snap.Generation < 1 || snap.Digest == "" {
			return fmt.Errorf("invalid %s payload: missing required identity fields", event.Type)
		}
		if snap.RunID != "" && event.RunID != "" && snap.RunID != event.RunID {
			return fmt.Errorf("%s payload run_id does not match event envelope", event.Type)
		}
		if computeRuleBindingsDigest(snap.Bindings) != snap.Digest {
			return fmt.Errorf("invalid %s payload: digest mismatch", event.Type)
		}
	case EventRuleRevisionNotified:
		var notif RuleRevisionNotification
		if err := decodeStrictRulePayload(event.Payload, &notif); err != nil {
			return fmt.Errorf("decode %s payload: %w", event.Type, err)
		}
		if notif.NotificationID == "" || notif.ProjectID == "" || notif.BoundSnapshotID == "" || notif.BoundDigest == "" || notif.TargetDigest == "" || notif.Status != RuleRevisionNotificationPending {
			return fmt.Errorf("invalid %s payload: missing or invalid fields", event.Type)
		}
		if notif.RunID != "" && event.RunID != "" && notif.RunID != event.RunID {
			return fmt.Errorf("%s payload run_id does not match event envelope", event.Type)
		}
	case EventRuleRevisionDecision:
		var p RuleRevisionDecisionPayload
		if err := decodeStrictRulePayload(event.Payload, &p); err != nil {
			return fmt.Errorf("decode %s payload: %w", event.Type, err)
		}
		if p.NotificationID == "" || p.Actor == "" || (p.Decision != RuleRevisionNotificationConfirmed && p.Decision != RuleRevisionNotificationRejected) {
			return fmt.Errorf("invalid %s payload: missing or invalid fields", event.Type)
		}
		if p.RunID != "" && event.RunID != "" && p.RunID != event.RunID {
			return fmt.Errorf("%s payload run_id does not match event envelope", event.Type)
		}
	case EventRuleRevisionRecompiled:
		var p RuleRevisionRecompiledPayload
		if err := decodeStrictRulePayload(event.Payload, &p); err != nil {
			return fmt.Errorf("decode %s payload: %w", event.Type, err)
		}
		if p.NotificationID == "" || p.PreviousSnapshotID == "" || p.AppliedSnapshotID == "" || p.ContextManifestRequestID == "" {
			return fmt.Errorf("invalid %s payload: missing required fields", event.Type)
		}
		if p.RunID != "" && event.RunID != "" && p.RunID != event.RunID {
			return fmt.Errorf("%s payload run_id does not match event envelope", event.Type)
		}
	}
	return nil
}

func appendRuleRevisionSnapshot(sd *SessionData, snap InvocationRuleSnapshot) {
	for i := range sd.RuleRevisionSnapshots {
		if sd.RuleRevisionSnapshots[i].SnapshotID == snap.SnapshotID {
			sd.ActiveRuleSnapshotID = snap.SnapshotID
			return
		}
	}
	sd.RuleRevisionSnapshots = append(sd.RuleRevisionSnapshots, *cloneInvocationRuleSnapshot(&snap))
	sd.ActiveRuleSnapshotID = snap.SnapshotID
}

func appendRuleRevisionNotification(sd *SessionData, notif RuleRevisionNotification) {
	for i := range sd.RuleRevisionNotifications {
		if sd.RuleRevisionNotifications[i].NotificationID == notif.NotificationID {
			return
		}
	}
	sd.RuleRevisionNotifications = append(sd.RuleRevisionNotifications, *cloneRuleRevisionNotification(&notif))
}

func applyRuleRevisionDecision(sd *SessionData, p RuleRevisionDecisionPayload) {
	for i := range sd.RuleRevisionNotifications {
		n := &sd.RuleRevisionNotifications[i]
		if n.NotificationID != p.NotificationID {
			continue
		}
		if n.Status == RuleRevisionNotificationApplied {
			return
		}
		n.Status = p.Decision
		n.DecidedBy = p.Actor
		n.DecidedAt = cloneTimePtr(&p.DecidedAt)
		n.Reason = p.Reason
		return
	}
}

func applyRuleRevisionRecompiled(sd *SessionData, p RuleRevisionRecompiledPayload) {
	for i := range sd.RuleRevisionNotifications {
		n := &sd.RuleRevisionNotifications[i]
		if n.NotificationID != p.NotificationID {
			continue
		}
		n.Status = RuleRevisionNotificationApplied
		n.AppliedSnapshotID = p.AppliedSnapshotID
		n.ContextManifestRequestID = p.ContextManifestRequestID
		n.AcceptanceState = p.AcceptanceState
		n.AppliedAt = cloneTimePtr(&p.AppliedAt)
		return
	}
}

func reduceRuleRevisionSnapshotBound(session *SessionData, e RunEvent) {
	var snap InvocationRuleSnapshot
	if err := json.Unmarshal(e.Payload, &snap); err == nil && snap.SnapshotID != "" && computeRuleBindingsDigest(snap.Bindings) == snap.Digest {
		appendRuleRevisionSnapshot(session, snap)
	}
}

func reduceRuleRevisionNotified(session *SessionData, e RunEvent) {
	var notif RuleRevisionNotification
	if err := json.Unmarshal(e.Payload, &notif); err == nil && notif.NotificationID != "" {
		appendRuleRevisionNotification(session, notif)
	}
}

func reduceRuleRevisionDecision(session *SessionData, e RunEvent) {
	var p RuleRevisionDecisionPayload
	if err := json.Unmarshal(e.Payload, &p); err == nil && p.NotificationID != "" {
		applyRuleRevisionDecision(session, p)
	}
}

func reduceRuleRevisionRecompiled(session *SessionData, e RunEvent) {
	var p RuleRevisionRecompiledPayload
	if err := json.Unmarshal(e.Payload, &p); err == nil && p.NotificationID != "" {
		applyRuleRevisionRecompiled(session, p)
	}
}

func compareRuleRevisionProjection(live, replayed *SessionData) error {
	if live.ActiveRuleSnapshotID != replayed.ActiveRuleSnapshotID {
		return fmt.Errorf("active rule snapshot differs: checkpoint=%q event_store=%q", live.ActiveRuleSnapshotID, replayed.ActiveRuleSnapshotID)
	}
	if !reflect.DeepEqual(live.RuleRevisionSnapshots, replayed.RuleRevisionSnapshots) {
		return fmt.Errorf("rule revision snapshots differ between checkpoint and event store")
	}
	if !reflect.DeepEqual(live.RuleRevisionNotifications, replayed.RuleRevisionNotifications) {
		return fmt.Errorf("rule revision notifications differ between checkpoint and event store")
	}
	return nil
}
