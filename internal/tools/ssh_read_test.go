//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/sshpolicy"
)

func TestRestrictedSSHReadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, stdout string
		lines        int
		want         string
		truncated    bool
	}{
		{"exact", strings.Repeat("a", 65536), 100, strings.Repeat("a", 65536), false},
		{"UTF-8", "界" + strings.Repeat("z", 65535), 100, strings.Repeat("z", 65535), true},
		{"lines", strings.Repeat("first\n", 100) + "last\n", 100, strings.Repeat("first\n", 99) + "last", true},
		{"requested tail", "a\nb\n", 1, "b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, r := BindSSHRead(t.Context(), "approved", tc.lines)
			if _, _, err := r.Observation(); err == nil {
				t.Fatal("unfinished read had an observation")
			}
			if boundSSHRead(ctx).validate("approved", sshpolicy.OperationSpec{Mode: sshpolicy.OperationModeReadOnly}) != nil ||
				r.validate("different", sshpolicy.OperationSpec{Mode: sshpolicy.OperationModeReadOnly}) == nil ||
				r.validate("approved", sshpolicy.OperationSpec{Mode: sshpolicy.OperationModeMutating}) == nil {
				t.Fatal("incorrect admission")
			}
			response := r.finish(tc.stdout, "")
			data, truncated, err := r.Observation()
			if err != nil || truncated != tc.truncated || data != tc.want || response.Content != data || !utf8.ValidString(data) {
				t.Fatalf("read %d bytes truncated=%v error %v", len(data), truncated, err)
			}
		})
	}
}

func TestRestrictedSSHReadStreamCapture(t *testing.T) {
	// Cutting a credential through the middle must never turn its tail into
	// standalone output. The following complete line remains readable.
	large := "password=" + strings.Repeat("x", 3*sshReadBytes) + "\nlast line"
	for _, bounded := range []bool{true, false} {
		src := strings.NewReader(large)
		got, cut := captureSSHStream(src, bounded)
		want := large
		if bounded {
			want = "last line"
		}
		if src.Len() != 0 || got != want || cut != bounded {
			t.Fatalf("bounded=%t received %d bytes, %d remain, cut=%v", bounded, len(got), src.Len(), cut)
		}
	}
}

func TestRestrictedSSHReadFailure(t *testing.T) {
	_, read := BindSSHRead(t.Context(), "approved", 2)
	response := read.failure("early", strings.Repeat("界", sshReadBytes), 255, context.DeadlineExceeded)
	code, err := read.Failure()
	if code != 255 || !errors.Is(err, context.DeadlineExceeded) || !response.IsError || !strings.HasPrefix(response.Content, "[truncated] ") || len(response.Content) > sshReadBytes || !utf8.ValidString(response.Content) {
		t.Fatalf("failure %v %v, %d bytes", code, err, len(response.Content))
	}
	if _, _, err := read.Observation(); err == nil {
		t.Fatal("failure became an observation")
	}
}
