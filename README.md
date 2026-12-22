# Argus

A multi-agent coding harness built with Go, SQLite, and Bubble Tea. An orchestrator delegates work to agents that can message each other and approve access to their assigned files.

![Argus terminal UI with demo agent activity](docs/ui.png)

*Actual TUI rendering with demo content.*

- OpenAI-compatible Chat Completions endpoints, configured entirely in `config.yaml`.
- Preserved `reasoning_content`, persistent sessions, and model-generated context summaries.
- Markdown replies, streamed reasoning, file tools, shell execution, and MCP tools.

## Run

Requires macOS or Linux and Go 1.25.8+.

```sh
go build -o argus ./cmd/argus
cp config.example.yaml config.yaml
# Set your endpoint, API key, model ID, and context limits in config.yaml.
./argus --check-config
./argus
```

**Tab** changes execution mode · **Ctrl+D** shows reasoning and tool details · **Ctrl+A** browses agents · **F1** opens help.

Configuration and session data stay local and are ignored by Git. Shell and MCP tools run with your user permissions; directory restrictions are not an OS sandbox.

See the [guide](docs/guide.md) and [example configuration](config.example.yaml) for details.

## License

New license grants for original, owner-controlled material are under **MITNC Strict (Zenith Source-Available No-Claude License, v1.0)**. See [LICENSE](LICENSE). This is source-available, not open source. Prior grants and third-party licenses remain unaffected.
