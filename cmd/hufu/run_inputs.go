package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/team"
)

func registerRunInputFlags(flags *pflag.FlagSet, inputs, files *[]string) {
	flags.StringArrayVarP(inputs, "input", "i", nil, "Set a typed input (name=value or name=JSON) or read @file (YAML/JSON mapping, repeatable)")
	flags.StringArrayVar(files, "input-file", nil, "Read typed run inputs from a JSON or YAML mapping (repeatable)")
	input := flags.Lookup("input")
	input.Value = runInputValue{Value: input.Value, flags: flags}
}

type runInputValue struct {
	pflag.Value
	flags *pflag.FlagSet
}

func (v runInputValue) Set(arg string) error {
	path, file := strings.CutPrefix(arg, "@")
	if !file {
		return v.Value.Set(arg)
	}
	if path == "" {
		return fmt.Errorf("expected a file path after @")
	}
	// Set the real flag in argument order so it overrides profile files
	// before expansion and shares the invocation's single cached read.
	return v.flags.Set("input-file", path)
}

type qualifiedRunInputAssignment struct {
	teamName   string
	assignment team.RunInputAssignment
}

// parsedRunInputs is the parse of one invocation's --input and --input-file
// arguments, kept with the arguments it was read from.
type parsedRunInputs struct {
	flags, files []string
	assignments  []qualifiedRunInputAssignment
}

// invocationRunInputAssignments reads --input and --input-file once per
// invocation. Execution-policy admission and typed input resolution must see
// the same values: a one-shot source such as /dev/stdin cannot be read twice,
// and a file edited between two reads could make the typed input disagree with
// the models admitted into the frozen policy.
func invocationRunInputAssignments() ([]qualifiedRunInputAssignment, error) {
	if cached := opts.parsedInputs; cached == nil || !slices.Equal(cached.flags, opts.inputFlags) || !slices.Equal(cached.files, opts.inputFiles) {
		assignments, err := readRunInputAssignments(opts.inputFlags, opts.inputFiles)
		if err != nil {
			return nil, err
		}
		opts.parsedInputs = &parsedRunInputs{flags: slices.Clone(opts.inputFlags), files: slices.Clone(opts.inputFiles), assignments: assignments}
	}
	assignments := make([]qualifiedRunInputAssignment, len(opts.parsedInputs.assignments))
	for index, qualified := range opts.parsedInputs.assignments {
		qualified.assignment.RawValue = bytes.Clone(qualified.assignment.RawValue)
		assignments[index] = qualified
	}
	return assignments, nil
}

func configureRunInputAssignments(loadedTeams map[string]*teamContext) error {
	assignments, err := invocationRunInputAssignments()
	if err != nil {
		return err
	}
	byTeam := make(map[string][]team.RunInputAssignment, len(loadedTeams))
	for _, qualified := range assignments {
		teamName := strings.ToLower(strings.TrimSpace(qualified.teamName))
		if teamName == "" {
			matches := make([]string, 0, 1)
			for name, context := range loadedTeams {
				if context == nil || context.session == nil {
					continue
				}
				for _, definition := range context.session.RunInputDefinitions {
					if definition.Name == qualified.assignment.Name {
						matches = append(matches, name)
						break
					}
				}
			}
			if len(matches) == 1 {
				teamName = matches[0]
			} else if len(loadedTeams) == 1 {
				for name := range loadedTeams {
					teamName = name
				}
			} else {
				return fmt.Errorf("input_team_ambiguous: unqualified input %q does not uniquely match one selected team", qualified.assignment.Name)
			}
		}
		if _, ok := loadedTeams[teamName]; !ok {
			return fmt.Errorf("input_team_unknown: input %q targets unloaded team %q", qualified.assignment.Name, teamName)
		}
		byTeam[teamName] = append(byTeam[teamName], qualified.assignment)
	}
	for name, context := range loadedTeams {
		if context != nil && context.coordinator != nil {
			context.coordinator.SetRunInputAssignments(byTeam[name])
		}
	}
	return nil
}

// runInputModelRouteAssignments returns the explicit --input and --input-file
// values for the team's model-route inputs. The coordinator admits their
// models into the execution policy before it is frozen; configureRunInputAssignments
// later validates every input, including these, for the invocation.
func runInputModelRouteAssignments(teamName string, session *team.TeamSession) ([]team.RunInputAssignment, error) {
	routeInputs := make(map[string]struct{})
	for _, definition := range session.RunInputDefinitions {
		if definition.ModelRoutes {
			routeInputs[definition.Name] = struct{}{}
		}
	}
	if len(routeInputs) == 0 {
		return nil, nil
	}
	assignments, err := invocationRunInputAssignments()
	if err != nil {
		return nil, err
	}
	teamName = strings.ToLower(strings.TrimSpace(teamName))
	selected := make([]team.RunInputAssignment, 0, len(assignments))
	for _, qualified := range assignments {
		if qualified.teamName != "" && strings.ToLower(strings.TrimSpace(qualified.teamName)) != teamName {
			continue
		}
		if _, ok := routeInputs[qualified.assignment.Name]; ok {
			selected = append(selected, qualified.assignment)
		}
	}
	return selected, nil
}

func readRunInputAssignments(flags, files []string) ([]qualifiedRunInputAssignment, error) {
	assignments := make([]qualifiedRunInputAssignment, 0, len(flags))
	for index, flag := range flags {
		name, value, ok := strings.Cut(flag, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("invalid --input %q: expected name=value", flag)
		}
		teamName, inputName := splitQualifiedRunInputName(name)
		assignments = append(assignments, qualifiedRunInputAssignment{teamName: teamName, assignment: team.RunInputAssignment{
			Name: inputName, RawValue: []byte(value), Source: team.RunInputSourceCLI,
			Location: fmt.Sprintf("--input[%d]", index+1),
		}})
	}
	for _, path := range files {
		fileAssignments, err := readRunInputFile(path)
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, fileAssignments...)
	}
	return assignments, nil
}

func readRunInputFile(path string) ([]qualifiedRunInputAssignment, error) {
	// A profile-expanded path may hold environment values; name the value as
	// configured instead.
	name := path
	if configured, ok := profilePathNames[path]; ok {
		name = configured
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read --input-file %q: %w", name, config.PathErrorNamed(err, name))
	}
	var values map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&values); err != nil {
		if yamlErr := yaml.Unmarshal(data, &values); yamlErr != nil {
			return nil, fmt.Errorf("decode --input-file %q as JSON or YAML: %w", name, err)
		}
	} else {
		var trailing any
		if err := decoder.Decode(&trailing); err == nil {
			return nil, fmt.Errorf("decode --input-file %q: trailing JSON value is not allowed", name)
		} else if err != io.EOF {
			return nil, fmt.Errorf("decode --input-file %q trailing JSON: %w", name, err)
		}
	}
	if values == nil {
		return nil, fmt.Errorf("decode --input-file %q: top-level mapping is required", name)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	assignments := make([]qualifiedRunInputAssignment, 0, len(keys))
	for _, key := range keys {
		encoded, err := json.Marshal(values[key])
		if err != nil {
			return nil, fmt.Errorf("encode --input-file %q key %q: %w", name, key, err)
		}
		teamName, inputName := splitQualifiedRunInputName(key)
		assignments = append(assignments, qualifiedRunInputAssignment{teamName: teamName, assignment: team.RunInputAssignment{
			Name: inputName, RawValue: encoded, Source: team.RunInputSourceFile, Location: name + ":" + key,
		}})
	}
	return assignments, nil
}

func splitQualifiedRunInputName(value string) (string, string) {
	value = strings.TrimSpace(value)
	teamName, inputName, qualified := strings.Cut(value, "::")
	if !qualified {
		return "", value
	}
	return strings.ToLower(strings.TrimSpace(teamName)), strings.TrimSpace(inputName)
}
