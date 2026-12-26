package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
)

type commandGroupMetadata struct {
	ID, Title string
	Commands  []string
}

var commandGroups = []commandGroupMetadata{
	{ID: "execution", Title: "Execution", Commands: []string{"run", "chat"}},
	{ID: "team", Title: "Teams and readiness", Commands: []string{"team", "doctor", "init", "list"}},
	{ID: "progress", Title: "Progress and recovery", Commands: []string{"explain", "session", "inspect", "results", "status", "resume", "retry", "reconcile", "history"}},
	{ID: "experience", Title: "Context and skills", Commands: []string{"context", "skill", "install"}},
	{ID: "environment", Title: "Environment", Commands: []string{"config", "models", "version"}},
	{ID: "advanced", Title: "Advanced and diagnostics", Commands: []string{"audit", "decision", "improve", "eval", "debug", "terminal", "migrate", "mcp", "completion", "__complete", "examples", "help-flags"}},
}

type exampleMetadata struct {
	Section string
	Argv    string
}

var canonicalExamples = []exampleMetadata{
	{Section: "Quick start", Argv: "hufu doctor"},
	{Section: "Quick start", Argv: "hufu team create dev-team --wizard"},
	{Section: "Quick start", Argv: "hufu team check dev-team"},
	{Section: "Quick start", Argv: "hufu team capabilities dev-team --output json"},
	{Section: "Quick start", Argv: `hufu run --team dev-team -- "review this codebase"`},
	{Section: "Quick start", Argv: `hufu run --profile coding -- "implement the feature"`},
	{Section: "Typed run inputs", Argv: `hufu run -i @vars.yaml -i env=staging "執行任務"`},
	{Section: "Model selection", Argv: `hufu run --team dev-team -m local/qwen3:8b --worker-model coder=ollama/qwen3.5:27b --worker-model reviewer=ollama/qwen3.5:27b -- "implement feature X"`},
	{Section: "Model selection", Argv: `hufu run --team dev-team --profile coding-balanced -- "implement feature X"`},
	{Section: "Progress and recovery", Argv: "hufu inspect overview --workspace ./workspace/dev-team"},
	{Section: "Progress and recovery", Argv: "hufu inspect control-decisions --workspace ./workspace/dev-team"},
	{Section: "Progress and recovery", Argv: "hufu inspect semantic-retrieval --workspace ./workspace/dev-team"},
	{Section: "Progress and recovery", Argv: "hufu inspect routes run-123 --workspace ./workspace/dev-team --output json"},
	{Section: "Progress and recovery", Argv: "hufu inspect economics run-123 --workspace ./workspace/dev-team --output json"},
	{Section: "Progress and recovery", Argv: "hufu explain --team dev-team"},
	{Section: "Historical results", Argv: "hufu results list --team dev-team --all-branches"},
	{Section: "Historical results", Argv: "hufu result --team dev-team"},
	{Section: "Historical results", Argv: "hufu result --team dev-team --render markdown --theme light"},
	{Section: "Historical results", Argv: "hufu results runs --team dev-team --all-branches"},
	{Section: "Historical results", Argv: "hufu results final --team dev-team --all-branches"},
	{Section: "Historical results", Argv: `hufu results query "what did yesterday's review find?" --team dev-team`},
	{Section: "Historical results", Argv: "hufu results invocation inv-123 --team dev-team --all-branches"},
	{Section: "Progress and recovery", Argv: `hufu explain --ai "why did the task fail?" --model local/qwen3:8b`},
	{Section: "Progress and recovery", Argv: "hufu session status --workspace ./workspace/dev-team --team dev-team"},
	{Section: "Progress and recovery", Argv: "hufu status --workers --verbose --workspace ./workspace/dev-team"},
	{Section: "Progress and recovery", Argv: "hufu session resume --workspace ./workspace/dev-team --team dev-team --run run-123 --branch main"},
	{Section: "Progress and recovery", Argv: "hufu resume --workspace ./workspace/dev-team --branch main --run run-123 --repair-result 7 --dry-run --output json"},
	{Section: "Progress and recovery", Argv: "hufu resume --workspace ./workspace/dev-team --branch main --run run-123 --repair-result 7 --model ollama/original-model --report"},
	{Section: "Learning and publication", Argv: "hufu context learning --workspace ./workspace/dev-team --project project-id --team dev-team"},
	{Section: "Learning and publication", Argv: "hufu context promotion review --workspace ./workspace/dev-team --project project-id --team dev-team"},
	{Section: "Learning and publication", Argv: "hufu context conflicts list --workspace ./workspace/dev-team --project project-id --team dev-team"},
	{Section: "Learning and publication", Argv: "hufu context semantic status --workspace ./workspace/dev-team"},
	{Section: "Learning and publication", Argv: "hufu context semantic build --workspace ./workspace/dev-team --dry-run"},
	{Section: "Learning and publication", Argv: "hufu context semantic verify --workspace ./workspace/dev-team --strict"},
	{Section: "Automation", Argv: `hufu run --team dev-team --quiet --output json --event-format jsonl -- "run checks"`},
	{Section: "Automation", Argv: `hufu run --team ops-team --unattended -- "check service health"`},
	{Section: "Automation", Argv: "hufu mcp serve --workspace /path/to/workspace --session session-123 --branch main --run run-123"},
	{Section: "Display", Argv: `hufu run --team dev-team --tui --theme light --display-preset epaper -- "monitor a long task"`},
	{Section: "Display", Argv: "hufu chat --agent-team dev-team --ui chat"},
}

var cliFlagGroups = map[string][]string{
	"core":       {"team", "agent-team", "model", "worker-model", "coordinator-model", "default", "workspace", "workspace-root"},
	"execution":  {"route", "plan", "auto-skills", "steps", "dry-run", "timeout", "graceful-wrap-up-timeout", "max-rounds", "input", "input-file"},
	"output":     {"verbose", "quiet", "output", "event-format", "report", "think"},
	"safety":     {"rbash", "no-net", "force-mcp", "allow-path", "unattended", "auto-approve"},
	"security":   {"rbash", "no-net", "force-mcp", "allow-path", "direnv"},
	"unattended": {"unattended", "max-duration", "max-total-tokens", "auto-approve"},
	"display":    {"ui", "tui", "tui-compact", "display-mode", "theme", "display-preset", "no-color", "no-spinner", "no-summary"},
	"advanced":   {"provider-url", "provider-api-key", "profile", "var", "var-file", "template"},
}

// flagGroups is retained as the characterized package seam; both names point
// at the single metadata registry above.
var flagGroups = cliFlagGroups

func configureCommandDiscovery(root *cobra.Command) {
	for _, group := range commandGroups {
		root.AddGroup(&cobra.Group{ID: group.ID, Title: group.Title + ":"})
		for _, name := range group.Commands {
			if command, _, err := root.Find([]string{name}); err == nil && command != root {
				command.GroupID = group.ID
			}
		}
	}
	root.InitDefaultHelpCmd()
	showAll := false
	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(command *cobra.Command, args []string) {
		if command == root && !showAll {
			_ = renderCompactRootHelp(command.OutOrStdout())
			return
		}
		if command.Name() == "run" && !showAll {
			_ = renderCompactRunHelp(command.OutOrStdout())
			return
		}
		defaultHelp(command, args)
	})
	if help, _, err := root.Find([]string{"help"}); err == nil && help != root && help.Flags().Lookup("all") == nil {
		help.Flags().BoolVar(&showAll, "all", false, "Show every command group, including advanced commands")
	}
}

func renderCompactRootHelp(writer io.Writer) error {
	if _, err := fmt.Fprint(writer, "hufu discovers and runs agent teams that collaborate on tasks.\n\nRun a task: hufu run --team <name> -- \"<task>\"\n            hufu run --profile <name> -- \"<task>\"\n\nThe root hufu [prompt] command and --agent-team spelling are compatibility syntax.\n\n"); err != nil {
		return err
	}
	for _, group := range commandGroups {
		if group.ID == "advanced" {
			continue
		}
		if _, err := fmt.Fprintf(writer, "%-24s %s\n", group.Title, strings.Join(group.Commands, "  ")); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(writer, "\nAdvanced tools: audit / decision / improve / eval / debug / terminal / migrate\nAll commands: hufu help --all\nExamples: hufu examples\nFlag groups: hufu help-flags <group>\n")
	return err
}

func renderCompactRunHelp(writer io.Writer) error {
	_, err := fmt.Fprint(writer, `Run a task with one agent team.

Usage:
  hufu run [flags] -- "<task>"

Examples:
  hufu run --team dev-team -- "review this codebase"
  hufu run --profile coding -- "implement the feature"
  hufu run -i @vars.yaml -i env=staging "執行任務"

Team selection:
  --team <name>       Select a team explicitly (recommended for scripts).
  --profile <name>    Apply a named profile from hufu.yaml; it may select the team.
  --default           Use the built-in team.
  --auto-team         Ask the model to choose a discovered team.
  --agent-team <name> Compatibility spelling for --team.
  With a TTY, omitting a team can open an interactive picker. Scripts should
  pass --team or a profile that names the team.

Common run options:
  -m, --model         Override the worker model.
  -i, --input         Repeat for name=value, name=JSON or @file (YAML/JSON mapping).
  --worker-model      Override one worker as agent=target.
  -w, --workspace     Use an exact team workspace.
  --plan              Require plan-first execution.
  --dry-run           Preview without executing agents.
  -q, --quiet         Suppress status output.
  --output            Set final output to text or json.

Safety and automation:
  --no-net            Block network access for agent subprocesses.
  --force-mcp         Require MCP servers for execution.
  --rbash             Use restricted bash for the bash tool.
  --unattended        Run without human interaction.
  --max-duration      Limit total wall-clock seconds.
  --max-total-tokens  Limit cumulative LLM tokens.

More options: hufu help-flags <core|execution|output|safety|display|advanced>
All run flags: hufu help --all run
`)
	return err
}
