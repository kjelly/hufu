package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

const (
	// One source query may be attempted this many times.
	sourceAttempts = 3
	// The reader shares these budgets across the merge base and all files.
	maxSourceRequests    = 2 * maxContextFiles
	sourceTimeBudget     = 60 * time.Second
	sourceRequestTimeout = 3 * time.Second
	sourceRetryDelay     = 250 * time.Millisecond
	maxStatusOutputBytes = 4 << 10
)

type sourceFailure int

const (
	sourceOK sourceFailure = iota
	// The request failed in a way a retry cannot change.
	sourceRejected
	// Transient failures used every attempt allowed for the query.
	sourceRetriesExhausted
	// The reader's shared request count or total time ran out.
	sourceBudgetExhausted
	sourceCanceled
)

// The GitHub CLI reports a JSON error as "message (HTTP nnn)" and any other
// failed response as a bare "gh: HTTP nnn".
var githubHTTPStatus = regexp.MustCompile(`(?m)(?:\(HTTP ([0-9]{3})\)|^gh: HTTP ([0-9]{3}))\s*$`)

// With --include the GitHub CLI writes the status line before it reads the
// body, so the status survives a body that is not JSON.
var githubStatusLine = regexp.MustCompile(`^HTTP/[0-9.]+ ([0-9]{3})\b`)

var responseHeaderEnd = []byte("\r\n\r\n")

// responseStatus reads the HTTP status from output that starts with a status line.
func responseStatus(output []byte) int {
	match := githubStatusLine.FindSubmatch(output)
	if match == nil {
		return 0
	}
	status, _ := strconv.Atoi(string(match[1]))
	return status
}

// responseBody drops the status line and headers that --include puts before the body.
func responseBody(output []byte) ([]byte, bool) {
	if responseStatus(output) == 0 {
		return output, true
	}
	end := bytes.Index(output, responseHeaderEnd)
	if end < 0 {
		return nil, false
	}
	return output[end+len(responseHeaderEnd):], true
}

// errGitHubServerError marks a request that GitHub answered with a 5xx status.
// It is a plain sentinel because the embedded Go runtime cannot match a
// custom error type with errors.As.
var errGitHubServerError = errors.New("GitHub returned a server error")

// statusOutput keeps the start of the GitHub CLI diagnostics to read the HTTP status.
type statusOutput struct {
	data []byte
}

func (o *statusOutput) Write(p []byte) (int, error) {
	if room := maxStatusOutputBytes - len(o.data); room >= len(p) {
		o.data = append(o.data, p...)
	} else if room > 0 {
		o.data = append(o.data, p[:room]...)
	}
	return len(p), nil
}

func (o *statusOutput) httpStatus() int {
	match := githubHTTPStatus.FindSubmatch(o.data)
	if match == nil {
		return 0
	}
	code := match[1]
	if len(code) == 0 {
		code = match[2]
	}
	status, _ := strconv.Atoi(string(code))
	return status
}

// githubRequestError marks a failed request when its diagnostics report a 5xx status.
func githubRequestError(err error, status int) error {
	if status >= 500 && status <= 599 {
		return fmt.Errorf("%w (HTTP %d): %w", errGitHubServerError, status, err)
	}
	return err
}

// transientSourceError reports a request timeout or a GitHub 5xx response.
func transientSourceError(err error, request context.Context) bool {
	return errors.Is(err, errGitHubServerError) || errors.Is(request.Err(), context.DeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (reader *contextReader) sourceLimits() (int, time.Duration, time.Duration) {
	if reader.limits != nil {
		return reader.limits.requests, reader.limits.total, reader.limits.retryDelay
	}
	return maxSourceRequests, sourceTimeBudget, sourceRetryDelay
}

// fetchSource runs one read-only GitHub query. It retries timeouts and 5xx
// responses within the per-query attempts and the reader's shared budgets.
// Callers pass --include so that a 5xx response is recognized whatever its body.
func (reader *contextReader) fetchSource(ctx context.Context, args []string) ([]byte, sourceFailure) {
	maxRequests, total, delay := reader.sourceLimits()
	if reader.sourceDeadline.IsZero() {
		reader.sourceDeadline = time.Now().Add(total)
	}
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return nil, sourceCanceled
		}
		remaining := time.Until(reader.sourceDeadline)
		if reader.sourceRequests >= maxRequests || remaining <= 0 {
			return nil, sourceBudgetExhausted
		}
		reader.sourceRequests++
		// The embedded Go runtime has no min builtin.
		timeout, shortened := sourceRequestTimeout, false
		if remaining < timeout {
			timeout, shortened = remaining, true
		}
		request, cancel := context.WithTimeout(ctx, timeout)
		raw, err := reader.run(request, reader.workspace, args)
		transient := err != nil && transientSourceError(err, request)
		// The shared deadline, not GitHub, ended an attempt that had less than its own timeout.
		cutShort := err != nil && shortened && errors.Is(request.Err(), context.DeadlineExceeded)
		cancel()
		switch {
		case err == nil:
			body, ok := responseBody(raw)
			if !ok {
				return nil, sourceRejected
			}
			return body, sourceOK
		case ctx.Err() != nil:
			return nil, sourceCanceled
		case cutShort:
			return nil, sourceBudgetExhausted
		case !transient:
			return nil, sourceRejected
		case attempt == sourceAttempts:
			return nil, sourceRetriesExhausted
		}
		// A backoff that outlasts the shared deadline ends the budget at once.
		if time.Until(reader.sourceDeadline) <= delay {
			reader.sourceDeadline = time.Now()
			return nil, sourceBudgetExhausted
		}
		wait := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil, sourceCanceled
		case <-wait.C:
		}
	}
}
