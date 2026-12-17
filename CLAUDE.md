# CLAUDE.md (AI Agent Development Guide)

Follow [AGENTS.md](AGENTS.md) for build and validation commands, workflow
selection and repository constraints. See [the documentation map](docs/README.md)
and [TUI instructions](internal/tui/AGENTS.md) for subsystem details.

## Code Style & Architecture Guidelines

1. **File Size Limit**: Keep individual source files small (ideally **< 800 lines**). If a file exceeds this limit, decompose it into smaller files with single responsibilities.
2. **Error Handling**: Always wrap errors with context using `fmt.Errorf("doing X: %w", err)`. Do not return raw errors from external dependencies.
3. **TUI State Machine**: The Bubble Tea TUI `Model.Update(msg)` must be a pure function `(Model, Msg) -> (Model, Cmd)`. Do not perform any direct I/O, channel operations, or global state mutations inside `Update()`.
4. **Table-Driven Tests**: Write test cases as slices of structs to verify correctness across multiple inputs. Use standard Go assertions.
5. **Lint Rules**: Follow `.golangci.yml` rules. Run `mise run vet` and `mise run lint` for code changes.
