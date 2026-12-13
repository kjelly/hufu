package team

import "testing"

func TestPreStartTaskEvent(t *testing.T) {
	for _, tc := range []struct {
		eventType string
		want      bool
	}{
		{string(EventTaskCreated), true},
		{string(EventTaskMediaBound), true},
		{string(EventDecisionAdmitted), true},
		{string(EventResourceClaimsResolved), true},
		{string(EventTaskStarted), false}, // includes legacy starts without dispatch_attempt
		{"action_started", false},
		{string(EventTaskFailed), false},
		{"unknown_future_event", false},
	} {
		if got := preStartTaskEvent(tc.eventType); got != tc.want {
			t.Errorf("preStartTaskEvent(%q) = %t, want %t", tc.eventType, got, tc.want)
		}
	}
}
