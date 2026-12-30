package team

import (
	"context"
	"strings"
	"testing"
)

// A rejected candidate whose overlength value cannot fit by trimming
// surrounding whitespace has no permitted edit. Result-only repair must stop
// for review before any model turn instead of requesting an impossible edit.
func TestResultCandidateRepairPromptStopsForUntrimmableLength(t *testing.T) {
	t.Parallel()
	overlength := strings.Repeat("x", 593)
	tests := []struct {
		name       string
		limitation string
		wantReview bool
	}{
		{name: "content exceeds the limit", limitation: overlength, wantReview: true},
		{name: "trimmed content still exceeds the limit", limitation: "  " + overlength + "  ", wantReview: true},
		{name: "surrounding whitespace alone exceeds the limit", limitation: strings.Repeat(" ", 20) + strings.Repeat("y", 490) + " ", wantReview: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, item, ctx, _ := resultCandidateFixture(t)
			raw := `{"status":"completed_with_gaps","summary":"audit","structured_payload":{"summary":"review","findings":[{"claim":"keep","verdict":"supported"}],"limitations":["` + tt.limitation + `"]}}`
			candidate := pinRejectedCandidate(t, c, item, ctx, raw)
			if len(candidate.Issues) != 1 || candidate.Issues[0].Code != "max_length" {
				t.Fatalf("issues = %+v", candidate.Issues)
			}
			_, err := c.resultCandidateRepairPrompt(context.WithValue(ctx, todoIDKey{}, item.ID), "repair")
			gotReview := err != nil && strings.Contains(err.Error(), "candidate_requires_review") &&
				strings.Contains(err.Error(), candidate.Issues[0].Pointer)
			if gotReview != tt.wantReview {
				t.Fatalf("review stop = %v, want %v (err: %v)", gotReview, tt.wantReview, err)
			}
			if !tt.wantReview && err != nil {
				t.Fatalf("trimmable candidate did not reach repair: %v", err)
			}
			if c.todoItemByID(item.ID).ResultCandidate.SHA256 != candidate.SHA256 {
				t.Fatal("preparing repair changed the pinned candidate")
			}
		})
	}
}
