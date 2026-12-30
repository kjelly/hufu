package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// PathExpandEnv supplies environment and home-directory lookups for path
// expansion. Nil fields default to os.LookupEnv and os.UserHomeDir.
type PathExpandEnv struct {
	LookupEnv   func(string) (string, bool)
	UserHomeDir func() (string, error)
}

// PathExpandContext identifies where a configured path originated so failures
// point to the config source, profile, and field without exposing values.
type PathExpandContext struct {
	Source  string
	Profile string
	Field   string
}

func (c PathExpandContext) prefix() string {
	var parts []string
	if c.Profile != "" {
		parts = append(parts, fmt.Sprintf("profile %q", c.Profile))
	}
	if c.Field != "" {
		parts = append(parts, c.Field)
	}
	if c.Source != "" {
		parts = append(parts, fmt.Sprintf("in %s", c.Source))
	}
	return strings.Join(parts, " ")
}

func (c PathExpandContext) errorf(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if prefix := c.prefix(); prefix != "" {
		return fmt.Errorf("%s: %s", prefix, msg)
	}
	return fmt.Errorf("%s", msg)
}

// PathErrorNamed returns err with the *fs.PathError it carries rebuilt against
// name, so an error about an expanded path reports the configured value
// instead of a path holding substituted environment values. Op and Err are
// kept, so errors.Is keeps matching.
func PathErrorNamed(err error, name string) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: name, Err: pathErr.Err}
	}
	return err
}

// ExpandConfigPath performs a single-pass, shell-free expansion of leading `~`
// / `~/`, `$VAR`, `${VAR}`, and `$$` escapes using the process environment.
func ExpandConfigPath(raw string, ctx PathExpandContext) (string, error) {
	return ExpandConfigPathWith(raw, ctx, PathExpandEnv{})
}

// ExpandConfigPathWith performs single-pass path expansion using the provided
// environment and home lookup functions.
func ExpandConfigPathWith(raw string, ctx PathExpandContext, env PathExpandEnv) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", ctx.errorf("path is empty")
	}
	lookupEnv := env.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	userHomeDir := env.UserHomeDir
	if userHomeDir == nil {
		userHomeDir = os.UserHomeDir
	}

	var b strings.Builder
	b.Grow(len(raw))
	i := 0

	// Expand `~` only as a standalone path or leading `~/` prefix on the raw
	// string before any `$VAR` substitution.
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := userHomeDir()
		if err != nil {
			if prefix := ctx.prefix(); prefix != "" {
				return "", fmt.Errorf("%s: cannot resolve home directory for ~: %w", prefix, err)
			}
			return "", fmt.Errorf("cannot resolve home directory for ~: %w", err)
		}
		if strings.TrimSpace(home) == "" {
			return "", ctx.errorf("cannot resolve home directory for ~: home directory is empty")
		}
		if raw == "~" {
			b.WriteString(home)
			i = 1
		} else {
			b.WriteString(strings.TrimRight(home, "/"))
			// Keep the `/` at raw[1] so root `/` + `/sub` stays `/sub`.
			i = 1
		}
	}

	for i < len(raw) {
		if raw[i] != '$' {
			b.WriteByte(raw[i])
			i++
			continue
		}
		if i+1 >= len(raw) {
			return "", ctx.errorf("trailing '$' in path (use '$$' for a literal '$')")
		}
		next := raw[i+1]
		switch {
		case next == '$':
			b.WriteByte('$')
			i += 2
		case next == '(':
			return "", ctx.errorf("unsupported shell substitution '$(' in path")
		case next == '{':
			closeRel := strings.IndexByte(raw[i+2:], '}')
			if closeRel < 0 {
				return "", ctx.errorf("unterminated '${' variable reference in path")
			}
			name := raw[i+2 : i+2+closeRel]
			if !isValidEnvVarName(name) {
				return "", ctx.errorf("invalid or unsupported variable syntax '${%s}' in path", name)
			}
			val, err := lookupRequiredEnv(lookupEnv, name, ctx)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i = i + 2 + closeRel + 1
		case isEnvVarStart(next):
			end := i + 2
			for end < len(raw) && isEnvVarCont(raw[end]) {
				end++
			}
			name := raw[i+1 : end]
			val, err := lookupRequiredEnv(lookupEnv, name, ctx)
			if err != nil {
				return "", err
			}
			b.WriteString(val)
			i = end
		default:
			return "", ctx.errorf("invalid '$' sequence in path (use '$$' for a literal '$')")
		}
	}

	expanded := b.String()
	if strings.TrimSpace(expanded) == "" {
		return "", ctx.errorf("expanded path is empty")
	}
	return expanded, nil
}

func lookupRequiredEnv(lookupEnv func(string) (string, bool), name string, ctx PathExpandContext) (string, error) {
	val, ok := lookupEnv(name)
	if !ok {
		return "", ctx.errorf("environment variable $%s is not set", name)
	}
	if val == "" {
		return "", ctx.errorf("environment variable $%s is empty", name)
	}
	return val, nil
}

func isEnvVarStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isEnvVarCont(b byte) bool {
	return isEnvVarStart(b) || (b >= '0' && b <= '9')
}

func isValidEnvVarName(name string) bool {
	if name == "" || !isEnvVarStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isEnvVarCont(name[i]) {
			return false
		}
	}
	return true
}

// ExpandAllowedPaths resolves authored roots against the invocation directory.
// Already expanded roots (including profile values) must not pass through here.
func ExpandAllowedPaths(paths []string, source, field string) ([]string, error) {
	var result []string
	for i, raw := range paths {
		ctx := PathExpandContext{Source: source, Field: fmt.Sprintf("%s[%d]", field, i+1)}
		expanded, err := ExpandConfigPath(strings.TrimSpace(raw), ctx)
		if err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return nil, ctx.errorf("cannot resolve absolute path")
		}
		result = append(result, abs)
	}
	return result, nil
}
