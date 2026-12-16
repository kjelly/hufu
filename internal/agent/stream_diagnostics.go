package agent

import (
	"bytes"
	"encoding/json"

	"charm.land/fantasy"
)

// StreamDiagnostics compares Chat Completions SSE data before index repair
// with Fantasy's delivered parts. A wire fragment need not be a complete
// tool call. Never persist provider strings, arguments, IDs or raw events.
type StreamDiagnostics struct {
	WireEvents         int64 `json:"wire_events"`
	WireUnparsed       int64 `json:"wire_unparsed"`
	WireErrors         int64 `json:"wire_errors"`
	WireDone           bool  `json:"wire_done"`
	WireLength         bool  `json:"wire_length"`
	WireTextBytes      int64 `json:"wire_text_bytes"`
	WireReasoningBytes int64 `json:"wire_reasoning_bytes"`
	WireToolFragments  int64 `json:"wire_tool_fragments"`
	WireArgumentBytes  int64 `json:"wire_argument_bytes"`
	SDKTextBytes       int64 `json:"sdk_text_bytes"`
	SDKReasoningBytes  int64 `json:"sdk_reasoning_bytes"`
	SDKToolCalls       int64 `json:"sdk_tool_calls"`
	SDKArgumentBytes   int64 `json:"sdk_argument_bytes"`
}

func (o *providerUsageObservation) observeChatData(data []byte) {
	data = bytes.TrimSpace(data)
	o.mu.Lock()
	defer o.mu.Unlock()
	s := &o.stream
	if bytes.Equal(data, []byte("[DONE]")) {
		s.WireDone = true
		return
	}
	s.WireEvents++
	var event struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Finish string `json:"finish_reason"`
			Delta  struct {
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				Tools            []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if len(data) > maxObservedProviderBody || json.Unmarshal(data, &event) != nil {
		s.WireUnparsed++
		return
	}
	if len(event.Error) > 0 && !bytes.Equal(event.Error, []byte("null")) {
		s.WireErrors++
	}
	for _, choice := range event.Choices {
		s.WireLength = s.WireLength || choice.Finish == "length"
		d := choice.Delta
		s.WireTextBytes += int64(len(d.Content))
		s.WireReasoningBytes += int64(len(d.Reasoning) + len(d.ReasoningContent))
		for _, tool := range d.Tools {
			s.WireToolFragments++
			s.WireArgumentBytes += int64(len(tool.Function.Arguments))
		}
	}
}

func (o *providerUsageObservation) observeSDKPart(part fantasy.StreamPart) (*ProviderInvocationUsage, fantasy.FinishReason, bool) {
	o.mu.Lock()
	switch part.Type {
	case fantasy.StreamPartTypeTextDelta:
		o.stream.SDKTextBytes += int64(len(part.Delta))
	case fantasy.StreamPartTypeReasoningDelta:
		o.stream.SDKReasoningBytes += int64(len(part.Delta))
	case fantasy.StreamPartTypeToolCall:
		o.stream.SDKToolCalls++
		o.stream.SDKArgumentBytes += int64(len(part.ToolCallInput))
	}
	o.mu.Unlock()
	return observeProviderStreamPart(part)
}
