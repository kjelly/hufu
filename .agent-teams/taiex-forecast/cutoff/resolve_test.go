package main

import (
	"encoding/json"
	"testing"
)

func TestResolveForecastCutoff(t *testing.T) {
	cases := []struct {
		name, prompt, explicit, status, value string
	}{
		{name: "normalizes UTC to Taipei", prompt: "以 2026-12-02T09:00:00Z 為截止", status: "matched", value: "2026-12-02T17:00:00+08:00"},
		{name: "equivalent timestamps", prompt: "2026-12-02T09:00:00Z (2026-12-02T17:00:00+08:00)", status: "matched", value: "2026-12-02T17:00:00+08:00"},
		{name: "ambiguous", prompt: "2026-12-02T09:00:00Z or 2026-12-03T09:00:00Z", status: "ambiguous"},
		{name: "invalid offset suffix", prompt: "2026-12-02T17:00:00+08:00:30", status: "no_match"},
		{name: "missing offset", prompt: "2026-12-02T09:00:00", status: "no_match"},
		{name: "invalid date", prompt: "2026-02-31T09:00:00Z", status: "no_match"},
		{name: "explicit value", explicit: `"2026-12-02T17:00:00+08:00"`, status: "matched", value: "2026-12-02T17:00:00+08:00"},
		{name: "invalid explicit value", explicit: `"2026-12-02T17:00:00+24:00"`, status: "invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolve(request{Prompt: tc.prompt, ExplicitValue: json.RawMessage(tc.explicit)})
			if got.Status != tc.status || got.Value != tc.value {
				t.Fatalf("resolve = %+v, want %s %q", got, tc.status, tc.value)
			}
		})
	}
}
