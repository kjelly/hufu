//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/utils"
)

func TestRestrictedSSHReadBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		lines                int
		want                 string
		truncated            bool
	}{
		{"exact", strings.Repeat("a", 65536), "", 100, strings.Repeat("a", 65536), false},
		{"UTF-8", "界" + strings.Repeat("z", 65535), "", 100, strings.Repeat("z", 65535), true},
		{"lines", strings.Repeat("first\n", 100) + "last\n", "", 100, strings.Repeat("first\n", 99) + "last", true},
		{"requested tail", "a\nb\n", "", 1, "b", true},
		{"banner after data", "a\nb\n", "notice 1\nnotice 2\n", 2, "a\nb\nSTDERR:\nnotice 1\nnotice 2", false},
		{"literal label", "a\nSTDERR:\nb", "notice", 3, "a\nSTDERR:\nb\nSTDERR:\nnotice", false},
		{"long banner", "a\n", "notice 1\nnotice 2\n", 1, "a\nSTDERR:\nnotice 2", true},
		{"banner without data", "", "notice\n", 5, "STDERR:\nnotice", false},
		{"no room for banner", strings.Repeat("a", 65536), "notice", 1, strings.Repeat("a", 65536), true},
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
			response := r.finish(tc.stdout, tc.stderr)
			data, truncated, err := r.Observation()
			if !truncated && r.Stdout() != strings.TrimSuffix(tc.stdout, "\n") {
				t.Fatalf("unexpected stdout %q", r.Stdout())
			}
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

func TestRestrictedSSHReadMasksSplitCredentials(t *testing.T) {
	// Each value is unique because the redactor remembers values it has seen.
	for _, tc := range []struct{ name, text, secret string }{
		{"color", "\x1b[32mpassword\x1b[0m=splitbycolor48151", "splitbycolor48151"},
		{"control byte", "pass\x00word=splitbynul62342", "splitbynul62342"},
		{"stderr failure", "\x1b[1mpassword\x1b[0m=splitinstderr10807", "splitinstderr10807"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, r := BindSSHRead(t.Context(), "approved", 100)
			outcome := restrictedSSHOutcome{rt: &sshpolicy.Runtime{}, stdout: tc.text}
			if tc.name == "stderr failure" {
				outcome.stdout, outcome.stderr, outcome.waitErr = "", tc.text, errors.New("remote failure")
			}
			response, err := classifyRestrictedSSHResult(ctx, outcome)
			if err != nil || strings.Contains(response.Content, tc.secret) || strings.Contains(r.output, tc.secret) || !strings.Contains(response.Content, "password=") {
				t.Fatalf("unmasked response %q, error %v", response.Content, err)
			}
		})
	}
}

func TestRestrictedSSHReadMatchesReceiptMasking(t *testing.T) {
	// A receipt masks the complete text. Doing so again must change nothing.
	for _, stdout := range []string{
		"", "ok", "Enter password:", "password=", "token:", "export API_KEY=", "Authorization: Bearer", `msg="password=`,
		`{"password":"jsonvalue73311"}`, "seen barevalue90412 earlier",
	} {
		for _, stderr := range []string{"", "notice", "\x1b[1mpassword\x1b[0m=barevalue90412"} {
			for _, failed := range []bool{false, true} {
				_, r := BindSSHRead(t.Context(), "approved", 100)
				got := r.limit(stdout, stderr, failed)
				if again := utils.RedactSecrets(got); again != got || r.truncated || (stderr != "" && strings.Contains(got, "barevalue90412")) {
					t.Errorf("stdout %q stderr %q failed=%t: %q masks to %q", stdout, stderr, failed, got, again)
				}
			}
		}
	}
}
