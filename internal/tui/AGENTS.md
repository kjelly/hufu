# TUI and CLI reporter changes

Follow the [repository instructions](../../AGENTS.md). Keep model fields,
`View()`, `Update()` and the CLI reporter (`makeTUIReporter`) in sync.

- Keep `Update()` pure. Return commands for I/O and avoid global mutations.
  Handle new messages in the model and the relevant reporter translation.
- Preserve overlay precedence in [currentOverlay](overlay.go) across rendering
  and input routing. Exercise overlapping states in [overlay tests](overlay_test.go).
- Check `vpReady` before setting viewport content. Resize all active views on
  `tea.WindowSizeMsg` and respect `detailRefreshScheduled` when delivering logs.
  Keep the mouse mode consistent with the user's manual toggle.
- [FinishedMsg](tui.go) ends the display lifecycle. Preserve the task statuses
  supplied by the runtime, including incomplete work.
- Test key bindings by sending messages and asserting resulting state as in
  [navigation tests](speckit_navigation_test.go). Verify visible content and
  use ANSI-aware wrapping and `lipgloss.Width` for terminal cell widths.
- Follow [the Speckit workflow](OPENCODE_INTEGRATION.md) for behavior
  checklists in `*_SPEC.md`, plans in `.opencode/plans/` and corresponding tests.
