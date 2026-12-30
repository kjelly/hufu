package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kjelly/hufu/internal/config"
)

// applyProfile applies a named flag bundle from hufu.yaml `profiles:` to the
// current command's flags. Precedence is: explicit CLI flag > profile > default,
// achieved by skipping any flag the user already set (flag.Changed). Flag values
// are stored as strings (or string lists for allowlisted repeatable flags) the
// flag itself parses, so type handling is automatic. A flag named in the profile
// that this command does not define is reported as an error rather than silently
// ignored, so typos surface early.
//
// worker-model is the one keyed flag: see applyProfileWorkerModels.
func applyProfile(cmd *cobra.Command) error {
	opts.profilePathNames = nil
	profileName := opts.profileName
	var diagnostics bytes.Buffer
	var cfg *config.Config
	if cmd.Name() == "run" && profileName == "" {
		explicitProfile := cmd.Flags().Changed("profile")
		if root := cmd.Root(); root != nil {
			explicitProfile = explicitProfile || root.PersistentFlags().Changed("profile")
		}
		if !explicitProfile {
			cfg = config.LoadConfigWithDiagnostics(&diagnostics)
			profileName = cfg.DefaultProfile
		}
	}
	if profileName != "" && cfg == nil {
		cfg = config.LoadConfigWithDiagnostics(&diagnostics)
	}
	if cfg == nil {
		return nil
	}
	defer func() {
		if flag := cmd.Flag("event-format"); flag != nil && flag.Value.String() == "jsonl" {
			for line := range bytes.SplitSeq(bytes.TrimSuffix(diagnostics.Bytes(), []byte("\n")), []byte("\n")) {
				if len(line) > 0 {
					writeJSONLStatusEvent(cmd.ErrOrStderr(), jsonStatusEvent{Type: "warning", Message: string(line), Time: time.Now().UTC().Format(time.RFC3339Nano)})
				}
			}
			return
		}
		_, _ = io.Copy(cmd.ErrOrStderr(), &diagnostics)
	}()
	return applyConfiguredProfile(cmd, cfg, profileName)
}

func applyNamedProfile(cmd *cobra.Command, profileName string) error {
	if profileName == "" {
		return nil
	}
	return applyConfiguredProfile(cmd, config.LoadConfig(), profileName)
}

func applyConfiguredProfile(cmd *cobra.Command, cfg *config.Config, profileName string) error {
	if profileName == "" {
		return nil
	}
	profile, ok := cfg.Profiles[profileName]
	if !ok {
		var names []string
		for name := range cfg.Profiles {
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return fmt.Errorf("profile %q not found: no profiles defined in hufu.yaml", profileName)
		}
		return fmt.Errorf("profile %q not found. Available: %s", profileName, strings.Join(names, ", "))
	}

	opts.profilePathNames = make(map[string][]string)

	// Resolve a flag by name against this command, then its root (for flags
	// bound on the root command while a subcommand is executing).
	lookup := func(name string) *pflag.FlagSet {
		if cmd.Flags().Lookup(name) != nil {
			return cmd.Flags()
		}
		if root := cmd.Root(); root != nil {
			if flag := root.Flags().Lookup(name); flag != nil {
				if len(flag.Annotations[profileCommandLocalFlag]) > 0 {
					return nil
				}
				return root.Flags()
			}
		}
		return nil
	}
	if ev, ok := profile["event-format"]; ok && !ev.IsList() && ev.Scalar() == "jsonl" {
		if fs := lookup("event-format"); fs != nil && !fs.Changed("event-format") {
			// Select framing before validating the rest of the profile.
			if err := fs.Set("event-format", "jsonl"); err != nil {
				return err
			}
		}
	}

	// Capture this before any profile value is applied: fs.Set marks a flag
	// changed, and a profile `model` sorts before `worker-model`.
	explicitModel := false
	if fs := lookup("model"); fs != nil {
		explicitModel = fs.Changed("model")
	}
	explicitTeamSelection := false
	for _, name := range []string{"team", "agent-team", "default", "auto-team"} {
		if fs := lookup(name); fs != nil && fs.Changed(name) {
			value := fs.Lookup(name).Value.String()
			explicitTeamSelection = explicitTeamSelection || (value != "" && value != "false")
		}
	}

	// Apply in sorted key order for deterministic behavior.
	keys := make([]string, 0, len(profile))
	for k := range profile {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, name := range keys {
		fs := lookup(name)
		if fs == nil {
			return fmt.Errorf("profile %q sets unknown flag %q", profileName, name)
		}
		if explicitTeamSelection && !fs.Changed(name) {
			switch name {
			case "team", "agent-team", "default", "auto-team":
				continue
			}
		}
		val := profile[name]
		if name == workerModelFlag {
			if val.IsList() {
				if explicitModel {
					continue
				}
				return profileFlagError(cfg.ProfileSource(profileName), profileName, "--"+name, "list values are not supported")
			}
			if err := applyProfileWorkerModels(fs, profileName, val.Scalar(), explicitModel); err != nil {
				return err
			}
			continue
		}
		if fs.Changed(name) {
			continue // explicit CLI flag wins
		}
		if err := applyProfileFlag(fs, cfg.ProfileSource(profileName), profileName, name, val); err != nil {
			return err
		}
		if profilePathExpandedFlags[name] {
			opts.profilePathNames[name] = val.Values()
		}
	}
	// JSONL is a framing contract on diagnostics as well as status events.
	// A profile may itself select JSONL, so inspect the now-resolved command
	// flag instead of only the package-level runtime snapshot.
	if flag := cmd.Flags().Lookup("event-format"); flag == nil || flag.Value.String() != "jsonl" {
		_, err := fmt.Fprintf(cmd.ErrOrStderr(), "%s Applied profile %s\n", dimStyle.Render("·"), boldStyle.Render(profileName))
		return err
	}
	return nil
}

// Command-local root flags cannot be set by profiles of unrelated subcommands.
const profileCommandLocalFlag = "hufu.profile.command-local"

const workerModelFlag = "worker-model"

var profilePathExpandedFlags = map[string]bool{
	"workspace": true, "workspace-root": true, "allow-path": true,
	"input-file": true,
	"var-file":   true,
}

var profileListFlags = map[string]bool{
	"input-file": true,
	"var-file":   true,
}

func applyProfileFlag(fs *pflag.FlagSet, source, profileName, name string, val config.ProfileValue) error {
	if name == "allow-path" {
		return applyProfileAllowPaths(fs, source, profileName, val.Values())
	}
	if val.IsList() {
		if !profileListFlags[name] {
			return profileFlagError(source, profileName, "--"+name, "list values are not supported")
		}
		items := val.Values()
		if len(items) == 0 {
			return profileFlagError(source, profileName, "--"+name, "list must not be empty")
		}
		// Validate and expand every item before mutating flags or provenance
		// so a malformed later entry never leaves partial inputs applied.
		expandedItems := make([]string, len(items))
		for i, raw := range items {
			expanded, err := config.ExpandConfigPath(raw, config.PathExpandContext{
				Source:  source,
				Profile: profileName,
				Field:   fmt.Sprintf("--%s[%d]", name, i+1),
			})
			if err != nil {
				return err
			}
			expandedItems[i] = expanded
		}
		for i, expanded := range expandedItems {
			if err := fs.Set(name, expanded); err != nil {
				return fmt.Errorf("profile %q: invalid value for --%s[%d]: %w", profileName, name, i+1, err)
			}
		}
		return nil
	}
	value := val.Scalar()
	if name == "input" && strings.HasPrefix(value, "@") {
		// The flag would forward the file to --input-file, bypassing that
		// key's path expansion and CLI override.
		return profileFlagError(source, profileName, "--"+name, "@file is only supported on the command line; use input-file")
	}
	if profilePathExpandedFlags[name] {
		expanded, err := config.ExpandConfigPath(value, config.PathExpandContext{
			Source:  source,
			Profile: profileName,
			Field:   "--" + name,
		})
		if err != nil {
			return err
		}
		value = expanded
	}
	if err := fs.Set(name, value); err != nil {
		return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, name, err)
	}
	return nil
}

// Each occurrence has pflag StringSlice CSV syntax. Split before expanding
// so a comma or quote in an environment value cannot create another grant.
func applyProfileAllowPaths(fs *pflag.FlagSet, source, profile string, values []string) error {
	if len(values) == 0 {
		return profileFlagError(source, profile, "--allow-path", "list must not be empty")
	}
	var paths []string
	for i, raw := range values {
		field := fmt.Sprintf("--allow-path[%d]", i+1)
		items, err := csv.NewReader(strings.NewReader(raw)).Read()
		if err != nil {
			return profileFlagError(source, profile, field, "expected a non-empty CSV path list")
		}
		for _, item := range items {
			path, err := config.ExpandConfigPath(strings.TrimSpace(item), config.PathExpandContext{Source: source, Profile: profile, Field: field})
			if err != nil {
				return err
			}
			paths = append(paths, path)
		}
	}
	// Let pflag mark the flag changed only after every item is valid.
	var encoded bytes.Buffer
	w := csv.NewWriter(&encoded)
	if err := w.WriteAll([][]string{paths}); err != nil {
		return err
	}
	return fs.Set("allow-path", encoded.String())
}

func profileFlagError(source, profileName, field, msg string) error {
	var parts []string
	if profileName != "" {
		parts = append(parts, fmt.Sprintf("profile %q", profileName))
	}
	if field != "" {
		parts = append(parts, field)
	}
	if source != "" {
		parts = append(parts, fmt.Sprintf("in %s", source))
	}
	if len(parts) > 0 {
		return fmt.Errorf("%s: %s", strings.Join(parts, " "), msg)
	}
	return fmt.Errorf("%s", msg)
}

// applyProfileWorkerModels merges a profile's worker-model entries into the
// --worker-model flag by agent instead of skipping the whole flag when the
// CLI set it: explicit CLI entries replace profile entries for the same agent
// and every other profile entry is kept. An explicit CLI --model outranks all
// profile worker entries, so they are ignored (unparsed) in that case; this
// keeps `-m` meaning "use this worker target for this run".
func applyProfileWorkerModels(fs *pflag.FlagSet, profileName, value string, explicitModel bool) error {
	if explicitModel {
		return nil
	}
	profileEntries, err := parseWorkerModelOverrides([]string{value})
	if err != nil {
		return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, workerModelFlag, err)
	}
	if !fs.Changed(workerModelFlag) {
		if err := fs.Set(workerModelFlag, value); err != nil {
			return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, workerModelFlag, err)
		}
		return nil
	}
	cliValues, err := fs.GetStringSlice(workerModelFlag)
	if err != nil {
		return fmt.Errorf("read --%s: %w", workerModelFlag, err)
	}
	cliEntries, err := parseWorkerModelOverrides(cliValues)
	if err != nil {
		return err
	}
	list, ok := fs.Lookup(workerModelFlag).Value.(pflag.SliceValue)
	if !ok {
		return fmt.Errorf("--%s is not a list flag", workerModelFlag)
	}
	merged := mergeWorkerModelOverrides(profileEntries, cliEntries)
	if err := list.Replace(formatWorkerModelOverrides(merged)); err != nil {
		return fmt.Errorf("merge profile %q into --%s: %w", profileName, workerModelFlag, err)
	}
	return nil
}
