# Argus

## Automated code review

`.github/workflows/styx.yml` runs Styx on branch pushes (excluding `styx/**`
and commits containing `Styx:`), or by manual dispatch. `styx.yaml` defines
the Argus-specific audit scope. The workflow creates a unique review branch,
validates committed fixes with build, vet, tests, and race tests, then pushes
and opens a PR against the triggering branch. No-change reviews open no PR.

Set repository Actions secrets `STYX_API_ENDPOINT` and `STYX_API_KEY` with
`gh secret set`; never put their values in source or workflow files. The
workflow uses the automatically supplied `GITHUB_TOKEN` for publication.
The organization/repository must allow GitHub Actions to create pull requests
(Actions settings → General → Workflow permissions). If organization policy
disables this, an organization administrator must enable it; a repository
override cannot bypass the policy. A failed PR step leaves the fixes branch
available for manually opening a PR.

A local software-development harness written in Go. An orchestrator delegates bounded tasks to dynamic workers in a shared checkout. Bubble Tea provides the terminal interface; SQLite stores sessions, original messages, reasoning, tools, task state, and generated summaries.

## Run

Requires macOS or Linux and Go 1.25.8 or newer. Go can download the required toolchain automatically. No C compiler is needed for the SQLite driver; the race detector does require a supported C toolchain.

```sh
go build -o argus ./cmd/argus
cp config.example.yaml config.yaml
# Edit config.yaml with your endpoint, API key, model ID, and context limits.
./argus --check-config
./argus
```

To work in another checkout:

```sh
./argus --config /absolute/path/config.yaml /path/to/project
./argus --config /absolute/path/config.yaml --resume SESSION_ID /path/to/project
```

Place flags before the optional directory argument. The default configuration is `config.yaml` in the directory where Argus was launched. Relative storage paths are resolved against the target workspace. The default database is `.argus/state.db`. A database lock prevents two Argus processes from sharing the same state file.

All model credentials, endpoint URLs, model IDs, and settings come from **one YAML file**. Argus does not read model configuration from environment variables, `.env`, or a credential store. Configured MCP subprocesses still inherit the ordinary process environment, with their YAML `env` entries applied on top.

## Model configuration

An endpoint must implement OpenAI-compatible `POST /chat/completions` with function tools. Set `base_url` to the API prefix, such as `https://provider.example/v1`; do not include `/chat/completions`. An empty `api_key` is supported for unauthenticated local servers. This version uses Chat Completions only, not Responses or provider-specific protocols.

Define multiple profiles under `models` and choose them in `agents.orchestrator`, `agents.worker`, and `context.model`. Workers default to the configured worker profile; the orchestrator can choose another configured profile when spawning one. Profile names and available model IDs are user-supplied; Argus does not auto-select models or infer their context windows.

The full configuration reference is [config.example.yaml](../config.example.yaml). `parameters` passes provider-specific request fields, for example:

```yaml
parameters:
  temperature: 0.6
  thinking:
    type: enabled
  stream_options:
    include_usage: true
```

Only set parameters your endpoint supports. Requests default to `max_tokens` using `max_output_tokens`. If your endpoint requires `max_completion_tokens`, set that parameter explicitly to a positive integer no larger than `max_output_tokens`. Runtime-owned fields such as `model`, `messages`, `tools`, `max_tokens`, and `stream` cannot be overridden. Invalid YAML keys and model references fail before the TUI starts.

`reasoning_content` is assembled independently from streamed visible text and tool arguments. Its absence, null value, or string value survives message storage and replay. Retained assistant messages are resent with their original reasoning. The harness cannot recover reasoning that an endpoint does not return.

## TUI

| Key / command | Action |
| --- | --- |
| Enter | Send a prompt; prompts sent during a run steer the orchestrator on its next model turn |
| Alt+Enter / Shift+Enter | Insert a newline in the composer |
| Tab | Cycle Unrestricted → Plan → Restricted directory |
| Ctrl+O | Switch focus between composer and conversation scrolling |
| PgUp / PgDn | Scroll the conversation without moving composer focus |
| Ctrl+End | Follow the newest message |
| Ctrl+D | Expand or collapse reasoning, tool results, and compaction summaries |
| Ctrl+A | Browse agents; Up/Down selects, Enter filters; select “All agents” to clear the filter |
| Escape | Close help/sessions, leave agent navigation, or clear the transcript filter |
| Ctrl+C | Cancel active work; when idle, quit |
| F1 / `/help` | Open keyboard help; arrows and Page keys scroll |
| F2 | Open the saved-session picker |
| `/new` | Cancel current work and start a fresh session |
| `/sessions` | Browse sessions for this workspace; Enter resumes the selected session |
| `/resume ID` | Resume a session in this workspace |
| `/compact` | Generate a summary of older turns while idle |
| `/cancel` | Cancel active work |
| `/quit` | Shut down the harness |

Wide terminals show framed conversation and agent panes beside each other. Narrow terminals show one pane at a time, with a minimum usable size of 36 columns by 16 rows. Replies wrap to the available width, agent lists scroll, and the composer stays visible. The header shows the active mode, session, model profile, and worker count. Tool and reasoning details are collapsed by default. Colors respect `NO_COLOR`.

Session reads run outside the Bubble Tea update loop. Persisted event sequence IDs prevent duplicate transcript entries after resume and recover messages when the streaming notification queue fills. Stream generations keep delayed fragments from contaminating newer responses. The TUI shows the newest 2,000 events with an explicit history notice; SQLite retains the earlier archive. Failed prompt submissions restore the draft.

## Execution modes

**Unrestricted** is the default for a new session. File tools, shell commands, and MCP calls run without approval prompts, using your OS user's permissions.

**Plan** exposes only built-in file reading, listing, search, and worker coordination. Every agent is denied edits, shell execution, and MCP tool calls by the execution gate. MCP servers are disconnected and are not started in Plan mode. Argus continues writing its own session database.

**Restricted directory** checks built-in paths against the canonical workspace, including symlink escapes and paths to files that do not exist yet. Shell working directories must be inside it. Shell commands and MCP servers remain trusted: a command can access an absolute path outside the workspace or perform network operations. This is an application guardrail, not an OS sandbox.

Tab applies globally, including workers. Argus pauses new dispatch, cancels active model requests and running commands, waits for built-in file writes to finish, then changes mode. If a task was active, it continues with an explicit mode-change instruction. Cancellation does not undo completed edits or guarantee cancellation of remote effects. Resumed sessions restore their last mode.

## Coordination and tools

The orchestrator can spawn, message, wait for, and cancel workers. Four workers may run concurrently by default; additional tasks queue. Dependencies reference existing worker IDs, so dependency cycles cannot be introduced. Each agent has its own context and persisted task state. Worker results return to the orchestrator for review and validation.

The built-in tools are `list_files`, `read_file`, `search`, `write_file`, `patch_file`, and `shell`. Read results include a SHA-256 digest. Writes and exact-text patches require that digest, while creation requires `expected_sha256: new`. File scopes cannot overlap between workers and remain owned after completion and session resume. Built-in worker edits must stay inside assigned scopes or an approved write grant; an empty scope is suitable for investigation. Workers can read unowned project files, but reading another worker’s scope requires approval. The orchestrator retains supervisory read access.

All agents have `list_agents`, `message_agent`, `request_access`, `respond_access`, and `list_access_requests`. The orchestrator assigns scopes with `spawn_agent` and can extend them with `assign_files`. Messages carry the actual sender identity, are persisted in SQLite, and wake a completed recipient during an active run. Access requests are asynchronous: the owner approves or denies a specific file or directory for read or write access. A write grant includes read access and does not transfer ownership. Agents should yield after requesting access so queued owners can respond even with one worker slot. Pending messages, requests, and approved grants survive restart.

```text
Orchestrator
  +-- owner: src/api/ <--- message / request_access --- worker: src/ui/
         |                                                   ^
         +---------- respond_access (approve/deny) -----------+
                            |
                  persisted in SQLite
                            |
                 built-in file permission check
```

File reads run concurrently. Built-in mutations are serialized, with ownership and stale-content checks. Shell and MCP calls hold the same exclusive gate because their affected paths are unknown. Models can still reason concurrently while another agent executes a tool. Commands and external tools are trusted to respect assigned ownership.

Reads and tool results have explicit output limits. Use read offsets and search offsets to paginate. Search skips `.git`, `.argus`, symlinks, binary files, and files larger than 8 MiB. Built-in edits support regular files up to 8 MiB; use shell commands for larger files. Shell output is drained even after its display limit is reached; redirect large output to a workspace file and read it in pages. Shell commands run through `/bin/sh` with a configurable timeout, and cancellation kills the local process group.

## MCP

Configure stdio or Streamable HTTP tool servers in YAML:

```yaml
mcp:
  local:
    transport: stdio
    command: /absolute/path/to/server
    args: []
    env: {}
    timeout: 30s
  remote:
    transport: http
    url: https://example.com/mcp
    headers:
      Authorization: Bearer replace-me
    timeout: 30s
```

Argus connects when work begins outside Plan mode and discovers tools using the official MCP Go SDK. Tool schemas are preserved; wire names are deterministically namespaced, and descriptions retain the server and original tool name. Connection failures appear in the transcript while local tools remain available. Uncertain tool calls are not automatically retried. Cycling through Plan disconnects servers; the next non-Plan run reconnects them.

V1 supports MCP tools, not resources, prompts, sampling, or OAuth onboarding. It does not load skills, plugins, or repository instruction files automatically.

## Context and recovery

Compaction asks the configured model to summarize older completed turns. It does not delete archived messages or reasoning. The next model request uses the generated summary plus system instructions, retained recent turns, and intact active tool chains. Oversized archives are summarized in complete-turn groups. A failed summary leaves the original context unchanged.

Argus reserves output capacity and a 1,024-token safety margin. Automatic compaction starts at the configured fraction of the remaining budget. The fallback estimate is conservative: one token per UTF-8 byte of serialized messages and tools, plus structural overhead. This may compact earlier than a model-specific tokenizer would. Endpoint token usage is displayed when returned. If protected context or an indivisible archived turn cannot fit, Argus stops with an actionable error rather than silently trimming it.

SQLite retains original messages, replay context, summaries, task dependencies, queued steering messages, and tool execution records. Interrupted assistant streams are marked incomplete. On resume, incomplete tool chains receive recovered results or an explicit uncertain/not-executed result. The model must inspect effects before deciding whether to retry; Argus does not replay side effects automatically. Runtime events and known credentials are redacted in diagnostic text; the conversation archive is local and contains the actual model messages.

## Development

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./cmd/argus
```

Tests use fake Chat Completions endpoints and local MCP servers; no model credentials are needed. Packages separate configuration, transport, persistence, tools, agent runtime, and TUI. The SQLite schema is versioned with `PRAGMA user_version`.

The transcript renders Markdown using Glamour: headings, emphasis, lists, links, tables, and highlighted fenced code blocks. Streaming replies, team messages, and reasoning use the same renderer; Ctrl+D reveals reasoning and tool details. Tool output stays literal. Rendering wraps to the transcript width, respects `NO_COLOR`, and leaves the original Markdown and `reasoning_content` unchanged in SQLite.
