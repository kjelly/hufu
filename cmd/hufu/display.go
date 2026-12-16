package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"

	"github.com/kjelly/hufu/internal/config"
	contextstore "github.com/kjelly/hufu/internal/context"
	inspectpkg "github.com/kjelly/hufu/internal/inspect"
	hulog "github.com/kjelly/hufu/internal/log"
	"github.com/kjelly/hufu/internal/modelprofile"
	"github.com/kjelly/hufu/internal/notify"
	operatorpkg "github.com/kjelly/hufu/internal/operator"
	"github.com/kjelly/hufu/internal/team"
	"github.com/kjelly/hufu/internal/tools"
	tuipkg "github.com/kjelly/hufu/internal/tui"
	"github.com/kjelly/hufu/internal/utils"
)

// CLI styles. They are always built from tuipkg.NewCLIStyleSet so that
// output without color support (no TTY, NO_COLOR) carries no ANSI codes.
var (
	boldStyle, dimStyle, agentStyle, toolStyle, resultStyle, errStyle lipgloss.Style
	stepStyle, doneStyle, textStyle, thinkStyle, headerStyle          lipgloss.Style
	pendingIcon, progressIcon, pausedIcon, doneIcon, errorIcon        lipgloss.Style
	skipTagStyle, doneTagStyle, errTagStyle, teamStyle, wrapUpStyle   lipgloss.Style
)

func handleAskUserTUI(ctx context.Context, question, qtype string, opts []tools.AskUserTUIOption, allowAny bool) (string, bool) {
	if err := askUserMu.LockContext(ctx); err != nil {
		return "", false
	}
	defer askUserMu.Unlock()

	select {
	case <-ctx.Done():
		return "", false
	default:
	}

	p := activeTUIProgram.Load()
	if p == nil {
		return "", false
	}
	replyCh := make(chan string, 1)
	tuiOpts := make([]tuipkg.AskUserOption, len(opts))
	for i, o := range opts {
		tuiOpts[i] = tuipkg.AskUserOption{Label: o.Label, Value: o.Value}
	}
	p.Send(tuipkg.AskUserMsg{
		Question: question,
		Type:     qtype,
		Options:  tuiOpts,
		AllowAny: allowAny,
		ReplyCh:  replyCh,
	})
	select {
	case resp := <-replyCh:
		return resp, true
	case <-ctx.Done():
		p.Send(tuipkg.AskUserCancelMsg{})
		return "", false
	}
}

func init() {
	applyCLIStyles(tuipkg.NewCLIStyleSet(tuipkg.ThemeAuto, false, cliColorProfile()))
}

// cliColorProfile detects stdout's color support, as the Lip Gloss v1
// default renderer did.
func cliColorProfile() colorprofile.Profile {
	return colorprofile.Detect(os.Stdout, os.Environ())
}

func applyCLIStyles(styles tuipkg.CLIStyleSet) {
	boldStyle, dimStyle, agentStyle, toolStyle = styles.Bold, styles.Dim, styles.Agent, styles.Tool
	resultStyle, errStyle, stepStyle, doneStyle = styles.Result, styles.Error, styles.Step, styles.Done
	textStyle, thinkStyle, headerStyle = styles.Text, styles.Think, styles.Header
	pendingIcon, progressIcon, pausedIcon = styles.PendingIcon, styles.ProgressIcon, styles.PausedIcon
	doneIcon, errorIcon = styles.DoneIcon, styles.ErrorIcon
	skipTagStyle, doneTagStyle, errTagStyle = styles.SkipTag, styles.DoneTag, styles.ErrorTag
	teamStyle, wrapUpStyle = styles.Team, styles.WrapUp
}

var activeStatusFlusher struct {
	mu        sync.Mutex
	w         *lineWriter
	taskDisp  *taskDisplay
	skillDisp *skillDisplay
}

func setStatusFlusher(w *lineWriter, taskDisp *taskDisplay, skillDisp *skillDisplay) {
	activeStatusFlusher.mu.Lock()
	defer activeStatusFlusher.mu.Unlock()
	activeStatusFlusher.w = w
	activeStatusFlusher.taskDisp = taskDisp
	activeStatusFlusher.skillDisp = skillDisp
}

var askUserMu tools.PromptMutex

func init() {
	tools.SetOnAskUserTUI(handleAskUserTUI)

	// path_consent still uses ReleaseTerminal/RestoreTerminal (no native TUI dialog).
	tools.SetOnAskUserStart(func() {
		if p := activeTUIProgram.Load(); p != nil {
			if err := p.ReleaseTerminal(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to release terminal: %v\n", err)
			}
		}
	})

	tools.SetOnAskUserDone(func() {
		if p := activeTUIProgram.Load(); p != nil {
			if err := p.RestoreTerminal(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to restore terminal: %v\n", err)
			}
			return
		}
		// Non-TUI mode: flush any buffered display output.
		activeStatusFlusher.mu.Lock()
		w := activeStatusFlusher.w
		td := activeStatusFlusher.taskDisp
		sd := activeStatusFlusher.skillDisp
		activeStatusFlusher.mu.Unlock()
		if w != nil {
			w.flush()
		}
		if td != nil {
			td.refreshIfDirty()
		}
		if sd != nil {
			sd.refreshIfDirty()
		}
	})
}

// Shared status event dispatch — eliminates ~150 lines of duplication between
// setupStatusReporter and makeFileReporter.

// statusWriter is satisfied by both lineWriter and fileWriter.
type statusWriter interface {
	write(string)
}

// reporterState holds mutable text-buffering state shared by all status reporters.
type reporterState struct {
	currentAgent string
	textBuf      string
	thinkBuf     string
	thinkLabel   string
}

// dispatchStatusEvent renders a single StatusEvent to w, updating state in-place.
// Returns true when the event type was handled (written to w). Callers should
// handle unrecognized event types themselves.
func dispatchStatusEvent(w statusWriter, st *reporterState, event team.StatusEvent) {
	width := previewTerminalWidth(120)
	switch event.Type {
	case "runtime_validation":
		if phase, _ := event.Data["phase"].(string); phase != "completed" {
			w.write(dimStyle.Render(event.Message) + "\n")
		}
	case "task_result_ready":
		if opts.quietMode || opts.outputFormat == "json" {
			return
		}
		if identity := resultStatusIdentity(event); identity != nil {
			w.write(fmt.Sprintf("  Result ID: %s (team: %s, task: %s)\n  View: %s\n", identity.ResultID, safeResultsText(event.TeamName), identity.TaskID, team.HistoricalResultCommand(identity.ResultID, event.TeamName)))
			if identity.ImageCount > 0 {
				w.write("  Images: " + team.HistoricalResultImagesCommand(identity.ResultID, event.TeamName) + "\n")
			}
		}
	case "provider_quota":
		w.write(dimStyle.Render(event.Message) + "\n")
	case "model_profile_resolved":
		if event.ModelProfile != nil {
			profile := event.ModelProfile
			w.write(fmt.Sprintf("  %s model profile: %s/%s effective context %d (%s)\n", stepStyle.Render("│"), profile.Provider, profile.ModelID, profile.Effective.Value, profile.Effective.Source))
		}
	case "context_window_admission", "context_window_compaction_committed", "context_window_downshift":
		if event.ContextWindowTelemetry != nil {
			telemetry := event.ContextWindowTelemetry
			w.write(fmt.Sprintf("  %s context window: %s (%s, requested %d / available %d)\n", stepStyle.Render("│"), telemetry.Phase, telemetry.Decision, telemetry.RequestedTokens, telemetry.AvailableTokens))
		}
	case "failure":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		if failure := failureEventFromStatus(event); failure != nil {
			w.write(errStyle.Render("✗ failure") + "\n" + team.RenderFailureText(failure) + "\n")
		} else if event.Message != "" {
			w.write(errStyle.Render("✗ "+event.Message) + "\n")
		}
		flushThink(w, st)

	case "warning":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(errStyle.Render("⚠ "+event.Message) + "\n")
		flushThink(w, st)

	case "start":
		if st.currentAgent != "" && st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		flushThink(w, st)
		st.currentAgent = event.Agent
		w.write(fmt.Sprintf("\n%s %s %s\n",
			headerStyle.Render("▶"),
			formatAgentLabel(event),
			dimStyle.Render("— "+event.Message),
		))

	case "step":
		label := event.Message
		if event.Step > 0 {
			label = fmt.Sprintf("step %d", event.Step)
		}
		w.write(fmt.Sprintf("  %s %s\n",
			stepStyle.Render("│"),
			stepStyle.Render(label),
		))

	case "codex_activity":
		firstPrefix := codexActivityPrefix(width, false)
		continuationPrefix := codexActivityPrefix(width, true)
		label := fitCodexActivityLabel(event, max(width-lipgloss.Width(firstPrefix)-2, 0))
		firstPayloadWidth := width - lipgloss.Width(firstPrefix)
		if label != "" {
			firstPayloadWidth -= lipgloss.Width(label) + 1
		}
		continuationPayloadWidth := width - lipgloss.Width(continuationPrefix)
		lines := wrapPreviewLinesWithWidths(event.Message, firstPayloadWidth, continuationPayloadWidth, 20)
		for i, line := range lines {
			if i == 0 {
				if label != "" {
					w.write(firstPrefix + label + " " + dimStyle.Render(line) + "\n")
				} else {
					w.write(firstPrefix + dimStyle.Render(line) + "\n")
				}
				continue
			}
			w.write(continuationPrefix + dimStyle.Render(line) + "\n")
		}

	case "action_started", "action_progress", "action_completed", "action_failed":
		w.write(fmt.Sprintf("  %s %s action %s\n", stepStyle.Render("│"), formatAgentLabel(event), dimStyle.Render(event.Message)))

	case "verify_start":
		w.write(fmt.Sprintf("  %s %s %s\n",
			stepStyle.Render("│"),
			formatAgentLabel(event),
			dimStyle.Render("verify "+event.Message),
		))

	case "verify_done":
		w.write(fmt.Sprintf("  %s %s %s\n",
			doneStyle.Render("✓"),
			formatAgentLabel(event),
			doneStyle.Render("verify passed"),
		))

	case "verify_error":
		w.write(fmt.Sprintf("  %s %s %s\n",
			errStyle.Render("✗"),
			formatAgentLabel(event),
			errStyle.Render(event.Message),
		))

	case "tool_call":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		argsPreview := formatToolArgs(event.ToolName, event.ToolArgs)
		w.write(fmt.Sprintf("  %s %s %s %s\n",
			toolStyle.Render("⟹"),
			formatAgentLabel(event),
			toolStyle.Render("›"),
			toolStyle.Render(event.ToolName),
		))
		if argsPreview != "" {
			for _, line := range wrapPreviewLines(argsPreview, max(width-4, 20), 4) {
				w.write(fmt.Sprintf("    %s\n", dimStyle.Render(line)))
			}
		}
		flushThink(w, st)

	case "tool_result":
		if event.ToolResult != "" {
			resultPreview := strings.Join(wrapPreviewLines(event.ToolResult, max(width-4, 20), 4), "\n    ")
			w.write(fmt.Sprintf("  %s %s %s %s\n    %s\n",
				doneStyle.Render("✓"),
				formatAgentLabel(event),
				toolStyle.Render("›"),
				toolStyle.Render(event.ToolName),
				resultStyle.Render(resultPreview),
			))
		} else {
			w.write(fmt.Sprintf("  %s %s %s %s\n",
				doneStyle.Render("✓"),
				formatAgentLabel(event),
				toolStyle.Render("›"),
				toolStyle.Render(event.ToolName),
			))
		}
		flushThink(w, st)

	case "text":
		st.textBuf += event.Message

	case "done":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		timingStr := ""
		if event.Duration > 0 {
			timingStr = formatTimingBreakdown(event.Duration, event.ModelTime, event.ToolTime)
		}
		if timingStr != "" {
			w.write(fmt.Sprintf("%s %s %s %s\n",
				doneStyle.Render("✓"),
				formatAgentLabel(event),
				doneStyle.Render(completionLabel(event)),
				dimStyle.Render(timingStr),
			))
		} else {
			w.write(fmt.Sprintf("%s %s %s\n",
				doneStyle.Render("✓"),
				formatAgentLabel(event),
				doneStyle.Render(completionLabel(event)),
			))
		}
		flushThink(w, st)
		st.currentAgent = ""

	case "wrap_up_phase":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("\n%s %s\n\n",
			wrapUpStyle.Render("⏹"),
			boldStyle.Render(strings.ToUpper(event.Message)),
		))
		flushThink(w, st)

	case "budget_exceeded":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("\n%s %s\n\n",
			wrapUpStyle.Render("⏹"),
			errStyle.Render("budget exceeded: "+event.Message),
		))
		flushThink(w, st)

	case "needs_human":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("\n%s %s\n\n",
			errStyle.Render("⚠"),
			errStyle.Render("needs human: "+event.Message),
		))
		flushThink(w, st)

	case "task_timeout":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		timingStr := ""
		if event.Duration > 0 {
			timingStr = formatTimingBreakdown(event.Duration, event.ModelTime, event.ToolTime)
		}
		if timingStr != "" {
			w.write(fmt.Sprintf("%s %s: %s %s\n",
				errStyle.Render("⌛"),
				formatAgentLabel(event),
				errStyle.Render(event.Message),
				dimStyle.Render(timingStr),
			))
		} else {
			w.write(fmt.Sprintf("%s %s: %s\n",
				errStyle.Render("⌛"),
				formatAgentLabel(event),
				errStyle.Render(event.Message),
			))
		}
		flushThink(w, st)

	case "error":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		timingStr := ""
		if event.Duration > 0 {
			timingStr = formatTimingBreakdown(event.Duration, event.ModelTime, event.ToolTime)
		}
		if timingStr != "" {
			w.write(fmt.Sprintf("%s %s: %s %s\n",
				errStyle.Render("✗"),
				formatAgentLabel(event),
				errStyle.Render(event.Message),
				dimStyle.Render(timingStr),
			))
		} else {
			w.write(fmt.Sprintf("%s %s: %s\n",
				errStyle.Render("✗"),
				formatAgentLabel(event),
				errStyle.Render(event.Message),
			))
		}
		flushThink(w, st)

	case "plan_approved":
		w.write(fmt.Sprintf("%s %s\n",
			doneStyle.Render("✓"),
			dimStyle.Render(event.Message),
		))

	case "loop_warning":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("%s %s\n",
			errStyle.Render("⚠ LOOP"),
			errStyle.Render(event.Message),
		))
		flushThink(w, st)

	case "sidecar_call":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		label := "sidecar"
		if event.Agent != "" {
			label = fmt.Sprintf("sidecar/%s", event.Agent)
		}
		msg := event.Message
		if msg == "summarize" {
			msg = "summarizing output"
		}
		w.write(fmt.Sprintf("%s %s %s\n",
			dimStyle.Render("⟐"),
			dimStyle.Render(label),
			dimStyle.Render(msg),
		))
		flushThink(w, st)

	case "cache_hit":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("%s %s %s %s\n",
			dimStyle.Render("⟐"),
			agentStyle.Render(event.Agent),
			doneStyle.Render("✓ cached"),
			dimStyle.Render(utils.TruncateLine(event.Message, 60)),
		))
		flushThink(w, st)

	case "skill_auto_loaded":
		if st.textBuf != "" {
			w.write(flushText(st.currentAgent, st.textBuf))
			st.textBuf = ""
		}
		w.write(fmt.Sprintf("%s %s auto-loaded: %s\n",
			dimStyle.Render("⟐"),
			agentStyle.Render(event.Agent),
			doneStyle.Render(event.SkillName),
		))
		flushThink(w, st)

	case "think_skills":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 skills"),
			dimStyle.Render(event.Message),
		))

	case "think_skill_detail":
		w.write(fmt.Sprintf("%s   %s — %s\n",
			thinkStyle.Render("💭"),
			agentStyle.Render(event.Agent),
			dimStyle.Render(utils.TruncateLine(event.Message, 80)),
		))

	case "think_agents":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 agents"),
			dimStyle.Render(event.Message),
		))

	case "think_prompt":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 prompt"),
			dimStyle.Render(event.Message),
		))

	case "think_prompt_dump":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 prompt"),
			dimStyle.Render(event.Message),
		))

	case "think_delegation":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 delegate"),
			dimStyle.Render(event.Message),
		))

	case "think_sidecar":
		w.write(fmt.Sprintf("%s %s\n",
			thinkStyle.Render("💭 sidecar"),
			dimStyle.Render(event.Message),
		))

	case "think_text", "reasoning":
		if st.thinkLabel == "" {
			st.thinkLabel = formatAgentLabel(event)
		}
		st.thinkBuf += event.Message
		if st.thinkLabel == "" && event.Agent != "" {
			st.thinkLabel = agentStyle.Render(event.Agent)
		}
	}
}

func failureEventFromStatus(event team.StatusEvent) *team.FailureEventPayload {
	if event.Data == nil {
		return nil
	}
	switch value := event.Data["failure_event"].(type) {
	case *team.FailureEventPayload:
		return value
	case team.FailureEventPayload:
		copy := value
		return &copy
	default:
		return nil
	}
}

type lineWriter struct {
	mu  sync.Mutex
	buf []string
}

func (w *lineWriter) write(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if tools.IsAskUserActive() {
		w.buf = append(w.buf, s)
		return
	}
	if len(w.buf) > 0 {
		for _, b := range w.buf {
			fmt.Fprint(os.Stderr, b)
		}
		w.buf = w.buf[:0]
	}
	fmt.Fprint(os.Stderr, s)
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range w.buf {
		fmt.Fprint(os.Stderr, b)
	}
	w.buf = w.buf[:0]
}

type taskDisplay struct {
	mu      sync.Mutex
	w       *lineWriter
	tracker *team.TaskTracker
	redraw  bool
	lines   int
	dirty   bool
}

func newTaskDisplay(w *lineWriter, tracker *team.TaskTracker) *taskDisplay {
	return &taskDisplay{
		w:       w,
		tracker: tracker,
		redraw:  shouldRedrawTaskDisplay(opts.displayMode, term.IsTerminal(os.Stderr.Fd())),
	}
}

func shouldRedrawTaskDisplay(mode string, stderrIsTerminal bool) bool {
	switch mode {
	case "terminal":
		return true
	case "plain":
		return false
	default:
		return stderrIsTerminal
	}
}

func (d *taskDisplay) render() {
	d.mu.Lock()
	defer d.mu.Unlock()

	todoItems := d.tracker.TodoList().Items()
	if len(todoItems) == 0 {
		return
	}

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── TODO ───"))
	b.WriteString("\n")

	for _, t := range todoItems {
		var icon string
		var desc string
		var tag string
		switch t.Status {
		case team.TaskPending:
			icon = pendingIcon.Render("○")
			desc = dimStyle.Render(t.Desc)
		case team.TaskInProgress:
			icon = progressIcon.Render("◑")
			desc = t.Desc
		case team.TaskVerifying:
			icon = progressIcon.Render("◔")
			desc = t.Desc
		case team.TaskDone:
			icon = doneIcon.Render("●")
			desc = dimStyle.Render(t.Desc)
			tag = doneTagStyle.Render(" [DONE]")
		case team.TaskError:
			icon = errorIcon.Render("✗")
			if failure := team.FailureDisplayText(t); failure != "" {
				desc = errStyle.Render(utils.TruncateLine(strings.ReplaceAll(failure, "\n", " | "), 120))
			} else {
				desc = dimStyle.Render(t.Desc)
			}
			tag = errTagStyle.Render(" [ERROR]")
		case team.TaskBlocked:
			icon = errorIcon.Render("⚠")
			if failure := team.FailureDisplayText(t); failure != "" {
				desc = errStyle.Render(utils.TruncateLine(strings.ReplaceAll(failure, "\n", " | "), 120))
			} else {
				desc = dimStyle.Render(t.Desc)
			}
			tag = errTagStyle.Render(" [BLOCKED]")
		case team.TaskSkipped:
			icon = dimStyle.Render("—")
			desc = dimStyle.Render(t.Desc)
			tag = skipTagStyle.Render(" [SKIP]")
		case team.TaskPaused:
			icon = pausedIcon.Render("◐")
			desc = dimStyle.Render(t.Desc)
			tag = skipTagStyle.Render(" [WAITING]")
		}
		agentLabel := agentStyle.Render(t.Agent)
		if t.Model != "" {
			agentLabel = fmt.Sprintf("%s %s", agentStyle.Render(t.Agent), dimStyle.Render("["+t.Model+"]"))
		}
		if len(t.DependsOn) > 0 && (t.Status == team.TaskPending || t.Status == team.TaskInProgress) {
			tag = dimStyle.Render(" [after:"+strings.Join(t.DependsOn, ",")+"]") + tag
		}
		timeStr := formatTodoItemTime(t)
		fmt.Fprintf(&b, "  %s %s %s %s%s %s\n", icon, dimStyle.Render(t.ID+"."), agentLabel, desc, tag, dimStyle.Render(timeStr))
	}

	d.w.write(b.String())
	d.lines = len(todoItems) + 2
}

func (d *taskDisplay) clear() {
	if d.redraw && d.lines > 0 {
		d.w.write(fmt.Sprintf("\033[%dA\033[J", d.lines))
		d.lines = 0
	}
}

func configureOutputRendering() {
	noColor := shouldDisableColor(opts.noColorMode, opts.outputFormat, os.Getenv("NO_COLOR")) || opts.displayMode == "plain"
	themeValue := opts.themeMode
	if themeValue == "" {
		themeValue = config.LoadConfig().Presentation.Theme
	}
	if themeValue == "" {
		themeValue = string(tuipkg.ThemeAuto)
	}
	theme, err := tuipkg.ParseThemeMode(themeValue)
	if err != nil {
		theme = tuipkg.ThemeAuto
	}
	applyCLIStyles(tuipkg.NewCLIStyleSet(theme, noColor, cliColorProfile()))
}

func shouldDisableColor(noColor bool, format, noColorEnv string) bool {
	return noColor || noColorEnv != "" || format == "json"
}

func (d *taskDisplay) update() {
	if tools.IsAskUserActive() {
		d.mu.Lock()
		d.dirty = true
		d.mu.Unlock()
		return
	}
	d.clear()
	d.render()
}

func (d *taskDisplay) refreshIfDirty() {
	d.mu.Lock()
	dirty := d.dirty
	d.dirty = false
	d.mu.Unlock()
	if dirty {
		d.clear()
		d.render()
	}
}

func completionLabel(event team.StatusEvent) string {
	if event.RepairModel != "" && event.RepairModel != event.Model && event.RepairModel != event.ExecutionTarget {
		return "done (result submitted by " + event.RepairModel + ")"
	}
	return "done"
}

func formatAgentLabel(event team.StatusEvent) string {
	agent := ""
	if event.TeamName != "" && event.Agent != "" {
		agent = fmt.Sprintf("%s/%s", teamStyle.Render(event.TeamName), agentStyle.Render(event.Agent))
	} else if event.Agent != "" {
		agent = agentStyle.Render(event.Agent)
	}
	if event.Model != "" && agent != "" {
		return fmt.Sprintf("%s %s", agent, dimStyle.Render("["+event.Model+"]"))
	}
	return agent
}

func codexActivityPrefix(width int, continuation bool) string {
	prefix := "  " + stepStyle.Render("│") + " "
	if continuation {
		prefix += "   "
	}
	if width > lipgloss.Width(prefix) {
		return prefix
	}
	compactPrefix := stepStyle.Render("│ ")
	if width > lipgloss.Width(compactPrefix) {
		return compactPrefix
	}
	marker := stepStyle.Render("│")
	if width > lipgloss.Width(marker) {
		return marker
	}
	return ""
}

func fitCodexActivityLabel(event team.StatusEvent, width int) string {
	if width <= 0 {
		return ""
	}
	if label := formatAgentLabel(event); lipgloss.Width(label) <= width {
		return label
	}
	withoutModel := event
	withoutModel.Model = ""
	return ansi.Truncate(formatAgentLabel(withoutModel), width, "…")
}

func setupStatusReporter(w *lineWriter, coordinator *team.Coordinator, taskDisp *taskDisplay, skillDisp *skillDisplay, idleTimer *idleWarningTimer, notifier *notify.Notifier) {
	var mu sync.Mutex
	st := reporterState{}

	coordinator.SetStatusReporter(func(event team.StatusEvent) {
		mu.Lock()
		defer mu.Unlock()
		idleTimer.reset()
		idleTimer.ObserveAction(event)
		idleTimer.ObserveValidation(event)

		if notifier != nil {
			notifier.NotifyWithData(event.Type, event.Agent, event.Message, event.Output, event.Data)
		}

		if event.Model != "" {
			idleTimer.SetModel(event.Model)
		}

		// Handle events that are unique to the interactive reporter.
		switch event.Type {
		case "todos_updated":
			taskDisp.update()
			return
		case "skill_used":
			if skillDisp != nil {
				skillDisp.record(event.SkillName, event.Agent)
				skillDisp.update()
			}
		}
		dispatchStatusEvent(w, &st, event)

		// After certain events, refresh the task display.
		if event.Type == "start" || event.Type == "done" || event.Type == "error" {
			taskDisp.update()
		}
	})
}

type fileWriter struct {
	mu sync.Mutex
	f  *os.File
}

func (w *fileWriter) write(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		_, _ = fmt.Fprint(w.f, s)
	}
}

func newFileWriter(f *os.File) *fileWriter {
	return &fileWriter{f: f}
}

// makeFileReporter returns a StatusReporter that writes CLI-format log lines
// to the given file. It mirrors the output of setupStatusReporter but without
// idle timer, task panel, or skill panel.
func makeFileReporter(f *os.File) team.StatusReporter {
	var mu sync.Mutex
	w := newFileWriter(f)
	st := reporterState{}

	return func(event team.StatusEvent) {
		mu.Lock()
		defer mu.Unlock()
		dispatchStatusEvent(w, &st, event)
	}
}

func flushText(agentName, text string) string {
	if text == "" {
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return fmt.Sprintf("  %s %s\n",
		textStyle.Render("💬"),
		textStyle.Render(text),
	)
}

func flushThink(w statusWriter, st *reporterState) {
	trimmed := strings.TrimSpace(st.thinkBuf)
	if trimmed == "" {
		st.thinkBuf = ""
		st.thinkLabel = ""
		return
	}
	label := st.thinkLabel
	if label == "" {
		label = thinkStyle.Render("💭")
	} else {
		label = thinkStyle.Render("💭 " + label)
	}
	w.write(fmt.Sprintf("  %s\n", label))
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		w.write(fmt.Sprintf("    %s\n", dimStyle.Render(line)))
	}
	st.thinkBuf = ""
	st.thinkLabel = ""
}

func formatTimingBreakdown(total, modelTime, toolTime time.Duration) string {
	if total == 0 {
		return ""
	}
	totalStr := formatDuration(total)
	if toolTime > 0 && modelTime > 0 {
		return fmt.Sprintf("(%s: %s model + %s tools)", totalStr, formatDuration(modelTime), formatDuration(toolTime))
	}
	return fmt.Sprintf("(%s)", totalStr)
}

func formatTodoItemTime(t *team.TodoItem) string {
	if t.EndedAt.IsZero() {
		if t.StartedAt.IsZero() {
			return ""
		}
		return fmt.Sprintf("(%s)", formatDuration(time.Since(t.StartedAt)))
	}
	if t.StartedAt.IsZero() {
		return ""
	}
	if t.ModelTime > 0 || t.ToolTime > 0 {
		return formatTimingBreakdown(t.EndedAt.Sub(t.StartedAt), t.ModelTime, t.ToolTime)
	}
	return fmt.Sprintf("(%s)", formatDuration(t.EndedAt.Sub(t.StartedAt)))
}

func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	m := int(d.Minutes())
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm%ds", m, s)
}

func formatToolArgs(toolName, args string) string {
	if args == "" || args == "{}" {
		return ""
	}
	args = strings.TrimSpace(args)
	if toolName == "bash" {
		return args
	}
	args = strings.ReplaceAll(args, "\n", " ")
	return args
}

func previewTerminalWidth(fallback int) int {
	if cols := os.Getenv("COLUMNS"); cols != "" {
		if n, err := strconv.Atoi(cols); err == nil && n > 0 {
			return n
		}
	}
	if w, _, err := term.GetSize(os.Stderr.Fd()); err == nil && w > 0 {
		return w
	}
	if w, _, err := term.GetSize(os.Stdout.Fd()); err == nil && w > 0 {
		return w
	}
	return fallback
}

func wrapPreviewLines(text string, width, maxLines int) []string {
	return wrapPreviewLinesWithWidths(text, width, width, maxLines)
}

func wrapPreviewLinesWithWidths(text string, firstWidth, continuationWidth, maxLines int) []string {
	text = strings.TrimSpace(text)
	if text == "" || firstWidth <= 0 || continuationWidth <= 0 || maxLines <= 0 {
		return nil
	}

	var lines []string
	lineWidth := func(lineIndex int) int {
		if lineIndex == 0 {
			return firstWidth
		}
		return continuationWidth
	}
	for src := range strings.SplitSeq(text, "\n") {
		hasWord := false
		cur := ""
		curWidth := 0
		flush := func() bool {
			if cur == "" {
				return false
			}
			lines = append(lines, cur)
			cur = ""
			curWidth = 0
			return len(lines) >= maxLines
		}

		for word := range strings.FieldsSeq(src) {
			hasWord = true
			wordWidth := ansi.StringWidth(word)
			wordOffset := 0
			for wordOffset < wordWidth {
				width := lineWidth(len(lines))
				if width <= 0 {
					return truncatePreviewLines(lines, lineWidth)
				}
				if cur == "" {
					remainingWidth := wordWidth - wordOffset
					if remainingWidth <= width {
						cur = ansi.Cut(word, wordOffset, wordWidth)
						curWidth = remainingWidth
						wordOffset = wordWidth
						break
					}
					chunk := ansi.Cut(word, wordOffset, wordOffset+width)
					chunkWidth := ansi.StringWidth(chunk)
					if chunk == "" {
						wideChunk := ansi.Cut(word, wordOffset, wordOffset+2)
						wideWidth := ansi.StringWidth(wideChunk)
						if wideWidth == 0 {
							break
						}
						chunk = "?"
						chunkWidth = 1
						wordOffset += wideWidth
					} else {
						wordOffset += chunkWidth
					}
					cur = chunk
					curWidth = chunkWidth
					if wordOffset < wordWidth && flush() {
						return truncatePreviewLines(lines, lineWidth)
					}
					continue
				}
				remainingWidth := wordWidth - wordOffset
				if curWidth+1+remainingWidth <= width {
					cur += " " + ansi.Cut(word, wordOffset, wordWidth)
					curWidth += 1 + remainingWidth
					wordOffset = wordWidth
					break
				}
				if flush() {
					return truncatePreviewLines(lines, lineWidth)
				}
			}
		}

		if !hasWord {
			if len(lines) >= maxLines {
				return truncatePreviewLines(lines, lineWidth)
			}
			lines = append(lines, "")
			continue
		}
		if flush() {
			return truncatePreviewLines(lines, lineWidth)
		}
	}

	return lines
}

func truncatePreviewLines(lines []string, lineWidth func(int) int) []string {
	if len(lines) == 0 {
		return nil
	}
	lastIndex := len(lines) - 1
	width := lineWidth(lastIndex)
	if width <= 0 {
		return lines
	}
	tail := ansi.Truncate("...", width, "")
	lines[lastIndex] = ansi.Truncate(lines[lastIndex], width-ansi.StringWidth(tail), "") + tail
	return lines
}

type skillEntry struct {
	name   string
	count  int
	agents []string
}

type skillDisplay struct {
	mu     sync.Mutex
	w      *lineWriter
	skills map[string]*skillEntry
	lines  int
	dirty  bool
}

func newSkillDisplay(w *lineWriter) *skillDisplay {
	return &skillDisplay{
		w:      w,
		skills: make(map[string]*skillEntry),
	}
}

func (d *skillDisplay) record(name, agent string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := strings.ToLower(name)
	entry, ok := d.skills[key]
	if !ok {
		entry = &skillEntry{name: name}
		d.skills[key] = entry
	}
	entry.count++
	seen := false
	for _, a := range entry.agents {
		if a == agent {
			seen = true
			break
		}
	}
	if !seen {
		entry.agents = append(entry.agents, agent)
	}
	d.dirty = true
}

func (d *skillDisplay) render() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.skills) == 0 {
		return
	}

	ordered := make([]*skillEntry, 0, len(d.skills))
	for _, entry := range d.skills {
		ordered = append(ordered, entry)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].name < ordered[j].name
	})

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── SKILLS ───"))
	b.WriteString("\n")

	for _, entry := range ordered {
		agentList := strings.Join(entry.agents, ", ")
		fmt.Fprintf(&b, "  %s %-20s ×%-2d %s\n",
			doneStyle.Render("✓"),
			entry.name,
			entry.count,
			dimStyle.Render(agentList))
	}

	d.w.write(b.String())
	d.lines = len(ordered) + 2
}

func (d *skillDisplay) clear() {
	if d.lines > 0 {
		d.w.write(fmt.Sprintf("\033[%dA\033[J", d.lines))
		d.lines = 0
	}
}

func (d *skillDisplay) update() {
	if tools.IsAskUserActive() {
		return
	}
	d.clear()
	d.render()
}

func (d *skillDisplay) refreshIfDirty() {
	d.mu.Lock()
	dirty := d.dirty
	d.dirty = false
	d.mu.Unlock()
	if dirty {
		d.clear()
		d.render()
	}
}

func renderSkillSummary(entries []team.SkillUsageEntry) {
	if len(entries) == 0 {
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── SKILLS ───"))
	b.WriteString("\n")
	for _, entry := range entries {
		agentList := strings.Join(entry.Agents, ", ")
		fmt.Fprintf(&b, "  %s %-20s ×%-2d %s\n",
			doneStyle.Render("✓"),
			entry.Name,
			entry.Count,
			dimStyle.Render(agentList))
	}
	fmt.Fprint(os.Stderr, b.String())
}

func padRight(str string, width int) string {
	visibleWidth := lipgloss.Width(str)
	if visibleWidth >= width {
		return str
	}
	return str + strings.Repeat(" ", width-visibleWidth)
}

// ── TUI support ───────────────────────────────────────────────────────────────

// activeTUIProgram is non-nil when --tui mode is active. Set by runWithTUI before
// executeSegments goroutine starts; read by newCoordDisplay inside that goroutine.
var activeTUIProgram atomic.Pointer[tea.Program]

// coordDisplay holds display handles for one coordinator run. In TUI mode both
// idleTimer and taskDisp are nil; stopThinking stops background ticker goroutines.
// logFile receives CLI-format event log when TUI is active.
type coordDisplay struct {
	idleTimer    *idleWarningTimer
	taskDisp     *taskDisplay
	stopThinking func()
	logFile      *os.File
}

func (d *coordDisplay) stopTimer() {
	if d.idleTimer != nil {
		d.idleTimer.stop()
	}
	if d.stopThinking != nil {
		d.stopThinking()
	}
	if d.logFile != nil {
		_ = d.logFile.Close()
		d.logFile = nil
	}
}

func (d *coordDisplay) finalizeTasks() {
	if d.taskDisp != nil {
		d.taskDisp.update()
	}
}

// newCoordDisplay wires up the coordinator's status reporter. In TUI mode it
// attaches the TUI reporter plus a file-based CLI-format log; otherwise it
// creates the normal line-writer chain.
func newCoordDisplay(tc *teamContext) *coordDisplay {
	if p := activeTUIProgram.Load(); p != nil {
		tuiReporter, stopAll := makeTUIReporter(p)
		requestSnapshot, stopSnapshots := newTUISnapshotReporter(p, tc.session.Workspace)
		stopTUI := func() {
			stopAll()
			stopSnapshots()
		}

		// Open session log file for post-hoc traceability
		logPath := filepath.Join(tc.session.Workspace, "execution_trace.log")
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			hulog.Printf("warning: cannot create session log %q: %v", logPath, err)
		}
		fileRep := makeFileReporter(logFile)

		compositeReporter := func(event team.StatusEvent) {
			tuiReporter(event)
			if isTUISnapshotRefreshEvent(event.Type) {
				requestSnapshot()
			}
			fileRep(event)
		}
		if tc.notifier != nil {
			orig := compositeReporter
			compositeReporter = func(event team.StatusEvent) {
				orig(event)
				tc.notifier.NotifyWithData(event.Type, event.Agent, event.Message, event.Output, event.Data)
			}
		}

		tc.coordinator.SetStatusReporter(compositeReporter)
		requestSnapshot()
		return &coordDisplay{stopThinking: stopTUI, logFile: logFile}
	}
	if opts.eventFormat == "jsonl" {
		tc.coordinator.SetStatusReporter(makeJSONLReporter(tc.notifier))
		return &coordDisplay{}
	}
	w := &lineWriter{}
	idleTimer := newIdleWarningTimer(w, 30*time.Second)

	taskDisp := newTaskDisplay(w, tc.coordinator.TaskTracker())
	skillDisp := newSkillDisplay(w)
	setupStatusReporter(w, tc.coordinator, taskDisp, skillDisp, idleTimer, tc.notifier)
	setStatusFlusher(w, taskDisp, skillDisp)
	return &coordDisplay{idleTimer: idleTimer, taskDisp: taskDisp}
}

func isTUISnapshotRefreshEvent(eventType string) bool {
	switch eventType {
	case "todos_updated", "plan_approved", "wrap_up_phase", "done", "error", "terminal_started":
		return true
	default:
		return false
	}
}

func newTUISnapshotReporter(program *tea.Program, workspace string) (func(), func()) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan uint64, 1)
	var latestGeneration atomic.Uint64
	var requestMu sync.Mutex
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case generation := <-requests:
				queryCtx, queryCancel := context.WithTimeout(ctx, time.Second)
				envelope, err := inspectpkg.InspectOverview(queryCtx, inspectpkg.InspectQuery{Workspace: workspace})
				if err != nil || envelope == nil {
					if generation == latestGeneration.Load() && ctx.Err() == nil {
						program.Send(tuipkg.OperatorSnapshotUnavailableMsg{Generation: generation})
					}
					queryCancel()
					continue
				}
				data, ok := envelope.Data.(inspectpkg.OverviewData)
				if ok && data.Snapshot != nil && generation == latestGeneration.Load() {
					program.Send(tuipkg.OperatorSnapshotMsg{Generation: generation, Snapshot: *data.Snapshot})
					details := loadTUIOperatorDetails(queryCtx, workspace, *data.Snapshot)
					if generation == latestGeneration.Load() {
						details.Generation = generation
						program.Send(details)
					}
				} else if generation == latestGeneration.Load() && ctx.Err() == nil {
					program.Send(tuipkg.OperatorSnapshotUnavailableMsg{Generation: generation})
				}
				queryCancel()
			}
		}
	})
	request := func() {
		generation := latestGeneration.Add(1)
		requestMu.Lock()
		defer requestMu.Unlock()
		select {
		case <-requests:
		default:
		}
		requests <- generation
	}
	stop := func() {
		cancel()
		workers.Wait()
	}
	return request, stop
}

func loadTUIOperatorDetails(ctx context.Context, workspace string, snapshot operatorpkg.OperatorSnapshot) tuipkg.OperatorDetailsMsg {
	details := tuipkg.OperatorDetailsMsg{
		Evidence:        tuipkg.OperatorEvidenceDetail{ManifestStatus: "unavailable", Verdict: "unavailable", Acceptance: "unavailable"},
		Promotions:      []tuipkg.OperatorPromotionDetail{},
		PromotionStatus: "unavailable",
	}
	evidenceEnvelope, err := inspectpkg.InspectEvidence(ctx, inspectpkg.InspectQuery{
		Workspace: workspace, RunID: snapshot.Scope.RunID, BranchID: snapshot.Scope.BranchID,
	})
	if err == nil && evidenceEnvelope != nil {
		if evidence, ok := evidenceEnvelope.Data.(inspectpkg.EvidenceData); ok {
			details.Evidence = tuipkg.OperatorEvidenceDetail{
				Available:      true,
				ManifestStatus: evidence.Manifest.Status,
				Verdict:        evidence.Verification.Verdict,
				Acceptance:     evidence.Acceptance,
				Requirements:   len(evidence.Requirements),
				Artifacts:      len(evidence.ArtifactRefs),
				Findings:       len(evidence.Findings),
			}
		}
	}
	if hub, err := inspectpkg.LoadWorkerAttempts(ctx, workspace, nil, time.Now()); err == nil {
		details.Attempts = tuiAttemptDetails(hub.Attempts)
	}
	if snapshot.Scope.ProjectID == "" || snapshot.Scope.TeamName == "" {
		return details
	}
	repo, err := contextstore.OpenSQLiteReadOnly(filepath.Join(workspace, "context.sqlite"))
	if err != nil {
		return details
	}
	defer func() { _ = repo.Close() }()
	proposals, err := repo.ListPromotions(ctx, snapshot.Scope.ProjectID, snapshot.Scope.TeamName)
	if err != nil {
		return details
	}
	details.PromotionStatus = "available"
	details.PromotionTotal = len(proposals)
	const promotionDisplayLimit = 100
	if len(proposals) > promotionDisplayLimit {
		proposals = proposals[:promotionDisplayLimit]
		details.PromotionLimited = true
	}
	for _, proposal := range proposals {
		details.Promotions = append(details.Promotions, tuipkg.OperatorPromotionDetail{
			ID: proposal.ID, Type: string(proposal.Type), Status: string(proposal.Status),
			TargetPath: proposal.TargetPath, SourceCount: len(proposal.Sources),
		})
	}
	return details
}

type jsonStatusEvent struct {
	RepairModel     string                            `json:"repair_model,omitempty"`
	Type            string                            `json:"type"`
	Team            string                            `json:"team,omitempty"`
	InvocationID    string                            `json:"invocation_id,omitempty"`
	RunID           string                            `json:"run_id,omitempty"`
	Agent           string                            `json:"agent,omitempty"`
	TodoID          string                            `json:"todo_id,omitempty"`
	Model           string                            `json:"model,omitempty"`
	ExecutionTarget string                            `json:"execution_target,omitempty"`
	Backend         string                            `json:"backend,omitempty"`
	BackendKind     string                            `json:"backend_kind,omitempty"`
	Message         string                            `json:"message,omitempty"`
	Tool            string                            `json:"tool,omitempty"`
	Time            string                            `json:"time"`
	ContextWindow   *team.ContextWindowTelemetryEvent `json:"context_window,omitempty"`
	ModelProfile    *modelprofile.TelemetryProjection `json:"model_profile,omitempty"`
	Result          *resultReadyIdentity              `json:"result,omitempty"`
	Validation      *runtimeValidationStatus          `json:"validation,omitempty"`
}

type decisionJSONLEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	Type          string `json:"type"`
	Sequence      uint64 `json:"sequence"`
	Data          any    `json:"data"`
}

var (
	decisionJSONLSequence atomic.Uint64
	jsonlOutputMu         sync.Mutex
)

func writeJSONLStatusEvent(w io.Writer, event jsonStatusEvent) {
	jsonlOutputMu.Lock()
	defer jsonlOutputMu.Unlock()
	if opts.intent == "decision" {
		_ = json.NewEncoder(w).Encode(decisionJSONLEnvelope{SchemaVersion: 1, Type: "status", Sequence: decisionJSONLSequence.Add(1), Data: event})
		return
	}
	_ = json.NewEncoder(w).Encode(event)
}

func makeJSONLReporter(notifier *notify.Notifier) team.StatusReporter {
	return func(event team.StatusEvent) {
		if notifier != nil {
			notifier.NotifyWithData(event.Type, event.Agent, event.Message, event.Output, event.Data)
		}
		writeJSONLStatusEvent(os.Stderr, projectStatusEvent(event))
	}
}

func projectStatusEvent(event team.StatusEvent) jsonStatusEvent {
	encoded := jsonStatusEvent{Type: event.Type, Team: event.TeamName, InvocationID: opts.invocationID, Agent: event.Agent, TodoID: event.TodoID, Model: event.Model, RepairModel: event.RepairModel, ExecutionTarget: event.ExecutionTarget, Backend: event.Backend, BackendKind: event.BackendKind, Message: event.Message, Tool: event.ToolName, Time: time.Now().UTC().Format(time.RFC3339Nano), ContextWindow: event.ContextWindowTelemetry, ModelProfile: event.ModelProfile}
	encoded.Result = resultStatusIdentity(event)
	encoded.Validation = validationStatusIdentity(event)
	if encoded.Result != nil {
		encoded.RunID = encoded.Result.RunID
	}
	return encoded
}

// emitJSONLCommandError keeps Cobra's terminal error from corrupting a JSONL
// status stream. Runtime status events and the command-boundary failure use
// the same stable envelope; successful commands emit nothing here.
func emitJSONLCommandError(writer io.Writer, invocationID string, err error) {
	if err == nil {
		return
	}
	encoded := jsonStatusEvent{
		Type:         "error",
		InvocationID: invocationID,
		Message:      err.Error(),
		Time:         time.Now().UTC().Format(time.RFC3339Nano),
	}
	writeJSONLStatusEvent(writer, encoded)
}

// thinkingEntry tracks one agent's LLM wait so the TUI status bar keeps
// updating even when the model is silent for >30 s.
type thinkingEntry struct {
	label     string // pre-rendered "agent [model]" string
	startTime time.Time
	cancel    context.CancelFunc
}

// thinkingTracker maintains one active ticker per agent-task. Each ticker fires
// every tickInterval and sends an updated "waiting …Xs" StatusBarMsg to p.
// The most recently started thinking entry is tracked as "latest" so the status
// bar always reflects the freshest activity.
type thinkingTracker struct {
	mu      sync.Mutex
	entries map[string]*thinkingEntry // todoID → entry
	latest  string                    // todoID of the most-recently started entry
	p       *tea.Program
}

const thinkingTickInterval = 5 * time.Second

func newThinkingTracker(p *tea.Program) *thinkingTracker {
	return &thinkingTracker{
		entries: make(map[string]*thinkingEntry),
		p:       p,
	}
}

func (tt *thinkingTracker) start(todoID, agentLabel string) {
	tt.mu.Lock()
	// Cancel any previous ticker for this todoID (e.g. retry).
	if old, ok := tt.entries[todoID]; ok {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &thinkingEntry{label: agentLabel, startTime: time.Now(), cancel: cancel}
	tt.entries[todoID] = e
	tt.latest = todoID
	tt.mu.Unlock()

	go func() {
		ticker := time.NewTicker(thinkingTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tt.mu.Lock()
				cur, ok := tt.entries[todoID]
				isLatest := tt.latest == todoID
				tt.mu.Unlock()
				if !ok {
					return
				}
				elapsed := time.Since(cur.startTime).Truncate(time.Second)
				waitStr := dimStyle.Render(fmt.Sprintf("  waiting for LLM… %v", elapsed))
				if isLatest {
					tt.p.Send(tuipkg.StatusBarMsg{Text: cur.label + waitStr})
				}
			}
		}
	}()
}

func (tt *thinkingTracker) stop(todoID string) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	if e, ok := tt.entries[todoID]; ok {
		e.cancel()
		delete(tt.entries, todoID)
	}
	// If this was the latest, promote the next remaining entry (if any).
	if tt.latest == todoID {
		tt.latest = ""
		for id := range tt.entries {
			tt.latest = id
			break
		}
	}
}

func (tt *thinkingTracker) stopAll() {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for _, e := range tt.entries {
		e.cancel()
	}
	tt.entries = make(map[string]*thinkingEntry)
	tt.latest = ""
}

// tuiTextBufs holds per-todoID text buffers and model mappings with
// concurrency-safe access for use by the multi-model reporter.
type tuiTextBufs struct {
	mu     sync.RWMutex
	texts  map[string]string
	models map[string]string
}

func newTUIBufs() *tuiTextBufs {
	return &tuiTextBufs{
		texts:  make(map[string]string),
		models: make(map[string]string),
	}
}

func (b *tuiTextBufs) append(todoID, text string) {
	b.mu.Lock()
	b.texts[todoID] += text
	b.mu.Unlock()
}

func (b *tuiTextBufs) setModel(todoID, model string) {
	b.mu.Lock()
	b.models[todoID] = model
	b.mu.Unlock()
}

func (b *tuiTextBufs) flush(todoID string) (text string, model string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	text = strings.TrimSpace(b.texts[todoID])
	model = b.models[todoID]
	delete(b.texts, todoID)
	delete(b.models, todoID)
	return
}

func (b *tuiTextBufs) get(todoID string) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.texts[todoID]
}

// splitLine atomically reads the buffer, extracts the first complete line (up to first \n),
// and removes that line from the buffer. Returns the line and true if successful,
// or "" and false if no complete line exists.
func (b *tuiTextBufs) splitLine(todoID string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	cur := b.texts[todoID]
	if cur == "" {
		return "", false
	}

	idx := strings.Index(cur, "\n")
	if idx == -1 {
		return "", false // No complete line yet
	}

	line := cur[:idx]
	b.texts[todoID] = cur[idx+1:]
	return line, true
}

// makeTUIReporter returns a StatusReporter that forwards relevant events to p,
// and a cleanup func that stops any background thinking-ticker goroutines.
func makeTUIReporter(p *tea.Program) (team.StatusReporter, func()) {
	tb := newTUIBufs()
	coordAdded := false
	tt := newThinkingTracker(p)

	return func(event team.StatusEvent) {
		switch event.Type {
		case "task_result_ready":
			if identity := resultStatusIdentity(event); identity != nil {
				p.Send(tuipkg.TaskResultIdentityMsg{TodoID: event.TodoID, ResultID: identity.ResultID, Team: event.TeamName, ImageCount: identity.ImageCount})
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: "Result ID: " + identity.ResultID + "\n" + team.HistoricalResultCommand(identity.ResultID, event.TeamName)})
			}
		case "model_profile_resolved":
			if event.ModelProfile != nil {
				profile := event.ModelProfile
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(fmt.Sprintf("model profile: %s/%s · context %d (%s)", profile.Provider, profile.ModelID, profile.Effective.Value, profile.Effective.Source))})
			}

		case "todos_updated":
			if event.Todos != nil {
				p.Send(tuipkg.TasksUpdatedMsg{Items: event.Todos})
			}
			if event.SSHSessions > 0 {
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(fmt.Sprintf("SSH: %d active", event.SSHSessions))})
				p.Send(tuipkg.SSHSessionsMsg{Count: event.SSHSessions})
			}

		case "decision_state":
			p.Send(tuipkg.DecisionStateMsg{Decisions: team.RedactedDecisionIndexEntries(event.Decisions)})

		case "plan_approved":
			if event.Message != "" {
				p.Send(tuipkg.StatusBarMsg{Text: doneStyle.Render("✓ " + event.Message)})
			}

		case "memory_learning", "provider_quota", "runtime_validation":
			if event.Message != "" {
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(event.Message)})
			}

		case "warning":
			if event.TodoID != "" {
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: errStyle.Render("⚠ " + event.Message), Model: event.Model})
			}
			p.Send(tuipkg.StatusBarMsg{Text: errStyle.Render("⚠ " + utils.TruncateLine(event.Message, 60))})

		case "context_routed":
			if event.Message != "" {
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(event.Message)})
				if event.TodoID != "" {
					p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: event.Message})
				}
			}

		case "context_window_admission", "context_window_compaction_committed", "context_window_downshift":
			if event.ContextWindowTelemetry != nil {
				telemetry := event.ContextWindowTelemetry
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(fmt.Sprintf("context window: %s (%s)", telemetry.Phase, telemetry.Decision))})
				if event.TodoID != "" {
					p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: fmt.Sprintf("context window %s: %s", telemetry.Phase, telemetry.Decision)})
				}
			}

		case "terminal_started":
			if event.TodoID != "" && event.Message != "" {
				p.Send(tuipkg.TerminalSessionMsg{TodoID: event.TodoID, SessionID: event.Message})
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render("PTY terminal ready — open task detail and press t to attach")})
			}

		case "wrap_up_phase":
			if event.Todos != nil {
				p.Send(tuipkg.TasksUpdatedMsg{Items: event.Todos})
			}
			if event.Message != "" {
				p.Send(tuipkg.StatusBarMsg{Text: wrapUpStyle.Render("⏹ " + event.Message + " — Ctrl+C to force quit")})
			}

		case "start":
			todoID := event.TodoID
			if todoID == "" {
				return
			}
			if event.Model != "" {
				tb.setModel(todoID, event.Model)
			}
			if todoID == team.CoordTodoID {
				if !coordAdded {
					coordAdded = true
					p.Send(tuipkg.CoordItemMsg{Item: &team.TodoItem{
						ID:     team.CoordTodoID,
						Agent:  event.Agent,
						Desc:   "coordinating",
						Status: team.TaskInProgress,
						Model:  event.Model,
					}})
				} else {
					p.Send(tuipkg.CoordStatusMsg{Status: team.TaskInProgress})
				}
			}
			label := agentStyle.Render(event.Agent)
			if event.Model != "" {
				label += " " + dimStyle.Render("["+event.Model+"]")
			}
			var line string
			if event.Message != "" {
				line = label + "\n" + dimStyle.Render("  Task: ") + event.Message
			} else {
				line = label
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: todoID, Line: line, Model: event.Model})
			p.Send(tuipkg.StatusBarMsg{Text: label + dimStyle.Render("  thinking…")})
			tt.start(todoID, label)

		case "step":
			if event.TodoID == "" {
				return
			}
			tt.stop(event.TodoID)
			if event.Step > 0 {
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderStep(event.Step), Model: event.Model})
				label := agentStyle.Render(event.Agent)
				p.Send(tuipkg.StatusBarMsg{Text: label + dimStyle.Render(fmt.Sprintf("  step %d", event.Step))})
			} else if event.Message != "" {
				p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(event.Message)})
			}

		case "action_started", "action_progress", "action_completed", "action_failed":
			if event.TodoID != "" {
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: dimStyle.Render("action " + event.Message)})
				p.Send(tuipkg.StatusBarMsg{Text: agentStyle.Render(event.Agent) + "  " + dimStyle.Render("action "+event.Message)})
			}

		case "codex_activity":
			if event.TodoID == "" {
				return
			}
			line := dimStyle.Render("⟳ " + event.Message)
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: line, Model: event.Model})
			label := agentStyle.Render(event.Agent)
			if event.Model != "" {
				label += " " + dimStyle.Render("["+event.Model+"]")
			}
			p.Send(tuipkg.StatusBarMsg{Text: label + "  " + dimStyle.Render(event.Message)})

		case "tool_call":
			if event.TodoID == "" {
				return
			}
			tt.stop(event.TodoID)
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderToolCall(event.ToolName, event.ToolArgs),
				FullLine: tuipkg.RenderToolCallExpanded(event.ToolName, event.ToolArgs), Model: event.Model})
			argsPreview := strings.TrimSpace(strings.ReplaceAll(event.ToolArgs, "\n", " "))
			toolLabel := toolStyle.Render("⟹ " + event.ToolName)
			agentLabel := agentStyle.Render(event.Agent)
			p.Send(tuipkg.StatusBarMsg{Text: agentLabel + "  " + toolLabel + dimStyle.Render("  "+argsPreview)})

		case "tool_result":
			if event.TodoID == "" {
				return
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderToolResult(event.ToolName, event.ToolResult),
				FullLine: tuipkg.RenderToolResultExpanded(event.ToolName, event.ToolResult), Model: event.Model})
			agentLabel := agentStyle.Render(event.Agent)
			p.Send(tuipkg.StatusBarMsg{Text: agentLabel + "  " + doneStyle.Render("✓ "+event.ToolName)})
			label := agentStyle.Render(event.Agent)
			if event.Model != "" {
				label += " " + dimStyle.Render("["+event.Model+"]")
			}
			tt.start(event.TodoID, label)

		case "cache_hit":
			if event.TodoID == "" {
				return
			}
			tt.stop(event.TodoID)
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: doneStyle.Render("✓ cached"), Model: event.Model})
			p.Send(tuipkg.StatusBarMsg{Text: agentStyle.Render(event.Agent) + "  " + doneStyle.Render("✓ cached") + "  " + dimStyle.Render(utils.TruncateLine(event.Message, 50))})

		case "text":
			if event.TodoID == "" {
				return
			}
			tb.append(event.TodoID, event.Message)

		case "done":
			if event.TodoID == "" {
				return
			}
			tt.stop(event.TodoID)
			hadText := strings.TrimSpace(tb.get(event.TodoID)) != ""
			if text, model := tb.flush(event.TodoID); true {
				if text != "" {
					p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderText(text), Model: model})
				} else if !hadText {
					if out := strings.TrimSpace(event.Output); out != "" {
						p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderText(out), Model: event.Model})
					}
				}
				_ = model
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: doneStyle.Render("✓ " + completionLabel(event)), Model: event.Model})
			p.Send(tuipkg.StatusBarMsg{Text: agentStyle.Render(event.Agent) + "  " + doneStyle.Render("✓ done")})
			if event.TodoID == team.CoordTodoID {
				p.Send(tuipkg.CoordStatusMsg{Status: team.TaskDone})
			}

		case "error":
			if event.TodoID == "" {
				return
			}
			tt.stop(event.TodoID)
			if text, model := tb.flush(event.TodoID); text != "" {
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: tuipkg.RenderText(text), Model: model})
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: errStyle.Render("✗ " + event.Message), Model: event.Model})
			p.Send(tuipkg.StatusBarMsg{Text: agentStyle.Render(event.Agent) + "  " + errStyle.Render("✗ "+utils.TruncateLine(event.Message, 60))})

		case "failure":
			if event.TodoID == "" {
				return
			}
			failure := failureEventFromStatus(event)
			if failure == nil {
				return
			}
			tt.stop(event.TodoID)
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: errStyle.Render("✗ failure") + "\n" + team.RenderFailureText(failure), Model: event.Model})
			p.Send(tuipkg.StatusBarMsg{Text: agentStyle.Render(event.Agent) + "  " + errStyle.Render("✗ "+utils.TruncateLine(failure.Summary, 60))})

		case "needs_human":
			if event.TodoID != "" {
				p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: errStyle.Render("⚠ " + event.Message), Model: event.Model})
			}
			p.Send(tuipkg.StatusBarMsg{Text: errStyle.Render("⚠ " + utils.TruncateLine(event.Message, 60))})

		case "reliability_metrics":
			p.Send(tuipkg.StatusBarMsg{Text: dimStyle.Render(utils.TruncateLine(event.Message, 100))})

		case "think_text", "reasoning":
			if event.TodoID == "" {
				return
			}
			tb.append(event.TodoID, event.Message)

			// Check if buffer exceeds threshold and flush if needed
			cur := tb.get(event.TodoID)
			if utf8.RuneCountInString(cur) > 10000 {
				if trimmed := strings.TrimSpace(cur); trimmed != "" {
					p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 " + trimmed)})
				}
				tb.flush(event.TodoID)
				return
			}

			// Atomically extract and send complete lines
			for {
				line, ok := tb.splitLine(event.TodoID)
				if !ok {
					break
				}
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 " + trimmed)})
				}
			}

		case "think_skills", "think_agents", "think_delegation", "think_sidecar":
			if event.TodoID == "" {
				return
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 " + event.Message)})

		case "think_skill_detail":
			if event.TodoID == "" {
				return
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 " + event.Agent + ": " + event.Message)})

		case "think_prompt":
			if event.TodoID == "" {
				return
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 prompt: " + event.Message)})

		case "think_prompt_dump":
			if event.TodoID == "" {
				return
			}
			p.Send(tuipkg.TaskLogMsg{TodoID: event.TodoID, Line: thinkStyle.Render("💭 prompt: " + event.Message)})
		}
	}, tt.stopAll
}

// stderrLog writes to stderr only when the TUI is not active. It is a thin
// wrapper around internal/log that preserves the historical call signature.
// All callers should prefer internal/log directly in new code; this wrapper
// exists only to avoid touching every existing call site.
func stderrLog(format string, args ...any) {
	hulog.Printf(format, args...)
}

// syncLogState pushes the current quiet/JSON/TUI state to internal/log so
// any internal/* package that logs through it stays in sync with the CLI.
func syncLogState() {
	hulog.SetQuiet(opts.quietMode || opts.outputFormat == "json" || opts.eventFormat == "jsonl")
	hulog.SetTUIActive(activeTUIProgram.Load() != nil)
}

func activateTUIProgram(program *tea.Program) func() {
	activeTUIProgram.Store(program)
	syncLogState()
	return sync.OnceFunc(func() {
		activeTUIProgram.Store(nil)
		syncLogState()
	})
}

// runWithTUI starts executeSegments in a goroutine and blocks on the Bubble Tea
// program in the main goroutine. Returns when the user quits or the work is done.
func runWithTUI(ctx context.Context, cancel context.CancelFunc, prompt string, segments []team.PromptSegment, registry *team.TeamRegistry, loadedTeams map[string]*teamContext, injector *promptInjector, activeCoord *activeCoordinator, pathConsent *tools.PathConsent, vars map[string]string, teamInfo tuipkg.TeamInfo, route RouteDecision) (string, error) {
	presentationOptions, err := resolvedTUIOptions(ctx)
	if err != nil {
		return "", err
	}
	gracefulTimeout, err := resolvedGracefulWrapUpTimeout(opts.gracefulWrapUpTimeout, opts.timeoutOverride, config.LoadConfig().GracefulWrapUpTimeout)
	if err != nil {
		return "", err
	}
	model := tuipkg.NewWithOptions(prompt, teamInfo, presentationOptions)
	if opts.isChatTUI {
		model.IsChat = true
	}
	// Model is copied into the program, so the submit hook must be set first.
	if injector != nil {
		model.SubmitPrompt = injector.enqueue
	}
	// The alternate screen is declared by the model's View.
	programOptions := []tea.ProgramOption{tea.WithoutSignalHandler()}
	if presentationOptions.DisplayPreset == tuipkg.DisplayEpaper {
		programOptions = append(programOptions, tea.WithFPS(1))
	}
	p := tea.NewProgram(model, programOptions...)

	deactivateTUI := activateTUIProgram(p)
	defer deactivateTUI()

	finished := make(chan struct{})
	var wrapUpCount int
	wrapUpCh := model.WrapUpCh
	wrapUpDone := make(chan struct{})
	go func() {
		defer close(wrapUpDone)
		var gracefulTimer *time.Timer
		defer func() {
			if gracefulTimer != nil {
				gracefulTimer.Stop()
			}
		}()
		for {
			select {
			case _, ok := <-wrapUpCh:
				if !ok {
					return
				}
				wrapUpCount++
				if wrapUpCount == 1 {
					if c := activeCoord.Load(); c != nil {
						c.SetWrapUp()
					}
					if injector != nil {
						injector.injectWrapUp()
					}
					gracefulTimer = time.AfterFunc(gracefulTimeout, func() {
						p.Send(tuipkg.StatusBarMsg{Text: errStyle.Render(fmt.Sprintf("Graceful wrap-up exceeded %s; cancelling active work", gracefulTimeout))})
						cancel()
					})
				} else {
					if gracefulTimer != nil {
						gracefulTimer.Stop()
					}
					cancel()
				}
			case <-finished:
				return
			}
		}
	}()
	defer func() {
		close(wrapUpCh)
		<-wrapUpDone
	}()

	reportCh := model.ReportCh
	var execResult string
	go func() {
		for range reportCh {
			generateReport(loadedTeams, execResult)
			p.Send(tuipkg.StatusBarMsg{Text: doneStyle.Render("✓ Report saved to workspace")})
		}
	}()
	defer close(reportCh)

	var execErr error
	go func() {
		defer close(finished)
		execResult, execErr = executeSegments(ctx, segments, registry, opts.providerURL, loadedTeams, injector, activeCoord, pathConsent, vars, route)
		if execResult != "" {
			p.Send(tuipkg.ResultMsg{Text: execResult})
		}
		var names []string
		for name := range loadedTeams {
			names = append(names, name)
		}
		sort.Strings(names)

		var resList []*team.RunResult
		for _, name := range names {
			tc := loadedTeams[name]
			if tc != nil && tc.coordinator != nil {
				if r := tc.coordinator.LastRunResult(); r != nil {
					resList = append(resList, r)
				}
			}
		}
		var finalRes *team.RunResult
		if len(resList) > 0 {
			aggregated := team.AggregateRunResults(resList, nil, team.RunStats{})
			finalRes = &aggregated
		}
		p.Send(tuipkg.FinishedMsg{Result: finalRes})
	}()

	if _, err := p.Run(); err != nil {
		cancel()
		waitWithTimeoutAndFinalize(finished, func() {
			emergencyFinalizeCoordinator(activeCoord)
			generateRequestedReports(loadedTeams, "(emergency finalization)")
		}, processExit)
		return "", fmt.Errorf("TUI error: %w", err)
	}

	select {
	case <-finished:
	default:
		cancel()
		waitWithTimeoutAndFinalize(finished, func() {
			emergencyFinalizeCoordinator(activeCoord)
			generateRequestedReports(loadedTeams, "(emergency finalization)")
		}, processExit)
	}

	if execErr != nil && ctx.Err() == context.Canceled {
		return "", errInterrupted{}
	}
	return execResult, execErr
}

func resolvedTUIOptions(ctx context.Context) (tuipkg.Options, error) {
	loaded := config.LoadConfig()
	themeValue := opts.themeMode
	if themeValue == "" {
		themeValue = loaded.Presentation.Theme
	}
	if themeValue == "" {
		themeValue = string(tuipkg.ThemeAuto)
	}
	theme, err := tuipkg.ParseThemeMode(themeValue)
	if err != nil {
		return tuipkg.Options{}, fmt.Errorf("presentation.theme: %w", err)
	}

	presetValue := opts.displayPreset
	if presetValue == "" {
		presetValue = loaded.Presentation.DisplayPreset
	}
	if presetValue == "" {
		presetValue = string(tuipkg.DisplayDefault)
	}
	preset, err := tuipkg.ParseDisplayPreset(presetValue)
	if err != nil {
		return tuipkg.Options{}, fmt.Errorf("presentation.display-preset: %w", err)
	}

	return tuipkg.Options{
		Theme: theme, DisplayPreset: preset,
		NoColor: opts.noColorMode || os.Getenv("NO_COLOR") != "" || opts.displayMode == "plain" || opts.outputFormat == "json",
		Spinner: !opts.noSpinner && os.Getenv("NO_SPINNER") == "", Compact: opts.tuiCompact,
		Owner: true, Context: ctx,
	}, nil
}

func waitWithTimeoutAndFinalize(finished chan struct{}, emergencyFinalize func(), exit func(int)) {
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		if emergencyFinalize != nil {
			emergencyFinalize()
		}
		if exit != nil {
			exit(130)
		}
	}
}

// formatDryRun renders the preview; roleSources, when known, name the
// configuration layer behind each role target.
func formatDryRun(result *team.DryRunResult, roleSources []roleModelSource) string {
	var b strings.Builder
	width := previewTerminalWidth(80)

	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── DRY RUN (no LLM calls) ───"))
	b.WriteString("\n\n")

	fmt.Fprintf(&b, "  %s %s\n", boldStyle.Render("Team:"), teamStyle.Render(result.TeamName))
	if result.RequestAcceptancePending {
		b.WriteString("  Request acceptance: enabled; requirement extraction is deferred until execution (no LLM calls in preview).\n")
	}
	if result.WorkspaceWouldCreate {
		fmt.Fprintf(&b, "  %s %s\n", boldStyle.Render("Subject:"), result.SubjectRoot)
		fmt.Fprintf(&b, "  %s\n", dimStyle.Render("Managed workspace will be created during a real run."))
	}
	if result.ResolvedProfile.Name != "" {
		fmt.Fprintf(&b, "  %s %s (v%d, strict=%t, acceptance=%s, failure_mode=%s)\n",
			boldStyle.Render("Profile:"),
			teamStyle.Render(string(result.ResolvedProfile.Name)),
			result.ResolvedProfile.SchemaVersion,
			result.ResolvedProfile.StrictPolicy,
			result.ResolvedProfile.AcceptanceMode,
			result.ResolvedProfile.PolicyFailureMode,
		)
	}
	fmt.Fprintf(&b, "  %s %s\n", boldStyle.Render("Model:"), result.Model)
	for _, role := range dryRunRoleTargets(result) {
		target := role.target
		if role.key == "worker" && result.WorkerRoute != "" {
			target = "route " + result.WorkerRoute + " → " + strings.Join(result.WorkerRouteCandidates, ", ")
		}
		if target == "" {
			continue
		}
		fmt.Fprintf(&b, "  %s %s", boldStyle.Render(role.name+":"), target)
		if source := roleSourceFor(roleSources, role.name); source != "" {
			fmt.Fprintf(&b, "  %s", dimStyle.Render("("+source+")"))
		}
		b.WriteString("\n")
	}
	if result.UserPrompt != "" {
		promptLines := wrapPreviewLines(result.UserPrompt, max(width-10, 20), 6)
		if len(promptLines) == 1 {
			fmt.Fprintf(&b, "  %s %s\n", boldStyle.Render("Prompt:"), dimStyle.Render(promptLines[0]))
		} else if len(promptLines) > 1 {
			fmt.Fprintf(&b, "  %s\n", boldStyle.Render("Prompt:"))
			for _, line := range promptLines {
				fmt.Fprintf(&b, "    %s\n", dimStyle.Render(line))
			}
		}
	}
	if result.ResolvedRunInputs != nil {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Resolved Run Inputs ───"))
		b.WriteString("\n")
		for _, input := range result.ResolvedRunInputs.Inputs {
			fmt.Fprintf(&b, "  %s = %s  %s\n", boldStyle.Render(input.Name), dimStyle.Render(string(input.CanonicalValue)), dimStyle.Render("["+string(input.Source)+"; "+input.ValueHash+"]"))
		}
	}

	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── Agents ───"))
	b.WriteString("\n")
	for _, a := range result.Agents {
		roleLabel := dimStyle.Render("(" + a.Role + ")")
		modelLabel := ""
		if a.Model != "" {
			modelLabel = dimStyle.Render("[" + a.Model + "]")
		}
		nameStr := agentStyle.Render(a.Name)
		fmt.Fprintf(&b, "  %s %s %s", padRight(nameStr, 20), padRight(roleLabel, 14), modelLabel)
		if len(a.Tools) > 0 {
			toolStr := strings.Join(a.Tools, ",")
			fmt.Fprintf(&b, "  %s", dimStyle.Render("tools: "+toolStr))
		}
		if len(a.Skills) > 0 {
			skillStr := strings.Join(a.Skills, ",")
			fmt.Fprintf(&b, "  %s", dimStyle.Render("skills: "+skillStr))
		}
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── Skills ───"))
	b.WriteString("\n")
	if len(result.AllSkills) == 0 {
		b.WriteString("  " + dimStyle.Render("No skills available") + "\n")
	} else {
		for _, s := range result.AllSkills {
			desc := utils.TruncateLine(s.Description, 60)
			fmt.Fprintf(&b, "  %s %s\n", padRight(doneStyle.Render(s.Name), 20), dimStyle.Render(desc))
		}
	}

	if len(result.MatchedSkillNames) > 0 {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Sidecar Skill Matching ───"))
		b.WriteString("\n")
		matchedDisplay := make([]string, len(result.MatchedSkillNames))
		for i, n := range result.MatchedSkillNames {
			matchedDisplay[i] = doneStyle.Render(n)
		}
		fmt.Fprintf(&b, "  Matched: %s\n", strings.Join(matchedDisplay, ", "))
	}

	if len(result.ContractFindings) > 0 {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Contract Findings ───"))
		b.WriteString("\n")
		for _, finding := range result.ContractFindings {
			severity := finding.Severity
			if severity == "" {
				severity = "info"
			}
			fmt.Fprintf(&b, "  [%s] %s: %s (%s)\n", severity, finding.Field, finding.Message, finding.Code)
		}
	}

	if rt := result.DecisionRuntime; rt != nil {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Decision Runtime ───"))
		b.WriteString("\n")
		fmt.Fprintf(&b, "  Shared: %s\n", formatDecisionTransportSummary(rt.Shared))
		if len(rt.Points) > 0 {
			b.WriteString("  Control points:\n")
			for _, point := range rt.Points {
				conf := ""
				if point.MinConfidence != nil {
					conf = fmt.Sprintf(" min-confidence=%.2f", *point.MinConfidence)
				}
				fmt.Fprintf(&b, "    %s: mode=%s%s %s\n", point.Point, point.Mode, conf, formatDecisionTransportSummary(point.Transport))
			}
		}
		if len(rt.Primitives) > 0 {
			b.WriteString("  Primitives:\n")
			for _, primitive := range rt.Primitives {
				fmt.Fprintf(&b, "    %s: %s\n", primitive.Name, formatDecisionTransportSummary(primitive.Transport))
			}
		}
	}

	if len(result.FirstRoundTasks) > 0 {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Coordinator Plan ───"))
		b.WriteString("\n")
		b.WriteString("  " + boldStyle.Render("Round 1:") + "\n")
		for _, t := range result.FirstRoundTasks {
			modelLabel := ""
			if t.Model != "" {
				modelLabel = " " + dimStyle.Render("["+t.Model+"]")
			}
			fmt.Fprintf(&b, "    %s → %s%s\n", agentStyle.Render(t.Agent), t.Goal, modelLabel)
		}
	} else {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Coordinator Plan ───"))
		b.WriteString("\n")
		b.WriteString("  " + dimStyle.Render("No tasks planned (dry-run is LLM-free; see Agents above for what *could* be used)") + "\n")
	}

	if result.Error != "" {
		b.WriteString("\n")
		b.WriteString(headerStyle.Render("─── Warning ───"))
		b.WriteString("\n")
		fmt.Fprintf(&b, "  %s\n", errStyle.Render(result.Error))
	}

	b.WriteString("\n")
	b.WriteString(headerStyle.Render("─── DRY RUN COMPLETE (no tasks were executed) ───"))
	b.WriteString("\n")
	return b.String()
}
