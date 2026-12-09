# Icebath Orchestration & Validation Policy (`ORCHESTRATION.md`)

> **Purpose:** Governs how the Orchestrating Agent (Lead) schedules waves from [docs/TODO.md](file:///home/nick/code/icebath/docs/TODO.md), dispatches disjoint Go worker subagents under [docs/RULES.md](file:///home/nick/code/icebath/docs/RULES.md), coordinates cross-slice seams & `.proto` generation, validates every deliverable through 7 mandatory gates, and promotes verified work to [docs/DONE.md](file:///home/nick/code/icebath/docs/DONE.md).

---

## 1. Authority Model & Execution Lifecycle

| Role | Responsibilities | Hard Prohibitions |
| :--- | :--- | :--- |
| **Orchestrator (Lead)** | Wave planning from `TODO.md`; pre-dispatch code reconnaissance; assigning disjoint slices; running `make gen` (`.proto` batching) & `make test` from `/home/nick/code/icebath`; enforcing the 7-Gate Validation Policy; fixing/routing regressions; promoting verified items from `TODO.md` → `DONE.md`. | Never skip a validation gate; never promote `PARTIAL` work into `DONE.md`; never run `make test` while workers are mid-edit; never touch `dev/` or modify `Makefile`. |
| **Worker Subagent** | Leaf implementation of `1–3` cohesive `TODO.md` items inside one assigned slice; reading target + sibling Go files whole; maintaining `SEAMS.md` and slice notes; running `gofmt -w` on edited files; returning exact structured exit report. | Never spawn sub-subagents; never run `make`, `go`, `buf`, or test/prose scripts; never edit `TODO.md`, `DONE.md`, `SKIP.md`, `Makefile`, `go.mod`, `pkg/gen/`, or `dev/`; never run mutating `git` commands. |

```mermaid
flowchart TD
  W0["Wave 0: Phase 0 Headless Decoupling (Serial Gate)"] --> G0{"7 Gates + make test Green?"}
  G0 -- "Fail" --> FIX0["Targeted Repair + Re-verify"] --> G0
  G0 -- "Pass" --> PLAN["Plan Next Wave from TODO.md (1-3 items / worker, MISSING before PARTIAL)"]
  PLAN --> DISP["Dispatch Disjoint Slice Workers (Slices A..G in parallel)"]
  DISP --> WAIT["Collect Worker Reports & SEAMS.md Entries"]
  WAIT --> PROTO{".proto Modified?"}
  PROTO -- "Yes" --> GEN["Run make gen Once for Wave"] --> V15["Run Gates 1-5 (Anti-Stub, Headless Ban, Wiring, Copy/Prose, Parity)"]
  PROTO -- "No" --> V15
  V15 --> WIRE["Slice H: Orchestrator Wires compose.go / defaults.go / Cross-Slice Seams"]
  WIRE --> V6["Gate 6: Run make test (All Workers Idle)"]
  V6 -- "Fail" --> TRIAGE["Proof-Based Triage -> Repair Dispatch"] --> V15
  V6 -- "Pass" --> PROMOTE["Gate 7: Promote Verified Items TODO.md -> DONE.md"]
  PROMOTE --> DONECHK{"TODO.md Empty?"}
  DONECHK -- "No" --> PLAN
  DONECHK -- "Yes" --> FINAL["Final Full-Tree Audit & Complete"]
```

---

## 2. Wave Ordering & Phase Gate Policy

Work strictly follows the dependency order in [docs/TODO.md](file:///home/nick/code/icebath/docs/TODO.md):

1. **Wave 0 (Mandatory Serial Prerequisite — Phase 0):**
   Complete all 4 headless decoupling refactors (`pkg/rpcerr` extraction, headless paste unfolding, headless theme schema validation, and `kernel.ComposeHeadless()` + `Frontend` split) **before** launching feature waves. Wave 0 is complete only when `make test` passes and `rg "pkg/tui|pkg/ui|bubbletea"` returns **0** hits outside legacy `app/` adapter packages.
2. **Waves 1 → 8 (Dependency-Ordered Feature Waves):**
   - **Phase 1:** Storage, Persistence, Authority & Core State Hygiene (`130` modules)
   - **Phase 2:** Threat Detection, Approvals, Redaction & Skill Guards (`48` modules)
   - **Phase 3:** Credentials, Auth, Provider Routing & Config Engine (`50` modules)
   - **Phase 4:** Agent Turn Loop, Context Compression, Prompt-Cache Lifecycle & Subagents (`115` modules)
   - **Phase 5:** Headless Client RPC Contract, Slash Router & ACP Adapter (`69` modules)
   - **Phase 6:** Terminal Sandboxes, Built-in Tools, Local MCP Lifecycle, Browser & Media (`97` modules)
   - **Phase 7:** Cron Scheduler, Multi-Platform Gateway, Generic Relay & Bot Rooms (`264` modules)
   - **Phase 8:** Extensions, Skills, Speech/Voice Live, Host Resolvers, Backup/Update & PM (`203` modules)
3. **Foundations First Rule:** Within each phase, dispatch `MISSING` foundational packages/types **before** `PARTIAL` items that depend on them.

---

## 3. The 8 Disjoint Repository Ownership Slices

Never assign two active workers overlapping paths in the same wave. Partition the repository across these 8 slices:

| Slice | Domain Role | Owned Repository Paths |
| :---: | :--- | :--- |
| **A** | `persistence-sessions` | `internal/{sessions,peers,state,migrate,trajectories,checkpoints}`, `internal/plugins/defaults/sessions`, `pkg/sqlitex` |
| **B** | `security-config-extensions` | `internal/{approvals,security,config,profile,secrets,vault,extensions,languages}`, `internal/plugins/defaults/{secrets,extensions}`, `pkg/{extensionsdk,lang,strs,jsonx,lines}` |
| **C** | `providers-models-media` | `internal/{provider,models,credentials,transport,auxiliary,generation,speech,web,network,monitoring}`, `internal/plugins/defaults/{modelproviders,transports,generators,speech,webbackends,egress}`, `pkg/httpx` |
| **D** | `agent-context-delegation` | `internal/plugins/defaults/{agents,delegation,contexts,memory,skills,importers,companions}`, `internal/{delegation,contexts,memory,skills,prompt,slash,pause,worktrees,git,acp,references,projects,tokenizers}`, `pkg/{slashmatch,acp,calls,coderun,tokenizers}` |
| **E** | `tools-terminals-browser` | `internal/{tools,terminal,browser,botdesktop,mcp}`, `internal/plugins/defaults/{tools,terminals,browsers,pastes}`, `pkg/{toolsearch,browser,term,termsetup,clipimage,filedrop,pdfpages}` |
| **F** | `gateway-automation-hooks` | `internal/{gateway,hooks,msgraph,mediacache}`, `internal/plugins/defaults/{platforms,automation,hooks}`, `pkg/{hookroutes,hooksig,msgraph}` |
| **G** | `runtime-ops-packages` | `internal/{packages,update,install,uninstall,backup,doctor,status,debug,diagnostics,logs,shellpath,osv,power,runner,launch,setup}`, `pkg/{termux,proc,logx,fsx,firstrun}` |
| **H** | `orchestrator-wiring-api` *(Lead-Owned / Serialized)* | `cmd/icebath`, `internal/kernel`, `internal/{server,api,client,cli}`, `internal/plugins/plugins.go`, `internal/plugins/<feature>/`, `internal/plugins/defaults/defaults.go`, `internal/plugins/defaults/<category>.go`, `internal/hooks/events.go`, `proto/icebath/**` coordination |

**Shared-File Rule:** Workers do **not** edit high-contention wiring files (`compose.go`, `main.go`, `plugins.go`, `defaults.go`, `hooks/events.go`). Workers build their packages and record the exact registration call needed in `SEAMS.md`; the Orchestrator integrates Slice H cleanly after the parallel workers return.

---

## 4. Dispatch Sizing, Context Hygiene & Worker Brief Template

### 4.1 Dispatch Sizing & Reconnaissance
- **Batch Size:** Dispatch `1–3` tightly coupled `TODO.md` items (`<= 8` touched files) per worker task. Never assign an entire phase to one agent.
- **Pre-Dispatch Reconnaissance (Orchestrator Duty):** Before writing a worker prompt, verify:
  1. Exact existing Go files in `/home/nick/code/icebath` (`TODO.md` target links).
  2. Closest committed sibling package demonstrating the exact registry/facet pattern.
  3. Exact upstream Hermes behavioral module path(s) and `TODO.md` parity delta notes.

### 4.2 65% Context Hand-Over Law
- Workers execute **one item/package to 100% completion** before starting the next.
- If a worker reaches ~65% context usage mid-task, it finishes the file/package currently in hand whole, writes a `## Hand-over` block listing completed files, untouched files, and the exact next step, and returns immediately so the Orchestrator can dispatch a fresh continuation worker with zero half-written state.

### 4.3 Canonical Worker Brief Template

Every worker prompt dispatched by the Orchestrator MUST follow this structure:

```markdown
You are implementing Slice <SLICE_ID> (<SLICE_NAME>) in `/home/nick/code/icebath` (Go).

## Assigned TODO Item(s)
- <Exact TODO.md line(s) + upstream reference file(s) & delta notes>

## Owned Paths (Edit ONLY These)
- <Exact package/file paths; shared Slice H wiring goes to SEAMS.md instead>

## Mandatory Read Order (Read Whole Files Before Editing)
1. `/home/nick/code/icebath/docs/RULES.md` (binding on every line you write).
2. Existing target files in your slice + closest committed sibling (`<sibling_path>`).
3. Upstream behavioral reference (`<hermes_path>` and `/home/nick/code/icebath/docs/TODO.md` delta notes).

## Owner Zero-Compromise Rule (Verbatim — Mandatory)
Questions to me, "your call", "needs a decision", "open items", "not done" and "things that behave differently" lists are BANNED as a place to store the unfinished or unsatisfactory portions of the work you were asked to do, or anything at all other than a question you genuinely cannot answer yourself. Before anything is handed back to me as a choice, apply this test and repeat it to yourself every single time, for every single case: "Out of all possible ways of handling this, which outcome is going to take more work? I choose that one." If the test produces an answer, it was never a question: it is work you have not done yet, so do it, completely, in the same session, and report it as done. "Do you want the good design you asked for, or the one with the flaw I left in it?" is not a question. A summary never ends with a list of work you chose not to do, and this rule goes, word for word, into the brief of every agent you delegate to.

## Hard Constraints
- Headless UI ban: ZERO imports of `pkg/tui`, `pkg/ui`, or `bubbletea`.
- Do NOT run `make`, `go`, `buf`, test scripts, or `scripts/prose/check.sh`. Only `gofmt -l/-w <your_files>` and read-only `rg`/`grep`/`git diff`.
- Do NOT touch `dev/`, `Makefile`, `pkg/gen/`, `go.mod`, `go.sum`, or run mutating `git` commands.
- Do NOT create new `_test.go` files unless explicitly asked above; keep existing tests compiling without weakening assertions.
- Do NOT spawn subagents.

## Cross-Slice Seams & Output
- If you add/change an exported signature needed outside your slice, or need Slice H registration, append an entry to `_work/notes/SEAMS.md`.
- If you add/modify any `.proto` under `proto/icebath/...`, write Go code against the deterministic Connect v2 generated names and flag `PROTO_CHANGED`.

## Required Final Report
1. `ITEM WHOLE` status per assigned item (or `Hand-over` if context limit hit).
2. Exact files created/modified (path + summary) and `gofmt -l` output.
3. Exported API / `SEAMS.md` entries + `PROTO_CHANGED` files (if any).
4. Verification grep outputs showing zero `TODO|FIXME|XXX|stub|placeholder`, zero `pkg/tui|pkg/ui|bubbletea`, and zero hardcoded model names in touched files.
5. Exact list of any file where compilation is uncertain (and why).
```

---

## 5. Cross-Slice Seam & Protobuf Coordination Protocol

1. **Append-Only Seam Ledger (`_work/notes/SEAMS.md`):**
   Every cross-slice dependency or Slice H wiring request appends:
   ```markdown
   ## <ISO-timestamp> <from-slice> -> <to-slice>: <pkg_path>
   - Added/Changed: `func NewThing(ctx context.Context, ...) (*Thing, error)`
   - Caller action / wiring needed: <exact 1-line instruction>
   ```
   When two workers need a new seam simultaneously, the provider slice implements and exports it; the Orchestrator arbitrates any signature conflict before Slice H wiring.
2. **Batch `.proto` → `make gen` Gate:**
   - Workers never edit `pkg/gen/`.
   - Whenever any wave modifies `.proto` files, all parallel workers finish first, then the Orchestrator ensures `make gen` (`buf generate`) runs **once** for the whole wave, verifies generated Go names match callers, and fixes any mismatch before running `make test`.

---

## 6. The 7-Gate Orchestrator Validation Policy

**No worker self-report is trusted on faith.** Every item MUST pass all 7 gates before moving from `TODO.md` to `DONE.md`:

| Gate | Name | Exact Orchestrator Check | Pass Criterion |
| :---: | :--- | :--- | :--- |
| **1** | **Diff & Anti-Stub Audit** | Inspect `git diff -- <touched_paths>`; run `rg -n "TODO\|FIXME\|XXX\|not yet\|for now\|placeholder\|unimplemented\|stub" <touched_files>`; scan for hardcoded model IDs or preferred-provider coupling. | `0` stubs/placeholders, `0` hardcoded model IDs, clean diff. |
| **2** | **Headless UI-Agnostic Check** | Run `rg -n "pkg/tui\|pkg/ui\|bubbletea" <touched_non_app_files>`; check for `os.Args`, self-exec, or new `cli/` flags. | `0` UI imports in headless code; `0` self-exec/CLI flags. |
| **3** | **Wiring, OS & Build-Tier Check** | Confirm `compose.go`/`defaults.go` wiring; every RPC mounted & served; every setting key read; `_unix`/`_windows`/`_darwin`/`_linux` & `//go:build` tiers (`goolm`, `icebath_core`, `icebath_noextras`) complete. | Zero dangling registries, protos, settings, or OS gaps. |
| **4** | **Format, Copy & Prose Audit** | Run `gofmt -l <touched_files>`; verify `config/defaults.go` limits & banned words (`RULES.md` §7.2); run `sh scripts/prose/check.sh <touched_files>`. | `gofmt` clean (`0` output); `check.sh` clean (`0` hits). |
| **5** | **100% Behavioral Parity Check** | Verify every function & edge case from the upstream Hermes module (`TODO.md` notes + `hermes-main`) is implemented end-to-end in Go. | `0` missing functions or partial sub-flows remain. |
| **6** | **Full-Repo `make test` Gate** | With **zero** workers active, run `make test` from `/home/nick/code/icebath` (`NotificationTimeoutSeconds` set, never modifying `Makefile`). | Exit code `0`, all packages pass, zero skipped/weakened tests. |
| **7** | **Atomic Ledger Promotion** | Remove verified item(s) from [docs/TODO.md](file:///home/nick/code/icebath/docs/TODO.md) and append to [docs/DONE.md](file:///home/nick/code/icebath/docs/DONE.md) with Go file links. | Zero `PARTIAL` items ever enter `DONE.md`. |

---

## 7. Failure Recovery, Regression Triage & Escalation

1. **Proof-Based Failure Triage:**
   When `make test` fails on a package, read both the test and production code before acting.
   - If production code broke or missed a requirement → fix the production code end-to-end.
   - If a test fails solely because it asserts an intentionally replaced behavior (e.g., an old hardcoded model ID or obsolete migration) → update only that assertion while preserving test strength. Never skip or delete tests to get green.
2. **Targeted Repair Dispatch:**
   Route each compiler/test failure back to its owning slice worker with exact `file:line` error output and caller signatures.
3. **Stuck / Drifting Worker Policy:**
   If a worker fails twice on the same compile/test issue or edits files outside its assigned slice:
   - Stop dispatching to that worker immediately.
   - Inspect `git diff -- <slice_paths>` directly.
   - Either repair the seam directly in Slice H or launch a fresh worker with a narrower surgical brief (`<= 2` files).
4. **Zero Carry-Over Debt Between Waves:**
   Never start Wave `N+1` while Wave `N` has failing `make test` packages, pending `make gen` updates, or unresolved `SEAMS.md` entries.

---

## 8. Definition of Project Completion

The port and headless harness overhaul is **done** only when all four conditions hold simultaneously:
1. [docs/TODO.md](file:///home/nick/code/icebath/docs/TODO.md) has **0** remaining items across Phases 0–8.
2. Every actionable module is verified in [docs/DONE.md](file:///home/nick/code/icebath/docs/DONE.md) (and all excluded surfaces remain documented in [docs/SKIP.md](file:///home/nick/code/icebath/docs/SKIP.md)).
3. `rg "pkg/tui|pkg/ui|bubbletea" cmd/ internal/` reports **0** headless-core leaks.
4. `gofmt -l cmd internal pkg`, `sh scripts/prose/check.sh`, and `make test` from `/home/nick/code/icebath` pass **100%**.
