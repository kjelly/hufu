package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/kjelly/hufu/internal/conversation"
	"github.com/kjelly/hufu/internal/team"
)

// TestChatProgramDropsUntrustedControlSequencesAndKeepsCJKText drives the real
// Bubble Tea renderer. Untrusted runtime text carries OSC 52, a window title,
// DCS, APC, PM, SOS, a cursor move and an unterminated CSI; none of their
// payloads may reach the terminal, while mixed Chinese/English text must.
func TestChatProgramDropsUntrustedControlSequencesAndKeepsCJKText(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("NO_SPINNER", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	commands := make(chan conversation.Command, 4)
	output := chatProgramOutput{ctx: ctx, chunks: make(chan string, 256)}
	model := NewChatModel(ChatOptions{Presentation: Options{Theme: ThemeDark, NoColor: true}, TeamInfo: TeamInfo{TeamName: "safety"},
		Actions: ChatActions{Submit: func(command conversation.Command) conversation.Ack {
			commands <- command
			return conversation.Ack{CommandID: command.ID, Status: conversation.AckAccepted}
		}},
	})
	program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(nil), tea.WithOutput(output), tea.WithoutSignals(), tea.WithWindowSize(100, 30))
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_, err := program.Run()
		done <- err
	}()
	defer func() {
		cancel()
		program.Kill()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Error("chat program did not drain during cleanup")
		}
	}()
	var raw strings.Builder
	waitText := func(want string) {
		for !strings.Contains(ansi.Strip(raw.String()), want) {
			select {
			case chunk := <-output.chunks:
				raw.WriteString(chunk)
			case <-ctx.Done():
				t.Fatalf("chat program did not render %q; stripped=%q", want, ansi.Strip(raw.String()))
			}
		}
	}
	waitText("Message the team")
	program.Send(tea.PasteMsg{Content: "請檢查 build"})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	<-commands
	program.Send(ChatEventMsg{Event: conversation.TurnStarted{TurnID: "turn-1", Prompt: "請檢查 build"}})
	program.Send(StatusBarMsg{Text: "階段 review\x1b]0;TITLE-LEAK\x07\x1b]52;c;QkFTRTY0LUxFQUs=\x07 ok"})
	program.Send(tea.WindowSizeMsg{Width: 60, Height: 20})
	hostile := "完成 done\x1b]52;c;QkFTRTY0LUxFQUs=\x1b\\\x1bPDCS-LEAK\x1b\\\x1b_APC-LEAK\x1b\\\x1b^PM-LEAK\x1b\\\x1bXSOS-LEAK\x1b\\" +
		"\x1b[2J\x1b[999;999H\n串流 stream 結束\x1b[?1049h\x1b[31;1"
	program.Send(ChatEventMsg{Event: conversation.TurnSettled{Result: conversation.TurnResult{
		TurnID: "turn-1", Answer: hostile, Result: &team.RunResult{Outcome: team.RunOutcomeUnverified}}}})
	waitText("串流 stream 結束")
	program.Quit()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("chat program did not exit")
	}
	// Drain what the renderer flushed on shutdown.
	for drained := false; !drained; {
		select {
		case chunk := <-output.chunks:
			raw.WriteString(chunk)
		default:
			drained = true
		}
	}
	got := raw.String()
	for _, leak := range []string{"TITLE-LEAK", "QkFTRTY0LUxFQUs=", "DCS-LEAK", "APC-LEAK", "PM-LEAK", "SOS-LEAK", "]52;", "]0;"} {
		if strings.Contains(got, leak) {
			t.Fatalf("untrusted terminal control payload %q reached the terminal output", leak)
		}
	}
	if !strings.Contains(ansi.Strip(got), "完成 done") {
		t.Fatal("mixed Chinese/English text was not rendered")
	}
}
