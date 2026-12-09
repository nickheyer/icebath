# Icebath Headless Harness & 5-Year Terminal UI Reference Architecture

> **Core Principle:** The agent harness (`icebath server` / `internal/kernel`) should have **zero knowledge of any terminal UI**. Any interface—your custom Go TUI, a headless CLI runner, an IDE client over ACP, or a web/mobile client—slots in cleanly over typed ConnectRPC streams. And the TUI itself should require **zero invented terminology**: if a developer already knows Claude Code, Codex CLI, tmux, lazygit, or VS Code, every part of Icebath should be immediately obvious on day one and still scale effortlessly 5 years from now as agents become asynchronous background teams.

---

## 1. Making the Harness 100% Headless & UI-Agnostic

### 1.1 Target Process & Package Boundary

Icebath already gets the hard backend part right: a unified Go daemon (`internal/server`) exposing 60+ typed Protobuf/ConnectRPC services (`proto/icebath/...`). To make the harness completely UI-agnostic so your custom Go TUI can slot in cleanly, separate the binary into two strictly decoupled layers:

```mermaid
flowchart LR
  subgraph CORE["Headless Harness Core (Zero pkg/tui or pkg/ui imports)"]
    direction TB
    K["Headless Kernel (internal/kernel)"] --> SRV["ConnectRPC Server (internal/server)"]
    SRV --> AG["Agent Runner & Subagents (internal/runner, internal/delegation)"]
    SRV --> SESS["Sessions, Checkpoints & Worktrees (internal/sessions, internal/checkpoints)"]
    SRV --> AUTH["Providers, Vault & Approvals (internal/provider, internal/approvals)"]
    SRV --> EXT["Tools, MCP, Cron, Kanban & Chat Gateway (internal/gateway, internal/plugins)"]
  end

  subgraph UI["Pluggable Frontend Slot (Any UI Implements Frontend)"]
    direction TB
    IFACE["Frontend.Run(ctx, *connect.Client) error"]
    TUI["Custom Go TUI (Your Engine)"]
    ACP["IDE / ACP Client (internal/acp)"]
    HTTP["Headless CLI / OpenAI API (internal/api)"]
  end

  SRV <-->|"Typed ConnectRPC + Server Streams"| IFACE
  IFACE --- TUI
  IFACE --- ACP
  IFACE --- HTTP
```

### 1.2 Exact Decoupling Fixes Needed Today (Phase 0 in `TODO.md`)

Right now, a small set of server and kernel files still import `pkg/tui` or `pkg/ui`, preventing pure headless compilation of the backend:

| Current Leak Site | Imported UI Symbol | Clean Headless Replacement |
| :--- | :--- | :--- |
| [agent/server/agent.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/agent.go#L391), [btw.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/btw.go#L98), [mixture.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/mixture.go#L389), [subagents.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/subagents.go#L270), [sessions/server/server.go](file:///home/nick/code/icebath/internal/sessions/server/server.go#L468) | `tui.Reason(err)` | Move pure error-to-user-message formatting into a headless package (`pkg/rpcerr.Reason(err)`). |
| [agent/server/titles.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/titles.go#L28) | `cards.Unfolded(display, text)` | Move paste-placeholder unfolding into a headless text utility (`internal/pastes` or `pkg/strs`). |
| [internal/extensions/install.go](file:///home/nick/code/icebath/internal/extensions/install.go#L253), [validate.go](file:///home/nick/code/icebath/internal/extensions/validate.go#L152) | `theme.Parse(name, data)` | Move pure YAML theme schema validation out of `pkg/ui/theme` into a UI-agnostic config/schema package. |
| [internal/kernel/compose.go](file:///home/nick/code/icebath/internal/kernel/compose.go), [internal/kernel/start.go](file:///home/nick/code/icebath/internal/kernel/start.go) | `internal/app`, `pkg/tui`, `pkg/ui/lang`, `internal/**/app` | Split `ComposeHeadless()` from `ComposeTUI()`, passing a `Frontend` callback into `Start()` so `icebath server` and headless tests boot with zero TUI code. |

### 1.3 The 5 ConnectRPC Contracts Any Frontend Slots Into

Your custom Go TUI (or any future GUI/web client) only needs to talk to these five headless RPC surfaces—never internal Go structs:

1. **Session & Stream Service (`AgentService` + `SessionService`):** Send/steer/queue/stop messages, subscribe to `Watch` streams (text deltas, reasoning summaries, tool start/finish events, subagent spawn/status events, token/context usage), list/fork/clone/rewind sessions.
2. **Pending Prompts / Approvals Queue (`ApprovalsService` + `AgentService` clarify/sudo/OAuth prompts):** Single ordered stream of pending questions, tool approvals, password prompts, and rate-limit choices—tagged with `session_id` and `owned_by_this_process`.
3. **Slash Commands & Autocomplete (`SlashService`):** `ListCommands()`, `Complete(input, cursor)`, and `Execute(session_id, line)` so `/commands` and `@file` completions work identically across TUI, ACP, and chat platforms.
4. **Live Sandbox Terminal & Diffs (`TerminalService` + `CheckpointService`):** Attach to a PTY byte stream, inspect git worktree / checkpoint diffs, and manage background processes.
5. **Typed Config Schema & Profiles (`ConfigService` + `ProviderService` + `ProfileService`):** Read schema-described settings (`section`, `key`, `type`, `value`, `default`, `short_help`), filter modified overrides (`/diff`), switch models/accounts, and run `/factory-reset`.

### 1.4 Custom Go TUI Engine Performance Contract

Because the backend stays behind ConnectRPC, your custom Go TUI can be purely reactive and zero-lag:
- **Snapshot-based rendering (`atomic.Pointer[ViewState]`):** Background goroutines consume ConnectRPC streams, update state, and publish an immutable `ViewState` snapshot. The render loop reads only the latest snapshot—zero mutex contention and zero RPCs on draw.
- **0 FPS when idle:** No polling loops or cursor-blink redraw timers (use native terminal cursor escape codes `\x1b[5 q`). Only redraw on key/mouse input, terminal resize, or incoming ConnectRPC stream events (coalesced at `16ms` during fast token streaming).
- **1 Hz timer updates only if a clock is visible:** If a live elapsed timer (`14s`) is visible on screen, dirty *only* those cells once per second—never re-wrap markdown.
- **OS-native shortcuts untouched:** Never intercept `Cmd+C`, `Cmd+V`, `Ctrl+Shift+C`, or host window bindings.

---

## 2. What Users Prefer Today—and for the Next 5+ Years

Over the past two years, developer consensus settled clearly on tools like **Claude Code** and **Codex CLI**: start instantly in a clean chat + input box, keep tool output collapsed to 1 line, and use `/commands` and `@files`. Over the **next 5+ years**, the biggest shift is moving from **babysitting 1 agent** to **supervising 3–10 parallel background tasks/agents** (worktrees, subagents, cron jobs, external Telegram/Slack threads), reviewing their code diffs, and unblocking them quickly when they hit an approval or quota wall.

That points to **5 dead-simple, zero-jargon UI patterns** everyone already understands:

### Pattern 1: Clean Chat + Input Box by Default (Zero Clutter)
When you launch `icebath`, all you see is a **1-line status bar** at the top, the **conversation**, and the **input box** at the bottom. No permanent mascot boxes, no 65-tab settings sidebar, no duplicate bottom command bars, and no multi-paragraph prose descriptions.

```
┌─ icebath · CLEANUP_DEV · gpt-6.2 · 18% ctx · 2 agents running ─────────────────────────────────┐
│                                                                                                │
│  You: Audit all plugins for hardcoded providers and fix the test suite.                        │
│                                                                                                │
│  ▸ Read 12 files (0.2s)                                                                        │
│  ▸ Subagent: provider-cleanup · running (14s · 12 tools)                              [Enter]  │
│  ▸ Subagent: test-fixes · needs approval                                              [Enter]  │
│  ▸ Ran go vet ./... (exit 0 · 0.3s)                                                            │
│                                                                                                │
│  Found 3 hardcoded provider references in picks.go and local.go. Waiting on your approval      │
│  for the test-fixes subagent before editing shared mocks.                                      │
│                                                                                                │
├────────────────────────────────────────────────────────────────────────────────────────────────┤
│ > _                                                                                            │
│   / commands · @ files/agents · ! shell · Ctrl+B agents (2) · Ctrl+, settings                  │
└────────────────────────────────────────────────────────────────────────────────────────────────┘
```

- **Why it lasts 5+ years:** Clean text-first ergonomics never go out of style. Unused features stay completely out of sight until you need them.
- **Standard prefixes everyone knows:**
  - Plain text: send message (or `Enter` to steer / `Tab` to queue while the agent is busy).
  - `/`: slash commands + command autocomplete (`/model`, `/diff`, `/sessions`, `/cron`, `/settings`, `/factory-reset`).
  - `@`: attach files, folders, skills, or mention a subagent (`@internal/provider/`, `@subagent:provider-cleanup`).
  - `!`: run a shell command directly in the session's sandbox/worktree (`!make test`).

### Pattern 2: Toggleable Sessions & Agents Sidebar (`Ctrl+B`, Like VS Code / Cursor / tmux)
As soon as you spawn subagents, open a git worktree, or check a background cron/Telegram thread, you need a fast way to see what is running and jump between them without digging through menus. Pressing `Ctrl+B` toggles a familiar left sidebar—color-coded by whether this terminal owns the session or is just watching it:

```
┌─ SESSIONS & AGENTS (Ctrl+B) ─────┬─ main · CLEANUP_DEV · gpt-6.2 · 34% ctx ────────────────────┐
│ ● main (this chat)               │  You: Fix the oauth refresh race.                           │
│   ├─ ◐ subagent: oauth-fix (14s) │  ▸ Edited internal/credentials/oauth.go (+24 -8)   [Enter]  │
│   ├─ ● subagent: tests (APPROVAL)│  ▸ Ran make test (passed · 0.9s)                   [Enter]  │
│   └─ ✓ subagent: docs (done)     │                                                             │
│                                  │  Fixed the refresh race and verified with make test.        │
│ OTHER TERMINALS / CHATS          │                                                             │
│ 🔒 telegram: ops-alerts          │                                                             │
│ 🔒 cron: nightly-audit (done)    │                                                             │
├──────────────────────────────────┴─────────────────────────────────────────────────────────────┤
│ > _                                                                                            │
└────────────────────────────────────────────────────────────────────────────────────────────────┘
```

- **Owned vs. Foreign Sessions (Safe by Default):**
  - Sessions spawned by **this** terminal (`main` + its subagents/forks) are directly interactive.
  - Sessions from **other** terminal processes, cron runs, or Telegram/Discord/Slack open with a clear **`READ-ONLY`** banner and `[Clone to New Session]` / `[Take Over]` buttons—impossible to corrupt accidentally.

### Pattern 3: On-Demand Right Split Pane (Like tmux / VS Code)
Instead of dumping 500-line subagent prompts, full file diffs, or raw terminal logs into your main chat, every tool row (`▸ Edited ...`, `▸ Ran ...`, `▸ Subagent ...`) stays **1 line** in chat. Press `Enter` on any row (or click it) to open a **Right Split Pane** with a single scrollbar:
- **Code Edit row** → opens the unified diff in the right pane.
- **Shell / PTY row** → opens the live terminal stream (`[Kill]`, `[Send Input]`).
- **Subagent row** → opens that subagent's own chat transcript (`[Send Message]`, `[Stop]`).
- **Checkpoint / Rewind** → shows files changed at each turn before restoring.

### Pattern 4: Non-Blocking Inline Approval Bar (Never Steals Your Draft)
Whether an approval comes from your main agent, a background subagent, an MCP tool OAuth prompt, or an OpenAI rate-limit choice (`Wait / Switch Account / Retry`), it renders in a clean **2-line prompt bar directly above the input box**:

```
┌────────────────────────────────────────────────────────────────────────────────────────────────┐
│  ⚠ APPROVAL (1 of 2 pending · subagent: tests)                                                 │
│  Run bash: rm -rf dist/ && mkdir dist     [y] Allow once   [a] Always allow   [n] Deny   [Tab] │
├────────────────────────────────────────────────────────────────────────────────────────────────┤
│  > finishing my note about the oauth bug_          (Your cursor & draft text are never lost!)  │
└────────────────────────────────────────────────────────────────────────────────────────────────┘
```

### Pattern 5: Flat, Searchable Settings (`Ctrl+,`) & `/diff`
Instead of 65 nested tabs where runtime items (`Jobs`, `Sessions`, `Kanban`) are mixed with config keys and 30%-height prose boxes:
- **Runtime features stay in normal views/commands** (`/sessions`, `/cron`, `/kanban`, `/mcp`, `/skills`).
- **Settings (`Ctrl+,`)** has just **5 plain-English categories** (`Models & Accounts`, `Tools & MCP`, `Safety & Approvals`, `Chat Apps & Automation`, `System & Profiles`), a **live search box at the top**, a **`[Modified Only]`** toggle (same as `/diff`), and **1-line inline descriptions** (`<= 8 words`).
- **Symmetric Providers:** Every model provider (OpenAI, Anthropic, Local OpenAI-Compatible endpoints like Ollama/llama.cpp/LM Studio, etc.) uses the exact same `Provider → Accounts (OAuth / API Key / Endpoint) → Models` structure—zero privileged defaults or duplicated provider tabs.
- **Built-in `/factory-reset`:** Opens a clear checkbox confirmation showing exactly what will be wiped (config overrides, sessions, cache) and what stays safe (Vault secrets) unless checked.

---

## 3. Feature Mapping Across Every Harness Subsystem (Plain-English Summary)

| Feature Area | How Users Access It | ConnectRPC Service |
| :--- | :--- | :--- |
| **Chat, Steer, Queue, Forks** | Type in Input Box (`Enter` send/steer, `Tab` queue); `/fork` | `AgentService`, `SessionService` |
| **Subagents & Parallel Tasks** | Left Sidebar (`Ctrl+B`) + 1-line chat rows (`Enter` opens split pane) | `AgentService.Subagents` |
| **Approvals, Clarify, OAuth & Quota Prompts** | Inline Approval Bar above Input Box (`y/a/n`, `Tab` next pending) | `ApprovalsService`, `AgentService` |
| **Code Diffs, Checkpoints & Rewind** | `Enter` on file edits, or `/rewind` split pane with diff preview | `CheckpointService`, `WorktreeService` |
| **Shell Commands & Sandboxes** | `!command` in Input Box; `/sandbox` (Local, Docker, SSH, Modal, etc.) | `TerminalService` |
| **Models, Accounts & Local Endpoints** | `/model` picker or `Ctrl+,` → `Models & Accounts` | `ProviderService`, `ModelsService` |
| **MCP Servers, Tools & Skills** | `/mcp`, `/skills`, `/tools` or `Ctrl+,` → `Tools & MCP` | `McpService`, `SkillsService`, `ToolService` |
| **Memory & Project Rules (`SOUL.md`, `AGENTS.md`)** | `/memory`, `/context` (token breakdown + compact), `@memory` | `MemoryService`, `ContextService` |
| **Cron Jobs, Loops, Kanban & Chat Apps** | `/cron`, `/kanban`, `/bridges` (Telegram, Discord, Slack, etc.) | `CronService`, `KanbanService`, `GatewayService` |
| **Secrets Vault, Doctor, Profiles & Factory Reset** | `/vault`, `/doctor`, `/profile`, `/diff`, `/factory-reset` | `VaultService`, `DoctorService`, `ConfigService` |
