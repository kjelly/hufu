package team

import "github.com/kjelly/hufu/internal/team/streamguard"

// ErrDegenerateRepetitionLoop indicates that the LLM output exceeded a repetition limit.
var ErrDegenerateRepetitionLoop = streamguard.ErrDegenerateRepetitionLoop

const (
	// DefaultMaxConsecutiveRunes is the abort threshold for repeated non-whitespace runes.
	DefaultMaxConsecutiveRunes = streamguard.DefaultMaxConsecutiveRunes

	// DefaultMaxRollingBufferRunes is the rolling history size for n-gram detection.
	DefaultMaxRollingBufferRunes = streamguard.DefaultMaxRollingBufferRunes

	maxConsecutiveWhitespaceRunes = streamguard.DefaultMaxConsecutiveWhitespaceRunes
)

// StreamRepetitionDetector tracks streaming chunks for degenerate repetition loops.
type StreamRepetitionDetector = streamguard.StreamRepetitionDetector

// NewStreamRepetitionDetector creates a detector with default thresholds.
func NewStreamRepetitionDetector() *StreamRepetitionDetector {
	return streamguard.NewStreamRepetitionDetector()
}
