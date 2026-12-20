package config

import (
	"errors"
	"strings"
	"testing"
)

func TestExpandConfigPathWith(t *testing.T) {
	const secret = "super-secret-value-do-not-leak"

	baseEnv := PathExpandEnv{
		LookupEnv: func(key string) (string, bool) {
			values := map[string]string{
				"HOME":            "/home/alice",
				"XDG_CONFIG_HOME": "/home/alice/.xdg",
				"SUB":             "nested dir",
				"EMPTY":           "",
				"WHITESPACE":      "   ",
				"WITH_VAR":        "$OTHER/sub",
				"WITH_TILDE":      "~/sub",
				"WITH_DOLLAR":     "cost$$100",
				"OTHER":           "/should/not/expand",
				"SECRET_VAR":      secret,
			}
			v, ok := values[key]
			return v, ok
		},
		UserHomeDir: func() (string, error) {
			return "/home/alice", nil
		},
	}
	ctx := PathExpandContext{
		Source:  "hufu.yaml",
		Profile: "pr-review-a",
		Field:   "--input-file",
	}

	tests := []struct {
		name    string
		raw     string
		env     PathExpandEnv
		want    string
		wantErr string
	}{
		{
			name: "tilde only",
			raw:  "~",
			env:  baseEnv,
			want: "/home/alice",
		},
		{
			name: "tilde slash prefix",
			raw:  "~/.config/hufu/pr-review-a.yaml",
			env:  baseEnv,
			want: "/home/alice/.config/hufu/pr-review-a.yaml",
		},
		{
			name: "tilde slash with trailing slash home",
			raw:  "~/.config/hufu/a.yaml",
			env: PathExpandEnv{
				LookupEnv:   baseEnv.LookupEnv,
				UserHomeDir: func() (string, error) { return "/home/alice/", nil },
			},
			want: "/home/alice/.config/hufu/a.yaml",
		},
		{
			name: "tilde slash with root home",
			raw:  "~/.config/hufu/a.yaml",
			env: PathExpandEnv{
				LookupEnv:   baseEnv.LookupEnv,
				UserHomeDir: func() (string, error) { return "/", nil },
			},
			want: "/.config/hufu/a.yaml",
		},
		{
			name: "tilde slash combined with env var",
			raw:  "~/$SUB/file.yaml",
			env:  baseEnv,
			want: "/home/alice/nested dir/file.yaml",
		},
		{
			name: "bare $VAR",
			raw:  "$HOME/.config/hufu/pr-review-a.yaml",
			env:  baseEnv,
			want: "/home/alice/.config/hufu/pr-review-a.yaml",
		},
		{
			name: "braced ${VAR}",
			raw:  "${HOME}/.config/hufu/pr-review-a.yaml",
			env:  baseEnv,
			want: "/home/alice/.config/hufu/pr-review-a.yaml",
		},
		{
			name: "multiple vars and spaces",
			raw:  "${XDG_CONFIG_HOME}/my profile/$SUB/vars.yaml",
			env:  baseEnv,
			want: "/home/alice/.xdg/my profile/nested dir/vars.yaml",
		},
		{
			name: "dollar escape",
			raw:  "$$HOME/${XDG_CONFIG_HOME}/a$$b/$$file.yaml",
			env:  baseEnv,
			want: "$HOME//home/alice/.xdg/a$b/$file.yaml",
		},
		{
			name: "relative path preserved",
			raw:  "./configs/$SUB/../vars.yaml",
			env:  baseEnv,
			want: "./configs/nested dir/../vars.yaml",
		},
		{
			name: "otheruser tilde remains literal",
			raw:  "~otheruser/inputs.yaml",
			env:  baseEnv,
			want: "~otheruser/inputs.yaml",
		},
		{
			name: "bare otheruser tilde remains literal",
			raw:  "~otheruser",
			env:  baseEnv,
			want: "~otheruser",
		},
		{
			name: "non-leading tilde remains literal",
			raw:  "dir/~/a~b.yaml",
			env:  baseEnv,
			want: "dir/~/a~b.yaml",
		},
		{
			name: "glob characters remain literal",
			raw:  "~/dir/file-*?[0-9].yaml",
			env:  baseEnv,
			want: "/home/alice/dir/file-*?[0-9].yaml",
		},
		{
			name: "env var path with literal glob characters",
			raw:  "$XDG_CONFIG_HOME/item-*.env",
			env:  baseEnv,
			want: "/home/alice/.xdg/item-*.env",
		},
		{
			name: "non-recursive env value with $OTHER",
			raw:  "$WITH_VAR/inputs.yaml",
			env:  baseEnv,
			want: "$OTHER/sub/inputs.yaml",
		},
		{
			name: "non-recursive env value with tilde",
			raw:  "$WITH_TILDE/inputs.yaml",
			env:  baseEnv,
			want: "~/sub/inputs.yaml",
		},
		{
			name: "non-recursive env value with double dollar",
			raw:  "$WITH_DOLLAR/inputs.yaml",
			env:  baseEnv,
			want: "cost$$100/inputs.yaml",
		},
		{
			name: "non-recursive home value with $OTHER",
			raw:  "~/inputs.yaml",
			env: PathExpandEnv{
				LookupEnv:   baseEnv.LookupEnv,
				UserHomeDir: func() (string, error) { return "/home/$OTHER", nil },
			},
			want: "/home/$OTHER/inputs.yaml",
		},
		{
			name:    "empty raw",
			raw:     "   ",
			env:     baseEnv,
			wantErr: "path is empty",
		},
		{
			name:    "unset bare var",
			raw:     "$MISSING_VAR/inputs.yaml",
			env:     baseEnv,
			wantErr: "$MISSING_VAR is not set",
		},
		{
			name:    "unset braced var",
			raw:     "${MISSING_VAR}/inputs.yaml",
			env:     baseEnv,
			wantErr: "$MISSING_VAR is not set",
		},
		{
			name:    "empty bare var",
			raw:     "$EMPTY/inputs.yaml",
			env:     baseEnv,
			wantErr: "$EMPTY is empty",
		},
		{
			name:    "empty braced var",
			raw:     "${EMPTY}/inputs.yaml",
			env:     baseEnv,
			wantErr: "$EMPTY is empty",
		},
		{
			name:    "whitespace only expanded path",
			raw:     "$WHITESPACE",
			env:     baseEnv,
			wantErr: "expanded path is empty",
		},
		{
			name: "home resolution error",
			raw:  "~/inputs.yaml",
			env: PathExpandEnv{
				LookupEnv:   baseEnv.LookupEnv,
				UserHomeDir: func() (string, error) { return "", errors.New("no home") },
			},
			wantErr: "cannot resolve home directory",
		},
		{
			name: "empty home resolution",
			raw:  "~/inputs.yaml",
			env: PathExpandEnv{
				LookupEnv:   baseEnv.LookupEnv,
				UserHomeDir: func() (string, error) { return "  ", nil },
			},
			wantErr: "home directory is empty",
		},
		{
			name:    "unterminated brace",
			raw:     "${HOME/inputs.yaml",
			env:     baseEnv,
			wantErr: "unterminated '${'",
		},
		{
			name:    "shell parameter expression rejected",
			raw:     "${HOME:-/tmp}/inputs.yaml",
			env:     baseEnv,
			wantErr: "invalid or unsupported variable syntax",
		},
		{
			name:    "empty braced expression rejected",
			raw:     "${}/inputs.yaml",
			env:     baseEnv,
			wantErr: "invalid or unsupported variable syntax",
		},
		{
			name:    "numeric braced expression rejected",
			raw:     "${123}/inputs.yaml",
			env:     baseEnv,
			wantErr: "invalid or unsupported variable syntax",
		},
		{
			name:    "command substitution rejected",
			raw:     "$(pwd)/inputs.yaml",
			env:     baseEnv,
			wantErr: "unsupported shell substitution",
		},
		{
			name:    "trailing dollar rejected",
			raw:     "inputs.yaml$",
			env:     baseEnv,
			wantErr: "use '$$'",
		},
		{
			name:    "invalid dollar sequence rejected",
			raw:     "$1/inputs.yaml",
			env:     baseEnv,
			wantErr: "use '$$'",
		},
		{
			name:    "secret value not leaked when subsequent var missing",
			raw:     "$SECRET_VAR/$MISSING_VAR/inputs.yaml",
			env:     baseEnv,
			wantErr: "$MISSING_VAR is not set",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExpandConfigPathWith(tt.raw, ctx, tt.env)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("ExpandConfigPathWith(%q) error = nil, want containing %q", tt.raw, tt.wantErr)
				}
				msg := err.Error()
				if !strings.Contains(msg, tt.wantErr) {
					t.Fatalf("error = %q, want containing %q", msg, tt.wantErr)
				}
				if !strings.Contains(msg, `profile "pr-review-a"`) || !strings.Contains(msg, "--input-file") || !strings.Contains(msg, "in hufu.yaml") {
					t.Fatalf("error missing context prefix: %q", msg)
				}
				if strings.Contains(msg, secret) || strings.Contains(msg, "   ") {
					t.Fatalf("error leaked env value: %q", msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExpandConfigPathWith(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("ExpandConfigPathWith(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
