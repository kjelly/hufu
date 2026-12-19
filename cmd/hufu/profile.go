package main

import (
	"bytes"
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
// are stored as strings the flag itself parses, so type handling is automatic.
// A flag named in the profile that this command does not define is reported as
// an error rather than silently ignored, so typos surface early.
//
// worker-model is the one keyed flag: see applyProfileWorkerModels.
func applyProfile(cmd *cobra.Command) error {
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
	if val := profile["event-format"]; !val.IsList() && val.String() == "jsonl" {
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
		if name == workerModelFlag {
			if err := applyProfileWorkerModels(fs, profileName, profile[name], explicitModel); err != nil {
				return err
			}
			continue
		}
		if fs.Changed(name) {
			continue // explicit CLI flag wins
		}
		pv := profile[name]
		if pv.IsList() {
			if _, ok := fs.Lookup(name).Value.(pflag.SliceValue); !ok {
				return fmt.Errorf("profile %q: --%s does not accept a list value", profileName, name)
			}
		}
		for _, item := range pv.Values() {
			if profilePathExpandedFlags[name] {
				expanded, err := config.ExpandConfigPath(item, config.PathExpandContext{
					Source:  cfg.ProfileSource(profileName),
					Profile: profileName,
					Field:   "--" + name,
				})
				if err != nil {
					return err
				}
				if expanded != item {
					profilePathNames[expanded] = item
				}
				item = expanded
			}
			if err := fs.Set(name, item); err != nil {
				return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, name, err)
			}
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

// profilePathNames maps each path a profile expanded back to the value as
// configured, so file errors and input evidence name that value and never
// one holding substituted environment values.
var profilePathNames = map[string]string{}

var profilePathExpandedFlags = map[string]bool{
	"input-file": true,
	"var-file":   true,
}

// applyProfileWorkerModels merges a profile's worker-model entries into the
// --worker-model flag by agent instead of skipping the whole flag when the
// CLI set it: explicit CLI entries replace profile entries for the same agent
// and every other profile entry is kept. An explicit CLI --model outranks all
// profile worker entries, so they are ignored (unparsed) in that case; this
// keeps `-m` meaning "use this worker target for this run".
func applyProfileWorkerModels(fs *pflag.FlagSet, profileName string, value config.ProfileValue, explicitModel bool) error {
	if explicitModel {
		return nil
	}
	profileEntries, err := parseWorkerModelOverrides(value.Values())
	if err != nil {
		return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, workerModelFlag, err)
	}
	if !fs.Changed(workerModelFlag) {
		for _, item := range value.Values() {
			if err := fs.Set(workerModelFlag, item); err != nil {
				return fmt.Errorf("profile %q: invalid value for --%s: %w", profileName, workerModelFlag, err)
			}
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
