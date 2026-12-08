package team

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A later failure transition can clear the optional fields an earlier one
// recorded, for example when repair supersedes the first failed submission.
// The nested failure_event omits empty optional fields, so replay must take
// the explicit empty values that the same payload carries at its top level.
func TestFailureEventReplayClearsOptionalFieldsOmittedFromNestedObject(t *testing.T) {
	t.Parallel()
	first := FailureEventPayload{
		TaskID: "7", Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
		Command: "submit_result", Summary: "first rejection", NextAction: "reconcile",
		FailedStepID: "call_first", ReceiptID: "receipt-first", FailureType: "validation",
		Diagnosis: &ActionFailureDiagnosis{Summary: "first diagnosis"},
	}
	later := FailureEventPayload{
		TaskID: "7", Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
		Command: "submit_result", Summary: "repair failed",
	}
	payload := func(t *testing.T, status TaskStatus, event FailureEventPayload, flattened bool) []byte {
		t.Helper()
		fields := map[string]any{"id": "7", "status": string(status), "failure_event": event}
		if flattened {
			fields = failureEventPayloadMap(&event)
			fields["id"], fields["status"] = "7", string(status)
		}
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	tests := []struct {
		name      string
		flattened bool
		want      FailureEventPayload
	}{
		{
			name:      "current payload clears earlier optional fields",
			flattened: true,
			want:      later,
		},
		{
			// A sparse nested update without top-level values remains a
			// partial update and keeps evidence it does not mention.
			name:      "sparse nested update keeps omitted evidence",
			flattened: false,
			want: FailureEventPayload{
				TaskID: "7", Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
				Command: "submit_result", Summary: "repair failed", NextAction: "reconcile",
				FailedStepID: "call_first", ReceiptID: "receipt-first", FailureType: "validation",
				Diagnosis: &ActionFailureDiagnosis{Summary: "first diagnosis"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			items := ReduceToTodoList([]RunEvent{
				{Type: "task_created", TaskID: "7", Payload: []byte(`{"id":"7","desc":"review","status":"pending"}`)},
				{Type: "task_protocol_incomplete", TaskID: "7", Payload: payload(t, TaskProtocolIncomplete, first, true)},
				{Type: "task_blocked", TaskID: "7", Payload: payload(t, TaskBlocked, later, tt.flattened)},
			})
			if len(items) != 1 || items[0].FailureEvent == nil {
				t.Fatalf("replayed items = %#v", items)
			}
			got, err := json.Marshal(items[0].FailureEvent)
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(RedactedFailureEvent(&tt.want))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("replayed failure event\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

// The live checkpoint replaces the failure event on every transition. Its
// event-store replay must reach the same projection, or resume preflight
// refuses the session as a projection mismatch.
func TestFailureTransitionClearingOptionalFieldsKeepsCheckpointParity(t *testing.T) {
	t.Parallel()
	c, item, _, journal := resultCandidateFixture(t)
	transitions := []struct {
		status TaskStatus
		event  *FailureEventPayload
	}{
		{TaskProtocolIncomplete, &FailureEventPayload{
			TaskID: item.ID, Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
			Command: "submit_result", Summary: "first rejection", FailedStepID: "call_first", ReceiptID: "receipt-first", FailureType: "validation",
		}},
		{TaskProtocolIncomplete, &FailureEventPayload{
			TaskID: item.ID, Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
			Command: "submit_result", Summary: "repair prepared",
		}},
		{TaskBlocked, &FailureEventPayload{
			TaskID: item.ID, Phase: "protocol", FailureClass: FailureProtocol, RetryDisposition: ReconcileOnly,
			Command: "submit_result", Summary: "repair failed",
		}},
	}
	for _, transition := range transitions {
		if err := c.commitTaskTransitionFromCurrent(t.Context(), item.ID, transition.status, transition.event.Summary, "", map[string]any{
			"failure_event": transition.event,
		}); err != nil {
			t.Fatal(err)
		}
	}
	live := c.todoItemByID(item.ID)
	if live.FailureEvent == nil || live.FailureEvent.FailedStepID != "" || live.FailureEvent.FailureType != "" {
		t.Fatalf("live checkpoint kept superseded failure fields: %#v", live.FailureEvent)
	}
	replayed := ReduceToTodoList(journal.events)
	if len(replayed) != 1 {
		t.Fatalf("replayed tasks = %d", len(replayed))
	}
	if err := compareSingleTaskProjection(live, replayed[0]); err != nil {
		t.Fatalf("checkpoint and event-store projections diverged: %v", err)
	}
}

// Every field that the nested failure_event can omit must be restorable from
// the top-level payload; a new omitempty field missing from the list would
// reintroduce the replay/checkpoint divergence.
func TestFailureEventOptionalFieldsMatchOmitemptyTags(t *testing.T) {
	t.Parallel()
	var omitempty []string
	fields := reflect.TypeFor[FailureEventPayload]()
	for i := range fields.NumField() {
		name, options, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		if slices.Contains(strings.Split(options, ","), "omitempty") {
			omitempty = append(omitempty, name)
		}
	}
	slices.Sort(omitempty)
	listed := slices.Sorted(slices.Values(failureEventOptionalFieldNames))
	if !slices.Equal(omitempty, listed) {
		t.Fatalf("optional failure fields = %v, omitempty JSON fields = %v", listed, omitempty)
	}
	written := failureEventPayloadMap(&FailureEventPayload{})
	for _, name := range listed {
		if _, ok := written[name]; !ok {
			t.Errorf("transition payload does not write optional field %q at the top level", name)
		}
	}
}
