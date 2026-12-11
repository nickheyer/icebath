# Hermes (`main`) vs. Icebath: Exhaustive Harness Feature Diff

> **Upstream Snapshot:** `NousResearch/hermes-agent` `main` @ [`3f521e42240d`](https://github.com/NousResearch/hermes-agent/commit/3f521e42240dd96e6b21f65807053260c030d101) (`2026-12-08 00:29:20 -0800`) — _fix(desktop): no empty "Worked for" line over a turn of generated images; core E2E follow the per-call work log_  
> **Icebath Codebase:** `/home/nick/code/icebath` (`1,790` Go/Proto packages indexed across `cmd/`, `internal/`, `pkg/`, `proto/`)  
> **Audit Coverage:** **3,759 / 3,759 (100.0%)** in-scope modules (`1,192,337` LOC · `57,024` AST-extracted classes/functions) audited across 12 parallel shards / 39 chunks (`0` skipped modules).

---

## 1. Executive Summary & Quantitative Parity

Across the **3,759** TUI and core agent harness modules in latest Hermes `main`, **2,890 modules (76.9%)** have existing Go counterparts in Icebath (`1,040` `1:1` + `1,134` `TRIMMED` + `716` `PARTIAL`). The remaining **869 `MISSING` modules (23.1%)** break down into **443** additions landed on Hermes `main` after the fork (`NEW_UPSTREAM_MAIN`), **160** unported harness/CLI/UI features (`UNPORTED_FEATURE`), and **266** Python-runtime shims (`PYTHON_RUNTIME_ONLY`) intentionally rendered obsolete by Icebath's single static Go binary.

Meanwhile, Icebath maintains **55 significant Icebath-only packages/capabilities** with no upstream Hermes counterpart—most notably its typed Protobuf/ConnectRPC daemon (`proto/icebath` + `internal/server`), native Go tiling window manager (`pkg/ui`), pure-Go VT220 terminal emulator (`pkg/term`), `wazero` WebAssembly + Go extension SDK (`pkg/extensionsdk` + `internal/extensions`), pure-Go HuggingFace/SentencePiece/GGUF tokenizers (`pkg/tokenizers`), pure-Go Termux APT/ELF relocator (`pkg/termux`), built-in `internal/osv` vulnerability scanner, `internal/pause` emergency stop, `internal/power` battery monitor, and 15+ extra built-in platform/memory/tool plugins.

| Metric | Count | Share | Notes |
| :--- | ---: | ---: | :--- |
| **Total Non-`.git` Files in `hermes-main`** | 30,376 | 100.0% | Full upstream repository walk |
| **Excluded Non-TUI / Test / Desktop / Web Files** | 23,645 | 77.8% | `apps/`, `web/`, `website/`, `tests/`, `evals/`, desktop/web CLI surfaces |
| **Audited In-Scope TUI & Harness Modules** | **3,759** | **100.0%** | `1,192,337` LOC · `57,024` extracted classes/functions |
| **`1:1` — Full Functional Parity** | **1,040** | **27.7%** | Complete functional behavior ported to Icebath Go |
| **`TRIMMED` — Intentional Go Adaptation** | **1,134** | **30.2%** | Streamlined for static Go types, ConnectRPC, single binary, or `wm` cards |
| **`PARTIAL` — Ported with Missing Functions** | **716** | **19.0%** | Core area exists in Go, missing specific upstream functions/sub-flows |
| **`MISSING` (`NEW_UPSTREAM_MAIN`)** | **443** | **11.8%** | Added on upstream `hermes-agent` `main` since Icebath fork |
| **`MISSING` (`UNPORTED_FEATURE`)** | **160** | **4.3%** | Unported CLI, TUI, approval, gateway, or runtime capabilities |
| **`MISSING` (`PYTHON_RUNTIME_ONLY`)** | **266** | **7.1%** | `uv`/venv/pip/importlib/ctypes plumbing obviated by static Go binary |

### Architecture Divergence Overview

```mermaid
flowchart TB
  subgraph UP["Upstream Hermes main (Python + Node/Ink)"]
    direction LR
    UCLI["cli.py + hermes_cli (831 mod)"] --> UTG["tui_gateway WS/RPC (137 mod)"]
    UTG --> UUI["ui-tui React-Ink (381 mod)"]
    UTG --> UAG["run_agent + agent/ (531 mod)"]
    UTG --> UGAT["gateway/ + relay/ (448 mod)"]
    UAG --> UTL["tools/ + approval/ + browser/ + terminal_backends/ (383 mod)"]
    UAG --> UPERS["persistence/ + cron/ (249 mod)"]
    UPM["pm/ + plugins/ + skills/ (707 mod)"] --> UAG
  end

  subgraph IB["Icebath (Single Static Go Binary + Registry + Tiling WM)"]
    direction LR
    IK["cmd/icebath -> internal/kernel"] --> ISRV["internal/server (ConnectRPC + proto/icebath)"]
    ISRV --> IUI["pkg/tui + pkg/ui/wm + pkg/ui/cards"]
    ISRV --> IAG["internal/plugins/defaults/agents/agent + internal/runner"]
    ISRV --> IGAT["internal/gateway + internal/plugins/defaults/platforms"]
    ISRV --> ITL["internal/approvals + internal/terminal + internal/plugins/defaults/tools"]
    ISRV --> IPERS["internal/sessions + internal/plugins/defaults/automation/cron"]
    IREG["pkg/registry + internal/extensions (Go/WASM) + internal/packages"] --> ISRV
  end
```

### 12-Shard Quantitative Rollup

| Shard | Subsystem | Modules | Symbols | `1:1` | `TRIMMED` | `PARTIAL` | `MISSING` (New / Unported / PyOnly) |
| :---: | :--- | ---: | ---: | ---: | ---: | ---: | :--- |
| `01` | Root Core, Bootstrap, State, Platform & Session Rules | 92 | 1,479 | 17 | 32 | 15 | **28** (`8` / `0` / `20`) |
| `02` | CLI & TUI Launcher, Subcommands, Setup & Worktrees (`hermes_cli`) | 831 | 15,373 | 200 | 200 | 161 | **270** (`131` / `78` / `61`) |
| `03` | TUI Gateway JSON-RPC / WS Bridge (`tui_gateway`) | 137 | 3,374 | 13 | 51 | 48 | **25** (`11` / `1` / `13`) |
| `04` | TUI Frontend & Ink Renderer vs. Icebath TUI/WM (`ui-tui`) | 381 | 1,872 | 112 | 158 | 65 | **46** (`17` / `22` / `7`) |
| `05` | Agent Core A: Init, Providers, Auxiliary, Compression & Checkpoints (`agent/[a-m]`) | 248 | 4,931 | 126 | 62 | 40 | **20** (`5` / `5` / `10`) |
| `06` | Agent Core B: Prompting, Reasoning, Redaction, Relay, Review & Usage (`agent/[n-z_0-9]`) | 283 | 4,293 | 82 | 78 | 60 | **63** (`39` / `7` / `17`) |
| `07` | Multi-Platform & Hosted-Room Session Gateway (`gateway`) | 448 | 7,894 | 77 | 167 | 99 | **105** (`62` / `23` / `20`) |
| `08` | Tools A, Approvals & Browser Runtime (`approval`, `browser`, `tools/[a-m]`) | 230 | 3,424 | 60 | 21 | 45 | **104** (`49` / `1` / `54`) |
| `09` | Tools B & Terminal Backends (`terminal_backends`, `tools/[n-z_]`) | 153 | 2,576 | 40 | 28 | 35 | **50** (`28` / `1` / `21`) |
| `10` | Persistence Engine & Cron Scheduler (`persistence`, `cron`) | 249 | 4,675 | 15 | 63 | 85 | **86** (`71` / `8` / `7`) |
| `11` | Plugins, Providers, Skills, Speech, Bots, ACP & Locales | 647 | 6,087 | 291 | 262 | 50 | **44** (`21` / `12` / `11`) |
| `12` | Package Manager (`pm`) & Reverse Icebath-Only Package Audit | 60 | 1,046 | 7 | 12 | 13 | **28** (`1` / `2` / `25`) |
| **Total** | **All 12 Shards** | **3,759** | **57,024** | **1,040** | **1,134** | **716** | **869** (`443` / `160` / `266`) |

### Companion Artifacts (Full 1-by-1 Module & Function Data)

- [feature_diff_catalog_core_tui.md](file:///home/nick/.gemini/antigravity/brain/8a82f365-0071-4b94-8ab5-c862dc54c645/feature_diff_catalog_core_tui.md) — Unabridged 1-by-1 catalog for Shards `01`–`04` (`1,441` modules).
- [feature_diff_catalog_agent_gateway.md](file:///home/nick/.gemini/antigravity/brain/8a82f365-0071-4b94-8ab5-c862dc54c645/feature_diff_catalog_agent_gateway.md) — Unabridged 1-by-1 catalog for Shards `05`–`07` (`979` modules).
- [feature_diff_catalog_tools_plugins_pm.md](file:///home/nick/.gemini/antigravity/brain/8a82f365-0071-4b94-8ab5-c862dc54c645/feature_diff_catalog_tools_plugins_pm.md) — Unabridged 1-by-1 catalog for Shards `08`–`12` (`1,339` modules + 55 Icebath-only packages).
- [tui_interactive_prototype.html](file:///home/nick/.gemini/antigravity/brain/8a82f365-0071-4b94-8ab5-c862dc54c645/tui_interactive_prototype.html) — Standalone interactive Deck & Lens TUI simulator + live searchable Parity Explorer over all 3,759 modules.
- [theoretical_tui_architecture.md](file:///home/nick/.gemini/antigravity/brain/8a82f365-0071-4b94-8ab5-c862dc54c645/theoretical_tui_architecture.md) — Theoretical TUI harness architecture designed around these exact subsystems.

---

## 2. Actionable Parity Gap Clusters (`716 PARTIAL` + `603` Non-Python-Only `MISSING`)

### 2.1 TUI Composer, Slash Commands, CLI & Frontend (`Shards 02, 03, 04`)

| Gap Cluster | Key Upstream Modules | Status | Icebath Go Counterparts & Specific Missing Functions / Deltas |
| :--- | :--- | :---: | :--- |
| **Composer `!command` Shell Bypass** | `hermes_cli/bang_shell.py`, `ui-tui/src/app/submissionCore.ts` | `MISSING` (`UNPORTED_FEATURE`) | No `!command` direct sandbox execution mode exists in [pkg/ui/cards/composer.go](file:///home/nick/code/icebath/pkg/ui/cards/composer.go) or [internal/plugins/defaults/agents/agent/app/chat.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/app/chat.go). |
| **`/blueprint` Slash Command** | `hermes_cli/blueprint_cmd.py` | `PARTIAL` | Backend cron & skill blueprints exist in [internal/plugins/defaults/automation/cron/server/blueprints.go](file:///home/nick/code/icebath/internal/plugins/defaults/automation/cron/server/blueprints.go) and [internal/skills/blueprints.go](file:///home/nick/code/icebath/internal/skills/blueprints.go), but `handle_blueprint_command`, `match_blueprint` fuzzy query, and `slot=value` parsing are missing from `cron/slash/slash.go` and `agent/slash/slash.go`. |
| **Unified `/reload [mcp\|skills]` & `/now` Inline Bypass** | `hermes_cli/cli_reload_command.py`, `hermes_cli/cli_tui/inline_commands.py`, `hermes_cli/commands.py` | `PARTIAL` | `/reload` in [internal/plugins/defaults/agents/agent/server/reload.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/reload.go) only reloads `.env` while MCP uses `/reload-mcp` ([mcp/slash/slash.go](file:///home/nick/code/icebath/internal/plugins/defaults/tools/mcp/slash/slash.go)); no `/now` immediate queue bypass or `RETIRED_COMMANDS` hints. |
| **Top-Level CLI Flags & Fast `--version`** | `hermes_cli/_parser.py`, `hermes_cli/_startup_fast.py`, `hermes_cli/completion.py`, `hermes_cli/clipboard_cmd.py` | `PARTIAL` / `MISSING` | [cmd/icebath/main.go](file:///home/nick/code/icebath/cmd/icebath/main.go) & [internal/cli/cli.go](file:///home/nick/code/icebath/internal/cli/cli.go) lack top-level `-V/--version`, `--cpu-profile`, `-t/--toolsets`, dynamic `-p/--profile` shell completion (`_hermes_profiles`), and `clipboard` CLI subcommand. |
| **Post-OAuth CLI Model Picker & Agent Plugin Metadata** | `hermes_cli/auth_model_picker.py`, `hermes_cli/agent_plugins.py` | `PARTIAL` | `icebath auth add` ([internal/provider/cli/auth.go](file:///home/nick/code/icebath/internal/provider/cli/auth.go)) skips interactive post-login model selection (`_prompt_model_selection`). [internal/extensions/manifest.go](file:///home/nick/code/icebath/internal/extensions/manifest.go) supports Agent Plugins v1 `plugin.json`/`mcp.json`, but omits `com.nousresearch.hermes` metadata (`_server_trust`, `_server_costs`, `${PLUGIN_ROOT}`/`${PLUGIN_DATA}` expansion). |
| **TUI Render / Selection / Rewind Primitives** | `ui-tui/packages/hermes-ink/src/*`, `ui-tui/src/components/rewind*.tsx`, `fpsOverlay.tsx` | `PARTIAL` / `MISSING` | [pkg/ui/wm/input.go](file:///home/nick/code/icebath/pkg/ui/wm/input.go) lacks `<NoSelect>` non-selectable cell masks during drag selection; [pkg/ui/cards/page.go](file:///home/nick/code/icebath/pkg/ui/cards/page.go) and [pkg/ui/wm/render.go](file:///home/nick/code/icebath/pkg/ui/wm/render.go) lack `ScrollBox` sticky-bottom scrollback coalescing and interactive error/FPS diagnostic overlays; `tui_gateway/contracts/*` (`19` gaps) uses per-service ConnectRPC streams instead of `canonical_hello` capabilities negotiation. |
| **TUI Gateway Checkpoints & Change Watcher** | `tui_gateway/checkpoints.py`, `tui_gateway/change_watcher.py` | `PARTIAL` | [internal/checkpoints/checkpoints.go](file:///home/nick/code/icebath/internal/checkpoints/checkpoints.go) implements `Restore`/`Diff`/`List`, but omits `undo_rollback_hint_for` rollback suggestions; `tui_gateway/connection_capabilities.py` client feature capability negotiation is absent. |

### 2.2 Agent Core, Prompt-Cache Lifecycle & Compaction (`Shards 01, 05, 06`)

| Gap Cluster | Key Upstream Modules | Status | Icebath Go Counterparts & Specific Missing Functions / Deltas |
| :--- | :--- | :---: | :--- |
| **Prompt-Cache Economics & Idle Edge Compaction** | `agent/prompt_cache_lifecycle/*` (8 modules: `divergence.py`, `economics.py`, `edge.py`, etc.) | `MISSING` (`NEW_UPSTREAM_MAIN`) | Upstream added blake2b per-segment prefix divergence tracking (`divergence.py`), keep-alive vs. cache-miss cost math (`evaluate_economics`), and idle cache-edge compaction/offload triggers (`human_paced`, `_compaction_reason`). Not ported to Icebath's context compressor ([internal/contexts](file:///home/nick/code/icebath/internal/contexts)). |
| **Native Compaction & Prompt Refresh Deltas** | `agent/native_compaction.py`, `run_agent.py`, `agent/subagents/*` (7 modules), `agent/lsp/*` (4 modules) | `PARTIAL` | [internal/plugins/defaults/agents/agent/server/turn.go](file:///home/nick/code/icebath/internal/plugins/defaults/agents/agent/server/turn.go) & [internal/contexts](file:///home/nick/code/icebath/internal/contexts) port `nativeMargin=8192`/`nativeShare=0.8` compaction and 400 rejection learning, but miss `_is_ollama_glm_backend`/`_should_treat_stop_as_truncated`, `_codex_silent_hang_hint`, `notification_presentation` ContextVar callback muting, and newer subagent/LSP helper refinements. |
| **Host Hardware Probes & Mac CLT / Windows Alias Guards** | `hermes_platform/host/{facts,products,darwin_pci}.py`, `hermes_platform/resolver/{git,known_dirs,windows_package}.py` | `PARTIAL` | [pkg/proc/gpu.go](file:///home/nick/code/icebath/pkg/proc/gpu.go) & [internal/git/git.go](file:///home/nick/code/icebath/internal/git/git.go) cover GPU/RAM/N1X detection and PATH lookup, but omit IOKit `IOPCIDevice` vendor probes (`darwin_pci`), `cpu_model()` brand strings, `rtx_spark` vs `dgx_spark` classification, `_CltGitCache` negative TTL on macOS, Win32 `IO_REPARSE_TAG_APPEXECLINK`, and `StartupWatchdogHandle` (`hermes_startup_watchdog.py`). |
| **Session Import Bounds & Activity Provenance** | `session_rules/{activity,imports,local_create,session_ids}.py`, `utils/{text,urls}.py` | `PARTIAL` | [internal/sessions/imports.go](file:///home/nick/code/icebath/internal/sessions/imports.go) & [internal/plugins/defaults/sessions/sqlite/sessions/records.go](file:///home/nick/code/icebath/internal/plugins/defaults/sessions/sqlite/sessions/records.go) lack `IMPORT_MAX_MESSAGES`/`IMPORT_MAX_BYTES` hard bounds, 120-char `bound_activity_description` capping, `is_known_session_id` centralized prefix recognizer, and `same_base_url_origin` bearer-secret origin guard ([internal/provider/provider.go](file:///home/nick/code/icebath/internal/provider/provider.go)). |

### 2.3 Tools, Hosted Connectors, User-Device Bridge & Approval Detection (`Shards 08, 09`)

| Gap Cluster | Key Upstream Modules | Status | Icebath Go Counterparts & Specific Missing Functions / Deltas |
| :--- | :--- | :---: | :--- |
| **Hosted Connector Catalog & Batch Dispatch** | `tools/connectors/*` (34 modules: `account.py`, `catalog.py`, `catalog_tool.py`, etc.) | `MISSING` (`NEW_UPSTREAM_MAIN`) / `PARTIAL` | Icebath only provides local MCP servers (`manage_connections` in [internal/plugins/defaults/tools/mcp/tools](file:///home/nick/code/icebath/internal/plugins/defaults/tools/mcp/tools)) with static catalog manifests; all hosted Nous/Composio connector discovery (`manage_catalog`), account targeting, and batch call dispatch are absent. |
| **Remote `device="user"` Execution Bridge** | `tools/user_device/*` (7 modules), `terminal_backends/device.py`, `hermes_platform/{declaration,resolver/*}` | `MISSING` (`NEW_UPSTREAM_MAIN`) | Upstream Desktop/Client capability bridge (`device.authorize`, `device.exec`, `device.release` and desktop-app availability probing) has no equivalent in Icebath. |
| **Hardened Shell Threat Detection & Normalization** | `approval/detection/*` (18 modules: `ansi_c.py`, `applescript.py`, `config_set.py`, `fetch_exec.py`, `deny_projection.py`, `env_split.py`, `git_options.py`) | `MISSING` (`NEW_UPSTREAM_MAIN`) / `PARTIAL` | [internal/approvals/detect/detect.go](file:///home/nick/code/icebath/internal/approvals/detect/detect.go) & [internal/approvals/floors.go](file:///home/nick/code/icebath/internal/approvals/floors.go) lack ANSI-C `$'...'` escape decoding (`ansi_c`), `osascript`/AppleScript/JXA classification (`applescript`), `config set|unset` tamper protection (`config_set`), `DownloadThenRunMatcher` download-then-execute correlation (`fetch_exec`), `_dequoted_escape`, and full GNU `env -S` splitting (`env_split`). |
| **Terminal Backend Conformance, Streaming Scrub & Multi-Tenant Scope** | `terminal_backends/{backends,conformance,credential_files,docker,environment,environment_output,environment_processes,hosted_scope}.py` | `PARTIAL` / `MISSING` | [internal/terminal](file:///home/nick/code/icebath/internal/terminal) & [internal/plugins/defaults/terminals](file:///home/nick/code/icebath/internal/plugins/defaults/terminals) cover local/docker/ssh/modal/daytona/vercel/singularity backends, but omit `hosted_scope` multi-tenant isolation + conformance tests, `ExactValueStreamScrubber` real-time secret scrubbing in `environment_output`, `_cd_with_fallback`, and per-environment `LongLivedProcessMixin` process tracking. |
| **Computer Use & Desktop VNC/RFB** | `tools/computer_use/*` (6 gaps), `bots/desktop/rfb_filter.py` | `PARTIAL` / `MISSING` | [internal/plugins/defaults/tools/computeruse](file:///home/nick/code/icebath/internal/plugins/defaults/tools/computeruse) & [internal/botdesktop](file:///home/nick/code/icebath/internal/botdesktop) omit `open_rfb_stream` / `RfbClientFilter` VNC WebSocket frame filtering and recent upstream `computer_use` updates. |

### 2.4 Gateway, Team Room Relay, Persistence & Cron Evolution (`Shards 07, 10, 11`)

| Gap Cluster | Key Upstream Modules | Status | Icebath Go Counterparts & Specific Missing Functions / Deltas |
| :--- | :--- | :---: | :--- |
| **Team Gateway Hosted-Room Relay** | `gateway/relay/*` (17 modules), `gateway/cron_fire.py`, `gateway/chat_mute.py`, `gateway/cgroup_cleanup.py`, `gateway/bot_loop_guard.py` | `MISSING` (`NEW_UPSTREAM_MAIN`) / `PARTIAL` | Icebath supports direct cross-gateway rooms ([internal/plugins/defaults/agents/rooms](file:///home/nick/code/icebath/internal/plugins/defaults/agents/rooms)), but lacks the new upstream Team Gateway `RelayPlatformAdapter` (`gateway/relay/`), `/api/cron/fire` JWT webhook (`cron_fire`), `/mute` per-chat mute command (`chat_mute`), `ExecStopPost` cgroup reaper (`cgroup_cleanup`), and `_Chain` `max_hops`/`duplicate_ask_hash` loop guard. |
| **Messaging Platform Manifests & Catalog Plugins** | `hermes_cli/commands_platforms.py`, `plugins/platforms/*` (41 gaps), `hermes_cli/catalog_platform*.py` | `PARTIAL` / `MISSING` | [internal/plugins/defaults/platforms](file:///home/nick/code/icebath/internal/plugins/defaults/platforms) compiles 19+ adapters directly in Go (including 7 Icebath-only Chinese/IoT platforms), omitting upstream `slack_app_manifest`/`slack_native_slashes`, `discord_skill_commands_by_category`, and dynamic catalog platform auto-installation (`catalog_platforms.py`). |
| **Modular Persistence (`sqlite`, `authority`, `workers`)** | `persistence/{sqlite,authority,workers,conversation,core,gateway}/*` (~122 gaps) | `PARTIAL` / `MISSING` | Upstream split `hermes_state.py` into modular persistence layers with `principal_id`/`request_id`/`digest` idempotent admissions (`persistence/authority/admissions.py`), receipted bindings (`bindings.py`), and background persistence workers (`persistence/workers/`). Icebath implements SQLite sessions & `coordination.go` in [internal/plugins/defaults/sessions/sqlite](file:///home/nick/code/icebath/internal/plugins/defaults/sessions/sqlite) and [internal/sessions](file:///home/nick/code/icebath/internal/sessions) without receipted idempotency bindings. |
| **Cron Occurrence, Hold & Execution Guards** | `cron/{dispatch_hold,fire_claim_loss,executions,delivery_outcome,extra_fire}.py`, `plugins/cron_providers/*` | `PARTIAL` / `MISSING` | [internal/plugins/defaults/automation/cron](file:///home/nick/code/icebath/internal/plugins/defaults/automation/cron) implements `executions.db`, incidents, and pause/estop, but lacks `dispatch_held` holds, detached worker `fire_claim_loss` recovery, and plugin-extensible `cron_providers`. |
| **ACP Standalone Stdio Server & PM R2 Fallback** | `acp_adapter/entry.py`, `acp_adapter/commands.py`, `pm/artifact_mirror.py`, `pm/native_build.py` | `PARTIAL` / `MISSING` | [internal/acp/server/server.go](file:///home/nick/code/icebath/internal/acp/server/server.go) serves HTTP/WS `/acp`, but lacks a standalone `icebath acp` stdio CLI entry; [internal/packages/sources.go](file:///home/nick/code/icebath/internal/packages/sources.go) omits R2 fallback CDN mirroring (`hermes-assets.nousresearch.com`) and Windows vcpkg/OpenSSL `native_build` provisioning. |

### 2.5 [NOUS IS BANNED, I NEED YOU TO SPECIFICALLY OMIT THIS FROM ALL PORTING] Nous Portal / Cloud / Product-Telemetry Ecosystem (`Shards 02, 05, 06, 11`)

These modules belong to Hermes's hosted Nous Research commercial/cloud stack and are **completely absent** from Icebath (evaluate explicitly whether to stay self-hosted/provider-agnostic or selectively adopt):
- **Nous Portal OAuth & Free-Tier Guest Auth:** `hermes_cli/auth_nous.py`, `anon_auth.py`, `anon_challenge.py`, `anon_sign_in.py`, `anon_sign_in_cli.py`, `agent/nous_rate_guard.py`, `agent/nous_wire.py`, `hermes_cli/proxy/*` (`8` inbound OAuth proxy modules).
- **Nous Billing & Subscriptions:** `hermes_cli/cli_billing_mixin.py`, `tui_gateway/billing_view.py`, `agent/billing_usage.py`, `agent/billing_view.py`, `agent/account_usage_nous.py`, `ui-tui/src/components/{billingOverlay,subscriptionOverlay}.tsx`.
- **Nous Cloud Agents & Machine Sync:** `hermes_cli/cloud_agents/*` (`11` modules: accounts, machines, passes, portal, sync, chunked state transfer).
- **Nous Product Telemetry Outbox & Achievements:** `hermes_cli/observability/*` (`35` modules writing `metrics.sqlite3` phone-home events; replaced in Icebath by operator-owned OTLP/Prometheus in [internal/monitoring](file:///home/nick/code/icebath/internal/monitoring)) and `plugins/hermes-achievements/*` (`2` modules).

---

## 3. Intentional `TRIMMED` Patterns & Complete `ICEBATH-ONLY` Capabilities (`55` Packages)

### 3.1 Why `1,134` Modules (`30.2%`) Are Classified `TRIMMED`
1. **Static Go Contracts Over Dynamic Python Coercion:** Typed ConnectRPC `.proto` schemas ([proto/icebath](file:///home/nick/code/icebath/proto/icebath)) replace runtime JSON-RPC validation dictionaries (`tui_gateway/contracts/*`) and multi-version WS compatibility fallbacks.
2. **Unified Daemon Instead of Multi-Process Shims:** A single Go process hosts the agent loop, ConnectRPC server, scheduler, and BubbleTea TUI—eliminating Python `os.execv` launcher gymnastics, `PYTHONPATH` isolation, and JSON-RPC process bridges.
3. **Pure-Go Primitives Replacing Shell/Python Dependencies:** Cross-platform file locking (`pkg/fsx`), SQLite lock inspection (`pkg/sqlitex`), audio capture (`internal/speech/portaudio`), and tokenizers (`pkg/tokenizers`) replace fragile external subprocesses and Python C extensions.

### 3.2 All `55` Icebath-Only Native Packages (Reverse Audit from Shard 12)

| Category | Icebath Package | Capability Absent from Upstream `hermes-main` |
| :--- | :--- | :--- |
| **Protocol (`2`)** | [proto/icebath](file:///home/nick/code/icebath/proto/icebath), [pkg/gen/icebath](file:///home/nick/code/icebath/pkg/gen/icebath) | 60+ Protobuf v1/plugin service contracts and generated Go/ConnectRPC client & server stubs. |
| **Transport (`3`)** | [internal/server](file:///home/nick/code/icebath/internal/server), [internal/client](file:///home/nick/code/icebath/internal/client), [internal/plugins/defaults/transports/gemininative](file:///home/nick/code/icebath/internal/plugins/defaults/transports/gemininative) | Unified ConnectRPC/HTTP daemon host, typed Go CLI/TUI client, and native Gemini API transport adapter. |
| **UI & Terminal (`8`)** | [pkg/ui](file:///home/nick/code/icebath/pkg/ui), [pkg/tui](file:///home/nick/code/icebath/pkg/tui), [pkg/term](file:///home/nick/code/icebath/pkg/term), [pkg/termsetup](file:///home/nick/code/icebath/pkg/termsetup), [pkg/firstrun](file:///home/nick/code/icebath/pkg/firstrun), [pkg/filedrop](file:///home/nick/code/icebath/pkg/filedrop), [pkg/slashmatch](file:///home/nick/code/icebath/pkg/slashmatch), [internal/packages/app](file:///home/nick/code/icebath/internal/packages/app) | Native Go tiling WM + cards + 16 UI subpackages, attention/state layer, pure-Go VT220/PTY terminal emulator, terminal setup probes, first-run step planner, drag-and-drop parser, fuzzy slash matcher, and interactive Programs UI. |
| **Security (`2`)** | [internal/osv](file:///home/nick/code/icebath/internal/osv), [internal/pause](file:///home/nick/code/icebath/internal/pause) | Native runtime OSV vulnerability scanner/audit and global/per-profile emergency kill-switch (`estop`). |
| **Core Go Engine (`15`)** | [pkg/tokenizers](file:///home/nick/code/icebath/pkg/tokenizers), [pkg/termux](file:///home/nick/code/icebath/pkg/termux), [pkg/fsx](file:///home/nick/code/icebath/pkg/fsx), [pkg/httpx](file:///home/nick/code/icebath/pkg/httpx), [pkg/pdfpages](file:///home/nick/code/icebath/pkg/pdfpages), [pkg/sqlitex](file:///home/nick/code/icebath/pkg/sqlitex), [internal/power](file:///home/nick/code/icebath/internal/power), [internal/shellpath](file:///home/nick/code/icebath/internal/shellpath), [internal/diagnostics](file:///home/nick/code/icebath/internal/diagnostics), [internal/heic](file:///home/nick/code/icebath/internal/heic), [internal/speech/portaudio](file:///home/nick/code/icebath/internal/speech/portaudio), [internal/speech/sherpa](file:///home/nick/code/icebath/internal/speech/sherpa), [internal/speech/native](file:///home/nick/code/icebath/internal/speech/native), [internal/languages](file:///home/nick/code/icebath/internal/languages), [internal/runner](file:///home/nick/code/icebath/internal/runner) | Pure-Go BPE/SentencePiece/GGUF/Jinja tokenizers, pure-Go Termux APT + ELF `DT_RUNPATH`/`PT_INTERP` relocator, atomic `fsx` locks & Windows ACL repair, IPv4-first `httpx`, Poppler PDF-to-PNG vision renderer, SQLite lock-holder inspection, AC/battery power monitor, shell PATH/completion service, continuous pprof diagnostics, WASM HEIC decoder, dynamic C-ABI PortAudio/Sherpa audio I/O, embedded i18n catalog, and unified `runner` TakeUp recovery. |
| **Extensions & Built-in Plugins (`25`)** | [pkg/extensionsdk](file:///home/nick/code/icebath/pkg/extensionsdk), [internal/extensions](file:///home/nick/code/icebath/internal/extensions), [internal/plugins/defaults/extensions](file:///home/nick/code/icebath/internal/plugins/defaults/extensions), `hooks/{nemorelay,langfuse,shellhooks}`, `tools/{googlemeet,lsp,spotify,camofox}`, `automation/teamspipeline`, `memory/{byterover,notes,retaindb}`, `modelproviders/{codeassist,antigravity}`, `platforms/{feishu,dingtalk,wecom,weixin,qqbot,homeassistant,yuanbao}`, `pastes`, `terminals/singularity` | First-class Go/WASM (`wazero`)/binary extension SDK & catalog; NeMo Relay, Langfuse & shell hooks; Google Meet, LSP, Spotify & Camofox tools; Teams transcript pipeline; ByteRover, Notes & RetainDB memory; Code Assist & Antigravity providers; 7 additional messaging/IoT bot adapters; dpaste/pasters uploaders; Singularity/Apptainer terminal sandbox. |

---

## 4. Excluded Non-TUI Surfaces Manifest (`23,645` Files)

| Exclusion Category | File Count | Reason |
| :--- | ---: | :--- |
| `tests/` + `tests-js/` + `ui-tui/**/__tests__/*.test.*` | 10,234 | Unit/integration test suites (excluded from production feature diff) |
| `apps/` (Electron/Tauri desktop app & GUI installer) | 6,671 | Desktop GUI surface (explicitly excluded per scope) |
| `contributors/` + `website/` + `scripts/` + `evals/` | 4,971 | Contributor docs, marketing site, CI scripts, benchmark evals |
| `web/` + `hermes_cli/web_*` + `dashboard_*` + `desktop_*` + `plugins/dashboard_auth/` | 461 | Web dashboard UI, HTTP dashboard server, and Electron desktop helpers |
| Non-code docs/assets/build configs (`.md`, `.json`, `.yml`, `docker/`, `nix/`, `assets/`, `ui-tui/scripts/`, etc.) | 1,308 | Documentation, Docker/Nix packaging, images, and non-manifest static files |
