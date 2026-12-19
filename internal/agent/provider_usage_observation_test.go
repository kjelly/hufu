package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
)

func TestProviderErrorOutcomeSurvivesConsumerStop(t *testing.T) {
	for _, object := range []bool{false, true} {
		for _, stop := range []bool{false, true} {
			for _, cancelled := range []bool{false, true} {
				t.Run(fmt.Sprintf("object_%t/stop_%t/cancel_%t", object, stop, cancelled), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					admission := &settlingAdmission{recordingAdmission: &recordingAdmission{}}
					failure := errors.New("provider fixture error")
					inner := &streamLanguageModel{
						streamFn: func(context.Context) fantasy.StreamResponse {
							return func(yield func(fantasy.StreamPart) bool) {
								yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: failure})
							}
						},
						objectStreamFn: func(context.Context) fantasy.ObjectStreamResponse {
							return func(yield func(fantasy.ObjectStreamPart) bool) {
								yield(fantasy.ObjectStreamPart{Type: fantasy.ObjectStreamPartTypeError, Error: failure})
							}
						},
					}
					model := NewAdmittedLanguageModel("fixture", inner, admission)
					consume := func() bool {
						if cancelled {
							cancel()
						}
						return !stop
					}
					if object {
						stream, err := model.StreamObject(ctx, fantasy.ObjectCall{})
						if err != nil {
							t.Fatal(err)
						}
						stream(func(fantasy.ObjectStreamPart) bool { return consume() })
					} else {
						stream, err := model.Stream(ctx, fantasy.Call{})
						if err != nil {
							t.Fatal(err)
						}
						stream(func(fantasy.StreamPart) bool { return consume() })
					}
					want := ProviderInvocationProviderError
					if cancelled {
						want = ProviderInvocationCancelled
					}
					results := admission.snapshotSettlements()
					if len(results) != 1 || results[0].result.Outcome != want {
						t.Fatalf("settlements=%v want outcome %s", results, want)
					}
				})
			}
		}
	}
}

type usageObservingModel struct {
	resultLanguageModel
	usage     *ProviderInvocationUsage
	duplicate bool
}

func (m *usageObservingModel) observe(ctx context.Context) {
	ObserveProviderResponseUsage(ctx, m.usage)
	if m.duplicate {
		ObserveProviderResponseUsage(ctx, m.usage)
	}
}

func (m *usageObservingModel) Generate(ctx context.Context, _ fantasy.Call) (*fantasy.Response, error) {
	m.observe(ctx)
	return &fantasy.Response{}, nil // SDK value fields cannot represent absence.
}

func (m *usageObservingModel) GenerateObject(ctx context.Context, _ fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	m.observe(ctx)
	return &fantasy.ObjectResponse{}, nil
}

func (m *usageObservingModel) Stream(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	return func(yield func(fantasy.StreamPart) bool) {
		m.observe(ctx)
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish})
	}, nil
}

func (m *usageObservingModel) StreamObject(ctx context.Context, _ fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return func(yield func(fantasy.ObjectStreamPart) bool) {
		m.observe(ctx)
		yield(fantasy.ObjectStreamPart{})
	}, nil
}

func TestProviderUsagePresenceSurvivesSDKValueFields(t *testing.T) {
	calls := map[string]func(context.Context, fantasy.LanguageModel) error{
		"generate": func(ctx context.Context, model fantasy.LanguageModel) error {
			_, err := model.Generate(ctx, fantasy.Call{})
			return err
		},
		"generate_object": func(ctx context.Context, model fantasy.LanguageModel) error {
			_, err := model.GenerateObject(ctx, fantasy.ObjectCall{})
			return err
		},
		"stream": func(ctx context.Context, model fantasy.LanguageModel) error {
			stream, err := model.Stream(ctx, fantasy.Call{})
			if err == nil {
				for range stream {
				}
			}
			return err
		},
		"stream_object": func(ctx context.Context, model fantasy.LanguageModel) error {
			stream, err := model.StreamObject(ctx, fantasy.ObjectCall{})
			if err == nil {
				for range stream {
				}
			}
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			for _, test := range []struct {
				name      string
				usage     *ProviderInvocationUsage
				duplicate bool
				known     bool
			}{
				{"absent", nil, false, false},
				{"explicit_zero", &ProviderInvocationUsage{}, false, true},
				{"explicit_positive", &ProviderInvocationUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}, false, true},
				{"conflicting_observations", &ProviderInvocationUsage{}, true, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					admission := &settlingAdmission{recordingAdmission: &recordingAdmission{}}
					inner := &usageObservingModel{usage: test.usage, duplicate: test.duplicate}
					model := NewAdmittedLanguageModel("test", inner, admission)
					// Repeated calls share a parent context but never the usage recorder.
					for range 2 {
						if err := call(t.Context(), model); err != nil {
							t.Fatal(err)
						}
					}
					settlements := admission.snapshotSettlements()
					if len(settlements) != 2 {
						t.Fatalf("got %d settlements", len(settlements))
					}
					for _, settlement := range settlements {
						if (settlement.result.Usage != nil) != test.known || settlement.result.UsageReported != test.known {
							t.Fatalf("usage presence lost: %+v", settlement.result)
						}
						if test.known && *settlement.result.Usage != *test.usage {
							t.Fatal("transport usage was replaced by SDK defaults")
						}
					}
				})
			}
		})
	}
}

type failingAfterFirstReadCloser struct {
	first []byte
	read  bool
	err   error
	ctx   context.Context
}

func (r *failingAfterFirstReadCloser) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		n := copy(p, r.first)
		return n, nil
	}
	if r.ctx != nil {
		<-r.ctx.Done()
		return 0, r.ctx.Err()
	}
	return 0, r.err
}

func (r *failingAfterFirstReadCloser) Close() error { return nil }

func TestOpenAICompatStreamSettlementAndFinishReasons(t *testing.T) {
	newCompatModel := func(t *testing.T, handler roundTripFunc, admission RequestAdmission) fantasy.LanguageModel {
		t.Helper()
		p, err := openaicompat.New(
			openaicompat.WithBaseURL("https://compat-fixture.invalid/v1"),
			openaicompat.WithName("fixture"),
			openaicompat.WithAPIKey("test-key"),
			openaicompat.WithHTTPClient(&http.Client{Transport: handler}),
		)
		if err != nil {
			t.Fatal(err)
		}
		inner, err := p.LanguageModel(t.Context(), "fixture-model")
		if err != nil {
			t.Fatal(err)
		}
		return NewAdmittedLanguageModel("fixture-model", inner, admission)
	}

	sseResponse := func(body io.ReadCloser) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       body,
		}
	}

	usagePayload := `data: {"id":"x","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}}` + "\n\n"
	deltaChunk := `data: {"id":"x","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}` + "\n\n"
	secondDeltaChunk := `data: {"id":"x","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}` + "\n\n"

	for _, tc := range []struct {
		name               string
		rawFinish          string
		wantFinish         fantasy.FinishReason
		wantWarningRaw     string
		wantOutcome        ProviderInvocationOutcome
		stopOnFirstDelta   bool
		cancelOnFirstDelta bool
		midStreamErr       error
		wantUsage          *ProviderInvocationUsage
	}{
		{
			name:        "normal_stop_settles_once_with_cache",
			rawFinish:   "stop",
			wantFinish:  fantasy.FinishReasonStop,
			wantOutcome: ProviderInvocationSuccess,
			wantUsage: &ProviderInvocationUsage{
				InputTokens:     6,
				CacheReadTokens: 4,
				OutputTokens:    5,
				TotalTokens:     15,
			},
		},
		{
			name:           "abnormal_length_warns_and_preserves_finish",
			rawFinish:      "length",
			wantFinish:     fantasy.FinishReasonLength,
			wantWarningRaw: "length",
			wantOutcome:    ProviderInvocationSuccess,
			wantUsage: &ProviderInvocationUsage{
				InputTokens:     6,
				CacheReadTokens: 4,
				OutputTokens:    5,
				TotalTokens:     15,
			},
		},
		{
			name:           "abnormal_content_filter_warns_and_preserves_finish",
			rawFinish:      "content_filter",
			wantFinish:     fantasy.FinishReasonContentFilter,
			wantWarningRaw: "content_filter",
			wantOutcome:    ProviderInvocationSuccess,
			wantUsage: &ProviderInvocationUsage{
				InputTokens:     6,
				CacheReadTokens: 4,
				OutputTokens:    5,
				TotalTokens:     15,
			},
		},
		{
			name:           "abnormal_unknown_warns_and_preserves_raw_reason",
			rawFinish:      "provider_halt",
			wantFinish:     fantasy.FinishReasonUnknown,
			wantWarningRaw: "provider_halt",
			wantOutcome:    ProviderInvocationSuccess,
			wantUsage: &ProviderInvocationUsage{
				InputTokens:     6,
				CacheReadTokens: 4,
				OutputTokens:    5,
				TotalTokens:     15,
			},
		},
		{
			name:             "abandoned_stream_never_reports_success",
			rawFinish:        "stop",
			wantOutcome:      ProviderInvocationStreamAbandoned,
			stopOnFirstDelta: true,
		},
		{
			name:               "cancelled_stream_never_reports_success",
			rawFinish:          "stop",
			wantOutcome:        ProviderInvocationCancelled,
			cancelOnFirstDelta: true,
		},
		{
			name:         "mid_stream_error_never_reports_success",
			wantOutcome:  ProviderInvocationProviderError,
			midStreamErr: errors.New("stream transport broken"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			admission := &settlingAdmission{recordingAdmission: &recordingAdmission{}}
			model := newCompatModel(t, func(r *http.Request) (*http.Response, error) {
				if tc.cancelOnFirstDelta {
					return sseResponse(&failingAfterFirstReadCloser{
						first: []byte(deltaChunk),
						ctx:   r.Context(),
					}), nil
				}
				if tc.midStreamErr != nil {
					return sseResponse(&failingAfterFirstReadCloser{
						first: []byte(deltaChunk),
						err:   tc.midStreamErr,
					}), nil
				}
				finishChunk := fmt.Sprintf(`data: {"id":"x","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, tc.rawFinish) + "\n\n"
				sse := deltaChunk + secondDeltaChunk + finishChunk + usagePayload + "data: [DONE]\n\n"
				return sseResponse(io.NopCloser(strings.NewReader(sse))), nil
			}, admission)

			stream, err := model.Stream(ctx, fantasy.Call{
				Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")},
			})
			if err != nil {
				t.Fatalf("Stream() error = %v", err)
			}

			var warnings []fantasy.CallWarning
			var finishReason fantasy.FinishReason
			var sawError bool
			stream(func(part fantasy.StreamPart) bool {
				switch part.Type {
				case fantasy.StreamPartTypeTextDelta:
					if tc.cancelOnFirstDelta {
						cancel()
					}
					if tc.stopOnFirstDelta {
						return false
					}
				case fantasy.StreamPartTypeWarnings:
					warnings = append(warnings, part.Warnings...)
				case fantasy.StreamPartTypeFinish:
					finishReason = part.FinishReason
				case fantasy.StreamPartTypeError:
					sawError = true
				}
				return true
			})

			settlements := admission.snapshotSettlements()
			if len(settlements) != 1 {
				t.Fatalf("got %d settlements, want 1: %+v", len(settlements), settlements)
			}
			settled := settlements[0].result
			if settled.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (settled=%+v)", settled.Outcome, tc.wantOutcome, settled)
			}
			if tc.wantFinish != "" && (finishReason != tc.wantFinish || settled.FinishReason != tc.wantFinish) {
				t.Fatalf("finish reasons = stream:%q settled:%q, want %q", finishReason, settled.FinishReason, tc.wantFinish)
			}
			if tc.wantWarningRaw != "" {
				if len(warnings) != 1 || warnings[0].RawFinishReason != tc.wantWarningRaw {
					t.Fatalf("warnings = %+v, want 1 warning with RawFinishReason=%q", warnings, tc.wantWarningRaw)
				}
			} else if tc.wantOutcome == ProviderInvocationSuccess && len(warnings) != 0 {
				t.Fatalf("unexpected warnings on healthy stop: %+v", warnings)
			}
			if tc.midStreamErr != nil && !sawError {
				t.Fatal("expected stream error part on mid-stream transport failure")
			}
			if tc.wantUsage != nil {
				if settled.Usage == nil || *settled.Usage != *tc.wantUsage {
					t.Fatalf("usage = %+v, want %+v", settled.Usage, tc.wantUsage)
				}
			} else if settled.Usage != nil {
				t.Fatalf("expected nil usage for incomplete stream, got %+v", settled.Usage)
			}
		})
	}
}
