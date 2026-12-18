package team

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/utils"
)

const (
	candidateReviewMarker  = "candidate_requires_review: "
	maxCandidateReviewHint = 500
)

// candidateReviewHint explains a stop that preserved a rejected result for a
// person to decide. It names the rejected pointers and why edits stopped, and
// says what the runtime left untouched, so the operator does not read the stop
// as a model that never called submit_result. It returns "" for any other failure.
func candidateReviewHint(item *TodoItem) string {
	if item == nil || item.ResultCandidate == nil || item.ResultCandidate.Prepared ||
		item.ExecutionReceipt == nil || item.ExecutionReceipt.RepairProvenance == nil || item.ExecutionReceipt.RepairProvenance.Success {
		return ""
	}
	_, reason, found := strings.Cut(item.ExecutionReceipt.RepairProvenance.Error, candidateReviewMarker)
	if !found {
		return ""
	}
	candidate := item.ResultCandidate
	var rejected []string
	for _, issue := range candidate.Issues {
		if len(rejected) == 3 {
			rejected = append(rejected, "...")
			break
		}
		rejected = append(rejected, fmt.Sprintf("%s (%s)", issue.Pointer, issue.Code))
	}
	digest := candidate.SHA256
	if len(digest) > 19 {
		digest = digest[:19]
	}
	const template = "submit_result was called and rejected, not omitted. Rejected: %s. Repair stopped: %s. The original candidate (%s) and its read receipts are preserved; nothing was deleted, renamed or re-collected. Needs a person to decide what the rejected value means."
	fixedBytes := len(fmt.Sprintf(template, "", "", digest))
	budget := max(0, maxCandidateReviewHint-fixedBytes)
	rejectedText := utils.RedactSecrets(strings.Join(rejected, ", "))
	reasonText := utils.RedactSecrets(strings.TrimSpace(reason))
	rejectedBudget := budget
	if len(rejectedText)+len(reasonText) > budget {
		rejectedBudget = min(len(rejectedText), budget/2)
	}
	rejectedText = truncateUTF8Bytes(rejectedText, rejectedBudget)
	reasonText = truncateUTF8Bytes(reasonText, max(0, budget-len(rejectedText)))
	return fmt.Sprintf(template, rejectedText, reasonText, digest)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return "..."[:max(0, maxBytes)]
	}
	cut := maxBytes - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
