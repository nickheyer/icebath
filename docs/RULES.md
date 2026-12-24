# Icebath Implementation Rules (`RULES.md`)

> **Applies To:** Every agent, orchestrator, and contributor modifying `/home/nick/code/icebath` (module `github.com/lotekrelay/icebath/v2`). Read this entire document before writing a single line of code.

---

## 1. Non-Negotiable Owner Charter

1. **Maximize Functionality & Completeness:**
   Always choose the design that delivers the most complete, reliable agentic harness without cutting corners or shipping inferior workarounds.
2. **Existing Installations Are Null and Void:**
   Do **not** write migrations for old installs, backwards-compatibility shims, or deprecated aliases. Delete obsolete shims outright.
3. **Zero Stubs, Placeholders, or Caveats:**
   `TODO`, `FIXME`, `XXX`, `"not yet"`, `"for now"`, `"placeholder"`, `"unimplemented"`, stub return values, partial code paths, and skipped edge cases are **banned**. Every gap or bug encountered while working in your area must be traced end-to-end and fixed completely.
4. **The Work-Maximizing Decision Test (Verbatim Owner Rule, Include Verbatim in Every Worker Brief):**
   > Questions to me, "your call", "needs a decision", "open items", "not done" and "things that behave differently" lists are BANNED as a place to store the unfinished or unsatisfactory portions of the work you were asked to do, or anything at all other than a question you genuinely cannot answer yourself. Before anything is handed back to me as a choice, apply this test and repeat it to yourself every single time, for every single case: "Out of all possible ways of handling this, which outcome is going to take more work? I choose that one." If the test produces an answer, it was never a question: it is work you have not done yet, so do it, completely, in the same session, and report it as done. "Do you want the good design you asked for, or the one with the flaw I left in it?" is not a question. A summary never ends with a list of work you chose not to do, and this rule goes, word for word, into the brief of every agent you delegate to.
5. **Self-Invocation Is BANNED:**
   `icebath` never executes its own binary (with or without arguments, hidden flags, or environment triggers) and never reads `os.Args` for internal sub-tasks. Execute work in-process or via standard OS facilities (`/bin/sh`, PowerShell, `systemd`, `launchd`).
6. **No CLI Flags, Arguments, or Subcommands:**
   Command-line arguments, flags, and subcommands are **NOT** to be added anywhere. The binary takes none: it starts the server.

---

## 2. Icebath Is a Go Package With a Server Entrypoint

Icebath is a **Go package that is also a server when built as a standalone program**. Between icebath and any UI there is a ConnectRPC boundary and that is all, and that holds for the program's own terminal client too. A UI decides what a screen is and what to do with the data that crosses the wire.

- **The program** (`cmd/icebath`) takes no arguments. Started in a terminal (its standard input and its standard output are both one) it is the terminal client: it joins a server with `icebath.Connect` and draws with the matrix framework (`github.com/lotekrelay/matrix`). Started without a terminal, as a service manager starts it or with its input or output redirected, it starts the server: `icebath.Main()`.
- **The package** (the module root, `github.com/lotekrelay/icebath/v2`, package `icebath`) gives a Go program two things: a way to start an icebath server inside its own process (`icebath.Start`), and the client of that server or of any other icebath server (`Server.Client`, `icebath.Local`, `icebath.Remote`, `icebath.Connect`). The program that imports it stays in control: icebath never runs the importing program's main loop, and an embedded server never touches the importing program's process-wide state (signals, exit, environment, working folder, standard streams, resource limits, default HTTP transport).
- **Every other language** gets the same functionality by generating a Connect client from `proto/icebath/**`, or by calling the HTTP routes of the server directly.

### 2.1 Hard UI Ban And The Parity Rule
- **UI only in the terminal client:** Outside `cmd/icebath` no package may import a terminal or UI toolkit, draw anything (escape sequences, cells, glyphs, colors, layouts), read or change the state of a terminal, hold a command line, or take control of a frontend's main loop. The terminal client is `cmd/icebath` and the packages under `cmd/icebath/internal`, which Go lets no other package import. It is a client like any other: it imports the public package (`github.com/lotekrelay/icebath/v2`), `pkg/gen` and `pkg/`, never a package under the module's own `internal/`, and no RPC, field or setting exists for its sake.
- **The frontend handles the frontend:** The server holds nothing that exists only so that a frontend looks or behaves a certain way. It does not store, serve, validate, declare, configure or stream any of it:
  - **No looks:** no styles, skins, themes, colors, glyphs, spinners, borders, backdrops, indicators, brand art or any other presentation preference, in a setting, a profile folder, an extension, a proto field or an RPC.
  - **No frontend content:** no tips, placeholder prompts or one-time hints for a client's own interface. The tips the server itself sends to chat apps through the gateway are the server's.
  - **No frontend state:** no drafts, input history, open views or layout, per-session view settings, or "the last session of this place". A client that needs one keeps it itself, and asks the server about the server's own objects (sessions, profiles, projects) to build it.
  - **No frontend settings:** no setting, section or picker for how a client draws, notifies, pastes, waits or binds keys. A client keeps its own settings, and the Go client package takes them as options.
  - **What stays:** everything the harness itself does, data about the harness's own objects, the server's own output (chat app replies, exports, slash command answers), and the places where the server must ask a client something (approvals, questions, secrets, sign-in steps on the client's computer, the device bridge, a client's own doctor checks and status sections).
- **Parity rule:** Every capability lives behind a typed RPC on the server (and, where it applies, a slash command). Nothing may exist only in Go client code. The Go client package holds only what is by nature the client's own: its transport, its identity, and what runs on the client's computer (the device bridge, the client's own doctor checks and status sections). Each such piece is a protocol written down in `docs/FRONTEND_CONTRACT.md` that a client in another language can implement.
- **Clean RPC surface:** All client-facing state, errors, streaming outputs, prompts/approvals, slash completions, and config schemas flow across typed Protobuf/ConnectRPC contracts (`proto/icebath/...`).
- **Words:** A *window* is the protocol's name for one view a client program shows (a browser tab, a desktop window, one run of a terminal program, or the single view of a program with no screen), identified by `Icebath-Window`. A *client* is the program (`DeclareRequest.client`). A program that runs an icebath server inside its own process is *embedded*. No text says "terminal app", "icebath terminal", "command line", "screen" or "page" for something icebath shows, or names a subcommand or a flag: a person is told a slash command, a setting key, or "your icebath client".

### 2.1.1 Where The Public Package Lives
- **`icebath` (module root):** the whole public Go API as a thin, fully documented face with real types (never aliases of internal types). It owns the friendly public types and converts at the boundary.
- **`internal/client`:** the client mechanics (identity and headers, the in-process, local and remote transports, call bounds, restart carry-over, observing and ensuring a settings folder's server, the hello handshake, answering the server's asks, the device bridge client half, following a host). It speaks generated protobuf messages and plain Go values and never imports `internal/kernel`.
- **`internal/kernel`:** composition, the standalone process (`Main`), the embedded start and hosting. It never imports the root package.
- Import direction: root -> `internal/kernel` -> `internal/client` -> `internal/server`, `internal/install`, `pkg/*`.
- **One server per process.** The standalone program and an embedded start share one guard.

### 2.2 How Capabilities Reach Clients (Facet Packages)
Every feature exposes its capabilities through standard facet packages:
- **`server/` + `proto/icebath/<feature>/v1/`** (or `proto/icebath/plugins/<name>/v1/`): ConnectRPC service (`unexported service` struct, `Register`, `Mount`). Rich verb families share one `server/` verb layer called by both `slash/` and `api/`.
- **`slash/`**: Session/chat slash commands parsed via `pkg/strs` (`strs.Chat`, `strs.Typed`) and [internal/slash/words.go](file:///home/nick/code/icebath/internal/slash/words.go) (`slash.Parse`, `slash.Given`, `slash.Answered`, `slash.Helping`, `slash.Asked`). Always check existing names (`rg -n 'Name:\s*"' internal`) to avoid command collisions.
- **`config/`**: Declarative keys (`config.go`) and typed metadata/defaults (`defaults.go`).
- **Additional facets where applicable:** `tools/`, `prompt/`, `gateway/`, `api/`, `hooks/` ([internal/hooks/events.go](file:///home/nick/code/icebath/internal/hooks/events.go)), `doctor/`, `status/`, `security/`, `backup/`, `monitoring/`, `uninstall/`.

### 2.3 Concurrency & Runtime Performance Invariants
- Never perform blocking I/O on hot notification or event-broadcast paths.
- Never spawn goroutines without `context.Context` cancellation and clean teardown on shutdown.
- Never replace event channels/watchers with busy-wait polling loops, and never recompute or emit redundant state deltas when nothing changed.

---

## 3. Domain Agnosticism & Provider/Model Neutrality

1. **Zero Hardcoded Model Names in Code:**
   Never embed a real model identifier, model-ID prefix, model family name, or model-keyed lookup table in Go code, tests, YAML/JSON defaults, comments, or user-facing prose.
   - Derive all model capabilities, limits, reasoning parameters, and quirks at runtime from `provider.Facts` ([internal/provider/facts.go](file:///home/nick/code/icebath/internal/provider/facts.go), [internal/models/facts.go](file:///home/nick/code/icebath/internal/models/facts.go)): provider model listings, profile overrides, provider refusal learning, `models.dev`, or an explicit local endpoint probe.
   - If a property is unknown, take the plain default path and adapt from the provider's response or refusal. Never guess from an ID string and never rewrite model IDs.
   - Tests and examples must use synthetic IDs only (`model-a`, `vendor/model-b`).
2. **Zero Privileged Providers or Runtimes:**
   There are **no** hardcoded default or preferred providers. Local runtimes (`llama.cpp`, `LM Studio`, `Ollama`, etc.) are generic provider/endpoint plugins, never hardcoded top-level configuration categories.
3. **One Provider Type Per Vendor:**
   Each vendor registers **one** provider type supporting multiple account/auth types (OAuth, API key, endpoint, IAM), never separate provider registrations per auth mechanism.
4. **No False-Positive Auto-Detection:**
   Never report a provider (e.g., AWS Bedrock) as configured or available solely from ambient host files unless capabilities are explicitly verified or configured by the user.

---

## 4. Package Layout & `pkg/registry` Architecture

### 4.1 Core Hosts vs. Plugins
- **Core Hosts:** `internal/<feature>/<feature>.go` alongside facet packages (`config/`, `server/`, `slash/`, `doctor/`, `status/`, etc.).
- **Plugins:** `internal/plugins/defaults/<category>/<name>/<name>.go` contains **only** `func Register(registries *plugins.Registries)` calling `Register` on each facet subpackage.
- **Nested Plugin Wrappers:** `internal/plugins/<feature>/<feature>.go` wraps `Register(host) *Registry` and wires into [internal/plugins/plugins.go](file:///home/nick/code/icebath/internal/plugins/plugins.go).

### 4.2 Registry Type Structure (`pkg/registry`)
- Define explicit `type Registrant interface { <PluralMethod>(...) ... }` (never `type Registrant any`).
- Embed `Registry` (`registrants []Registrant`, optional `host *<Host>` with comment `// Host the registry is nested in, nil for the host's own`). `Register(registrant Registrant)` **only** appends (setting `nested.host = h` when nesting).
- Discover optional abilities via type assertions (`all()` / `capability[T]`). Never add side-channel registration slices, package-level mutable globals, or `init()` registration.
- Core-to-core dependencies are explicit setter/hand-over methods wired in `compose` ([internal/kernel/compose.go](file:///home/nick/code/icebath/internal/kernel/compose.go)) with a 1-line comment above each hand-over explaining its purpose.

### 4.3 Strict Import Boundaries
- Core packages (`internal/<feature>`, `pkg/`) **never** import `internal/plugins/defaults/...` and **never** name a plugin's tool, setting, or command by hardcoded string literal. Plugins describe themselves through `tools.Def` / `config.Setting` / `Registrant` fields.
- Plugins **never** import other plugins. The only committed exceptions are sibling generator/speech plugins reading their paired provider's config, and `agents/agent` using `sessions/sqlite`.

---

## 5. Cross-Platform & Build-Tag Completeness

- Every feature must build and operate identically on **`linux`, `darwin`, and `windows`** (`amd64` and `arm64`). Isolate OS-specific calls cleanly into `_unix.go`, `_windows.go`, `_darwin.go`, and `_linux.go` sibling files with matching internal contracts.
- Preserve all active build tags used in the tree (`wasip1` and platform constraints) so every target compiles cleanly without dead imports or missing symbols.

---

## 6. Go Style, Formatting, Naming & Reliability

- **Exact `gofmt` Style:** Use tabs, three sorted import groups (stdlib, third-party, `github.com/lotekrelay/icebath/v2/...`), and column-aligned struct fields, `const`/`var` blocks, and consecutive `key: value` entries separated by blank or comment lines.
- **Concise Naming:** Use short plain names (`cfg`, `srv`, `host`, `kept`, `told`), 1-letter receivers, no `Get*` prefixes, no `Impl`, `Manager`, `Helper`, or `Util` suffixes, and standard facet aliases (`<feature>config`, `<feature>server`, `agentv1`, `sessionsv1`).
- **No Test-Only Seams or Interface Guards:** Do not add `var _ Interface = (*impl)(nil)` assertions or function-valued struct fields or single-method interfaces created solely for mocking.
- **Standard Repo Primitives:** Use [pkg/fsx](file:///home/nick/code/icebath/pkg/fsx) for atomic writes & advisory locks, [pkg/httpx](file:///home/nick/code/icebath/pkg/httpx) for HTTP transport, [pkg/sqlitex](file:///home/nick/code/icebath/pkg/sqlitex) for SQLite safe copies/locks, and [internal/tools/redact](file:///home/nick/code/icebath/internal/tools/redact) for secret scrubbing. Always propagate `context.Context` and close/unlock resources on every path.

---

## 7. Comments, Settings Copy & Prose Hygiene

### 7.1 Comments & Error Messages
- Comments state what the thing IS or what happens in plain, direct words (wrapped near 140 columns, sentence case, no trailing period on trailing/field comments, never starting with the identifier's name in a tautology). No commented-out code, no banners, no history words (`now`, `previously`, `was changed`, `legacy`).
- Config facet packages and plugin facet packages carry no `// Package ...` comment.
- User-facing errors are complete, plain-English sentences ending with a period explaining what failed and what to do, never raw wrapped Go errors or internal jargon.

### 7.2 Settings Copy Rules (Enforced by `make test`)
In `config/defaults.go`:
- **Section:** `Title` <= 24 chars and <= 3 words, and `About` <= 60 chars with **no trailing period**.
- **Setting:** `Title` <= 28 chars and <= 4 words (must not repeat section title). `About` <= 90 chars **ending with `.`**. `Help` <= 200 chars **ending with `.` or `?`**. Numeric settings set `Counts`, table settings set `Entry`, and `Zero` <= 3 words starting with a capital letter or digit.
- **Option:** `Title` <= 24 chars, and `About` <= 70 chars with **no trailing period**.
- **Banned in Title / About / Option Copy:** `;`, `its`, `backend`, `surface`, `one-shot`, capitalized `Icebath` (use lowercase `icebath`), `picture`, `directory`, `login` / `log in`, `summarise`, `turn` / `turns`, `conversation`, `empty`, `unset`, `"Bot Desktop"` / `"Bot screen"`, `platform`, `endpoint`, `LLM`, parentheses `( )`, `assistant`, `TUI`, `gateway`, or any `snake_case` identifier containing `_`.

### 7.3 Contrived-Prose Ban ([scripts/prose/structures.tsv](file:///home/nick/code/icebath/scripts/prose/structures.tsv))
Write plain, natural English everywhere (strings, comments, docs, locales). Never use Unicode ellipsis (`...` only), em-dashes, semicolons joining prose clauses, nested "of" possession chains, fronted participle clauses, trailing absolutes, causative "Having X do Y", "Such as" sentence fragments, or negative-subject clauses.

---

## 8. Protobuf, Dependencies & Protected Paths

| Path | Policy |
| :--- | :--- |
| `/home/nick/code/icebath/dev/` | **STRICTLY IMMUTABLE (READ-ONLY)** Never touch, move, edit, or execute anything inside `dev/`. |
| `/home/nick/code/icebath/Makefile` | **PROTECTED** Never edit `Makefile`. |
| `/home/nick/code/icebath/pkg/gen/` | **GENERATED ONLY** Never hand-edit. Regenerated solely via `make gen` (`buf generate`). |
| `/home/nick/code/icebath/go.mod`, `go.sum` | **ORCHESTRATOR-LOCKED** Workers must use existing modules in `go.mod` unless explicitly authorized by the orchestrator. |

- Place new `.proto` files under `proto/icebath/<feature>/v1/` or `proto/icebath/plugins/<name>/v1/`, follow the Connect v2 handler conventions that `pkg/gen` generates (a unary handler takes `context.Context` and the request message pointer and returns the response message pointer and an `error`, a streaming handler takes the generated `<Service><Method>ServerStream`, and a handler reads request headers through `connect.CallInfoForServerContext`), and immediately notify the orchestrator whenever any `.proto` file changes so `make gen` runs before testing.

---

## 9. Build, Test, Command & Git Restrictions (Workers vs. Orchestrator)

1. **Workers NEVER Build, Test, or Generate:**
   Implementation workers may **not** run `make`, `go build`, `go test`, `go vet`, `go list`, `go run`, `buf`, `staticcheck`, or `scripts/prose/check.sh`. **Only the Orchestrator runs `make test` from `/home/nick/code/icebath`** (and never any ad-hoc `go test` command outside `Makefile`).
2. **No New Tests Unless Instructed:**
   Do not create new `_test.go` files for their own sake unless specifically instructed by the user or orchestrator for a pure headless instrument. If a signature change breaks an existing test's compilation, make the smallest edit keeping that test compiling and asserting the same behavior (never weaken, skip, or delete tests).
3. **Allowed Worker Commands:**
   Read-only inspection (`rg`, `grep`, `ls`, `wc`, `head`, `sed -n`, `find`, `git diff`, `git show`, `git status`, `git log`), `gofmt -l <edited_files>`, `gofmt -w <edited_files>` on your own edited files only, and IDE/LSP diagnostics.
4. **Strict Git Hygiene:**
   Workers **never** run `git add`, `git commit`, `git checkout`, `git restore`, `git reset`, `git clean`, or `git stash`. Multiple agents edit disjoint slices of a live working tree simultaneously: edit **only** your assigned files and re-read shared files right before editing.
