# Icebath Frontend Interface Contract

This specification defines the complete Go harness interface, ConnectRPC wire protocol, interactive session state machine, configuration schema, tool presentation contract, and service catalog required to build a frontend for icebath.

Icebath runs as a headless, UI-agnostic core engine exposing **89** `.proto` files under `proto/icebath/`: **86** service files defining **90** ConnectRPC services and **939** RPCs (**860** unary, **77** server-stream, and **2** bidirectional-stream), plus **3** shared message files. Every frontend connects through this exact ConnectRPC v2 contract, regardless of transport topology:

- **In-process server (`connectinprocess`)**: a Go frontend runs inside the icebath binary through `pkg/harness.Main` or `pkg/harness.Run` when no local daemon or remote server serves the profile.
- **Local host daemon or window host**: a frontend connects to the local control channel (Unix domain socket on Linux and macOS, or Windows named pipe), mints a peer-verified ticket, and dials loopback HTTP/2.
- **Remote server**: a terminal app, browser app, desktop shell, mobile client, or IDE bridge connects over HTTP/1.1 or HTTP/2 at an `http://` or `https://` address using identical services, headers, and event streams. The server listens in plain HTTP/1.1 and unencrypted HTTP/2 and does not speak TLS itself, so an `https://` address needs TLS terminated in front of it.

### Decoupling Boundary and Import Rules

Icebath enforces a strict two-way isolation boundary between core packages and frontends (`docs/RULES.md`):

- **Headless core rule**: core packages (`cmd/`, `internal/<feature>`, `internal/kernel`, `internal/**/server`, `internal/**/slash`, `internal/**/config`, `internal/**/tools`, `internal/**/gateway`, and `internal/plugins/defaults/**` outside isolated `app/` directories) NEVER import `pkg/tui`, `pkg/ui/...`, or `charm.land/bubbletea/...`.
- **Public frontend boundary**: a frontend in another module cannot import `github.com/nickheyer/icebath/v2/internal/...` (the Go toolchain refuses it), so it reaches icebath only through `pkg/...`. `pkg/harness` and every other `pkg/` package outside `pkg/tui`, `pkg/ui`, and `pkg/term/emu`, like every `internal/` package outside an `app/` folder, NEVER import, directly or through any chain of packages, `pkg/tui`, `pkg/ui`, `pkg/term/emu`, `internal/app` or an `app/` facet, `charm.land/...`, `github.com/charmbracelet/ultraviolet`, or `github.com/charmbracelet/colorprofile` (`internal/kernel/app/boundary_test.go`), so a frontend built on `pkg/harness` carries none of them unless it imports them itself.

### Service Tier Summary

| Tier | Scope | Services | RPCs |
| --- | --- | ---: | ---: |
| **Level 0** | Harness lifecycle, window headers, handshake, capability negotiation, presence, window asks, retries | 4 | 14 |
| **Level 1** | Interactive chat streaming, transcripts, prompts, slash commands, references, background streams | 12 | 231 |
| **Level 2** | Configuration schemas, pickers, providers, onboarding, workspaces, approvals, tools, diagnostics | 30 | 263 |
| **Level 3** | Optional domain plugins, automations, companions, and messaging transports | 44 | 431 |
| **Total** | Full `proto/icebath/` ConnectRPC surface | **90** | **939** |

## Contents

- [1. Go Process Harness (`pkg/harness`)](#1-go-process-harness-pkgharness)
  - [1.1 Entry Points, Required `Frontend` Interface, and `*Rejoin` Loop](#11-entry-points-required-frontend-interface-and-rejoin-loop)
  - [1.2 Optional Frontend Interfaces](#12-optional-frontend-interfaces)
  - [1.3 `Host` vs `LocalHost` Boundary](#13-host-vs-localhost-boundary)
  - [1.4 Exported Constants, `ClientInfo`, `DeviceConsent`, and `Reach`](#14-exported-constants-clientinfo-deviceconsent-and-reach)
- [2. Wire Protocol, Transport, and Connection Lifecycle](#2-wire-protocol-transport-and-connection-lifecycle)
  - [2.1 Transport Modes and ConnectRPC v2](#21-transport-modes-and-connectrpc-v2)
  - [2.2 Mandatory HTTP Headers and Profile Filling](#22-mandatory-http-headers-and-profile-filling)
  - [2.3 Startup Handshake (`ServerService.Hello` and `Declare`)](#23-startup-handshake-serverservicehello-and-declare)
  - [2.4 Per-Kind Capability Negotiation and Fail-Closed Prompt Delivery](#24-per-kind-capability-negotiation-and-fail-closed-prompt-delivery)
  - [2.5 Timeouts, Repeatability, and `calls.TimedOut` Prompting](#25-timeouts-repeatability-and-callstimedout-prompting)
  - [2.6 Presence, Activity Reporting, Hosting, and Busy Checks](#26-presence-activity-reporting-hosting-and-busy-checks)
  - [2.7 Multi-Profile Switching and `ProfileService.Attend`](#27-multi-profile-switching-and-profileserviceattend)
- [3. Core Interactive Session Protocol (Level 1)](#3-core-interactive-session-protocol-level-1)
  - [3.1 `AgentService.Watch` Stream, Cursors, Epochs, and Replay](#31-agentservicewatch-stream-cursors-epochs-and-replay)
  - [3.2 Exhaustive `WatchResponse` Event Reference (Fields 1 through 32)](#32-exhaustive-watchresponse-event-reference-fields-1-through-32)
  - [3.3 Interactive Prompt Flows (Approvals, Questions, Sudo, Browser Codes, Skill Secrets)](#33-interactive-prompt-flows-approvals-questions-sudo-browser-codes-skill-secrets)
  - [3.4 Sessions, Slash Commands, `UiAction` Routing, and `@`-References](#34-sessions-slash-commands-uiaction-routing-and--references)
  - [3.5 Extension Cards and Live Extension Messages](#35-extension-cards-and-live-extension-messages)
- [4. Settings, Custom Domains, Dynamic Pickers, and Client Scope](#4-settings-custom-domains-dynamic-pickers-and-client-scope)
  - [4.1 `ConfigService.List` Schema](#41-configservicelist-schema)
  - [4.2 Client-Scoped Settings and Remote Persistence](#42-client-scoped-settings-and-remote-persistence)
  - [4.3 Custom Settings and Domain Navigation](#43-custom-settings-and-domain-navigation)
  - [4.4 Dynamic Pickers (`Setting.picker` and `ConfigService.Options`)](#44-dynamic-pickers-settingpicker-and-configserviceoptions)
  - [4.5 Appearance and Feature Tips (`AppService`)](#45-appearance-and-feature-tips-appservice)
- [5. Self-Describing Tools, Setup Onboarding, and Extensions](#5-self-describing-tools-setup-onboarding-and-extensions)
  - [5.1 Tool Display (`ToolDisplay` and `ToolLabel`)](#51-tool-display-tooldisplay-and-toollabel)
  - [5.2 Tool Groups (`GroupManagement`, `GroupLink`, `SectionRef`)](#52-tool-groups-groupmanagement-grouplink-sectionref)
  - [5.3 First-Run Onboarding (`SetupService`)](#53-first-run-onboarding-setupservice)
  - [5.4 Extensions: Required vs Optional Contract](#54-extensions-required-vs-optional-contract)
  - [5.5 Provider Sign-In (`ProviderService`)](#55-provider-sign-in-providerservice)
- [6. Service and RPC Reference Catalog](#6-service-and-rpc-reference-catalog)
  - [6.1 Level 0: Harness, Connection, and Window Services](#61-level-0-harness-connection-and-window-services)
  - [6.2 Level 1: Interactive Session Services](#62-level-1-interactive-session-services)
  - [6.3 Level 2: Core Configuration and Management Services](#63-level-2-core-configuration-and-management-services)
  - [6.4 Level 3: Optional Plugin, Automation, Companion, and Transport Services](#64-level-3-optional-plugin-automation-companion-and-transport-services)

---

## 1. Go Process Harness (`pkg/harness`)

Go frontends embedded in an icebath binary integrate through `github.com/nickheyer/icebath/v2/pkg/harness` (`pkg/harness/frontend.go` and `pkg/harness/run.go`). Non-Go frontends (browser, mobile, or standalone desktop shells) skip `pkg/harness` and speak the identical wire contract in Sections 2 through 6 directly over ConnectRPC.

### 1.1 Entry Points, Required `Frontend` Interface, and `*Rejoin` Loop

A custom Go binary boots icebath by calling `harness.Main(front)` (handling OS signals, Windows service stop events, formatted error output, and process exit codes) or `harness.Run(ctx, args, front)` directly:

```go
// Frontend is the single required interface for a Go frontend.
type Frontend interface {
	Run(ctx context.Context, conn *connect.Client) error
}

// Rejoin instructs the harness to reconnect to the server for Profile.
type Rejoin struct {
	Profile string
}
```

Lifecycle rules enforced by the harness (`pkg/harness/run.go` and `internal/kernel/start.go`):

1. **Headless mode**: passing `front == nil` runs icebath as a headless server or CLI. Running `icebath server` always clears `front` to `nil` so long-lived daemons never host an embedded UI.
2. **Pre-connection wiring**: before the first `Run` call, the harness invokes `LocaleCarrier.Locales`, `Seated.Seat(host)`, `Speaker.Speak(language)`, and `Reacher.Reached(reach)` for any optional interfaces implemented by `front`, and hands `MarkdownDrawer` and `SessionPicker` to the CLI, which calls `MarkdownDrawer.Markdown` when a command prints markdown and `SessionPicker.PickSession` when a command picks a session.
3. **Startup handshake and window streams**: on every connection leg, the harness sends `ServerService.Hello` with `server_requests = true` and the frontend's `ClientInfo`, starts window-side `DoctorWindowService.Asks` and `StatusWindowService.Asks` streams for a frontend implementing `DoctorChecker` or `StatusReporter` (gated by `negotiated_requests`), and starts `DeviceService.Serve` for remote servers when bridged device support is offered.
   A frontend never calls `Hello` or opens a window ask stream itself.
4. **Reconnection loop (`*Rejoin`)**:
   - When a profile switch requires another server (or when `Reach.Move` switches from local fallback back to a recovered remote server), the frontend returns `&harness.Rejoin{Profile: target}` from `Run`.
   - If the frontend implements `Mover`, the harness calls `Mover.Move(profile)` so the frontend can save layout state and return `*Rejoin`. Otherwise, the harness cancels `Run`'s `ctx` with `*harness.Rejoin` as `context.Cause(ctx)` (distinct from normal process shutdown).
   - After `Run` returns `*Rejoin`, the harness stops window ask streams and device bridges on the old leg, dials the target server for `Rejoin.Profile`, calls `Settle` (for a remote server) and `Hello`, updates `Reacher` and `Speaker`, and invokes `Run` again on the new `*connect.Client`.
   - Returning `nil` or any error other than `*Rejoin` ends the loop, unless the harness had canceled `ctx` with a `*Rejoin` cause, which reconnects all the same. A returned error ends the process with that error (`harness.Main` prints it and exits with a nonzero code).

### 1.2 Optional Frontend Interfaces

Frontends implement only the optional interfaces matching their UI capabilities. The harness discovers them by type assertion: `pkg/harness.adapt` wraps `front` in an adapter that implements every optional kernel interface and passes each call through only when `front` implements the matching interface here (otherwise the call does nothing, or its accessor returns `nil`):

| Interface | Method | Role |
| --- | --- | --- |
| `Seated` | `Seat(host Host)` | Receives the `Host` handle before the first `Run` call. The harness never passes `nil`. |
| `Identifier` | `ClientInfo() ClientInfo` | Declares client name, kind, version, local desktop status, handled request kinds, and client features. |
| `Reacher` | `Reached(reach Reach)` | Receives ordered connection target changes (local, remote, fallback, recovery). Must return quickly without blocking. |
| `Sayer` | `Say(text string)` | Displays startup warnings and connection notices. Blank strings are ignored, and unimplemented frontends fall back to warning logs. |
| `Shedder` | `Shed(all bool)` | Releases cached rendering memory on host memory pressure. When `all` is `false`, frees only cheap-to-rebuild state. |
| `Mover` | `Move(profile string)` | Signals that the frontend should save layout state and exit `Run` with `*Rejoin{Profile: profile}`. |
| `Speaker` | `Speak(language *lang.Language)` | Applies the resolved localization catalog (including `RTL` directionality). The harness never passes `nil`. |
| `Consenter` | `Consent(ctx context.Context, ask DeviceConsent) DeviceDecision` | Prompts the user when a remote server requests a tool run on this computer. Must return `DeviceDeny` immediately when `ctx` ends. |
| `DoctorChecker` | `DoctorChecks(ctx, req, planOnly)` | Answers window-side diagnostic checks arriving over `DoctorWindowService.Asks`. |
| `StatusReporter` | `StatusSections(ctx, req)` | Supplies window-side status sections arriving over `StatusWindowService.Asks`. |
| `LocaleCarrier` | `Locales() fs.FS` | Supplies bundled translation catalogs (a filesystem with a `locales/` directory at its root). |
| `MarkdownDrawer` | `Markdown(ctx, conn, profile)` | Supplies a themed markdown renderer callback (`func(markdown string, width int) string`) for CLI output. |
| `SessionPicker` | `PickSession(ctx, attended, sessions, remove)` | Supplies an interactive session browser for CLI session picking. |

Exact Go interface signatures from `pkg/harness/frontend.go`:

```go
type Seated interface {
	Seat(host Host)
}

type Identifier interface {
	ClientInfo() ClientInfo
}

type Reacher interface {
	Reached(reach Reach)
}

type Sayer interface {
	Say(text string)
}

type Shedder interface {
	Shed(all bool)
}

type Mover interface {
	Move(profile string)
}

type Speaker interface {
	Speak(language *lang.Language)
}

type Consenter interface {
	Consent(ctx context.Context, ask DeviceConsent) DeviceDecision
}

type DoctorChecker interface {
	DoctorChecks(ctx context.Context, req *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error)
}

type StatusReporter interface {
	StatusSections(ctx context.Context, req *statusv1.ReportRequest) (*statusv1.AnswerRequest, error)
}

type LocaleCarrier interface {
	Locales() fs.FS
}

type MarkdownDrawer interface {
	Markdown(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string
}

type SessionPicker interface {
	PickSession(ctx context.Context, attended bool, sessions []*sessionsv1.Session,
		remove func(session *sessionsv1.Session) error) (string, bool)
}
```

### 1.3 `Host` vs `LocalHost` Boundary

`Seated.Seat(host Host)` delivers a `Host` interface (never a concrete struct pointer). Icebath splits host capabilities into two interfaces so remote-safe frontends never depend on local disk files, host environment variables, or in-process server internals.

#### `Host` (RPC-First, Remote-Safe)

Every `Host` implementation (including remote wrappers) implements all 13 methods:

| Method | Signature | Semantics |
| --- | --- | --- |
| `WindowID` | `WindowID() string` | Returns the stable lowercase hex window identifier sent in `Icebath-Window`. |
| `Profile` | `Profile() string` | Returns the active profile name sent in `Icebath-Profile`. |
| `UseProfile` | `UseProfile(profile string)` | Updates the active profile name attached to subsequent RPCs. |
| `Language` | `Language() string` | Returns the active UI language identifier sent in `Icebath-Language`. |
| `SetLanguage` | `SetLanguage(id string)` | Updates the language identifier attached to subsequent RPCs. |
| `Waits` | `Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool)` | Registers the per-call timeout getter and the retry prompt callback for timed-out `Prompt` RPCs. A `nil` `wait` keeps the existing timeout callback. |
| `Restarting` | `Restarting(say func())` | Registers a callback invoked when a local host restart wait begins during session opens. |
| `Settle` | `Settle(ctx context.Context, conn *connect.Client) error` | Aligns the window's active profile with the profiles exposed on `conn` via `ProfileService.List`. |
| `RequestWait` | `RequestWait() time.Duration` | Returns the configured ConnectRPC request wait duration (`app.window.request_wait`). |
| `DeviceMode` | `DeviceMode() string` | Returns the remote device execution mode: `DeviceOff`, `DeviceAsk`, or `DeviceAlways`. |
| `SetDeviceMode` | `SetDeviceMode(mode string) error` | Persists the remote device execution mode on this computer and announces it to the connected server. |
| `ResumeToken` | `ResumeToken() string` | Returns the OSC 7577 resume token claimed at process startup, or empty if absent. |
| `Reach` | `Reach() Reach` | Returns the current connection target and fallback state snapshot. |

`Host` intentionally omits config directories, `.env` files, raw credentials, and local filesystem paths. Frontends read and mutate profile settings, secrets, and providers exclusively over ConnectRPC (`ConfigService`, `ProviderService`, `SecretService`, `ProfileService`).

#### `LocalHost` (Opt-In Local Process Extension)

When a frontend shares a local host process on the user's computer, it acquires optional local-process operations via `harness.AsLocalHost(host)`:

```go
if local, ok := harness.AsLocalHost(host); ok {
	block, err := local.CheckSwitch(ctx, targetProfile, "")
	if err == nil && block != nil {
		showNotice(block.Summary("switch profiles"))
	}
}
```

| Method | Signature | Semantics |
| --- | --- | --- |
| `LocalClient` | `LocalClient() *connect.Client` | Returns an in-process `*connect.Client` connected to this process's built-in server. |
| `Backend` | `Backend(profile string) (string, error)` | Returns the saved remote server address for `profile`, or empty when using the local server. |
| `SetBackend` | `SetBackend(profile, address string) error` | Saves the remote server address for `profile`, or clears it to use the local server. |
| `CheckSwitch` | `CheckSwitch(ctx context.Context, profile, backend string) (*SwitchBlock, error)` | Checks whether active local server work prevents switching `profile` to `backend`. Returns `nil` when switching is safe. |
| `NeedsRejoin` | `NeedsRejoin(ctx context.Context, profile string) bool` | Reports whether switching to `profile` requires returning `*Rejoin` to connect to a different server. |
| `ShellEnv` | `ShellEnv(profile string) []string` | Returns carried environment variables (`KEY=VALUE`) for child shells so nested icebath commands target the same settings folder and active profile. |

`SwitchBlock` carries `WorkingSessions`, `WaitingSessions`, `RunningSubagents`, and `ProfileBusy`, matching `ServerService.Busy`. `ProfileBusy` is the reason no profile folder may move right now, or empty, and never a profile name. Calling `(*SwitchBlock).Summary(action)` formats a plain-English explanation ending with `action` (or empty when unblocked).

### 1.4 Exported Constants, `ClientInfo`, `DeviceConsent`, and `Reach`

`pkg/harness` exports three constant groups so frontends never hardcode wire strings:

```go
// ConnectRPC HTTP request headers.
const (
	HeaderProfile  = "Icebath-Profile"
	HeaderWindow   = "Icebath-Window"
	HeaderLanguage = "Icebath-Language"
	HeaderYolo     = "Icebath-Yolo"
)

// Remote device execution modes.
const (
	DeviceOff    = "off"
	DeviceAsk    = "ask"
	DeviceAlways = "always"
)

// Canonical server-to-client request kinds.
const (
	RequestApproval    = "approval"
	RequestBrowserCode = "browser_code"
	RequestClarify     = "clarify"
	RequestDoctor      = "doctor"
	RequestSecret      = "secret"
	RequestStatus      = "status"
	RequestSudo        = "sudo"
)
```

#### `ClientInfo` Validation and Normalization

Frontends implementing `Identifier` return `harness.ClientInfo`:

- `Name`: 1 to 64 characters matching `^[a-z0-9][a-z0-9._-]{0,63}$`. Empty defaults to `"icebath"`.
- `Kind`: one of `"desktop"`, `"webapp"`, `"tui"`, `"mobile"`, or `"cli"`. Empty leaves the window kind unset, and non-window CLI commands always declare `"cli"`. Any other string up to 32 characters is accepted and dropped from the display label rather than refused.
- `Version`: 1 to 64 printable ASCII characters without spaces (`^[!-~]{1,64}$`). Empty defaults to the icebath build version.
- `DesktopLocal`: declares a desktop app running on the same machine as the server (honored only with a local host-scoped interactive ticket).
- `HandledRequests`: list of `Request*` constants handled by this frontend. Empty accepts all 7 core request kinds when `server_requests = true`. When non-empty, the harness automatically merges `RequestDoctor` or `RequestStatus` (placed first) if the frontend implements `DoctorChecker` or `StatusReporter`. The harness trims and lowercases every entry, drops blanks and duplicates, and leaves out, with a logged warning, each entry that is not a capability identifier the server takes (`^[a-z][a-z0-9_.-]{0,63}$`) and every entry past the 64th, so one malformed entry never costs the window its whole declaration. A non-empty list with no entry left declares `server_requests = false`: the window handles no kind.
- `ClientFeatures`: list of named optional client capabilities supported by this frontend, normalized the same way. A CLI command run without a window declares neither request kinds nor client features.

If a Go frontend returns an invalid `Name`, `Kind`, or `Version`, the harness sanitizes the label via `server.Client.Fit` (lowercasing `Name`, collapsing invalid runs into single `"-"`, falling back to `"client"`, keeping only the printable ASCII characters other than space in `Version` and cutting it to 64, and dropping overly long `Kind`) and logs a warning so the server does not reject the window declaration.

#### `DeviceConsent` and `DeviceDecision`

When a remote server invokes a local device tool under `DeviceAsk` mode, the harness calls `Consenter.Consent(ctx, ask)` with `DeviceConsent{Profile, Session, Tool, Summary, Detail}`. The frontend returns one of:

- `DeviceDeny` (0): refuses the tool call. Always returned immediately if `ctx` cancels before the user answers.
- `DeviceAllowOnce` (1): permits this single tool call.
- `DeviceAllowSession` (2): permits this and subsequent calls for the same session until the grant expires or the mode changes.

#### `Reach` and `Open`

`Reach{Profile, Server, Local, Fell, Why, Answers, Move}` reports live transport state:

- `Server == ""`: connected to the in-process server.
- `Server != ""` and `Local == true`: attached to the local server or hosting window serving the same settings folder on this machine.
- `Server != ""` and `Local == false`: connected to a remote server.
- `Fell != ""`: the window runs temporarily on its own in-process server in place of the server at `Fell`, either because the configured remote server was unreachable or because work under way on the in-process server held a reconnect to another server (in that case `Answers` is already `true`). `Why` holds the sentence that says which of the two happened, the server's error or the work that held the move, and is empty while `Fell` is. For an unreachable server the harness probes the remote server every 30 seconds (`serverRecheck = 30s`) and flips `Answers = true` once reachable again.
- `Move(open []Open) error`: non-nil while `Fell != ""`. Verifies that no blocking local work is active, verifies that every open session in `open` (`Open{Profile, ID}`) exists on the server at `Fell`, and triggers a `*Rejoin` move when ready.

---

## 2. Wire Protocol, Transport, and Connection Lifecycle

### 2.1 Transport Modes and ConnectRPC v2

All 90 icebath services run on ConnectRPC v2 (`connectrpc.com/connect/v2`), accepting standard Connect, gRPC, and gRPC-Web wire encodings over HTTP/1.1 and HTTP/2:

1. **In-process (`connectinprocess`)**: Go callers embed the server directly without network sockets. `PeerAddr` is empty (`server.Own(ctx) == true`), granting full interactive standing without network tickets.
2. **Local host control channel (`internal/server/control.go`)**:
   - Local servers and hosting windows listen on a private same-user control channel: a Unix domain socket on Linux and macOS (peer UID and PID verified via OS socket credentials) or a Windows named pipe (protected by a DACL granting only the owning account and refusing remote clients; agent child processes are told apart through the Windows Job Object the serving process encloses itself in).
   - The control channel speaks newline-delimited JSON (`ControlProtocol = 1`) with four verbs: `identify`, `status`, `ticket`, and `yield`.
   - Local clients request a single-use `ticket` over the control channel and redeem it over loopback HTTP/2 (`h2c` on direct unproxied HTTP connections, or HTTP/1.1).
3. **Remote HTTP/HTTPS**: remote frontends connect directly to the server URL over HTTP/2 or HTTP/1.1 with configured authentication credentials (HTTP Basic authentication carrying the server password). The server's own listener speaks plain HTTP/1.1 and `h2c` only, so an `https://` URL requires a TLS-terminating proxy in front of it.

#### Process Standing and Protection Guards

Same-account execution does not prove human origin. The server classifies every peer using OS process lineage and loopback socket ownership (`internal/server/standing.go`):

- **Agent-spawned processes**: processes spawned by the icebath server or tracked background commands receive a read-only grant restricted strictly to `Readable` procedures. They cannot answer prompts, mutate sessions, modify config, or set `Icebath-Yolo`.
- **Unproven local processes**: non-agent local processes with no live controlling terminal and no live interactive window cannot lower protections directly. Calls guarded by `server.CanLower` or `server.CanLock` pause for up to 2 minutes and send a 6-character `/confirm <code>` notice to attached windows. A profile named in a profile-scoped connection's `Icebath-Profile` header outside its ticket scope is refused with `CodePermissionDenied` before pausing for `/confirm`.
- **Interactive windows**: connected windows with a valid `Icebath-Window` header and active `server_requests` declaration run with full interactive standing subject to their grant scope.

### 2.2 Mandatory HTTP Headers and Profile Filling

Interactive clients attach four protocol headers on every unary and streaming ConnectRPC request (`internal/server/window.go` and `internal/server/language.go`):

| Header | Format | Behavior |
| --- | --- | --- |
| `Icebath-Window` | Lowercase hex, 16 to 64 chars (`^[0-9a-f]{16,64}$`) | Stable per-window identity for declarations, presence, session write ownership, and prompt delivery. Invalid values are ignored by the server. |
| `Icebath-Profile` | Profile name string | Active profile for this window. The server's `windowed` interceptor automatically fills any empty singular string `profile` field on incoming protobuf requests via `protoreflect`. |
| `Icebath-Language` | Locale ID (such as `en` or `ar`) | Preferred UI language for localized error messages, tips, setting descriptions, and setup copy. |
| `Icebath-Yolo` | `"1"` when active, omitted otherwise | Signals session-wide approval skipping for the window. Ignored unconditionally for agent-spawned grants. |

#### Window Liveness and Disconnect Grace Period

The server tracks every active window in `server.Windows`:

- In-process windows remain live for the process lifetime.
- Remote windows remain live while keeping at least one stream open (any server-streaming, client-streaming or bidirectional call carrying the window's `Icebath-Window` header, such as `AgentService.Watch`, `ProfileService.Attend` or `DeviceService.Serve`; a unary call holds nothing open), plus a disconnect grace window of **60 seconds** (`windowGrace = 2 * AttendPauseMost`, where `AttendPauseMost = 30s`) after the last stream closes so brief network outages or server restarts do not discard declarations or session views.
- After the grace timer expires with zero reconnected streams, the server deletes the window's client record, withdraws any declared remote device, and fires `OnGone` listeners.

### 2.3 Startup Handshake (`ServerService.Hello` and `Declare`)

When opening a connection (and after any reconnect), a window calls `ServerService.Hello` (`proto/icebath/server/v1/server.proto`) to declare its identity and capabilities while fetching canonical startup state in one round-trip. For a Go frontend run through `pkg/harness`, the harness makes this call from `ClientInfo` before every `Run`, and the frontend never makes it. A client that speaks the wire protocol without the harness makes the call itself:

```protobuf
message HelloRequest {
  DeclareRequest declare = 1;
  map<string, int64> watermarks = 2; // At most 256 entries
  map<string, string> epochs = 3;    // At most 256 entries
  map<string, string> profiles = 4;  // At most 256 entries
}

message HelloResponse {
  DeclareResponse declared = 1;
  CapabilitiesResponse capabilities = 2;
  HealthResponse health = 3;
  repeated google.protobuf.Any parts = 4;
  repeated Refusal refused = 5;
}
```

Handshake behavior and invariants:

1. **Atomic validation**: if any map in `HelloRequest` exceeds **256** entries (`HelloSessionsMost = 256`), or if `declare` fails validation, the server rejects the entire call with `CodeInvalidArgument` before mutating window state.
2. **`DeclareRequest` validation rules**:
   - `client.name`: `^[a-z0-9][a-z0-9._-]{0,63}$`.
   - `client.version`: empty or `^[!-~]{1,64}$`.
   - `client.kind`: at most 32 runes. Values outside `desktop`, `webapp`, `tui`, `mobile`, and `cli` are cleared from the stored label rather than rejected.
   - `device`: `device_id` matches `^[A-Za-z0-9_-]{8,64}$`. `mode` is `"ask"`, `"always"`, or `"off"` (`"off"` sets `device_id` alone and withdraws the device). `os` is `"windows"`, `"macos"`, or `"linux"`, text fields are at most 512 runes, `arch` is at most 32 runes, and `app_version` is at most 64 runes.
   - `handled_requests` and `client_features`: at most **64** entries each (`CapabilitiesMost = 64`), every entry matching `^[a-z][a-z0-9_.-]{0,63}$`.
   - `desktop_local`: recorded as `true` only for non-in-process connections authenticated with a local host-scoped interactive ticket (`server.Here(ctx)`). `DeclareResponse.desktop_local` reports whether the server accepted it.
3. **Concurrent `Greeter` parts**: after applying `declare`, the server runs every registered `Greeter` concurrently and packs non-nil responses into `HelloResponse.parts` via `google.protobuf.Any` (including `agentv1.HelloPart` for session watermark catch-up and open prompts, and `appv1.SkinsResponse` for skin etag comparison). A failing contributor records an entry in `HelloResponse.refused` (`Refusal{part, why}`) without failing sibling contributors.
4. **Mandatory label-refusal retry rule**: if `Hello` (or `Declare`) fails with `CodeInvalidArgument`, the caller (the harness, or a client that speaks the wire protocol without it) MUST log a warning and immediately retry the call with `declare.client = nil`, preserving `server_requests = true`, `desktop_local`, `handled_requests`, and `client_features`. This guarantees a rejected display label never blocks approval prompts or session catch-up.

### 2.4 Per-Kind Capability Negotiation and Fail-Closed Prompt Delivery

Frontends negotiate exact server-to-client prompt support through `DeclareRequest.handled_requests`, `DeclareRequest.client_features`, and `DeclareResponse.negotiated_requests` (`internal/server/clients.go`).

#### Seven Canonical Request Kinds

| Constant (`pkg/harness`) | Wire String | Backing Service / Stream | Purpose |
| --- | --- | --- | --- |
| `RequestApproval` | `"approval"` | `AgentService.Watch` (`Approvals`), `Approve`, `Deny` | Interactive tool and command approval cards. |
| `RequestBrowserCode` | `"browser_code"` | `BrowserService.Codes`, `Code` | Private one-time verification code prompts for browser autofill. |
| `RequestClarify` | `"clarify"` | `AgentService.Watch` (`Questions`), `Answer`, `Dismiss` | Agent and extension clarifying question batches. |
| `RequestDoctor` | `"doctor"` | `DoctorWindowService.Asks`, `Answer` | Window-side diagnostic checks requested by `DoctorService.Checks`, `Run`, and `Dismiss`. |
| `RequestSecret` | `"secret"` | `SkillsService.Secrets`, `AnswerSecret`, secret `Questions` | Masked runtime secret prompts for skills and secret questions. |
| `RequestStatus` | `"status"` | `StatusWindowService.Asks`, `Answer` | Window-side status sections requested by `StatusService.Report` and `Dump`. |
| `RequestSudo` | `"sudo"` | `SudoService.Asks`, `Answer` | Profile-scoped sudo password prompts for terminal tools. |

#### Negotiation Semantics

- **Contradictory declaration refusal**: passing `server_requests = false` alongside a non-empty `handled_requests` list fails atomically with `CodeInvalidArgument`.
- **Full-core shorthand**: passing `server_requests = true` with an empty `handled_requests` list registers the window for all 7 core request kinds.
- **Explicit subset**: passing a non-empty `handled_requests` list restricts the window strictly to those named kinds. Omitting both `server_requests` and `handled_requests` preserves the window's prior declaration across partial re-declarations (such as updating `device`).
- **Intersection result**: `DeclareResponse.negotiated_requests` returns the sorted intersection of server-offered `requests` and the window's effective handled kinds. Frontends open `DoctorWindowService.Asks` and `StatusWindowService.Asks` only when `"doctor"` and `"status"` appear in `negotiated_requests`.
- **Client features**: `DeclareRequest.client_features` declares what the client itself can do. The server reads them to decide which slash commands and startup tips the window is offered (Sections 3.4 and 4.5): `action.<name>` says the client performs the client action of that name, and `composer.shell`, `composer.mentions` and `composer.images` say what its message box does. A client that declares none is offered no client action and no message box tip. The list replaces the window's earlier one when it is not empty.

#### Fail-Closed Delivery and Dynamic Downgrade (`CapabilityObserver`)

Interactive prompts NEVER stall waiting for a window that cannot render them:

1. **Before enqueueing**: `Approvals` checks `WatchDeliverable` (requiring `RequestApproval`) and `AgentService` checks `canAnswer` (requiring `RequestClarify`, plus `RequestSecret` whenever any question in the batch sets `Question.secret = true`). If attached Connect windows exist and none handles the required kinds, the prompt settles immediately as undeliverable (`SettledUndelivered` / `tools.Undelivered`) and informs the agent so the turn can continue or adapt without waiting for a timeout.
2. **During `Hello` catch-up**: `agentv1.HelloPart.open_requests` filters out pending approvals and questions whose required kinds the calling window does not handle.
3. **On live downgrade**: if a window sends a later `Declare` or `Hello` that removes a previously declared request kind, the server notifies every registered `server.CapabilityObserver` (`CapabilitiesChanged(window)`). `AgentService` immediately re-checks every session watched by that window and withdraws any pending approval or question batch that became undeliverable, emitting `WatchResponse.withdrawn`.

### 2.5 Timeouts, Repeatability, and `calls.TimedOut` Prompting

`pkg/calls` (`pkg/calls/calls.go`) classifies every ConnectRPC procedure into one of three timeout classes (`calls.Of(procedure, isStream)`):

| Class | Constant | Client Timeout Behavior |
| --- | --- | --- |
| **Prompt** | `calls.Prompt` | Bounded by `calls.Deadline(Prompt, wait)`, clamped to at least `calls.Least` (**5 seconds**) when `wait > 0` (disabled when `wait <= 0`). Respects any shorter caller `ctx` deadline without prompting. |
| **Long** | `calls.Long` | No client-side per-call timeout. Covers long-running unary operations (`AgentService.Command`, `Call`, `OneShot`, `Finalize`, `Observe`, `SetupService.ApplyBlank`, `Reset`, `StatusService.Report`, `SpeechService.Transcribe`, installs, backups, downloads, audits, restores). |
| **Stream** | `calls.Stream` | Open-ended streams monitored by single-flight `ServerService.Ping` liveness probes after `calls.Quiet(Stream, wait)` of silence (each probe waits at most that same interval for its answer; the separate HTTP/2 transport ping timeout is capped at 15 seconds). Unresponsive streams cancel with `*calls.Silent` wrapped in `CodeUnavailable`. |

#### Deterministic Retry Prompting (`Host.Waits` and `calls.TimedOut`)

When a `Prompt` RPC exceeds its deadline while the caller's parent context remains active (`internal/client/bound.go`):

1. The interceptor computes `repeatable := calls.Repeatable(procedure, idempotent)` (matching explicit Connect idempotency levels or read-only method prefixes in `pkg/calls`).
2. It constructs `&calls.TimedOut{Procedure: procedure, Wait: deadline, Changes: !repeatable}`.
   - `Changes == false`: read-only or idempotent call safe to retry immediately.
   - `Changes == true`: mutating call where `TimedOut.Said()` warns the user to check whether the change already took effect before retrying.
3. It invokes the `ask(*calls.TimedOut) bool` callback registered through `Host.Waits(wait, ask)` (frontends typically offer the retry prompt for up to `calls.Offered` = **30 seconds**).
4. If `ask` returns `true`, the client replays the buffered request on a fresh attempt. If `ask` returns `false` (or no `ask` callback is registered), the RPC fails with `CodeDeadlineExceeded` wrapping `*calls.TimedOut`.

#### Local Server Restart Recovery

For connections attached to a local folder server, `calls.Restartable(procedure)` covers the four session-opening RPCs (`SessionService.Create`, `Branch`, `Get`, `Resolve`). If the local server refuses or drops one of these calls while restarting, the client invokes `Host.Restarting` callbacks, waits for the replacement host to become ready, and replays the call (relying on `request_id` idempotency for `Create` and `Branch`).

### 2.6 Presence, Activity Reporting, Hosting, and Busy Checks

- **`ServerService.Activity`**: reports every session currently visible in the window as a complete replacement statement (`ActivityRequest{sessions, idle_seconds, basis, can_alert, away}`):
  - `sessions`: at most **16** session IDs (`PresenceSessionsMost = 16`), each at most **256** runes (`PresenceIDMost = 256`).
  - `idle_seconds`: finite number `>= 0` measuring elapsed seconds since the user's last input.
  - `basis`: `"system"` (OS-wide idle clock) or `"page"` (input inside the client window only).
  - `can_alert`: whether the client can notify the user directly (defaults to `true` when unset).
  - `away = true`: indicates screen lock or suspend and clears all stored presence records for the window.
- **`ServerService.Viewers`**: returns every window currently watching `(profile, session_id)` along with its declared `name`, `kind`, effective `idle_seconds`, `basis` (`"input"` for server-observed RPC input, `"system"`, `"page"`, or empty), and `can_alert`.
- **`ServerService.Hosting`**: server-stream emitting `HostingEvent{window, pid, leaving, replaced}` so local windows detect when the process hosting a settings folder leaves or hands off to a background daemon.
- **`ServerService.Busy`**: read-only RPC returning `BusyResponse{working_sessions, waiting_sessions, running_subagents, profile_busy, summary}` so both local and remote frontends can inspect blocking work before switching profiles or servers. `profile_busy` is the reason no profile folder may move or be deleted right now, or empty when nothing holds one; a connection whose ticket is bound to one profile is told only of work holding a profile it reaches. `summary` is one English sentence the server writes that names the work under way and says to stop it or wait, or empty when the server is idle.

### 2.7 Multi-Profile Switching and `ProfileService.Attend`

Profiles isolate providers, models, settings, sessions, skills, and extensions on the same server. Frontends coordinate profile switches through `icebath.profile.v1.ProfileService`:

1. **Discovery (`ProfileService.List`)**: returns `profiles`, `active`, `unfinished`, `install_id` (unique server installation ID), `default_profile` (permanent fallback profile name), and `opening_profile` (sticky startup profile name, or `default_profile` if none is sticky).
2. **Switching**:
   - Call `ProfileService.Switch(SwitchRequest{name})` to verify the target profile exists and is usable (no global server state is mutated).
   - If the target profile runs on the same server, update `Host.UseProfile(name)` (sending the new `Icebath-Profile` header), re-open `ProfileService.Attend` for `name`, and reload profile-scoped views.
   - If `LocalHost.NeedsRejoin(ctx, name)` is `true` (for example, the profile points to another server), check `LocalHost.CheckSwitch` and return `&harness.Rejoin{Profile: name}`.
3. **Live tracking (`ProfileService.Attend`)**: keep `ProfileService.Attend(AttendRequest{profile})` open for the window's active profile. The server tracks the window attachment and streams `AttendResponse`:
   - `renamed`: the active profile was renamed. Call `Host.UseProfile(resp.GetRenamed())` immediately and re-anchor profile-scoped state.
   - `deleted`: the active profile was deleted. Call `Host.UseProfile(resp.GetFallback())` using the server-supplied `fallback` profile name (never hardcode `"default"`).

---

## 3. Core Interactive Session Protocol (Level 1)

### 3.1 `AgentService.Watch` Stream, Cursors, Epochs, and Replay

`AgentService.Watch` (`proto/icebath/plugins/agent/v1/agent.proto`) is the single authoritative real-time stream for an interactive conversation. Every Level 1 frontend drives its session view from `Watch` rather than polling storage.

#### Stream Opening and Cursor Resumption

1. **First event is `Cursor`**: before sending any state, messages, or live updates, the server emits `WatchResponse.cursor` (`Cursor{epoch, sequence, resumed}`). The one event that can precede it is `continued`: when the requested session was closed by context compaction, the server first sends `continued` naming the continuation it followed (item 4), then the `Cursor`.
2. **Cold snapshot (`Cursor.resumed == false`)**:
   - Occurs on initial session open (`after_sequence == 0`), when `WatchRequest.epoch` is empty or differs from the session's current `epoch`, when events after `after_sequence` were evicted from the replay ring buffer, or when the session is not running in this process. A stored session that is not running has no event numbering: its stream opens with `Cursor{epoch: "", sequence: 0, resumed: false}`, and every event on that stream carries `sequence == 0` until the stream hands over to a live run (item 3).
   - Frontends MUST clear cached live session state and apply the opening snapshot events (`sequence == 0`: `state`, `title`, transcript `message` rows with the stored `notice` events between them, `busy`, `queue`, the live draft `delta`, `approvals`, `questions`, `attached`, `exhausted`, `activity`, `todos`, and a `subagent` event for each running subagent) before processing subsequent numbered live events (`sequence >= 1`).
3. **Warm resume (`Cursor.resumed == true`)**:
   - Occurs when `WatchRequest.after_sequence > 0`, `WatchRequest.epoch` matches the active epoch of the session's live run in this process, and the replay ring buffer still retains every event after `after_sequence`.
   - The server streams only missed numbered events (`sequence > after_sequence`) in order, followed seamlessly by live events. Frontends keep their existing transcript and update their watermark to each received non-zero `sequence`.
   - A stream that opened on a stored session hands over to the session's live run when this process starts running it: it then sends a second `Cursor` with `resumed == true` and the run's `epoch`, followed by `sequence == 0` snapshot events (`state`, `title`, only the transcript messages it had not sent yet, and the live status events of item 2). Frontends keep their transcript.
4. **Compaction and rename tracking**: when watching a session that context compaction closed, the server automatically follows in-profile continuations to the tip, sends `continued` with the tip's ID, and retargets window presence (`server.RetargetView`).
5. **Catch-up via `ServerService.Hello` and `AgentService.Events`**:
   - On reconnect, a client that sends its own `Hello` passes saved `(session_id -> sequence)` and `(session_id -> epoch)` maps in `HelloRequest` (up to 256 sessions). A frontend run through `pkg/harness`, whose `Hello` carries no cursors, opens `Watch` with its saved cursor or queries `AgentService.Events(EventsRequest{session_id, profile, after, epoch})`.
   - If `SessionReplay.truncated` is `true`, its `events` is empty. If `EventsResponse.truncated` is `true`, its `events` can still hold the retained events after a gap, which the frontend MUST NOT apply. In both cases the frontend MUST perform a cold `Watch` or reload via `SessionService.Page`.
   - Check `SessionReplay.error`: drop the saved cursor when `"not_found"`, and keep it for transient or scope mismatches (`"permission_denied"`, `"profile_mismatch"`, `"invalid_params"`).

### 3.2 Exhaustive `WatchResponse` Event Reference (Fields 1 through 32)

Every `WatchResponse` carries `uint64 sequence = 20` (`0` for `Cursor`, a leading `continued`, opening snapshot items, and every event of a stream on a stored session that is not running, whose `Cursor.epoch` is empty; strictly increasing `>= 1` for live and replayed events of a running session) and one of **31** `oneof event` variants (field tags 1 through 19 and 21 through 32):

| Tag | Field | Payload Type | Required Frontend Behavior |
| ---: | --- | --- | --- |
| 1 | `message` | `sessionsv1.Message` | Append committed message to transcript. Render `extension_card` rows from `shown` JSON (Section 3.5), `ToolCall.labels` for tool calls (Section 5.1), and offer `SessionService.Expand` when `truncated == true`. |
| 2 | `delta` | `Delta` | Append `text` and `reasoning` to the live assistant draft buffer. When `restart == true`, clear the buffered draft before appending. |
| 3 | `approvals` | `Approvals` | Replace the session's pending approval queue with `pending` (oldest first). An empty `pending` list clears all approval cards. |
| 4 | `notice` | `string` | Display an informational session notice in the transcript or notification bar. |
| 5 | `busy` | `bool` | Update turn execution state (`true` while a reply runs, `false` when idle). |
| 6 | `rewind` | `Rewind` | **Keep-count semantics**: `rewind.messages` is the count of leading transcript messages KEPT (`messages = messages[:kept]`), NOT a count of messages to drop. `messages == 0` empties the transcript. |
| 7 | `state` | `State` | Replace session metadata (model, provider, effort, speed, tokens, cost, `yolo`, `approval_mode`, `holder`, `owner`, `mine`, `columns`, `rows`, `prompt_cache`, `route_from`). When `mine == false`, render read-only and refuse local write actions (`Send`, `Stop`, `Edit`, `Resize`). |
| 8 | `questions` | `Questions` | Replace the active clarifying question batch. An empty `id` clears active question cards. Secret answers arrive masked (`"secret"`). |
| 9 | `title` | `string` | Update the displayed session title. |
| 10 | `progress` | `Progress` | Update live execution progress (`progress`, optional `total`, `message`) for `tool_call_id`. |
| 11 | `continued` | `string` | Context compaction closed this session and created replacement session ID `continued`. Seamlessly switch active session tracking and watches to the new ID. |
| 12 | `activity` | `string` | Display transient background status label (such as context compaction), and clear when empty. |
| 13 | `subagent` | `Subagent` | Update the session spawn tree node (`id`, `parent_id`, `depth`, `kind`, `status`, `tool`, `preview`, `summary`, tokens, cost). |
| 14 | `exhausted` | `AccountExhausted` | Display quota exhaustion card with `account`, `resets`, `reason`, and `ready` accounts so the user can switch via `SetAccount` or wait/retry via `WaitAccount`. |
| 15 | `queue` | `Queue` | Replace the displayed pending message queue (`messages` ordered `STEERING`, `QUEUED`, `HELD`) and optional `held` reason. |
| 16 | `changed` | `sessionsv1.Message` | Update an existing transcript message in place (matching by `id` or `uid`) for edits, retractions, or updated reactions. |
| 17 | `sign_in` | `SignIn` | Display re-authentication card with `provider_title`, `relogin` instructions, `why`, and attempted `fallback`. |
| 18 | `turn` | `TurnBoundary` | Record completed turn boundary (`turn_id`, `user_row`, `exit`) and clear transient streaming draft buffers. |
| 19 | `failure` | `Failure` | Render structured turn failure card (`layer`, `code`, `retryable`, `provider_title`, `model`, `auth`, `key_env`, `resets`, `message`) with retry or sign-in actions when applicable. |
| 20 | `sequence` | `uint64` | Envelope field (outside `oneof`): `0` for opening snapshot items and for every event of a stream whose `Cursor.epoch` is empty (a stored session that is not running), monotonic `>= 1` for live and replayed events of a running session. Persist highest seen value per session as reconnect watermark. |
| 21 | `cursor` | `Cursor` | The first event on every `Watch` stream, preceded only by a `continued` when the requested session was closed by compaction. Sent again, with `resumed == true`, when a stream on a stored session hands over to the session's live run (Section 3.1). Record `epoch` and `sequence` (an empty `epoch` means the stream has no numbering), and clear cached live state when `resumed == false`. |
| 22 | `withdrawn` | `Withdrawn` | Close the prompt card identified by `(id, kind)` (`"approval"` or `"questions"`) and optionally note `reason` (`"answered"`, `"timeout"`, `"cancelled"`, `"replaced"`, or settlement reason). |
| 23 | `control` | `SessionControl` | Update displayed standing goal, wait barrier, and automations. Retain `revision` and pass it as `ControlRequest.expected_revision` on mutations (stale revisions fail with `CodeAborted`). |
| 24 | `attached` | `AttachedResponse` | Replace the session's staged attachment chip list (`staged`). |
| 25 | `tool_risk` | `ToolRisk` | Annotate tool call `tool_call_id` with security risk level (`risk`), matched `findings`, and whether content was `redacted`. |
| 26 | `mixture` | `Mixture` | Display mixture-of-agents step progress (`asking`, `reference`, `progress`, `acting`) for `preset` and adviser `label`. |
| 27 | `todos` | `Todos` | Replace the session task list **only if** `todos.revision` is greater than or equal to the highest revision already applied for this session. Older revisions MUST be ignored. |
| 28 | `renewed` | `string` | Session was ended and replaced by `renewed` (`AgentService.Renew` or `/new`). Always the final event before the stream closes, signaling the client to open `Watch` on the new session ID. |
| 29 | `extension_event` | `ExtensionEvent` | Route extension session events (`extension`, `name`, `event`, `payload`, `at`). Handle `<extension>.message` edit-in-place events (Section 3.5) and safely ignore unrecognized events. |
| 30 | `turn_started` | `TurnStart` | Record active `turn_id` (pass to `AgentService.Stop` to cancel only this turn). Honor `quiet` on linked chat surfaces. |
| 31 | `stopped` | `TurnStopped` | Render `notice` in place of a plain stop notice, styled by `StopCause` (`ASKED`, `PAUSED`, `SHUTDOWN`, `RESTART`, `LEASE_LOST`, `STALLED`, `UNATTENDED`). |
| 32 | `side` | `SideResult` | Display `btw` side-question answer or `background` task result (`task_id`, `kind`, `question`, `text`, `failed`, `session_id`) outside the main conversation transcript. |

#### Session Write Ownership (`State.mine`) and Viewport Sizing (`AgentService.Resize`)

One window holds a live session at a time (`State.holder`). `State.mine == true` tells a client it may write: it holds the session, it may take over a session no connected window claims, or it is a terminal attached to the window hosting the session that shows the session, which writes beside the holder without taking it over. When `State.mine == false`, the server rejects mutating RPCs (`Send`, `Stop`, `Edit`, `Resize`, `Approve`, `Deny`, `Answer`, `Dismiss`) with `CodeFailedPrecondition`. Frontends MUST disable composer input and skip `AgentService.Resize` calls whenever `State.mine` is `false`. A frontend that holds a session reports the size of its transcript area with `AgentService.Resize` when it opens or takes over the session and whenever that size changes, one call at a time so a resize drag ends on the final size. The server passes the size as `COLUMNS` and `LINES` to commands it runs for the user in that session. The built-in terminal app does this.

### 3.3 Interactive Prompt Flows (Approvals, Questions, Sudo, Browser Codes, Skill Secrets)

#### Approvals (`AgentService.Approve`, `Deny`, `Acknowledge`, `Confirm`)

1. Pending approvals arrive via `WatchResponse.approvals` and `HelloPart.open_requests` (`kind = "approval"`).
2. Frontends may call `AgentService.Acknowledge(AcknowledgeRequest{session_id, profile, id})` when displaying a card. If `pending == false`, close the card immediately.
3. Display `Approval.command` (secrets already redacted and hidden control characters revealed), `reason`, `title`, `deadline`, `smart_denied` (disabling persistent options when flagged), optional `edits` diffs, and `choices` (with `"deny"` last).
4. Submit decisions via `Approve(ApproveRequest{session_id, scope, id, all, profile})` (`APPROVAL_SCOPE_ONCE`, `APPROVAL_SCOPE_SESSION`, `APPROVAL_SCOPE_ALWAYS`) or `Deny(DenyRequest{session_id, reason, id, all, profile})`.
5. Remove the card immediately on `WatchResponse.withdrawn` (`kind = "approval"`) or when `id` disappears from `WatchResponse.approvals`.

#### Clarifying Questions (`AgentService.Answer`, `Dismiss`, `Acknowledge`)

1. Active batches arrive via `WatchResponse.questions` and `HelloPart.open_requests` (`kind = "questions"`).
2. Each `Question` specifies `id`, `text`, optional `choices` (recommended first), `multi_select`, `secret` (mask input and suppress echo), and `closed`.
3. Submit answers one question at a time via `AgentService.Answer(AnswerRequest{session_id, id, question_id, answer, profile})`.
   - `AnswerResponse.remaining` lists unanswered question IDs in the batch.
   - `AnswerResponse.expired == true` indicates the batch already settled (answered, timed out, or withdrawn). This is NOT an error: close the card cleanly.
4. Cancel the entire batch while keeping answers recorded so far via `AgentService.Dismiss(DismissRequest{session_id, id, profile})`.
5. Close the card on `WatchResponse.withdrawn` (`kind = "questions"`) or when `WatchResponse.questions` arrives with an empty `id`.

#### Profile Background Prompt Streams

Interactive Level 1 frontends maintain three profile-scoped background ask streams (gated by `negotiated_requests` when declared):

- **Sudo passwords (`SudoService.Asks` and `SudoService.Answer`)**:
  - Open `SudoService.Asks(SudoAsksRequest{profile, shown})`, passing prompt IDs still displayed on screen in `shown` on every reconnect. Any ID in `shown` that settled while disconnected arrives immediately as `SudoAsksResponse.settled`.
  - Display `SudoAsk{id, profile, session, command, at, again}` (indicating a retry prompt when `again == true`) with a masked password input.
  - Submit via `SudoService.Answer(AnswerSudoRequest{id, password, profile})` (empty `password` declines). Dismiss when `settled` arrives or `AnswerSudoResponse.gone == true`.
- **Browser verification codes (`BrowserService.Codes` and `BrowserService.Code`)**:
  - Open `BrowserService.Codes(CodesRequest{session, profile})` for the active session.
  - Display `CodeAsk{id, session, site, hint, deadline, ended, profile}`. Dismiss immediately when `ended == true`.
  - Submit the code via `BrowserService.Code(CodeRequest{id, code, profile})`. Codes pass straight to the browser vault and are never stored in session transcripts.
  - Delivery fails closed on the `browser_code` request kind. A window that declared its handled requests without it is refused `Codes` with `CodeFailedPrecondition` and gets `CodeReply.accepted == false` from `Code`. A window that drops the kind while `Codes` is open has the stream ended without an error and its offer withdrawn, so a code request it was showing moves to the next window that offers the session. A window that declared nothing is accepted.
- **Skill secret prompts (`SkillsService.Secrets` and `SkillsService.AnswerSecret`)**:
  - Open `SkillsService.Secrets(SecretsRequest{scope, shown})`, passing currently displayed prompt IDs in `shown` on reconnect to reconcile settled prompts.
  - Submit masked input via `SkillsService.AnswerSecret(AnswerSecretRequest{scope, id, value})` (empty `value` skips). Dismiss on `SecretsResponse.settled` or `AnswerSecretResponse.gone == true`.
  - Delivery fails closed on the `secret` request kind in the same way: a window that declared its handled requests without it is refused `Secrets` with `CodeFailedPrecondition` and gets `AnswerSecretResponse.gone == true` from `AnswerSecret`, and a window that drops the kind while `Secrets` is open has the stream ended without an error. The prompts stay open for the other windows that show them, and a frontend treats the end of the stream as the withdrawal of every prompt it showed from it.

### 3.4 Sessions, Slash Commands, `UiAction` Routing, and `@`-References

#### Session Management (`SessionService`)

- **Creation and listing**: `SessionService.Create` supports `request_id` idempotency, `client_env`, and `client_host`. `SessionService.List` supports cursor pagination (`Filter.cursor` / `ListResponse.next_cursor`), `Filter.picker = true` (populating `workspace` and `directory` from the conversation's first session and `last_reply` from the listed segment, while `preview`, `pinned`, and `turn_running` are filled on every listing), and store `revision`/`cookie` change detection.
- **History paging and expansion**: `SessionService.Page` reads `"active"`, `"display"`, or `"all"` views with backward pagination (`latest = true`, `before = next_cursor`), `include_lineage = true` across compaction chains, and `tool_preview_chars` truncation. When a returned `Message` sets `truncated = true`, fetch the complete body via `SessionService.Expand(ExpandRequest{id, profile, message, lineage})`.
- **Mutations and live updates**: `Rename`, `Mark` (pinned, archived, hidden, read/unread), `Branch` (`before` cutoff, `request_id`, `expected_revision`), `Delete` (`keep_pinned = true` fails with `session_pinned` rather than deleting pinned descendants), and `SessionService.Watch` for live session list updates.

#### Slash Commands and `UiAction` Routing

Frontends discover, autocomplete, and execute slash commands from the server registry rather than duplicating command tables (`proto/icebath/slash/v1/slash.proto` and `proto/icebath/plugins/agent/v1/agent.proto`).

**The one rule for who is offered a command** (`slash.Command.Refusal` in `internal/slash/surface.go`). The server decides from facts the caller gave and guesses nothing about what a client can do. The facts are the `surface` field of the request, the client kind and the `client_features` the caller's window declared in `ServerService.Declare`, and the folder. A command is offered when every one of these holds:

1. The folder is inside the project the command belongs to, when it belongs to one.
2. The surface is not one the command is turned off on. Two names of one client kind count as the same surface: `web` and `webapp`, `gui` and `desktop`, `cli` and `oneshot`.
3. The surface is one of icebath's own when the command is `local_only`. Icebath's own surfaces are the client surfaces `tui`, `web`, `webapp`, `desktop`, `gui`, `mobile` and `local`, the command line surfaces `cli` and `oneshot`, and an empty surface. Any other surface is a chat platform or another source and is never offered a `local_only` command. A command with a chat gate, such as `/verbose` (gated by `gateway.tool_progress_command`), is offered on any other surface only while that setting is on.
4. The client is of a kind the setting the command edits applies to. `Command.clients` lists those kinds and is empty for a command every kind gets. The kind is the one the window declared (`desktop`, `webapp`, `tui`, `mobile` or `cli`), and for a window that declared none it is the kind the surface stands for. This is the same client scope `Setting.clients` gives settings (Section 4.2), so `/mouse`, `/keys`, `/statusbar`, `/battery` and `/indicator` are offered to a terminal client and to no other, while `/style` and `/theme` are offered to every client, because styles are for every frontend (Section 4.5).
5. The window declared every client feature in `Command.needs`.

The same rule decides listing, completion, suggestion, `/help`, the startup tips (Section 4.5), the command menu a chat app is given, and whether a command runs. A command that is not offered is refused when it is sent anyway, with `outcome = "failed"` and a sentence that says which condition failed.

A request with an empty `surface` asks about no client in particular. It skips conditions 4 and 5 and returns the whole catalog for the folder, which is how a frontend author reads every command together with the `clients` and `needs` that say whom it is for.

1. **Discovery (`SlashService.List`)**: pass `ListRequest{profile, surface, folder}`. Each `Command` supplies `name`, `aliases`, `usage`, `help`, `group`, `argument_mode` (`"options"`, `"text"`, `"mixed"`, or empty), `busy` (`"run"`, `"idle"`, or `"stop"`), `local_only`, `ui_action`, `needs_session`, `clients`, and `needs`.
2. **Completion and ghost suggestions**:
   - `SlashService.Complete(CompleteRequest{profile, line, session, folder, surface, usage})` returns ranked `Offer{text, shown, about, group}` entries plus rune offset `from` where accepted replacement text begins.
   - `SlashService.Suggest(SuggestRequest{...})` returns inline ghost continuation `suffix` and `source` (`"command"`, `"argument"`, or `"history"`).
3. **Execution (`AgentService.Command` and `AgentService.Send`)**:
   - `AgentService.Command(CommandRequest{session_id, profile, line, known, surface, folder, notify, request_id})` runs a slash command and returns `CommandResponse{outcome, command, argument, output, queued, released, renewed, ui_action}` where `outcome` is `"ran"`, `"failed"`, `"blocked"`, or `"unknown"`.
   - **Sessionless execution**: when `session_id == ""` and `Command.needs_session == false`, `AgentService.Command` executes using `profile` and `folder` without requiring an open session.
   - **Read-only gating**: read-only commands skip exclusive write-ownership gating unless a `pre_command` hook rewrites the command into a mutating command, or `notify = true` asks for the output to be posted to the session, which writes to it. A read-only command reads a session that is not running as it is stored and never loads it, so the caller does not become its holder by reading it.
   - **Surface claim**: a command that changes the session claims it for the `surface` it was sent from, as a message does, once it is known to run. The claim comes after the `pre_command` hooks, which are told the command came from that `surface` (with no `surface`, from the one the session is on, and nothing is claimed), and as the command starts, so what it asks is asked there; a skill claims it as it sends what it loaded, and what it asks as it loads, such as whether a program it needs may be downloaded, is asked on that `surface` too. A command sent with no `surface`, and a read-only command, ask on the surface the session is on. A command that starts and then fails on its own, such as with a usage error, has claimed it. When the session store cannot record the claim, the request fails as a message's would, also for a quick command whose target makes the claim, and the command does not run; a skill, which has loaded by then, sends nothing; a `busy = "stop"` command has stopped the reply by then, since it claims the session only once the reply stopped. A quick command that runs a shell command claims the session as it starts; one that stands for another command claims nothing itself, and that command claims the session as it would have if it had been typed, with what its `pre_command` hooks ask asked on the `surface` the quick command was sent from; one that stands for text for the model sends that text as a message, which claims the session. A quick command is of the kind it was when the line was taken, also when the settings change while its `pre_command` hooks run. A line that names no command, typed or what a quick command stands for, claims the session as a message does when it is sent with `Send`, which posts the answer to the session, and claims nothing when it is sent with `Command`, which answers `outcome = "unknown"`. A read-only command, a command a `pre_command` hook blocks, handles or rewrites into no command, a command refused to the caller (not offered to its client, a form or command its sender has no permission for, or a `busy = "idle"` command sent while a reply runs), a skill turned off where it was sent, a `busy = "stop"` command whose caller gives up while the reply stops, and a quick command whose target is any of these leave the session on the surface it was on and with the window that holds it.
   - **Notices and idempotency**: set `notify = true` to also post `output` into the session stream as a notice, and set `request_id` to deduplicate retried commands.
   - **Hook observation**: when a frontend executes a purely client-local slash command without calling `AgentService.Command` or `Send`, it calls `AgentService.Observe(ObserveRequest{session_id, command, alias, args, profile})` so `pre_command` hooks still observe the invocation.
4. **Caller-scoped `UiAction`**:
   - `CommandResponse.ui_action` and `SendResponse.ui_action` carry `slashv1.UiAction{kind, target, argument}` to the calling client alone. It is never broadcast over `Watch` to other windows.
   - `Command.ui_action` in a listing is what the bare command asks for. A call asks for it when the command is sent with no argument, and a call with an argument asks for what that argument needs, which may be another action or none.
   - **The text is complete without the action.** `output` holds the full answer of the command. A client that does not act on an open kind shows `output` and loses only the richer view. A client that does act on it may show the view instead of the text.
   - Every `target` comes from a vocabulary the client reads from this server:

     | `UiActionKind` | `target` | `argument` |
     | --- | --- | --- |
     | `UI_ACTION_KIND_OPEN_VIEW` (1) | Name of the slash command that owns the view, as `SlashService.List` gives it, such as `settings`, `voice`, `sandbox` or `agents`. | What the command was given, such as the page of the view to open on, or `@profile` followed by it. |
     | `UI_ACTION_KIND_OPEN_AREA` (2) | Key of a settings section, as `ConfigService.List` gives it. | Empty. |
     | `UI_ACTION_KIND_OPEN_SETTING` (3) | Key of a setting, as `ConfigService.List` gives it. | Empty. |
     | `UI_ACTION_KIND_CLIENT_ACTION` (4) | Name of the slash command the client performs itself, as `SlashService.List` gives it. | The argument the command was sent with. |

   - **Views.** Every screen the built-in terminal app opens by a slash word is a command this server lists under the same word with an `OPEN_VIEW` action (or `OPEN_SETTING` for a display toggle, or `CLIENT_ACTION` for a screen only the client can show, such as `/palette`, `/redraw` or `/terminal-setup`), and the `output` of a view or a display toggle is the owning feature's own account of what the view shows: its status rows, its list, or its search result. `/search <words>` answers with the matching messages, `/storage` with the size of the session store, `/secrets` with the configured stores and never a value. A test pins the terminal app's screens to the listed commands, so the list cannot fall behind.
   - **Switching sessions.** `/resume` (also `/sessions`, `/switch`, `/session`) sent from a client lists the profile's newest sessions, and with an ID or a title answers with that session and `OPEN_VIEW` target `resume` whose `argument` is the session ID to open. `/branch` sent from a client copies the session and answers with the same action for the branch. `/save` sent from a client writes the export into the profile's exports folder and names the file.
   - **Client actions** are what only a client can do: they work on its clipboard, its message box, its editor, its windows or what it has drawn. A client action has no `output`. A command that does nothing but ask for its client action carries the client feature `action.<target>` in `needs`, so a client is offered the command only after it declared that feature. `/keys` and `/detail` also change settings, so they are offered without it, and a client that did not declare `action.keys` or `action.detail` is refused the forms that need the action with a sentence instead of receiving an action it would ignore, except `/keys export`, which then answers with the shortcuts the profile changed. The built-in client actions are `palette`, `redraw`, `suspend`, `terminal`, `terminal-setup`, `device`, `keys` (for `/keys edit`, `export`, `import` and `reload`), `detail` (for a detail level of one session, with the argument `<level> --session`, kept for the window that sent the command), `rewind`, `history`, `prompt`, `copy`, `paste`, `image`, `stash`, `delete`, `replay`, `replay-diff` and `quit`. The terminal app declares all of them. `redraw`, `suspend` and `terminal-setup` concern a terminal emulator and mean nothing to another kind of client, which simply does not declare them.

#### `@`-References (`ReferencesService`)

`icebath.references.v1.ReferencesService` supplies prompt reference metadata and completion (`Prefixes`, `Complete`) plus rich link-card previews (`PullRequest`, `Issue`).

### 3.5 Extension Cards and Live Extension Messages

Level 1 frontends render two display-only extension constructs inside the conversation view:

#### Transcript Extension Cards (`Message.display == "extension_card"`)

Extensions post visual cards into a private session without triggering a model turn (`internal/plugins/defaults/agents/agent/server/extended.go`):

- Stored as a `ROLE_USER` message with `display = "extension_card"`. `Message.text` carries an opaque reference line read by the model, while `Message.shown` contains a JSON object:

```json
{
  "extension": "ext-name",
  "title": "Card Title",
  "id": "card-1234",
  "text": "Plain-text fallback summary for all clients.",
  "directive": "optional-renderer-key",
  "attrs": {
    "status": "ok"
  }
}
```

- Every Level 1 frontend MUST detect `Message.display == "extension_card"`, parse `Message.shown`, render a card titled `title` (or `extension` when `title` is empty), and fall back to rendering `text` when `directive` is absent or unrecognized (falling back to `Message.text` if `shown` is malformed JSON).

#### Edit-in-Place Extension Messages (`<extension>.message`)

Extensions post and update live display-only notices on interactive sessions via `WatchResponse.extension_event` (`ExtensionEvent{extension, name, event, payload, at}`):

- Identified by `name == "<extension>.message"` (`event == "message"`).
- `payload` contains `id` (string), `text` (string), and `edited` (bool).
- Frontends key these messages by `(extension, id)`. When a message arrives with an existing `id` or `edited == true`, replace its displayed text in place instead of appending a duplicate row. Because extension events carry monotonic `WatchResponse.sequence` numbers, reconnecting clients receive both initial posts and subsequent edits in order.

---

## 4. Settings, Custom Domains, Dynamic Pickers, and Client Scope

Icebath exposes configuration metadata, value updates, dynamic option catalogs, appearance styles, and feature tips over `icebath.config.v1.ConfigService` and `icebath.app.v1.AppService`. Frontends render settings interfaces from server schemas rather than hardcoding key tables, option lists, or YAML parsing rules.

### 4.1 `ConfigService.List` Schema

`ConfigService.List` (`proto/icebath/config/v1/config.proto`) returns `ListResponse` containing top-level display groups (`groups`), hierarchical sections (`sections`), setting definitions with current values (`settings`), and the resolved `profile` name.

`ListRequest` accepts four fields:

- `profile`: target profile name, defaulting to the active profile when empty.
- `bare`: omits dynamic option probing when `true`.
- `entries`: expands declared fields for existing named entries inside structured `KIND_TABLE` settings into standalone `Setting` messages with `entry_of` set to the parent table key. Entries with their own dedicated `Section` remain under that section.
- `client`: filters returned settings and sections to a canonical client kind (Section 4.2).

Mutating RPCs (`Set`, `Put`, `Unset`, `Write`, `Seed`) require the `server.CanLower` capability guard. `ConfigService.Set` accepts YAML-encoded values for settings, table entries, section maps, and scalar `.env` variables. Rejected configuration writes attach a machine-readable `connect.ErrorDetail.Type`:

| Error Detail Type | Connect Code | Meaning |
| --- | --- | --- |
| `config_key_locked` | `PermissionDenied` | Setting is locked by managed config, declarative config, Remote Config, or a package manager. |
| `config_ignored` | `FailedPrecondition` | User config files are ignored for the current server run. |
| `config_masked` | `InvalidArgument` | Write attempted to save a masked secret placeholder back to disk. |
| `config_phantom` | `InvalidArgument` | Key conflicts with a dotted sibling key. |
| `config_unreadable` | `FailedPrecondition` | Target config file could not be read or parsed. |
| `config_profile_gone` | `NotFound` | Target profile folder does not exist. |

`ConfigService.Watch` (`WatchRequest{profile, keys}`) streams `WatchResponse{changes}` whenever any client or manual file edit modifies a watched key. The stream emits nothing on initial open. Each `ValueChange{key, found, json}` delivers unmasked JSON matching `ConfigService.Value(raw=true)`.

#### Setting Enums (`Kind`, `Source`, `Apply`)

| Enum | Values | Semantics |
| --- | --- | --- |
| `Kind` | `KIND_TEXT`, `KIND_NUMBER`, `KIND_TOGGLE`, `KIND_CHOICE`, `KIND_LIST`, `KIND_TABLE`, `KIND_DURATION` | Editor control type. `KIND_DURATION` measures time in `Setting.unit` (such as `ms`, `s`, or `min`). |
| `Source` | `SOURCE_DEFAULT`, `SOURCE_FILE`, `SOURCE_ENVIRONMENT`, `SOURCE_MANAGED` | Value provenance. `SOURCE_MANAGED` marks administrator-enforced configuration. |
| `Apply` | `APPLY_NEXT_MESSAGE`, `APPLY_NEW_SESSIONS`, `APPLY_RESTART` | Effect timing after a change. Clients surface restart or new-session notices from this field. |

#### Structured Schema Messages (`Path`, `Entry`)

`Setting.path` (`Path{kind, exists}`) specifies local filesystem constraints for path settings:

- `PathKind`: `PATH_KIND_FILE`, `PATH_KIND_FOLDER`, or `PATH_KIND_PROGRAM` (executable resolved through `PATH`).
- `exists`: `true` when the referenced file, folder, or executable must exist before acceptance.

`Setting.entry` (`Entry`) describes structured `KIND_TABLE` items, and the items or records of `KIND_LIST` settings that declare one (unset for free-form YAML maps):

- `noun`: singular lowercase noun for an item (for example `header`, `server`, or `model`).
- `name`: prompt label for the entry key.
- `fields`: `repeated Setting` schema for each entry. A single field with an empty `key` describes a scalar value mapped directly to the entry name (for example HTTP header values or shortcut key lists).
- `names`: optional `repeated Option` restricting allowed entry keys with display titles. Any key is permitted when `names` is empty.
- `ignore_case`: `true` when entry keys match case-insensitively (such as HTTP headers), or `false` to preserve key case.

#### Editor Behavioral Fields on `Setting`

Frontends MUST honor every behavioral flag declared on `Setting`:

- `locked`: non-empty explanation when the setting cannot be edited. Clients render the setting read-only and display the reason.
- `secret`: marks credentials and tokens. The server masks non-empty secret values in `value` and `shown` while keeping standalone `${VAR}` environment references intact. Clients MUST render masked inputs and MUST NEVER submit the masked placeholder back to `ConfigService.Set`.
- `bounds`, `least`, `most`, `counts`, `unit`, `starts`, `need`: `least` and `most` supply YAML numeric bounds (in `unit` for durations), `bounds` provides a pre-formatted label of the accepted values (such as `1 to 8`, `at least 1`, or `30s, 5m or 2h`), `counts` provides the plural unit noun, `starts` restricts allowed text prefixes, and `need` marks required table-entry fields.
- `consent`: non-empty confirmation text for `KIND_TOGGLE` settings. Clients MUST ask for explicit confirmation before enabling a toggle with a non-empty `consent` string.
- `ordered`: `true` on `KIND_LIST` settings where element order changes behavior. List editors SHOULD provide move-up, move-down, or drag reordering.
- `nullable`: `true` when blank input stores YAML `null` instead of `0`.
- `unlimited`: `true` when `0` or blank input on a `KIND_NUMBER` or `KIND_DURATION` setting disables the limit.
- Display and visibility helpers: `shown` and `default_shown` supply server-formatted strings. `default_shown` says the setting's default, the program's own text, as the server formats any value (On or Off, a count with its unit, a length of time, a choice's title), and `shown` says a value that is the default the same way; any other value `shown` says as `/settings` says it: `${VAR}` references as written, a table or list of records as a count, an address (a list item by item) without its user, password or fragment, each path segment of 32 or more characters masked as `***` (a DevTools target ID, and an image's content digest such as `sha256:` and 64 hex digits, excepted), the secret of an incoming webhook or heartbeat address of a service the server knows (such as Slack, Discord, Teams, Mattermost, Zapier, IFTTT or Home Assistant) masked, and with its query, in which the value of each parameter whose name names a credential (such as `token`, `key` or `sig`), a `?` in it included, is masked as `***` unless it is only `${VAR}` references, a pattern such as `^https://(www\.)?example\.com/.*$` whole (but for the value of a query parameter that names a credential, with any user and password, in one that holds a query parameter) unless it is an address all the same (it parses as one with a host and holds a fragment, a query parameter or a user, or begins with a `${VAR}` standing for the scheme and host and holds a fragment or a query parameter), the whole text of a setting whose `starts` are all schemes (such as `https://`) as one address, a path of a setting that holds paths whole, and any other text without the keys and passwords the server recognizes in it, while `value` keeps the written text a client edits; `empty` treats zero values as blank input, `invalid` flags a broken file or environment value falling back to default, `from` indicates a fallback key prefix or `computer`, `advanced` groups the setting under an Advanced section, `internal` hides machine-managed settings from standard lists, `slash` gives the equivalent slash command without `/`, `skill` identifies the declaring skill, and `variable` plus `env` report overriding or unresolved environment variables.

#### Section Layout Fields

`Section` organizes settings into navigable screens via `key`, `parent`, `title`, `description`, `global`, `group`, `area`, and `into`:

- `area = true` marks a standalone top-level settings menu area (`into == ""` and either `parent == ""` or explicit area status).
- `into` embeds a section's settings inside another area page instead of creating a separate menu entry.
- `parent` establishes visual subsection nesting under a parent section key.

### 4.2 Client-Scoped Settings and Remote Persistence

Settings and sections declare target client kinds and configuration scope so every frontend displays only relevant preferences and persists them in the right location.

#### Canonical Client Kinds and `Scope`

Canonical client kinds match `icebath.server.v1.Client.kind` (`config.ClientKinds()`):

- `desktop`
- `webapp`
- `tui`
- `mobile`
- `cli`

`Scope` applies to both `Section.scope` and `Setting.scope`:

| Scope | Meaning | Storage Location |
| --- | --- | --- |
| `SCOPE_PROFILE` | Server behavior for one profile. | Profile `config.yaml` or Remote Config. |
| `SCOPE_GLOBAL` | Server behavior shared across all profiles. | Shared global `config.yaml` on the server host. |
| `SCOPE_CLIENT` | Client presentation, input, or local integration preferences. | Local client storage for remote frontends. For local single-host clients writing through `ConfigService.Set`, the file of the section the setting sits in: shared global `config.yaml` for a global section (such as `theme`), otherwise profile `config.yaml` or Remote Config (such as `agent.thinking`). |

#### Resolution Rules and Non-Cascading `Parent -> Child` Rule

The server resolves effective client lists and scopes with four rules (`internal/config/config.go`, and `internal/config/server/server.go` for rule 4):

1. **Setting precedence**: `EffectiveClients(section, setting)` uses `setting.clients` when non-empty, otherwise `section.clients`. An empty list applies to every client.
2. **Non-cascading `Parent -> Child` rule**: `Section.clients` applies only to direct settings in that section and NEVER cascades from a `parent` section to child sections. For example, `app.window` sets `parent = "app"` while `app` restricts direct settings to `tui`. Because `app.window` leaves `Section.clients` empty, global settings such as `app.window.startup_wait`, `app.window.request_wait`, and `app.window.tips` stay visible to all clients with `SCOPE_GLOBAL`, while terminal-specific siblings such as `app.window.copy`, `app.window.title`, and `app.window.notify` explicitly declare `Setting.clients = ["tui"]` and `app.window.utf8` declares `["tui", "cli"]`.
3. **Effective scope**: `EffectiveScope(section, setting)` selects explicit `setting.scope`, then explicit `section.scope`, then `SCOPE_CLIENT` if effective `clients` is non-empty, then `SCOPE_GLOBAL` for global sections, and finally `SCOPE_PROFILE`.
4. **Entry field inheritance**: declared fields inside `KIND_TABLE` settings inherit the parent table's effective `clients`, `scope`, and `domain` unless overridden on the field itself. Fields nested inside a field inherit the same way at every depth.

#### `ListRequest.client` Filtering

Frontends SHOULD pass their canonical client kind in `ListRequest.client`:

- An empty `client` returns every shown setting and section.
- An unrecognized non-empty `client` fails with `CodeInvalidArgument`.
- A valid `client` filters out settings, expanded table entries, and `Entry.fields` at every depth whose effective `clients` list is non-empty and excludes `client`.
- A section stays when at least one setting it declares is for `client`, whether or not that setting is shown at the moment. Other sections are omitted, except the transitive `Section.into` targets of kept sections and the transitive `Section.parent` ancestors of kept sections that are neither marked as areas nor embedded with `into`, needed to anchor them in the navigation tree.
- A frontend that edits settings for more than one kind of client lists without a filter and keeps what applies by reading `Setting.clients` and `Section.clients`. The built-in terminal app does this for `tui` and `cli`, since its settings screen is also where a person edits what the command line honors.

#### Client-Local Persistence for Remote Frontends

A remote frontend (such as a browser app, mobile client, or desktop app connected to a remote server) may connect to shared servers or switch across multiple hosts. Settings with `SCOPE_CLIENT` control UI presentation, input handling, and local device behavior.

- Remote frontends SHOULD persist `SCOPE_CLIENT` preferences locally on the client device (for example browser `localStorage`, native platform preferences, or a local user config file) as local overrides over server defaults. Writing client-scoped preferences to a shared remote server via `ConfigService.Set` can overwrite another device's preferences.
- Local single-host clients running alongside the server may continue reading and writing `SCOPE_CLIENT` values through `ConfigService.Set` so local windows share appearance and input settings.
- All frontends MUST read and write `SCOPE_PROFILE` and `SCOPE_GLOBAL` settings through `ConfigService` or their owning domain RPC service.
- A setting is restricted to a client kind only when no other kind of client can honor it, such as a terminal escape sequence, a terminal graphics protocol, or a size counted in terminal columns. A setting any client can honor carries no `clients`, even when the terminal app is the only client in this repository. The active style (`theme.style`), the light style (`theme.light`), the color mode (`theme.mode`), the writing direction (`theme.direction`) and animations (`theme.motion`) are for every client.

### 4.3 Custom Settings and Domain Navigation

Complex subsystems validate credentials, manage multi-file state, or run live network checks when values change. Editing their underlying YAML keys directly through `ConfigService.Set` bypasses validation and side effects. Icebath marks those settings with `Setting.custom` and names the service that manages them in `Domain` metadata on `Section.domain` and `Setting.domain`.

#### `Domain` Message Contract

`Domain` (`proto/icebath/config/v1/config.proto`) contains six fields:

- `domain`: canonical domain identifier (for example `providers`, `mcp`, `speech.tts`, `agent.aliases`).
- `service`: fully qualified ConnectRPC service name (for example `icebath.provider.v1.ProviderService`).
- `rpcs`: RPC method names on `service` that manage this setting or section.
- `resource`: optional target resource identifier (such as an MCP server name, LSP server ID, secret store name, or vault source name).
- `label`: label for the domain management screen or navigation card, translated into the language of the request where a language pack holds it.
- `config_write`: computed by the server and never declared. On a setting it is `true` exactly when `Setting.custom` is `false`, which means `ConfigService.Set` is the way to edit the setting. On a section it is `true` when the section holds at least one setting that is not custom.

`Setting.custom` is what the feature that owns the setting declares, and nothing else changes it. A domain never turns a setting custom. The two fields answer different questions:

| `custom` | `domain` | Meaning |
| --- | --- | --- |
| `false` | absent | An ordinary setting. Edit it with `ConfigService.Set`. |
| `false` | present, `config_write = true` | An ordinary setting that sits in a managed area, such as the command of one MCP server or a field of a custom table. Edit it with `ConfigService.Set`, and link to the management screen of `domain`. |
| `true` | present, `config_write = false` | A managed setting. Change it only through `domain.service`. |

The server resolves the domain of a setting from the setting itself, then from the service that registered itself as the manager of that setting, then from the section. A setting and a section that name the same `domain` merge, with the fields of the setting winning and the missing ones taken from the section. The declared fields of a `KIND_TABLE` setting take the domain of the table.

The feature or plugin that serves a management screen is the one that names it. A plugin whose service manages a setting that the core declares, such as the image service choice or the web search service choice, registers that from its own `server/` facet. The core setting never names the plugin.

#### Frontend Rendering Contract

Generic settings pages MUST NOT write a setting with `custom == true` through `ConfigService.Set`:

1. Render a **domain navigation card** displaying `domain.label` (falling back to `Setting.title`), the server-formatted summary `Setting.shown`, and `Setting.description`.
2. Route clicks on the card to the frontend's dedicated management screen for `domain.domain` (passing `domain.resource` when non-empty), backed by `domain.service` and `domain.rpcs`.
3. If the frontend does not implement a dedicated UI for an optional domain, keep the card read-only and display `Setting.shown` plus `Setting.slash` guidance if present.
4. Render the ordinary editor for a setting with `custom == false`, with or without a `domain`. When it has one, the frontend MAY also link to the management screen.

#### Canonical Domain Catalog

| Domain ID | Backing Service | Domain RPCs | Resource |
| --- | --- | --- | --- |
| `agent.aliases` | `icebath.plugins.agent.v1.AgentService` | `Aliases`, `SaveAlias`, `RemoveAlias` (`ModelAlias` with write-only `api_key` and `has_api_key`) | none |
| `agent.personalities` | `icebath.plugins.agent.v1.AgentService` | `Personalities`, `SavePersonality`, `RemovePersonality` (`Personality`) | none |
| `agent.quick_commands` | `icebath.plugins.agent.v1.AgentService` | `QuickCommands`, `SaveQuickCommand`, `RemoveQuickCommand` (`QuickCommand`) | none |
| `approvals` | `icebath.approvals.v1.ApprovalsService` | `List`, `Allow`, `Disallow`, `Change`, `Suggest` | none |
| `browser` | `icebath.plugins.browser.v1.BrowserService` | `Status`, `Connect`, `Disconnect` | none |
| `egress` | `icebath.plugins.egress.v1.EgressService` | `Status`, `Turn`, `Start`, `Stop`, `Reload`, `Text` | none |
| `extensions` | `icebath.extensions.v1.ExtensionService` | `List`, `Watch`, `Turn` | none |
| `generate.images` | `icebath.plugins.generate.v1.GenerateService` | `List`, `Choose` | none |
| `generate.videos` | `icebath.plugins.generate.v1.GenerateService` | `List`, `Choose`, `Videos` | none |
| `hooks` | `icebath.plugins.hooks.v1.HooksService` | `List`, `Add`, `Edit`, `Remove`, `Allow`, `Revoke`, `Accept`, `Test`, `Check`, `AddWebhook`, `EditWebhook`, `RemoveWebhook`, `TestWebhook` | none |
| `lsp` | `icebath.plugins.lsp.v1.LspService` | `Status`, `Add`, `Remove`, `Turn`, `Install`, `Which`, `Stop`, `Trust` | `<server id>` on the section of one server |
| `mcp` | `icebath.plugins.mcp.v1.McpService` | `List`, `Get`, `Catalog`, `InstallConfig`, `GitInstall`, `Check`, `Save`, `Remove`, `Enable`, `Probe`, `Reload`, `SetFilter`, `SaveKey`, `SaveBearer`, `HasValue`, `SetValue`, `Login`, `Callback`, `CancelLogin`, `Logout` | `<server name>` on the sections of one server |
| `memory` | `icebath.memory.v1.MemoryService` | `State`, `Setup` | none |
| `model` | `icebath.provider.v1.ProviderService` | `List`, `Specs`, `Models`, `Guard`, `Allow`, `SetPrimary` | none |
| `models` | `icebath.provider.v1.ProviderService` | `Limits`, `SetLimit`, `RemoveLimit` | none |
| `profiles` | `icebath.profile.v1.ProfileService` | `List`, `Show`, `SetOpening` | none |
| `providers` | `icebath.provider.v1.ProviderService` | `List`, `Add`, `Rename`, `SetEnabled`, `Models`, `MoveRetired`, `SetDefaultModel`, `SetOffered`, `SetModels`, `UseAccount`, `SetAddress`, `SetOnExhausted`, `SetOutside`, `SignOut`, `SetTurns`, `MoveAccount`, `Connect`, `Renew`, `RemoveAccount`, `RenameAccount`, `Status`, `KeepKey`, `SetModelTimeouts`, `RemoveModelTimeouts` | none |
| `secrets` | `icebath.secrets.v1.SecretService`, `icebath.plugins.bitwarden.v1.BitwardenService`, `icebath.plugins.onepassword.v1.OnePasswordService` | `SecretService`: `Sources`, `Reorder`, `Switch`, `Reload`, `Preview`, `Bind`, `Unbind`. `BitwardenService`: `State`, `Projects`, `Setup`, `Validate`. `OnePasswordService`: `State`, `Accounts`, `Setup`. | `<store name>` on the settings of one store |
| `skills` | `icebath.plugins.skills.v1.SkillsService` | `List`, `Toggle`, `Trust` | none |
| `speech.live` | `icebath.speech.v1.SpeechService` | `Services`, `Choose` | none |
| `speech.stt` | `icebath.speech.v1.SpeechService` | `Voice`, `Services`, `Choose`, `AddProgram`, `ChangeProgram`, `RemoveProgram` | none |
| `speech.tts` | `icebath.speech.v1.SpeechService` | `Voice`, `Services`, `Choose`, `AddProgram`, `ChangeProgram`, `RemoveProgram` | none |
| `speech.wake` | `icebath.speech.v1.SpeechService` | `Voice`, `WakeStatus`, `SetWake` | none |
| `terminal` | `icebath.terminal.v1.BackendService` | `Backends`, `Prepare`, `Use` | none |
| `tools` | `icebath.tools.v1.ToolService` | `List`, `Turn` | none |
| `tools.places` | `icebath.tools.v1.ToolService` | `List`, `Arrange` | none |
| `vault` | `icebath.vault.v1.VaultService` | `List`, `MoveKey`, `SetSource`, `Unlock`, `Lock` | `<source name>` on the sections and settings of one source |
| `web` | `icebath.plugins.web.v1.WebService` | `List`, `Choose` | none |

The sections of one MCP server and of one language server hold ordinary settings beside managed ones, and the key proxy section holds only ordinary settings, so those sections and their ordinary settings report `config_write = true`. The address of a provider whose service has a fixed address of its own is an ordinary setting in the `providers` domain, and reports `config_write = true` as well. Every other row describes managed settings, which report `config_write = false`.

Write RPCs on `AgentService` (`SaveAlias`, `RemoveAlias`, `SaveQuickCommand`, `RemoveQuickCommand`, `SavePersonality`, `RemovePersonality`), `ProviderService` (every write except `Renew` and `Reset`, which refresh an account's sign-in and clear rate-limit state), and `SpeechService` (`AddProgram`, `ChangeProgram`, `RemoveProgram`, `Choose`, `SetWake`) enforce `server.CanLower`.

A domain RPC that can loosen what its setting protects needs what writing the setting through `ConfigService.Set` needs, so these enforce `server.CanLower` as well: `EgressService` `Turn` and `Stop`; `VaultService` `SetSource` and `MoveKey`; `SecretService` `Switch`, `Bind`, `Reorder`, and `Preview` (a preview fetches from a store whether or not it is on, runs a command store's command, and can apply what it fetched); `BitwardenService` `Setup`, `SaveToken`, and `Token`; `OnePasswordService` `Setup` and `Token`; `HooksService` `Add`, `Edit`, `Allow`, `Accept`, `Test`, `AddWebhook`, `EditWebhook`, `AllowFolder`, `SwitchFolder`, and `TestFolder` (`Test` and `TestFolder` run a hook or a folder whether or not it is approved); `LspService` `Add`, `Install`, `Turn`, and `Trust`; `McpService` `Save`, `Enable`, `InstallConfig`, `GitInstall`, `SaveBearer`, `SaveKey`, `SetValue`, `SetFilter`, `Probe` (it runs the command of the settings it names), and `Login`; `SkillsService` `Toggle` and `Trust`; `MemoryService` `Setup` (it saves the memory service and its keys, and can install the service's program); `GatewayService` `Turn` (it writes a chat app's enabled setting, and a chat app turned on lets remote senders reach the agent); `MigrateService` `Apply`, `Again` and `Undo` (an import adds tool servers, scheduled jobs, hooks and keys to a profile, and an undo puts back the settings an import replaced); `BackupService` `Restore` (it writes back every setting, allowlist and key an archive or snapshot holds); `BrowserService` `Connect` (it connects the agent to a browser already open, with every site its user is signed in to); `WebService` `Choose`; `GenerateService` `Choose` and `Videos`; `CodexAppService` `Install` and `SignIn`; `NemoRelayService` `Reinstall`; `RelayService` `AddClient` and `RenewClient` (a relay key lets another program use the profile's model accounts); `ConnectorService` `RequestLink` (a link code admits whichever chat account sends it to the shared bot); `CamofoxService` `Setup`; `MeetService` `SignIn`; `SpotifyService` `SignIn` and `Paste`; `LocalModelsService` `AddServer`, `Choose`, and `Use` (they add a model provider or make a local model the default, as `ProviderService` `Add` and `SetPrimary` do); `PeersService` `Save` (it saves another server's key and the address the key is sent to); `MonitoringService` `Token`, which a profile-scoped connection is refused outright; and `BackendService` `Use`. Some requests need `server.CanLower` only for one value of a field, so the handler holds them by the same rules (`server.Demand`, with the same `/confirm` wait for an unproven caller): `CodexAppService.Use`, `LangfuseService.Switch`, `NemoRelayService.Switch`, and `TeamsPipelineService.Switch` when they turn something on, `NemoRelayService.Keep` when it lets a plugin run again, `NemoRelayService.Save` unless it only checks the file, `DesignService.Pack` when it turns a pack on, `LoopsService.SetLoop` and `LoopsService.SetHeartbeat` when they name writable folders (a wakeup changes files in them without asking, the folders `LoopsService.SetWritable`, which requires `server.CanLower`, replaces), `McpService.ServeTools` with `accept_hooks` (it approves every hook, as `HooksService.Accept` does), `CronService.Run` with `context` and `CronService.Note` for a job with writable folders (both steer what a job that changes files without asking does, as saving its prompt through `CronService.Save` does), the repairs of `DoctorService.Run` that lift the emergency stop (as `PauseService.Unpause` does), make commands run on this computer when the configured command environment is gone (as `BackendService.Use` does), or restart an extension's code or install its update (as `ExtensionService.Restart` and `Update` do), and the `/connector link`, `/meet signin`, `/spotify signin`, `/peers add` and `/peers set`, `/teams-pipeline on`, `/design on`, and `/hallmark-install` commands run through their service's `Command`. The `/curator` subcommands that change a skill lock or can change a locked skill (`run`, `undo`, `revert`, `lock`, `unlock`, `adopt`, `archive`, `restore`, `prune`, `purge`, `rollback`) hold their caller to `server.CanLock` in the same way, as the `CuratorService` procedures doing the same require it. `RoomsService` `Approve` enforces `server.CanApprove`, as `AgentService` `Approve` does, and the MCP bridge's `permissions_respond` tool and `/rooms approve` and `/rooms deny` hold the caller to `server.CanApprove` in the same way, except for the profile's owner on the HTTP API (`/api/rooms/command`, with its key or an owner ticket), who answers there as it answers a run's approval through `/v1/runs/{run_id}/approval`. The other RPCs of those domains do not: they read, take something away (such as `Remove`, `Revoke`, `Unbind`, `Forget`, `Logout`, `CancelLogin`, and `Lock`), or act only on what is already on and approved (`EgressService` `Start` and `Reload`, `SecretService` `Reload`, `VaultService` `Unlock`, which needs the password manager's own master password, `HooksService` `TestWebhook`, which posts a fixed sample event, `HooksService` `Check`, which runs only the hooks already approved, and `McpService` `Reload` and `Callback`, which continues a sign-in that `Login` began).

### 4.4 Dynamic Pickers (`Setting.picker` and `ConfigService.Options`)

A setting whose values come from a list names a picker kind in `Setting.picks`, as `<kind>` or `<kind>:<param>`. `Setting.picker` (`Picker{kind, param, allow_custom, multi, searchable, locality}`) holds the same kind and parameter already separated, with how a client presents the list.

The feature or plugin that owns a picker kind supplies its choices from its own `server/` facet. `ConfigService` asks the owner and holds no list of kinds itself, so a plugin adds a kind without any change to the core. A kind that no feature owns is not an error: the setting is presented with the options it declares, and with a text box when it declares none.

#### Querying `ConfigService.Options`

`ConfigService.Options` is a read-only RPC (`OptionsRequest{profile, key, picks, query}`) returning `OptionsResponse{options, allow_custom, note, picks, multi, locality}`:

- Callers MUST provide `key`, `picks`, or both (omitting both returns `CodeInvalidArgument`). `key` resolves both top-level settings and table-entry fields (`<table>.<entry>.<field>`), and a `key` that names no setting returns `CodeNotFound` unless `picks` is given.
- `key` alone lists the choices for that setting. `picks` alone asks the owner of a kind with no setting in mind. Both together present the setting with another kind.
- The list holds, in order: the values the setting holds that nothing else lists, the options the setting declares (or its suggested names when it declares no options), and the choices of the owner of the kind. An owner's choice replaces a declared option of the same value in place, since the owner knows more about it, and a value is listed once. An owner whose kind depends on something only it can read, such as `effort` and `project`, supplies the whole list and the declared options are left out.
- Each `Option` contains `value`, `title`, `description`, `group`, `badge`, `current`, and `unavailable`. `unavailable = true` marks a choice that is listed but cannot be used yet, such as a provider that is turned off.
- `query` keeps the options that hold every word of the query, without regard to case, in `value`, `title`, `description`, `group`, or `badge`.
- `multi = true` when the setting is a `KIND_LIST`. `searchable = true` on `Setting.picker` signals that frontends should provide a search input.
- `note` conveys why a list could not be read in full (for example a missing microphone program, or a list only a client on the server's computer may read). The options that could be read are still returned.
- An owner that fails outright returns its own Connect error, or `CodeInternal` for any other failure. A request that was cancelled or ran past its deadline ends with `CodeCanceled` or `CodeDeadlineExceeded`.

Titles and descriptions of declared options are translated into the language of the request. Choices an owner lists are returned as the owner gives them, untranslated: mostly names of things, such as models and chats, and a few English titles such as `Default microphone`, `Most recent profile` and `All tools`.

#### Dynamic Picker Kind Catalog

These are the kinds the features and plugins in this repository own:

| Picker Kind | Optional `param` | `allow_custom` | `searchable` | `locality` | Owner | Choices |
| --- | --- | --- | --- | --- | --- | --- |
| `model` | provider kinds or IDs, comma-separated | `true` | `true` | `SERVER` | `ProviderService` | Kept and configured models of each matching provider. A setting inside a provider's own section lists that provider, a model setting beside a provider setting follows the provider chosen there, and a list outside any provider uses `<provider>:<model>` values. `badge` is `Default` or `Off`. |
| `provider` | none | `false` | `true` | `SERVER` | `ProviderService` | Configured providers with `badge` `Ready`, `Needs setup`, or `Off` (`unavailable = true` when off). |
| `account` | none | `false` | `true` | `SERVER` | `ProviderService` | After the ways of choosing among accounts that the setting declares, each account of the provider the setting belongs to, with its state in `description`. `Rotation` is `unavailable` while no account is enabled for it. |
| `effort` | none | `false` | `false` | `SERVER` | `ProviderService` | The reasoning efforts of the model the setting governs: the model the settings beside it name, or the one new sessions start on. The declared options are left out, since they list every effort. A model that cannot reason lists nothing and says so in `note`. The terminal app shows this same list. |
| `chat` | `<app>` (for example `telegram`) | `true` | `true` | `SERVER` | `GatewayService` | Chats the named app can reach, by their address inside that app. Without `param`, the chats of every connected app by full target. `badge` is `Home` on a home chat. |
| `deliver` | none | `true` | `true` | `SERVER` | `RunnerService` | `origin`, `local` and `all`, then each registered delivery target, then each chat a connected chat app reaches as `<app>:<chat>`. A target that needs the rest of its address ends in `:` for the person to complete. An address that cannot be delivered to at the moment is `unavailable` and says why. The terminal app shows this same list. |
| `image-model` | `<service>` | `true` | `true` | `SERVER` | `GenerateService` | Image models of the named service, or of every image service without `param`. `badge` is `Default`. |
| `video-model` | `<service>` | `true` | `true` | `SERVER` | `GenerateService` | Video models of the named service, or of every video service without `param`. `badge` is `Default`. |
| `speech.microphone` | none | `true` | `true` | `CLIENT_PREFERRED` | `SpeechService` | The default microphone, then the audio inputs of the server's computer. |
| `browser place` | none | `false` | `false` | `SERVER` | `BrowserService` | Local and cloud browsers with their state in `badge` and `unavailable` when not ready. |
| `browser program` | none | `true` | `true` | `CLIENT_PREFERRED` | `BrowserService` | Browsers installed on the server's computer. |
| `browser profile` | none | `false` | `true` | `CLIENT_PREFERRED` | `BrowserService` | The most recent profile, then the profiles of the person's own browser on the server's computer. |
| `onepassword-account` | none | `true` | `true` | `CLIENT_PREFERRED` | `OnePasswordService` | Accounts the 1Password `op` program on the server's computer knows. |
| `tool-pattern` | none | `true` | `true` | `SERVER` | `HooksService` | `*`, then every registered tool by group and name. |
| `language` | none | `false` | `true` | `SERVER` | `LanguageService` | Languages of the profile under the name their speakers use, with the English name in `description`. |
| `style` | none | `false` | `true` | `SERVER` | `AppService` | Built-in styles, the profile's own, and the ones enabled extensions bundle. |
| `pet` | none | `false` | `true` | `SERVER` | `PetService` | Installed pets. |
| `project` | none | `false` | `true` | `SERVER` | `ProjectService` | Projects that are not archived, with the main folder in `description`. |
| `picture` | none | `true` | `false` | `CLIENT_PREFERRED` | `AppService` | The backdrop that comes with icebath. Any other value is the path of an image file on the computer of the client that draws it. |
| `shell` | none | `true` | `true` | `CLIENT_PREFERRED` | `LineService` | Interactive shells listed in `/etc/shells` on the server's computer. A terminal window runs its shell on the client's computer, so a client elsewhere lists its own. |

Two kinds have no owner because the options the setting declares are already the whole answer:

- `method`: the subagent execution methods. The terminal app lists the same declared options.
- `proxy`: sits on the switch that turns the key proxy on, and has no choices. In the terminal app it opens the key proxy screen. Other frontends toggle the switch with `ConfigService.Set` and reach the same management through the `egress` domain on that section (`icebath.plugins.egress.v1.EgressService`).

A setting that names a kind nobody owns is answered from its declared options: `allow_custom` is `true` only when it declares none and is not a switch, `searchable` is `true`, and `locality` is `SERVER`.

The time zone setting names no kind. It declares the IANA zone names as suggestions, which `ConfigService.Options` returns for its key with `allow_custom = true`.

#### Picker Locality Semantics (`SERVER` vs `CLIENT_PREFERRED`)

- `PICKER_LOCALITY_SERVER`: options reflect server-side state and credentials. Clients ALWAYS populate the picker from `ConfigService.Options`.
- `PICKER_LOCALITY_CLIENT_PREFERRED`: options describe the hardware and programs of the server's computer (`speech.microphone`, `browser program`, `browser profile`, `onepassword-account`, `shell`, `picture`). A frontend on that computer uses `ConfigService.Options`. A frontend on another computer SHOULD list its own devices when the choice is about the client's side (such as a client microphone fed to `SpeechService.FeedWake`), and otherwise uses `ConfigService.Options` and a typed value.

An owner applies the same guards to `ConfigService.Options` as to its own RPCs. Installed browsers and browser profiles are listed only for a client on the server's computer. Any other client receives the reason in `note` and no installed browser or browser profile, so its `browser profile` list holds only the most recent profile choice. 1Password accounts, the ones the `op` program on the server's computer knows, are listed for every client.

#### `${ENV_VAR}` and Custom Value Preservation

Before filtering by `query`, `ConfigService.Options` reads the value the setting holds as written, for settings that are not secret (and, when `Setting.invalid` is `true` on a setting that is not a table entry field, the invalid value held by the source that decides it: the config file, an environment variable, or an administrator pin):

- Every listed option matching a held value gets `current = true`. A setting that holds an empty text marks the option whose `value` is empty.
- Any held text or list entry that no option names is listed first under `group = "Current"` with `current = true`.
- Environment variable references matching `${NAME}` (`config.Referencing`) include `badge = "Env"` and `description = "Environment variable reference"`.
- Other held values include `badge = "Current"` and `description = "Current configured value"`.
- The value of a `secret` setting is never listed, never marked, and never handed to the owner of the kind.

Frontends MUST preserve `${ENV_VAR}` references and custom values verbatim when displaying pickers and saving edits, even when `allow_custom` is `false` for new selections.

### 4.5 Appearance and Feature Tips (`AppService`)

`icebath.app.v1.AppService` (`proto/icebath/app/v1/app.proto`) serves self-describing visual palettes and the feature tips each caller can act on.

#### Styles, Palettes, `plain`, and `Paint`

`AppService.Styles(StylesRequest{profile})` returns `StylesResponse{styles, active, parts, light}`:

- **Catalog order**: built-in styles first in sorted name order (`blackwall`, `contrast`, `cyberpunk`, `dracula`, `light`, `plain`, `taro`, with `blackwall` as default), followed by profile style files in `<profile>/styles/*.yaml` sorted by name, followed by enabled extension styles sorted by name. A profile style with the same name hides an extension style.
- **`active` and `light`**: `active` names the style the `theme.style` setting holds, which a client wears on a dark background and whenever the color mode is not light. `light` names the style the `theme.light` setting holds, which a client wears when `theme.mode` is `light` or follows a light system theme. `Style.active` marks the `active` style. Both names are stored on the server and shared by every client of the profile.
- **Resolved `Style` fields**: `name`, `source` (`STYLE_SOURCE_BUILTIN`, `STYLE_SOURCE_PROFILE`, `STYLE_SOURCE_EXTENSION`), `about` (localized for built-in styles, and as the style file writes it otherwise), `extension` (extension styles only), `active`, `file` (profile styles only), `base` (inherited built-in name for custom or extension styles), `plain`, `colors` (`map<string, string>` of lowercase `#rrggbb` 24-bit colors), and `ring` (ordered `#rrggbb` accent ring stops).
- **`plain` ANSI-16 semantics**: the built-in `plain` style (and custom styles inheriting `base: plain`) sets `plain = true` and returns empty `colors` and `ring` maps unless a custom style file explicitly overrides individual keys. Terminal clients render `plain` using standard ANSI-16 terminal colors and ASCII borders. Non-terminal clients (Web, Desktop, Mobile) render `plain` using platform system light or dark defaults (respecting `theme.mode`) overlaid with any explicit `#rrggbb` overrides present in `colors`.
- **`StylesResponse.parts` for `Paint`**: returns the ordered list of 12 valid color keys accepted by `AppService.Paint`: `bg`, `surface`, `text`, `text_dim`, `steel`, `steel_bright`, `ghost`, `accent`, `ice`, `pulse`, `alive`, `alarm`. Frontends MUST populate theme color editors from `StylesResponse.parts`.
- **Activating and editing styles (`WearRequest` and `AppService.Paint`)**: activating a style through `AppService` (`WearRequest{profile, name}`) sets `theme.style`, matches names case-insensitively and returns `CodeNotFound` with available names when unknown. A client sets the light style by writing `theme.light` through `ConfigService.Set`. `PaintRequest{profile, style, part, color}` changes the named style, or the `active` one when `style` is empty, so a client that is wearing the light style passes its name. `AppService.Paint` validates `part` against `parts` and `color` against `^#[0-9a-fA-F]{6}$`. Painting a `STYLE_SOURCE_PROFILE` style updates its YAML file in place while preserving comments and key order. Painting a built-in or extension style creates or updates `<profile>/styles/<name>-custom.yaml`, activates the forked style (updating matching `theme.style` and `theme.light` settings), and returns `PaintResponse{style, file, forked: true}`.

```protobuf
service AppService {
  rpc Styles(StylesRequest) returns (StylesResponse);
  rpc Wear(WearRequest) returns (WearResponse);
  rpc Paint(PaintRequest) returns (PaintResponse);
  rpc Skins(SkinsRequest) returns (SkinsResponse);
  rpc WatchSkins(WatchSkinsRequest) returns (stream SkinsResponse);
  rpc Tips(TipsRequest) returns (TipsResponse);
}
```

- **`AppService.Skins` and `AppService.WatchSkins`**: stream raw profile YAML skin bytes and a 16-hex-character SHA-256 `etag` (skipping the opening message when `WatchSkinsRequest.etag` matches). Terminal clients use raw skin files for glyphs, borders, banner art and the 16 colors of a terminal pane, none of which another kind of client draws. Every color a non-terminal frontend needs is in `AppService.Styles`, already resolved against the base style, so such a frontend never reads a skin file.

#### Feature Tips (`AppService.Tips`)

`AppService.Tips(TipsRequest{surface})` returns localized `tips` and empty-input `placeholders` in catalog order using the `Icebath-Language` header.

No tip is tagged with the clients it is for. A tip is returned to a caller that could act on it, by the rule that decides the caller's slash commands (Section 3.4):

- A tip that names slash commands is returned when the caller is offered every one of them. The commands are read from the tip's own text, so a tip cannot name a command the rule did not check.
- A tip about the message box is returned when the caller's window declared the client feature it is about in `ServerService.Declare`: `composer.shell` for running a line that starts with `!` as a shell command, `composer.mentions` for completing a file or folder after `@`, and `composer.images` for pasting an image.
- A tip about something a command does only on icebath's own surfaces is not returned to a chat platform.

A terminal client is therefore the only one told about `/mouse`, `/keys` and `/statusbar`, every client is told about `/style`, a client is told about `/palette`, `/redraw` or `/suspend` only when it declared that it performs them, and a chat app is told about no `local_only` command. An empty `surface` asks about no client in particular and returns every tip.

| `surface` | Tips Returned |
| --- | --- |
| `""` (empty) | Every tip in the catalog. `TipsRequest` has no other field. |
| `tui` | The tips whose commands a terminal client is offered, which include `/mouse`, `/keys` and `/statusbar`. The `!`, `@` and image paste tips and the `/palette`, `/redraw` and `/suspend` tips come only when the window declared their `composer.*` or `action.*` feature. The client kind is the one the window declared, and else the one the surface names. |
| `web`, `webapp`, `gui`, `desktop`, `mobile` | The tips whose commands that kind of client is offered, which leave out `/mouse`, `/keys` and `/statusbar` because their settings are for terminal clients only. The message box and client action tips come only for the features the window declared. |
| `cli`, `oneshot` | The tips whose commands the command line (client kind `cli`) is offered, with the same rule for declared features. |
| A chat platform or any other surface that is not icebath's own (such as `telegram`, `discord`, `slack`, `chat`) | No tip naming a `local_only` command, a command turned off on that surface, a command whose chat app setting is off, or a command whose setting is for certain client kinds only, and no tip about something a command does only on icebath's own surfaces. Message box tips come only for features the window declared. |

---

## 5. Self-Describing Tools, Setup Onboarding, and Extensions

### 5.1 Tool Display (`ToolDisplay` and `ToolLabel`)

Frontends MUST NOT parse raw model-facing tool identifiers (such as `mcp__github__create_issue` or `tool_call` bridge payloads) to derive titles, icons, groups, or renderers. `ToolService.List` populates `toolsv1.Tool.display` (`ToolDisplay`) and hydrated session messages populate `sessionsv1.ToolCall.labels` (`repeated ToolLabel`). Bridged `tool_call` invocations automatically expand into a `ToolLabel` for each nested tool call.

`Tool.display` and the typed fields on `ToolLabel` are the only display metadata: `Tool` carries no string icon, subject, or view field beside them. `ToolLabel.origin` says where a call runs.

#### `ToolDisplay` and `ToolLabel` Fields

- `ToolDisplay` (`proto/icebath/tools/v1/tools.proto`): `icon` (`ToolIcon`), `emoji` (Unicode glyph fallback), `badge` (ASCII fallback token), `view_kind` (`ToolViewKind`), `view_hint` (optional specialized renderer key), `subject_arg` (primary target argument name such as `path`), `line_arg` (starting line argument name such as `offset`), `latest_only` (`bool`), and `carries_tasks` (`bool`).
- `ToolLabel` (`proto/icebath/sessions/v1/sessions.proto`): `origin` (`ToolOrigin`), `app` (localized tool, MCP server, or extension title), `action` (specific action or empty when `app` is complete), `text` (pre-rendered `<app> · <action>` or `<app>`), `name` (model-facing tool name), `preview` (sanitized primary argument preview clipped to 120 characters, with `...` appended when clipped), `group` (logical group title), plus `icon`, `emoji`, `badge`, `view_kind`, `view_hint`, `carries_tasks`, and `latest_only`.
- `ToolOrigin` enum:
  - `TOOL_ORIGIN_UNSPECIFIED` (0): unknown or unnamed tool call.
  - `TOOL_ORIGIN_BUILTIN` (1): built-in icebath tool.
  - `TOOL_ORIGIN_MCP` (2): tool served by an MCP server.
  - `TOOL_ORIGIN_EXTENSION` (3): tool registered by an extension.

#### `ToolIcon` Catalog (14 Icons with ASCII Badges)

Every `ToolDisplay` and `ToolLabel` includes `icon`, `emoji`, and `badge` computed by the server (`internal/tools/display.go`). `badge` is the ASCII word in the table. `emoji` is one Unicode pictograph for the same icon, set by `IconSign` in that file.

| `ToolIcon` Enum | Value | ASCII Badge (`badge`) |
| --- | --- | --- |
| `TOOL_ICON_UNSPECIFIED` | 0 | `tool` |
| `TOOL_ICON_READ` | 1 | `read` |
| `TOOL_ICON_WRITE` | 2 | `write` |
| `TOOL_ICON_EDIT` | 3 | `edit` |
| `TOOL_ICON_FIND` | 4 | `find` |
| `TOOL_ICON_SEARCH` | 5 | `search` |
| `TOOL_ICON_SHELL` | 6 | `shell` |
| `TOOL_ICON_OUTPUT` | 7 | `output` |
| `TOOL_ICON_KILL` | 8 | `kill` |
| `TOOL_ICON_FETCH` | 9 | `fetch` |
| `TOOL_ICON_AGENT` | 10 | `agent` |
| `TOOL_ICON_RECORD` | 11 | `record` |
| `TOOL_ICON_PLAN` | 12 | `plan` |
| `TOOL_ICON_SERVER` | 13 | `server` |
| `TOOL_ICON_ASK` | 14 | `ask` |

Frontends with custom vector icons map `ToolIcon` enum values directly. Plain or constrained frontends render `emoji` or `[badge]` without maintaining a local tool-to-icon table.

#### `ToolViewKind` Optional Renderer Families and Plain-Text Fallback

`ToolViewKind` defines 11 optional structured renderer categories (`proto/icebath/tools/v1/tools.proto`):

| `ToolViewKind` Enum | Value | Renderer Family |
| --- | --- | --- |
| `TOOL_VIEW_KIND_DIFF` | 1 | File diffs and structured patch hunks. |
| `TOOL_VIEW_KIND_TERMINAL` | 2 | Shell command invocations and terminal output blocks. |
| `TOOL_VIEW_KIND_CONTENT_BLOCKS` | 3 | Structured multi-block tool or MCP payloads. |
| `TOOL_VIEW_KIND_MEDIA_IMAGE` | 4 | Image generation or visual inspection results. |
| `TOOL_VIEW_KIND_MEDIA_VIDEO` | 5 | Generated video players and job metadata. |
| `TOOL_VIEW_KIND_TASK_LIST` | 6 | Session checklist and todo snapshots. |
| `TOOL_VIEW_KIND_SEARCH_RESULTS` | 7 | Web search or tool search result lists. |
| `TOOL_VIEW_KIND_CONNECTIONS` | 8 | External connection and MCP server management output. |
| `TOOL_VIEW_KIND_DELEGATION` | 9 | Delegated subagent spawn cards and status summaries. |
| `TOOL_VIEW_KIND_CLARIFY` | 10 | Clarifying question prompts and submitted answers. |
| `TOOL_VIEW_KIND_FILE_READ` | 11 | Line-numbered file content previews. |

All 11 structured renderers are optional. Frontends resolve a renderer by checking `view_hint` (if recognized), then `view_kind`. `view_hint` names one result format: every tool that carries the same hint returns results one renderer can parse. `view_kind` names a presentation family only: tools of one kind do not share a result format, so a renderer chosen by kind draws the same `shown` text and arguments as the fallback, in the style of that family. When no specialized renderer matches or `view_kind` is `TOOL_VIEW_KIND_UNSPECIFIED`, frontends MUST fall back to plain-text rendering:

- **Call header and arguments**: display `ToolLabel.text` and `ToolLabel.preview`, using `ToolCall.shown` (when non-empty) or `ToolCall.arguments` for expandable input details.
- **Tool result body**: display the paired `ROLE_TOOL` `Message.shown` when non-empty, otherwise `Message.text`. When `Message.truncated` is `true`, offer an expand action calling `SessionService.Expand`.

#### `carries_tasks` and `latest_only` Behavior

- **`carries_tasks = true`**: marks tools that update the session task list. When `view_kind` is unspecified on a task-carrying tool, the server automatically assigns `TOOL_VIEW_KIND_TASK_LIST`, and on every task-carrying tool it forces `latest_only = true`. Frontends can mirror these updates in a task panel alongside `WatchResponse.todos` and `AgentService.Todos`.
- **`latest_only = true`**: instructs frontends to render only the newest call result for that tool within a turn or contiguous call group, collapsing superseded intermediate snapshots.

### 5.2 Tool Groups (`GroupManagement`, `GroupLink`, `SectionRef`)

`ToolService.List` returns `repeated Group` (`proto/icebath/tools/v1/tools.proto`) describing logical tool groupings, enablement summaries, and where each group is managed. A group carries `title`, `state`, `note`, `blocked`, `total`, `on`, `management`, `managed_state`, `managed_note`, `link`, and `section_refs`. Every tool names its group in `Tool.group`, and every group describes itself: the server holds no table of tool or group names, and a frontend needs none.

#### Inline vs External Management (`GroupManagement`)

- **`GROUP_MANAGEMENT_INLINE` (1)**: tools in the group are toggled directly inside the Tools view through `ToolService.Turn` (guarded by `server.CanLower`). Frontends display `state` (such as `On`, `Off`, or `3 of 4 on`), `on` / `total` counts, `note`, and `blocked` (`Blocked{tool, why}`). `managed_state` and `managed_note` are empty. An inline group can still carry a `link` to the page that holds the options of the feature behind it.
- **`GROUP_MANAGEMENT_EXTERNAL` (2)**: tools in the group are managed where `link` leads, and `ToolService.Turn` skips them and answers with `managed_note`. Frontends MUST NOT render inline toggle switches for external groups. Instead, frontends display the server-owned `managed_state` (a short status label, empty when the group declares none) and `managed_note` (a sentence in the request language, which is `Tools from <Title> are managed outside the Tools screen.` when the group declares none), paired with an action driven by `Group.link`.

#### Navigation Links (`GroupLink`)

`GroupLink` carries five fields: `config_section`, `resource_id`, `label`, `guidance`, and `slash_command`.

- `config_section`: key of the settings section whose page manages the group. It is the same key `ConfigService.List` returns the section under, with the `Domain` metadata of section 4.3 that names the service behind the page.
- `resource_id`: the one resource on that page the group stands for, such as an MCP server name, or empty for the whole page.
- `label`: short label for the link in the request language. A link that declares none takes the title of the section it leads to.
- `guidance`: a sentence in the request language that tells where the group is managed.
- `slash_command`: a slash command, without the leading slash, that opens the page from chat, or empty.

Frontends resolve a `GroupLink` in two steps:

1. If the frontend has a page for `config_section` (a dedicated management view for the section's domain, or its generic settings page), open it, on `resource_id` when non-empty.
2. Otherwise show `guidance` and offer `slash_command` when non-empty.

A frontend keeps no list of link destinations of its own: the section key is the destination, and the settings contract already tells it how to show every section.

#### `SectionRef`

`Group.section_refs` (`repeated SectionRef{key, title}`) lists the settings sections that hold options for the group, each with its title in the request language (the key itself when the profile has no such section). Frontends show the settings of the first section inline with the group's tools and link the others, without waiting for `ConfigService.List`.

### 5.3 First-Run Onboarding (`SetupService`)

`icebath.setup.v1.SetupService` (`proto/icebath/setup/v1/setup.proto`) coordinates first-run setup across local and remote frontends while keeping locality detection, step filtering, and progress state authoritative on the server.

#### Server-Authoritative `Caller{Here}` Locality and `StepScope`

Clients NEVER declare whether they run on the server host (field 11 `here` on `Step` is reserved). For every RPC, the server derives `setup.Caller{Here: server.Here(ctx), Window: server.WindowID(ctx)}` from the connection transport and grant (`Here` is `true` only for in-process callers or local ticketed connections with `PurposeInteractive` and `ScopeHost`). The server returns its computed `here` flag on `PlanResponse.here`, `StateResponse.here`, and `BlankResponse.here`.

Each `Step` declares a `StepScope`:

- `STEP_SCOPE_PROFILE` (1): step stored per profile, available to both local and remote callers.
- `STEP_SCOPE_HOST` (2): step applying only on the machine running the server (for example macOS Full Disk Access `disk-access`). The server omits `STEP_SCOPE_HOST` steps from `Plan`, `Start`, `Mark`, `Skip`, and `State` for remote callers (`here == false`), and rejects direct `Mark` or `Prove` calls on a host-only step from a remote caller with `CodePermissionDenied` (`setup.ErrHostOnly`).

#### Server-Computed `StepState` and `PlanResponse` Summaries

Frontends MUST render onboarding directly from server-computed state without reimplementing path filtering or readiness rules:

- **`StepState` on every `Step`**:
  - `STEP_STATE_HIDDEN` (1): step is absent or excluded from the active onboarding path.
  - `STEP_STATE_DONE` (2): `found.done` is `true` and `found.lacks` is `false`, and the step was neither skipped nor visited.
  - `STEP_STATE_GONE` (3): configuration screen was visited (`MARK_ACTION_GONE`), `found.lacks` is `false`, the step is configured (`found.done`) or not required, and it was not skipped.
  - `STEP_STATE_SKIPPED` (4): step was explicitly skipped (`MARK_ACTION_SKIP`).
  - `STEP_STATE_DUE` (5): step requires configuration or user review.
- **`Step.proved`**: `true` when live verification via `SetupService.Prove` succeeded since configuration.
- **Go frontends (`pkg/firstrun`)**: `firstrun.Read(response)` turns a `PlanResponse` into the `firstrun.Plan` and `firstrun.Progress` the server worked out, with every `StepState` taken as sent, and `firstrun.Answer(plan, progress)` is the conversion the server uses to build one. `firstrun.Make` is the planning rule itself and belongs to the server: a frontend calls `Read`, and never `Make`, on what `SetupService` returns.
- **`PlanResponse` summary fields**: `way` (`quick`, `full`, `blank`, or `import`), `current` (next step ID to display, or empty), `due` (`true` when onboarding should open), `ready` (`true` when `needs` is empty so the agent can reply), `finished` (`true` when setup was marked finished and no required step is missing, no shown step is still `STEP_STATE_DUE`, and no provable done or visited step is unproved), `needs` (required step IDs still unconfigured), `resumed` (`true` when `Start` returned an existing open run), `said` (human-readable change summary), `here`, `revision` (deterministic 16-hex-character SHA-256 digest of progress and ordered plan rows), and `backup_path` (server backup path, populated only when `here == true`).

#### Typed `MarkAction` (`SetupService.Mark`)

Field 2 `mark` on `MarkRequest` is reserved. Clients send a typed `MarkAction` enum alongside `about`:

| `MarkAction` | Value | `about` Argument | Effect |
| --- | --- | --- | --- |
| `MARK_ACTION_VIEW` | 1 | Step ID | Records the focused step and starts the run. |
| `MARK_ACTION_SKIP` | 2 | Step ID | Marks the step skipped and clears its visited status. |
| `MARK_ACTION_UNSKIP` | 3 | Step ID | Clears the step's skipped status, so it takes its worked-out state again (`STEP_STATE_DUE` while it still needs configuration), and clears `finished`. |
| `MARK_ACTION_GONE` | 4 | Step ID | Marks the step's configuration screen visited and clears `skipped`. |
| `MARK_ACTION_WAY` | 5 | `quick`, `full`, `blank`, or `import` | Switches the active onboarding mode (clearing `finished` if the mode changed). |
| `MARK_ACTION_FINISH` | 6 | empty | Marks setup complete so it does not auto-open (also marks host install used when `here == true`). |
| `MARK_ACTION_AGAIN` | 7 | empty | Clears `skipped`, `gone`, `at`, and `finished` while preserving `proved` results. |
| `MARK_ACTION_OFFERED` | 8 | empty | Records that the personalization offer was shown. |

#### Guarded Destructive and Blank-Slate RPCs (`Reset`, `PreviewBlank`, `ApplyBlank`)

`SetupService` splits read-only preview from settings mutations guarded by `server.CanLower`:

- `PreviewBlank(PreviewBlankRequest) returns (BlankResponse)`: read-only preview returning `blanks` (`Blanked{id, key, title, said, already}`) and `here` without touching settings.
- `ApplyBlank(ApplyBlankRequest) returns (BlankResponse)`: guarded by `server.CanLower`. Backs up profile `config.yaml` (when the file exists and a pending blank changes a setting), applies every pending blank-slate setting, marks step `blank` as visited, and returns `BlankResponse{blanks, said, here, backup_path}`. When any change fails, the call fails with an error naming what could not be changed, and step `blank` stays unvisited.
- `Reset(ResetRequest) returns (PlanResponse)`: guarded by `server.CanLower`. Rejects profiles managed by Remote Config. For file-backed profiles, backs up `config.yaml`, rewrites defaults, restarts setup progress (`MARK_ACTION_AGAIN`), and returns the refreshed `PlanResponse` with `said` and `backup_path`.

When `caller.Here` is `false`, `Reset` and `ApplyBlank` keep `backup_path` empty and return a generic server-backup sentence instead of disclosing local server filesystem paths.

#### Launch State (`StateResponse`) and `Watch` Revision Sync

`SetupService.State` provides a cached, low-latency launch check (cache keys partition by profile, `here`, and remote caller language, and invalidate on progress or config writes).

`StateResponse` distinguishes two locality fields:

- `here`: `true` whenever the caller runs interactively on the server host with host scope (TUI, CLI, or desktop app on the server machine).
- `desktop_local`: `true` only when the calling window proved it is the local desktop application running on the server machine.

`SetupService.Watch(WatchRequest{profile})` streams an immediate `StateResponse` snapshot and pushes a new `StateResponse` whenever state changes (including `desktop_local` updates for that window) or a setup run ends in any window (setting `ended` to `finished`, `skipped`, or `replaced`).

Frontends synchronize multi-window onboarding using `revision`:

1. Keep `SetupService.Watch` open while onboarding is active or pending.
2. Compare each incoming `StateResponse.revision` against the last fetched `PlanResponse.revision`. When the revision changes, call `SetupService.Plan` to refresh steps and summary fields.
3. When `StateResponse.ended` is non-empty, dismiss or settle any open onboarding flow in other windows.
4. On initial app launch, call `SetupService.Start` with `fresh_launch = true`. The server resets an abandoned open run unless another window currently keeps an active `Watch` stream on that profile, avoiding conflicts across concurrent windows. Calling `SetupService.Skip` skips all remaining `DUE` steps, finishes the run, notifies all watchers with `ended = "skipped"`, and returns `SkipResponse{skipped, plan}`.

### 5.4 Extensions: Required vs Optional Contract

Icebath separates extension features into a required baseline for standard clients and optional capabilities for frontends that host terminal widgets, subscribe to profile broadcasts, invoke extension methods, or parse raw terminal skins.

#### Required Extension Contract

Every Level 1 and Level 2 frontend implements three core extension behaviors:

1. **Session extension events (`WatchResponse.extension_event`)**:
   - Delivered on `AgentService.Watch` as `agentv1.ExtensionEvent{extension, name, payload, event, at}` where `name` is `<extension>.<event>`, `event` is the unqualified event name, `payload` is a JSON-compatible `google.protobuf.Struct`, and `at` is the emission timestamp.
   - Stored in the session's monotonic event sequence so reconnecting clients receive missed events via `ServerService.Hello` or `AgentService.Events`.
   - Clients MUST accept unknown extension events without error, route recognized events to local handlers when supported, and safely ignore unrecognized events.
2. **Display-only transcript cards (`Message.display == "extension_card"`)**:
   - Extensions post visual cards into a conversation without triggering an agent reply. The model receives only `Message.text` (an opaque reference line such as `[<extension> posted a card <16-hex>]`).
   - `Message.shown` contains a JSON object with fields `extension`, `title`, `id`, `text`, `directive`, and `attrs` (`map<string, string>`).
   - Every Level 1 frontend MUST detect `Message.display == "extension_card"`, parse `Message.shown`, display a card with `title` (or `extension`), and render `text` as the guaranteed plain-text fallback when `directive` is absent or unrecognized (falling back to `Message.text` if `shown` is malformed).
3. **Core `ExtensionService` lifecycle and remote-capable OAuth (Level 2)**:
   - Lifecycle RPCs: `List`, `Watch`, `Catalog`, `Inspect`, `Update`, `UpdateAll`, `Install`, `Cancel`, `Turn`, `Remove`, `Verify`, `CheckUpdates`, `Restart`, `Validate`, `Presence` (`state` values: `present`, `missing_app`, `app_not_running`, `unknown`), `Onboarding`, pack RPCs (`ShowPack`, `InstallPack`, `CancelPack`, `ExportPack`, `Packs`, `RemovePack`), project extension RPCs (`Projects`, `AllowProject`, `TurnProject`, `ForgetProject`, `SetProjectSetting`), and idle task RPCs (`IdleTasks`, `PauseIdleTask`). `Install`, `Update`, `UpdateAll`, `Turn`, `Remove`, `Restart`, `InstallPack`, `ExportPack`, `RemovePack`, `AllowProject`, `TurnProject`, `ForgetProject`, `SetProjectSetting`, `PauseIdleTask`, and every sign-in RPC except `SignIns` (`SignIn`, `CompleteSignIn`, `CancelSignIn`, `RefreshSignIn`, `SignOut`) require `server.CanLower`. `Cancel` and `CancelPack`, which discard a pending review, do not.
   - **Remote-capable OAuth sign-in (`SignIn`, `CompleteSignIn`, `CancelSignIn`, `keepalive`)**: the server advertises `"extension_signin_remote"` in `ServerService.Capabilities`. `SignIns` reports each declared OAuth client (`ExtensionSignIn` with `state` equal to `signed_in`, `signed_out`, `revoked`, or `changed`). Calling `SignIn(SignInRequest{profile, extension, id, remote})` opens a server stream emitting `SignInStep` messages:
     - First, the server emits `SignInStep.open` (`SignInOpen{url, text, flow_id, redirect_uri}`). Local clients open `url` and wait for the server loopback callback. Remote clients set `remote = true`, open `url` in the user's browser, display `text` and `redirect_uri`, and ask the user to paste the final callback URL (or its query string) from the browser's address bar. A bare authorization code is refused, since the pasted address must carry a `code` or `error` parameter and the flow checks its `state`.
     - While waiting (up to 3 minutes), the server sends `SignInStep.keepalive = true` every 10 seconds to prevent proxy or transport idle timeouts. Clients MUST ignore `keepalive` steps without altering prompt state.
     - Remote clients submit the pasted redirect via `CompleteSignIn(CompleteSignInRequest{profile, flow_id, pasted})` (returning `CodeNotFound` if the flow expired, and `CodeInvalidArgument` on malformed input or when the flow can no longer take it: it stopped waiting for the browser, or it already has the address the browser came back to, which it goes on with).
     - Any client cancels an active flow by calling `CancelSignIn(CancelSignInRequest{profile, flow_id})` or canceling the `SignIn` stream, causing `SignIn` to finish with `CodeCanceled`.
     - After token exchange, the server emits `SignInStep.done` (`ExtensionSignIn`) and closes the stream. `RefreshSignIn` and `SignOut` manage existing grants.

#### Optional Extension Capabilities

Frontends MAY omit any of the four optional capabilities below and still be a complete Level 1 or Level 2 frontend:

1. **Optional `WidgetService` terminal-grid state machine (`proto/icebath/extensions/v1/widgets.proto`)**:
   - Server advertises `"terminal_widgets"` in `ServerService.Capabilities` and mounts `icebath.extensions.v1.WidgetService` (`List`, `Open`, `Press`, `Tick`, `Render`). It is the only home of the widget RPCs: `ExtensionService` carries none.
   - **What a non-terminal frontend gets**: a widget is drawn by its extension as a character grid and nothing else. `Render` takes a size in columns and rows and returns `WidgetView.lines`, where each line is a run of `spans` (text with one of 8 theme color roles and bold, dim, italic, underline, and inverse flags) or one inline `picture`. Input is a key event (`Press`) and time (`Tick`). There is no HTML, no layout tree, and no pointer input. A frontend that is not a terminal shows a widget by drawing that grid in a fixed-width font inside a box of the size it asked for, maps the color roles to its own palette, and turns its key events into `protocolv1.Key`. The `mode`, `zone`, and `width` fields of a widget spec are placement hints for a terminal layout, which another frontend is free to place as it sees fit.
   - `List` returns built-in widgets first under extension `"icebath"`, followed by enabled extension widgets. Each `protocolv1.Widget` spec defines `id`, `help`, `usage`, `mode` (`MODE_AMBIENT` or `MODE_MODAL`), `zone` (`ZONE_TOP_LEFT`, `ZONE_TOP_RIGHT`, `ZONE_BOTTOM_LEFT`, `ZONE_BOTTOM_RIGHT`, `ZONE_DOCK_TOP`, `ZONE_DOCK_BOTTOM`), `width`, `refresh` (`Duration`), `tick` (`bool`), and `input` (`bool`).
   - **Lifecycle and `Press` / `Tick` serialization**: `Open` returns `WidgetState{state, open}` (when `open == false`, do not open the widget and show `spec.usage`). Frontends MUST serialize state-mutating RPCs (`Press` and `Tick`) per open widget so only one call mutates `state` at a time. While `Press` is in flight, pause the background refresh loop and queue incoming key events in FIFO order. After `Press` finishes, update `state`, render, close the widget if `open == false`, dispatch the next queued key, and re-arm the refresh timer.
   - **`refresh > 0` without `tick`**: when `spec.refresh > 0` and `spec.tick == true`, each refresh interval calls `Tick` followed by `Render` (closing if `open == false`). When `spec.refresh > 0` and `spec.tick == false`, the refresh loop MUST skip `Tick` and call `Render` periodically with the existing `state` bytes.
   - **`Key.name` and `Key.paste`**: `protocolv1.Key{text, name, ctrl, alt, shift, paste}` sends normalized modifier-free `name` tokens: `esc`, `enter`, `tab`, `backspace`, `delete`, `insert`, `space`, `up`, `down`, `left`, `right`, `home`, `end`, `pgup`, `pgdn`, `f1` through `f12`, or a lowercase single character. Pasted input sets `paste = true` and places the pasted string in `text`.
   - **Rendering and `WidgetLine.picture_mime`**: `Render` rejects negative `cols` or `rows` with `CodeInvalidArgument`. Passing `0` defaults `cols` to `spec.width` (or `44` for `MODE_AMBIENT`, `80` otherwise) and `rows` to `24`. Each `WidgetLine` contains styled `spans` (`Span{text, role, bold, dim, italic, underline, inverse}` using 8 theme color roles defaulting to `ROLE_TEXT`) or inline image bytes in `picture`. When `picture` is non-empty, `picture` takes precedence over `spans`, and the server populates `picture_mime` (detecting PNG, JPEG, GIF, WebP, BMP, TIFF, or ICO) while sanitizing span text.
2. **Optional `ExtensionService.Events` profile broadcast stream**:
   - Server advertises `"extension_events_ready"`. `Events(EventsRequest{profile, names})` filters by exact `<extension>.<event>` strings or dot-terminated prefixes (`<extension>.`), streaming every profile event when `names` is empty.
   - **`sequence = 0` ready sentinel**: right after subscribing, the server emits an empty `ExtensionEvent` with `sequence = 0` and `at` populated. Clients wait for this sentinel before reading initial state so live updates are never missed. Broadcast events follow with per-listener monotonic `sequence` starting at `1`.
   - **`dropped` overflow counter**: each listener buffers up to 64 events (`listenerBuffer = 64`). When a slow client overflows the buffer, the server drops newer events without blocking and reports the skipped count since the prior delivered event in `ExtensionEvent.dropped`. Clients observing `dropped > 0` SHOULD re-fetch state.
3. **Optional `AgentService.Methods` and `AgentService.Call`**:
   - `Methods(MethodsRequest{profile})` lists `ExtensionMethod{extension, title, name, about}` entries registered by running extensions.
   - `Call(CallRequest{profile, extension, method, session_id, params})` invokes an extension method and returns its JSON `google.protobuf.Value`. When `session_id` is non-empty, the server resolves the session tip inside `profile` and verifies write authorization. Servers built without an extension host return `CodeUnimplemented`.
4. **TUI-only `ExtensionService.Skins`**:
   - Returns raw YAML style files bundled by enabled extensions (`Skin{extension, name, data}`). Terminal frontends use `ExtensionService.Skins` for glyph and banner overrides. Non-terminal frontends MUST use `AppService.Styles` instead.

### 5.5 Provider Sign-In (`ProviderService`)

Every interactive provider sign-in (browser OAuth, device codes, setup tokens, credentials read from another tool) runs on the server, and the server saves the resulting account. This covers the sign-ins built into provider plugins and the sign-in methods that a profile's enabled extensions register. A frontend needs no provider code and no extension code, and it never receives a credential. `SignInMethods`, `StartSignIn`, `AnswerSignIn`, and `CancelSignIn` on `icebath.provider.v1.ProviderService` (`proto/icebath/provider/v1/provider.proto`) drive every sign-in. `StartSignIn`, `AnswerSignIn`, and `CancelSignIn` require `server.CanLower`.

#### Methods

`SignInMethods(SignInMethodsRequest{profile, spec})` lists one provider kind's sign-ins when `spec` gives its name or alias, and every kind's sign-ins when `spec` is empty. Each `SignInMethod` carries:

- `spec`, `name`, `title`, `about`: the provider kind, the name that `StartSignIn` accepts for the method, and the text to show.
- `type`: the flow type, `oauth` or a type specific to the provider kind. `name` equals the type for a kind's only method of that type. An extension method's `name` is `extension/method`.
- `through`: set when the kind reaches the method through another kind's sign-in. The server then saves the account to a provider of that other kind.
- `elsewhere`: instructions for signing in to the kind outside icebath. Show them when the user asks for a browser sign-in and the kind lists none.
- `outside`: true when the server cannot run the method, which then carries only the `elsewhere` instructions. `StartSignIn` refuses such a method with `CodeFailedPrecondition` and that text.
- `browser`: a description of the flow's browser variant, for a flow that uses a device code unless the `browser` setting is `true`.
- `attended`: the flow needs a person to answer it, so an unattended caller does not pick it by default.
- `exclusive`: signing in with an identity ends that identity's earlier sign-ins, so a second account for the same identity adds no capacity.
- `shared`: environment variables that the kind shares with other programs, each with a note to show beside it.

#### Starting a Flow

`StartSignIn(StartSignInRequest{profile, provider, spec, method, settings, remote, timeout_seconds, terminal, account, title})` runs a method and streams `SignInStep` messages until it ends.

- `provider` is the configured provider that gets the account, and the flow reads that provider's settings. With `provider` empty and `spec` set, the server adds a provider of that kind after the sign-in succeeds, at the address in `settings["base_url"]` when given. For a local kind, or a kind with no default address, a provider of that kind already configured at that address is used instead of adding another.
- `spec` is the provider kind to sign in for. It may differ from the kind of `provider` only for a method with `through`, where `provider` is of the `through` kind. With `provider` empty, such a method saves to the configured provider of the `through` kind whose name is that kind's name, else the first other configured provider of that kind, or adds one.
- `method` is a `SignInMethod.name`, type, or title. When empty the server picks the kind's OAuth method, or its first method.
- `settings` adds provider settings and flow options by name, such as `browser`.
- `remote = true` tells the flow the user's browser is not on the server's computer.
- `timeout_seconds` sets how long each wait of the flow lasts (zero keeps the flow's own), and `terminal = true` makes its waiting lines say how to stop a terminal command.
- `account` names an existing account to sign in again. Left empty, the sign-in saves a new account titled `title` (or by the signed-in identity), or signs in again the account the identity already has.

`StartSignIn` answers `CodeInvalidArgument` when neither `provider` nor `spec` is set, when `spec` does not match the provider, or when `timeout_seconds` is negative or not a number, and `CodeNotFound` when the provider kind has no such method.

One flow runs for each profile and provider at a time (for a flow that adds its provider, for each profile and provider kind). A flow started while another is under way for the same one replaces it: the older stream ends with a `done` step whose `failure` is `SIGN_IN_FAILURE_REPLACED`.

#### Steps

Every `SignInStep` carries the flow `id`. The first step carries nothing else. After it:

- `say`: lines of progress text to show.
- `link` and `code`: the address to open in the user's browser and, for device flows, the code to enter there. The server never opens a browser: the frontend opens `link`.
- `redirect`: sent with a `link` whose sign-in sends the browser back to a loopback address on the server's computer. A browser on that computer reaches it and the flow goes on by itself. A browser anywhere else ends on an address that does not load, and the frontend has the user paste that address into `AnswerSignIn.pasted`.
- `ask`, `secret`, and `question`: a question for the user, to mask when `secret` is true, with its sequence number.
- `done`: the last step, in one of two shapes.
  - Saved: `account` is the account the server saved (the `Account` message `Connect` answers with, which holds no secret), `provider` the provider it was saved to as it stands after the save, `identity` the signed-in identity, `added` whether the sign-in added that provider, and `again` whether the account existed before.
  - Not saved: `account` is unset, `failure` says why, `error` gives the reason as one sentence, and `advice` holds the lines to show the user, with what to do next.

`SignInFailure` values: `SIGN_IN_FAILURE_FAILED` (1), `SIGN_IN_FAILURE_CANCELLED` (2), `SIGN_IN_FAILURE_UNREACHABLE` (3, the sign-in service could not be reached), `SIGN_IN_FAILURE_EXPIRED` (4, a code or link ran out), `SIGN_IN_FAILURE_REPLACED` (5), and `SIGN_IN_FAILURE_UNSAVED` (6, the sign-in worked and the account could not be saved, in which case a provider the sign-in added is removed again).

#### Answering and Cancelling

- `AnswerSignIn(AnswerSignInRequest{profile, id, text, question})` answers the open question. An answer whose `question` is set and is not the open one is dropped without an error, and so is an answer when no question is open.
- `AnswerSignIn` with `pasted` set hands the pasted browser address to the flow: as the answer when a question is open, and otherwise to the callback listener the flow itself opened, never to another listener at the address the flow names. It answers `CodeInvalidArgument` when the address carries no `code` or `error` parameter or cannot be handed to that listener (the flow opened none, it stopped waiting for the browser, or it already has the address the browser came back to, which it goes on with), and `CodeFailedPrecondition` when the flow has sent no `redirect` and opened no callback listener. The message says which, and none of them tells a flow that is still under way to start again: the flow's own next step says what comes next.
- `CancelSignIn(CancelSignInRequest{profile, id})` ends the flow, whose stream ends with a `done` step with `SIGN_IN_FAILURE_CANCELLED`. Closing the stream cancels a flow that is still waiting, and so does server shutdown. A flow that already signed in when its client left still saves its account.
- `AnswerSignIn` answers `CodeNotFound` for a flow that ended or belongs to another profile. `CancelSignIn` answers with success for one.

No step carries a credential. The only secrets that cross the connection go from the frontend to the server: the answer to a `secret` question, an API key a frontend passes in `settings` as the `key` option of a sign-in that takes one instead of asking for it, and the authorization code inside a pasted browser address. The server writes them to no log and to no other step. A frontend MUST NOT log or keep them.

`ProviderService.Connect` remains the way to save a credential the frontend holds itself: an API key the user typed, or the result of a sign-in the frontend ran with its own code. The built-in terminal app runs a provider's sign-in itself when it is not on the server's computer, where the browser and the files such a sign-in reads are, and hands the result to `Connect`.

---

## 6. Service and RPC Reference Catalog

The `proto/icebath/` tree contains 89 `.proto` files: 86 service files defining 90 ConnectRPC services and 939 RPCs (860 unary, 77 server-stream, 2 bidi-stream), plus 3 shared message files (`proto/icebath/extensions/protocol/v1/kinds.proto`, `proto/icebath/extensions/protocol/v1/protocol.proto`, and `proto/icebath/plugins/computeruse/v1/driver.proto`).

Services are grouped below by tier (`Level 0` through `Level 3`).

### 6.1 Level 0: Harness, Connection, and Window Services

Every client connects to these foundational services during window startup, capability negotiation, and host-directed checks. (4 services, 14 RPCs)

#### `icebath.server.v1.ServerService`

- Proto: `proto/icebath/server/v1/server.proto`
- Summary: Manages server liveness probes, capability negotiation, window handshake registration, active viewer presence, and busy state queries.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Health` | `unary` | `HealthRequest` | `HealthResponse` |
| `Ping` | `unary` | `PingRequest` | `PingResponse` |
| `Capabilities` | `unary` | `CapabilitiesRequest` | `CapabilitiesResponse` |
| `Declare` | `unary` | `DeclareRequest` | `DeclareResponse` |
| `Hello` | `unary` | `HelloRequest` | `HelloResponse` |
| `Activity` | `unary` | `ActivityRequest` | `ActivityResponse` |
| `Viewers` | `unary` | `ViewersRequest` | `ViewersResponse` |
| `Busy` | `unary` | `BusyRequest` | `BusyResponse` |
| `Hosting` | `server-stream` | `HostingRequest` | `HostingEvent` |

#### `icebath.doctor.v1.DoctorWindowService`

- Proto: `proto/icebath/doctor/v1/doctor.proto`
- Summary: Streams host-directed diagnostic check requests to a connected window and collects check answers.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Asks` | `server-stream` | `AsksRequest` | `Ask` |
| `Answer` | `unary` | `AnswerRequest` | `AnswerResponse` |

#### `icebath.status.v1.StatusWindowService`

- Proto: `proto/icebath/status/v1/status.proto`
- Summary: Streams host-directed status section requests to a connected window and collects section answers.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Asks` | `server-stream` | `AsksRequest` | `Ask` |
| `Answer` | `unary` | `AnswerRequest` | `AnswerResponse` |

#### `icebath.plugins.device.v1.DeviceService`

- Proto: `proto/icebath/plugins/device/v1/device.proto`
- Summary: Bridges client-hosted device tool calls over a bidirectional stream between the server and a connected window.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Serve` | `bidi-stream` | `ServeRequest` | `ServeResponse` |

### 6.2 Level 1: Interactive Session Services

Interactive chat frontends call these services to drive conversations, session history, slash commands, profiles, and runtime prompts. (12 services, 231 RPCs)

#### `icebath.plugins.agent.v1.AgentService`

- Proto: `proto/icebath/plugins/agent/v1/agent.proto`
- Summary: Drives live agent turns, streaming transcript events, approval and question prompts, queued messages, slash commands, model aliases, quick commands, and personalities.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Send` | `unary` | `SendRequest` | `SendResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `WatchResponse` |
| `Live` | `unary` | `LiveRequest` | `LiveResponse` |
| `Shut` | `unary` | `ShutRequest` | `ShutResponse` |
| `End` | `unary` | `EndRequest` | `EndResponse` |
| `Renew` | `unary` | `RenewRequest` | `RenewResponse` |
| `Leave` | `unary` | `LeaveRequest` | `LeaveResponse` |
| `Edit` | `unary` | `EditRequest` | `EditResponse` |
| `Approve` | `unary` | `ApproveRequest` | `ApproveResponse` |
| `Deny` | `unary` | `DenyRequest` | `DenyResponse` |
| `Confirm` | `unary` | `ConfirmRequest` | `ConfirmResponse` |
| `Answer` | `unary` | `AnswerRequest` | `AnswerResponse` |
| `Dismiss` | `unary` | `DismissRequest` | `DismissResponse` |
| `Subagents` | `unary` | `SubagentsRequest` | `SubagentsResponse` |
| `Interrupt` | `unary` | `InterruptRequest` | `InterruptResponse` |
| `Steer` | `unary` | `SteerRequest` | `SteerResponse` |
| `Pause` | `unary` | `PauseRequest` | `PauseResponse` |
| `Tail` | `unary` | `TailRequest` | `TailResponse` |
| `SaveTree` | `unary` | `SaveTreeRequest` | `SaveTreeResponse` |
| `Trees` | `unary` | `TreesRequest` | `TreesResponse` |
| `LoadTree` | `unary` | `LoadTreeRequest` | `LoadTreeResponse` |
| `SetAccount` | `unary` | `SetAccountRequest` | `SetAccountResponse` |
| `WaitAccount` | `unary` | `WaitAccountRequest` | `WaitAccountResponse` |
| `Finalize` | `unary` | `FinalizeRequest` | `FinalizeResponse` |
| `Observe` | `unary` | `ObserveRequest` | `ObserveResponse` |
| `Chat` | `unary` | `ChatRequest` | `ChatResponse` |
| `SetModel` | `unary` | `SetModelRequest` | `SetModelResponse` |
| `SetEffort` | `unary` | `SetEffortRequest` | `SetEffortResponse` |
| `SetBusy` | `unary` | `SetBusyRequest` | `SetBusyResponse` |
| `SetSpeed` | `unary` | `SetSpeedRequest` | `SetSpeedResponse` |
| `SetMixture` | `unary` | `SetMixtureRequest` | `SetMixtureResponse` |
| `Goals` | `unary` | `GoalsRequest` | `GoalsResponse` |
| `SetGoal` | `unary` | `SetGoalRequest` | `SetGoalResponse` |
| `PauseGoal` | `unary` | `PauseGoalRequest` | `PauseGoalResponse` |
| `ResumeGoal` | `unary` | `ResumeGoalRequest` | `ResumeGoalResponse` |
| `ClearGoal` | `unary` | `ClearGoalRequest` | `ClearGoalResponse` |
| `UnwaitGoal` | `unary` | `UnwaitGoalRequest` | `UnwaitGoalResponse` |
| `AddSubgoal` | `unary` | `AddSubgoalRequest` | `AddSubgoalResponse` |
| `RemoveSubgoal` | `unary` | `RemoveSubgoalRequest` | `RemoveSubgoalResponse` |
| `ClearSubgoals` | `unary` | `ClearSubgoalsRequest` | `ClearSubgoalsResponse` |
| `CheckFallbacks` | `unary` | `CheckFallbacksRequest` | `CheckFallbacksResponse` |
| `AddGate` | `unary` | `AddGateRequest` | `AddGateResponse` |
| `RemoveGate` | `unary` | `RemoveGateRequest` | `RemoveGateResponse` |
| `ClearGates` | `unary` | `ClearGatesRequest` | `ClearGatesResponse` |
| `ListQueue` | `unary` | `ListQueueRequest` | `ListQueueResponse` |
| `EditQueued` | `unary` | `EditQueuedRequest` | `EditQueuedResponse` |
| `RemoveQueued` | `unary` | `RemoveQueuedRequest` | `RemoveQueuedResponse` |
| `MoveQueued` | `unary` | `MoveQueuedRequest` | `MoveQueuedResponse` |
| `SteerQueued` | `unary` | `SteerQueuedRequest` | `SteerQueuedResponse` |
| `ReleaseQueue` | `unary` | `ReleaseQueueRequest` | `ReleaseQueueResponse` |
| `ClearQueue` | `unary` | `ClearQueueRequest` | `ClearQueueResponse` |
| `Ongoing` | `server-stream` | `OngoingRequest` | `OngoingResponse` |
| `OneShot` | `unary` | `OneShotRequest` | `OneShotResponse` |
| `ContextView` | `unary` | `ContextViewRequest` | `ContextViewResponse` |
| `Worktrees` | `unary` | `WorktreesRequest` | `WorktreesResponse` |
| `Attach` | `unary` | `AttachRequest` | `AttachResponse` |
| `Detach` | `unary` | `DetachRequest` | `DetachResponse` |
| `Attached` | `unary` | `AttachedRequest` | `AttachedResponse` |
| `DetectDrop` | `unary` | `DetectDropRequest` | `DetectDropResponse` |
| `React` | `unary` | `ReactRequest` | `ReactResponse` |
| `Redirect` | `unary` | `RedirectRequest` | `RedirectResponse` |
| `Resize` | `unary` | `ResizeRequest` | `ResizeResponse` |
| `Events` | `unary` | `EventsRequest` | `EventsResponse` |
| `EventStats` | `unary` | `EventStatsRequest` | `EventStatsResponse` |
| `Controls` | `unary` | `ControlsRequest` | `ControlsResponse` |
| `Control` | `unary` | `ControlRequest` | `ControlResponse` |
| `Acknowledge` | `unary` | `AcknowledgeRequest` | `AcknowledgeResponse` |
| `Roster` | `unary` | `RosterRequest` | `RosterResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |
| `Inject` | `unary` | `InjectRequest` | `InjectResponse` |
| `Methods` | `unary` | `MethodsRequest` | `MethodsResponse` |
| `Call` | `unary` | `CallRequest` | `CallResponse` |
| `Changes` | `server-stream` | `ChangesRequest` | `Change` |
| `Todos` | `unary` | `TodosRequest` | `TodosResponse` |
| `Battery` | `unary` | `BatteryRequest` | `BatteryResponse` |
| `ReloadEnv` | `unary` | `ReloadEnvRequest` | `ReloadEnvResponse` |
| `SetEdits` | `unary` | `SetEditsRequest` | `SetEditsResponse` |
| `Workdir` | `unary` | `WorkdirRequest` | `WorkdirResponse` |
| `Btw` | `unary` | `BtwRequest` | `BtwResponse` |
| `Background` | `unary` | `BackgroundRequest` | `BackgroundResponse` |
| `Aliases` | `unary` | `AliasesRequest` | `AliasesResponse` |
| `SaveAlias` | `unary` | `SaveAliasRequest` | `SaveAliasResponse` |
| `RemoveAlias` | `unary` | `RemoveAliasRequest` | `RemoveAliasResponse` |
| `QuickCommands` | `unary` | `QuickCommandsRequest` | `QuickCommandsResponse` |
| `SaveQuickCommand` | `unary` | `SaveQuickCommandRequest` | `SaveQuickCommandResponse` |
| `RemoveQuickCommand` | `unary` | `RemoveQuickCommandRequest` | `RemoveQuickCommandResponse` |
| `Personalities` | `unary` | `PersonalitiesRequest` | `PersonalitiesResponse` |
| `SavePersonality` | `unary` | `SavePersonalityRequest` | `SavePersonalityResponse` |
| `RemovePersonality` | `unary` | `RemovePersonalityRequest` | `RemovePersonalityResponse` |

#### `icebath.sessions.v1.SessionService`

- Proto: `proto/icebath/sessions/v1/sessions.proto`
- Summary: Manages session creation, lookup, paging, branching, archiving, searching, export, and live session list updates.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Create` | `unary` | `CreateRequest` | `CreateResponse` |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Get` | `unary` | `GetRequest` | `GetResponse` |
| `Resolve` | `unary` | `ResolveRequest` | `ResolveResponse` |
| `Rename` | `unary` | `RenameRequest` | `RenameResponse` |
| `Delete` | `unary` | `DeleteRequest` | `DeleteResponse` |
| `Mark` | `unary` | `MarkRequest` | `MarkResponse` |
| `Branch` | `unary` | `BranchRequest` | `BranchResponse` |
| `Search` | `unary` | `SearchRequest` | `SearchResponse` |
| `Prompts` | `unary` | `PromptsRequest` | `PromptsResponse` |
| `Page` | `unary` | `PageRequest` | `PageResponse` |
| `Expand` | `unary` | `ExpandRequest` | `ExpandResponse` |
| `Timeline` | `unary` | `TimelineRequest` | `TimelineResponse` |
| `Jump` | `unary` | `JumpRequest` | `JumpResponse` |
| `Stored` | `unary` | `StoredRequest` | `StoredResponse` |
| `Export` | `unary` | `ExportRequest` | `ExportResponse` |
| `Import` | `unary` | `ImportRequest` | `ImportResponse` |
| `Save` | `server-stream` | `SaveRequest` | `SaveResponse` |
| `Restore` | `server-stream` | `RestoreRequest` | `RestoreResponse` |
| `Importers` | `unary` | `ImportersRequest` | `ImportersResponse` |
| `Importable` | `unary` | `ImportableRequest` | `ImportableResponse` |
| `Adopt` | `unary` | `AdoptRequest` | `AdoptResponse` |
| `Preview` | `unary` | `PreviewRequest` | `PreviewResponse` |
| `Prune` | `unary` | `PruneRequest` | `PruneResponse` |
| `Archive` | `unary` | `ArchiveRequest` | `ArchiveResponse` |
| `Stats` | `unary` | `StatsRequest` | `StatsResponse` |
| `Maintain` | `server-stream` | `MaintainRequest` | `MaintainResponse` |
| `RefreshPrompts` | `unary` | `RefreshPromptsRequest` | `RefreshPromptsResponse` |
| `RepairPrompts` | `unary` | `RepairPromptsRequest` | `RepairPromptsResponse` |
| `Lost` | `unary` | `LostRequest` | `LostResponse` |
| `Discard` | `unary` | `DiscardRequest` | `DiscardResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `WatchResponse` |
| `Notices` | `unary` | `NoticesRequest` | `NoticesResponse` |
| `Insights` | `unary` | `InsightsRequest` | `InsightsResponse` |
| `Analytics` | `unary` | `AnalyticsRequest` | `AnalyticsResponse` |
| `Recap` | `unary` | `RecapRequest` | `RecapResponse` |
| `Inventory` | `unary` | `InventoryRequest` | `InventoryResponse` |

#### `icebath.slash.v1.SlashService`

- Proto: `proto/icebath/slash/v1/slash.proto`
- Summary: Lists the slash commands the caller is offered and returns ranked command completions and inline ghost-text suggestions for them. The caller's surface, the client kind and client features its window declared, and its folder decide what it is offered (Section 3.4).

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Complete` | `unary` | `CompleteRequest` | `CompleteResponse` |
| `Suggest` | `unary` | `SuggestRequest` | `SuggestResponse` |

#### `icebath.references.v1.ReferencesService`

- Proto: `proto/icebath/references/v1/references.proto`
- Summary: Autocompletes prompt `@`-references and fetches link-card previews for pull requests and issues.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Complete` | `unary` | `CompleteRequest` | `CompleteResponse` |
| `Prefixes` | `unary` | `PrefixesRequest` | `PrefixesResponse` |
| `PullRequest` | `unary` | `PullRequestRequest` | `PullRequestResponse` |
| `Issue` | `unary` | `IssueRequest` | `IssueResponse` |

#### `icebath.profile.v1.ProfileService`

- Proto: `proto/icebath/profile/v1/profile.proto`
- Summary: Manages profile creation, switching, renaming, import, export, distribution installation, and live profile change events.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Show` | `unary` | `ShowRequest` | `ShowResponse` |
| `Create` | `unary` | `CreateRequest` | `CreateResponse` |
| `Delete` | `unary` | `DeleteRequest` | `DeleteResponse` |
| `Rename` | `unary` | `RenameRequest` | `RenameResponse` |
| `Export` | `unary` | `ExportRequest` | `ExportResponse` |
| `Import` | `unary` | `ImportRequest` | `ImportResponse` |
| `Plan` | `unary` | `PlanRequest` | `PlanResponse` |
| `Install` | `unary` | `InstallRequest` | `InstallResponse` |
| `Update` | `unary` | `UpdateRequest` | `UpdateResponse` |
| `Info` | `unary` | `InfoRequest` | `InfoResponse` |
| `Bundled` | `unary` | `BundledRequest` | `BundledResponse` |
| `SyncImports` | `unary` | `SyncImportsRequest` | `SyncImportsResponse` |
| `Attend` | `server-stream` | `AttendRequest` | `AttendResponse` |
| `Switch` | `unary` | `SwitchRequest` | `SwitchResponse` |
| `SetOpening` | `unary` | `SetOpeningRequest` | `SetOpeningResponse` |
| `Describe` | `unary` | `DescribeRequest` | `DescribeResponse` |
| `SetAsset` | `unary` | `SetAssetRequest` | `SetAssetResponse` |
| `Asset` | `unary` | `AssetRequest` | `AssetResponse` |
| `CollapsePaste` | `unary` | `CollapsePasteRequest` | `CollapsePasteResponse` |
| `Alias` | `unary` | `AliasRequest` | `AliasResponse` |
| `Aliases` | `unary` | `AliasesRequest` | `AliasesResponse` |
| `Settle` | `unary` | `SettleRequest` | `SettleResponse` |
| `Elsewhere` | `unary` | `ElsewhereRequest` | `ElsewhereResponse` |
| `Persona` | `unary` | `PersonaRequest` | `PersonaResponse` |
| `SetUiMeta` | `unary` | `SetUiMetaRequest` | `SetUiMetaResponse` |

#### `icebath.pause.v1.PauseService`

- Proto: `proto/icebath/pause/v1/pause.proto`
- Summary: Controls global and per-profile emergency pause states and streams live pause transitions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Get` | `unary` | `GetRequest` | `GetResponse` |
| `Pause` | `unary` | `PauseRequest` | `PauseResponse` |
| `Unpause` | `unary` | `UnpauseRequest` | `UnpauseResponse` |
| `Watch` | `server-stream` | `GetRequest` | `GetResponse` |

#### `icebath.update.v1.UpdateService`

- Proto: `proto/icebath/update/v1/update.proto`
- Summary: Checks for software updates, plans and applies upgrades, switches release channels, and restarts outdated service-managed servers or this server.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Plan` | `unary` | `PlanRequest` | `PlanResponse` |
| `Apply` | `server-stream` | `ApplyRequest` | `ApplyResponse` |
| `Channel` | `unary` | `ChannelRequest` | `ChannelResponse` |
| `Channels` | `unary` | `ChannelsRequest` | `ChannelsResponse` |
| `History` | `unary` | `HistoryRequest` | `HistoryResponse` |
| `Receipt` | `unary` | `ReceiptRequest` | `ReceiptResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `WatchResponse` |
| `Settle` | `unary` | `SettleRequest` | `SettleResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |
| `Fleet` | `unary` | `FleetRequest` | `FleetResponse` |
| `Restart` | `unary` | `RestartRequest` | `RestartResponse` |
| `RestartServer` | `unary` | `RestartServerRequest` | `RestartServerResponse` |

#### `icebath.terminal.v1.SudoService`

- Proto: `proto/icebath/terminal/v1/terminal.proto`
- Summary: Streams profile-scoped sudo password prompts to connected windows and accepts submitted credentials.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Asks` | `server-stream` | `SudoAsksRequest` | `SudoAsksResponse` |
| `Answer` | `unary` | `AnswerSudoRequest` | `AnswerSudoResponse` |

#### `icebath.plugins.browser.v1.BrowserService`

- Proto: `proto/icebath/plugins/browser/v1/browser.proto`
- Summary: Manages live Chromium DevTools connections, browser verification codes, and local browser profile copies.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Connect` | `server-stream` | `ConnectRequest` | `ConnectEvent` |
| `Disconnect` | `unary` | `DisconnectRequest` | `DisconnectResponse` |
| `CloseProfile` | `unary` | `CloseProfileRequest` | `CloseProfileResponse` |
| `Services` | `unary` | `ServicesRequest` | `ServicesResponse` |
| `Installed` | `unary` | `InstalledRequest` | `InstalledResponse` |
| `Codes` | `server-stream` | `CodesRequest` | `CodeAsk` |
| `Code` | `unary` | `CodeRequest` | `CodeReply` |

#### `icebath.plugins.skills.v1.SkillsService`

- Proto: `proto/icebath/plugins/skills/v1/skills.proto`
- Summary: Manages skill discovery, activation, authoring, skill bundles, hub installation, catalog search, and runtime secret prompts.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Show` | `unary` | `ShowRequest` | `ShowResponse` |
| `Toggle` | `unary` | `ToggleRequest` | `ToggleResponse` |
| `Reset` | `unary` | `ResetRequest` | `ResetResponse` |
| `Modified` | `unary` | `ModifiedRequest` | `ModifiedResponse` |
| `Diff` | `unary` | `DiffRequest` | `DiffResponse` |
| `OptOut` | `unary` | `OptOutRequest` | `OptOutResponse` |
| `Repair` | `unary` | `RepairRequest` | `RepairResponse` |
| `Reload` | `unary` | `ReloadRequest` | `ReloadResponse` |
| `Bundles` | `unary` | `BundlesRequest` | `BundlesResponse` |
| `SaveBundle` | `unary` | `SaveBundleRequest` | `SaveBundleResponse` |
| `DeleteBundle` | `unary` | `DeleteBundleRequest` | `DeleteBundleResponse` |
| `Search` | `unary` | `SearchRequest` | `SearchResponse` |
| `Browse` | `server-stream` | `BrowseRequest` | `BrowseResponse` |
| `Inspect` | `server-stream` | `InspectRequest` | `InspectResponse` |
| `Stage` | `server-stream` | `StageRequest` | `StageResponse` |
| `Commit` | `server-stream` | `CommitRequest` | `CommitResponse` |
| `Discard` | `unary` | `DiscardRequest` | `DiscardResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Update` | `server-stream` | `UpdateRequest` | `UpdateResponse` |
| `Audit` | `server-stream` | `AuditRequest` | `AuditResponse` |
| `Uninstall` | `unary` | `UninstallRequest` | `UninstallResponse` |
| `Publish` | `server-stream` | `PublishRequest` | `PublishResponse` |
| `Export` | `unary` | `ExportRequest` | `ExportResponse` |
| `Taps` | `unary` | `TapsRequest` | `TapsResponse` |
| `Tap` | `unary` | `TapRequest` | `TapResponse` |
| `Trust` | `unary` | `TrustRequest` | `TrustResponse` |
| `Waiting` | `unary` | `WaitingRequest` | `WaitingResponse` |
| `Answer` | `unary` | `AnswerRequest` | `AnswerResponse` |
| `Revise` | `unary` | `ReviseRequest` | `ReviseResponse` |
| `Import` | `server-stream` | `ImportRequest` | `ImportResponse` |
| `Secrets` | `server-stream` | `SecretsRequest` | `SecretsResponse` |
| `AnswerSecret` | `unary` | `AnswerSecretRequest` | `AnswerSecretResponse` |

#### `icebath.languages.v1.LanguageService`

- Proto: `proto/icebath/languages/v1/languages.proto`
- Summary: Lists supported locales, resolves localization catalogs, and inspects translation coverage.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Catalog` | `unary` | `CatalogRequest` | `CatalogResponse` |
| `Resolve` | `unary` | `ResolveRequest` | `ResolveResponse` |
| `Export` | `unary` | `ExportRequest` | `ExportResponse` |

#### `icebath.app.v1.AppService`

- Proto: `proto/icebath/app/v1/app.proto`
- Summary: Serves shared visual styles, skin previews, live skin updates, and the feature tips the caller can act on.

```protobuf
// 6 RPCs (5 unary, 1 server-stream)
service AppService {
  rpc Skins(SkinsRequest) returns (SkinsResponse);                  // unary
  rpc WatchSkins(WatchSkinsRequest) returns (stream SkinsResponse); // server-stream
  rpc Styles(StylesRequest) returns (StylesResponse);               // unary
  rpc Wear(WearRequest) returns (WearResponse);                     // unary
  rpc Paint(PaintRequest) returns (PaintResponse);                  // unary
  rpc Tips(TipsRequest) returns (TipsResponse);                     // unary
}
```

### 6.3 Level 2: Core Configuration and Management Services

Full management clients call these services for settings, providers, onboarding, extensions, security, and installation administration. (30 services, 263 RPCs)

#### `icebath.config.v1.ConfigService`

- Proto: `proto/icebath/config/v1/config.proto`
- Summary: Exposes typed setting schemas, client-scoped filtering, dynamic picker options, read and write operations, and live setting change streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Get` | `unary` | `GetRequest` | `GetResponse` |
| `Set` | `unary` | `SetRequest` | `SetResponse` |
| `Options` | `unary` | `OptionsRequest` | `OptionsResponse` |
| `Value` | `unary` | `ValueRequest` | `ValueResponse` |
| `Put` | `unary` | `PutRequest` | `PutResponse` |
| `Unset` | `unary` | `UnsetRequest` | `UnsetResponse` |
| `Files` | `unary` | `FilesRequest` | `FilesResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Show` | `unary` | `ShowRequest` | `ShowResponse` |
| `Read` | `unary` | `ReadRequest` | `ReadResponse` |
| `Write` | `unary` | `WriteRequest` | `WriteResponse` |
| `Seed` | `unary` | `SeedRequest` | `SeedResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `WatchResponse` |

#### `icebath.provider.v1.ProviderService`

- Proto: `proto/icebath/provider/v1/provider.proto`
- Summary: Manages LLM providers, accounts, credentials, model catalogs, timeouts, primary selection guards, and the sign-in flows in section 5.5, built-in and extension-provided.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Specs` | `unary` | `SpecsRequest` | `SpecsResponse` |
| `Models` | `unary` | `ModelsRequest` | `ModelsResponse` |
| `Guard` | `unary` | `GuardRequest` | `GuardResponse` |
| `Allow` | `unary` | `AllowRequest` | `AllowResponse` |
| `SetPrimary` | `unary` | `SetPrimaryRequest` | `SetPrimaryResponse` |
| `Add` | `unary` | `AddRequest` | `AddResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Rename` | `unary` | `RenameRequest` | `RenameResponse` |
| `SetAddress` | `unary` | `SetAddressRequest` | `SetAddressResponse` |
| `Connect` | `unary` | `ConnectRequest` | `ConnectResponse` |
| `RemoveAccount` | `unary` | `RemoveAccountRequest` | `RemoveAccountResponse` |
| `UseAccount` | `unary` | `UseAccountRequest` | `UseAccountResponse` |
| `SetTurns` | `unary` | `SetTurnsRequest` | `SetTurnsResponse` |
| `SetOutside` | `unary` | `SetOutsideRequest` | `SetOutsideResponse` |
| `SetOffered` | `unary` | `SetOfferedRequest` | `SetOfferedResponse` |
| `SetEnabled` | `unary` | `SetEnabledRequest` | `SetEnabledResponse` |
| `Limits` | `unary` | `LimitsRequest` | `LimitsResponse` |
| `SetLimit` | `unary` | `SetLimitRequest` | `SetLimitResponse` |
| `RemoveLimit` | `unary` | `RemoveLimitRequest` | `RemoveLimitResponse` |
| `Usage` | `unary` | `UsageRequest` | `UsageResponse` |
| `Renew` | `unary` | `RenewRequest` | `RenewResponse` |
| `Reset` | `unary` | `ResetRequest` | `ResetResponse` |
| `MoveAccount` | `unary` | `MoveAccountRequest` | `MoveAccountResponse` |
| `RenameAccount` | `unary` | `RenameAccountRequest` | `RenameAccountResponse` |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `KeepKey` | `unary` | `KeepKeyRequest` | `KeepKeyResponse` |
| `SignOut` | `unary` | `SignOutRequest` | `SignOutResponse` |
| `Retired` | `unary` | `RetiredRequest` | `RetiredResponse` |
| `MoveRetired` | `unary` | `MoveRetiredRequest` | `MoveRetiredResponse` |
| `SetDefaultModel` | `unary` | `SetDefaultModelRequest` | `SetDefaultModelResponse` |
| `SetModels` | `unary` | `SetModelsRequest` | `SetModelsResponse` |
| `SetOnExhausted` | `unary` | `SetOnExhaustedRequest` | `SetOnExhaustedResponse` |
| `SetModelTimeouts` | `unary` | `SetModelTimeoutsRequest` | `SetModelTimeoutsResponse` |
| `RemoveModelTimeouts` | `unary` | `RemoveModelTimeoutsRequest` | `RemoveModelTimeoutsResponse` |
| `SignInMethods` | `unary` | `SignInMethodsRequest` | `SignInMethodsResponse` |
| `StartSignIn` | `server-stream` | `StartSignInRequest` | `SignInStep` |
| `AnswerSignIn` | `unary` | `AnswerSignInRequest` | `AnswerSignInResponse` |
| `CancelSignIn` | `unary` | `CancelSignInRequest` | `CancelSignInResponse` |

#### `icebath.setup.v1.SetupService`

- Proto: `proto/icebath/setup/v1/setup.proto`
- Summary: Guides first-run onboarding with server-computed step plans, verification probes, blank-slate previews, and live progress streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Plan` | `unary` | `PlanRequest` | `PlanResponse` |
| `Mark` | `unary` | `MarkRequest` | `PlanResponse` |
| `Prove` | `unary` | `ProveRequest` | `ProveResponse` |
| `Reset` | `unary` | `ResetRequest` | `PlanResponse` |
| `PreviewBlank` | `unary` | `PreviewBlankRequest` | `BlankResponse` |
| `ApplyBlank` | `unary` | `ApplyBlankRequest` | `BlankResponse` |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Start` | `unary` | `StartRequest` | `PlanResponse` |
| `Skip` | `unary` | `SkipRequest` | `SkipResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `StateResponse` |

#### `icebath.setup.v1.ChatAppsService`

- Proto: `proto/icebath/setup/v1/chatapps.proto`
- Summary: Reports chat app connection setup states and catalog metadata for onboarding workflows.
- `Install` installs and turns on the extension of a catalog chat app, so it requires `server.CanLower`, as `ExtensionService.Install` does.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ChatAppsRequest` | `ChatAppsResponse` |
| `Install` | `unary` | `InstallAppRequest` | `InstallAppResponse` |
| `Watch` | `server-stream` | `ChatAppsRequest` | `ChatAppsResponse` |

#### `icebath.tools.v1.ToolService`

- Proto: `proto/icebath/tools/v1/tools.proto`
- Summary: Lists self-describing tools and groups, toggles tool availability, searches tool definitions, and arranges surface toolsets.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Turn` | `unary` | `TurnRequest` | `TurnResponse` |
| `Search` | `unary` | `SearchRequest` | `SearchResponse` |
| `Arrange` | `unary` | `ArrangeRequest` | `ArrangeResponse` |

#### `icebath.plugins.workspace.v1.WorkspaceService`

- Proto: `proto/icebath/plugins/workspace/v1/workspace.proto`
- Summary: Browses, streams, reads, writes, renames, and inspects git state in session workspaces.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Where` | `unary` | `WhereRequest` | `WhereResponse` |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Read` | `unary` | `ReadRequest` | `ReadResponse` |
| `Stream` | `server-stream` | `StreamRequest` | `StreamResponse` |
| `Stat` | `unary` | `StatRequest` | `StatResponse` |
| `Write` | `unary` | `WriteRequest` | `WriteResponse` |
| `Rename` | `unary` | `RenameRequest` | `RenameResponse` |
| `Git` | `unary` | `GitRequest` | `GitResponse` |

#### `icebath.approvals.v1.ApprovalsService`

- Proto: `proto/icebath/approvals/v1/approvals.proto`
- Summary: Evaluates command approval rules, manages allowlist entries, configures approval modes, and toggles session skip state.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Test` | `unary` | `TestRequest` | `TestResponse` |
| `Suggest` | `unary` | `SuggestRequest` | `SuggestResponse` |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Allow` | `unary` | `AllowRequest` | `AllowResponse` |
| `Disallow` | `unary` | `DisallowRequest` | `DisallowResponse` |
| `Change` | `unary` | `ChangeRequest` | `ChangeResponse` |
| `Mode` | `unary` | `ModeRequest` | `ModeResponse` |
| `Skip` | `unary` | `SkipRequest` | `SkipResponse` |

#### `icebath.doctor.v1.DoctorService`

- Proto: `proto/icebath/doctor/v1/doctor.proto`
- Summary: Lists diagnostic checks, streams installation check runs with optional auto-repair, and dismisses findings.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Checks` | `unary` | `ChecksRequest` | `ChecksResponse` |
| `Run` | `server-stream` | `RunRequest` | `RunResponse` |
| `Dismiss` | `unary` | `DismissRequest` | `DismissResponse` |

#### `icebath.status.v1.StatusService`

- Proto: `proto/icebath/status/v1/status.proto`
- Summary: Builds structured installation status reports, plain-text support dumps, and process health snapshots.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Report` | `unary` | `ReportRequest` | `ReportResponse` |
| `Dump` | `unary` | `DumpRequest` | `DumpResponse` |
| `Health` | `unary` | `HealthRequest` | `HealthResponse` |

#### `icebath.extensions.v1.ExtensionService`

- Proto: `proto/icebath/extensions/v1/extensions.proto`
- Summary: Manages profile and project extensions, catalog discovery, security checks, OAuth sign-ins, and event streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Catalog` | `unary` | `CatalogRequest` | `CatalogResponse` |
| `Inspect` | `unary` | `InspectRequest` | `Review` |
| `Update` | `unary` | `UpdateRequest` | `Review` |
| `Install` | `unary` | `InstallRequest` | `InstallResponse` |
| `Cancel` | `unary` | `CancelRequest` | `CancelResponse` |
| `Turn` | `unary` | `TurnRequest` | `TurnResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Verify` | `unary` | `VerifyRequest` | `VerifyResponse` |
| `CheckUpdates` | `unary` | `CheckUpdatesRequest` | `CheckUpdatesResponse` |
| `Restart` | `unary` | `RestartRequest` | `RestartResponse` |
| `Skins` | `unary` | `SkinsRequest` | `SkinsResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `ListResponse` |
| `ShowPack` | `unary` | `ShowPackRequest` | `PackReview` |
| `InstallPack` | `unary` | `InstallPackRequest` | `InstallPackResponse` |
| `CancelPack` | `unary` | `CancelPackRequest` | `CancelPackResponse` |
| `ExportPack` | `unary` | `ExportPackRequest` | `ExportPackResponse` |
| `Packs` | `unary` | `PacksRequest` | `PacksResponse` |
| `RemovePack` | `unary` | `RemovePackRequest` | `RemovePackResponse` |
| `Validate` | `unary` | `ValidateRequest` | `ValidateResponse` |
| `Projects` | `unary` | `ProjectsRequest` | `ProjectsResponse` |
| `AllowProject` | `unary` | `ProjectExtensionRequest` | `ProjectExtensionResponse` |
| `TurnProject` | `unary` | `TurnProjectRequest` | `ProjectExtensionResponse` |
| `ForgetProject` | `unary` | `ProjectExtensionRequest` | `ProjectExtensionResponse` |
| `SetProjectSetting` | `unary` | `SetProjectSettingRequest` | `ProjectExtensionResponse` |
| `UpdateAll` | `unary` | `UpdateAllRequest` | `UpdateAllResponse` |
| `IdleTasks` | `unary` | `IdleTasksRequest` | `IdleTasksResponse` |
| `PauseIdleTask` | `unary` | `PauseIdleTaskRequest` | `IdleTaskState` |
| `SignIns` | `unary` | `SignInsRequest` | `SignInsResponse` |
| `SignIn` | `server-stream` | `SignInRequest` | `SignInStep` |
| `CompleteSignIn` | `unary` | `CompleteSignInRequest` | `CompleteSignInResponse` |
| `CancelSignIn` | `unary` | `CancelSignInRequest` | `CancelSignInResponse` |
| `RefreshSignIn` | `unary` | `SignInGrantRequest` | `ExtensionSignIn` |
| `SignOut` | `unary` | `SignInGrantRequest` | `ExtensionSignIn` |
| `Events` | `server-stream` | `EventsRequest` | `ExtensionEvent` |
| `Presence` | `unary` | `PresenceRequest` | `PresenceResponse` |
| `Onboarding` | `unary` | `OnboardingRequest` | `PresenceResponse` |

#### `icebath.extensions.v1.WidgetService`

- Proto: `proto/icebath/extensions/v1/widgets.proto`
- Summary: Lists the built-in and extension widgets and drives one through open, keypress, tick, and render. A widget is a character grid of styled text lines and inline pictures, and this service is the only one that carries the widget RPCs.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `WidgetsRequest` | `WidgetsResponse` |
| `Open` | `unary` | `OpenWidgetRequest` | `OpenWidgetResponse` |
| `Press` | `unary` | `PressWidgetRequest` | `PressWidgetResponse` |
| `Tick` | `unary` | `TickWidgetRequest` | `TickWidgetResponse` |
| `Render` | `unary` | `RenderWidgetRequest` | `RenderWidgetResponse` |

#### `icebath.memory.v1.MemoryService`

- Proto: `proto/icebath/memory/v1/memory.proto`
- Summary: Manages persistent agent memory notes, external memory backends, and pending memory write approvals.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Add` | `unary` | `AddRequest` | `ChangeResponse` |
| `Edit` | `unary` | `EditRequest` | `ChangeResponse` |
| `Remove` | `unary` | `RemoveRequest` | `ChangeResponse` |
| `Approve` | `unary` | `PendingRequest` | `ChangeResponse` |
| `Reject` | `unary` | `PendingRequest` | `ChangeResponse` |
| `Journey` | `unary` | `JourneyRequest` | `JourneyResponse` |
| `Node` | `unary` | `NodeRequest` | `NodeResponse` |
| `EditNode` | `unary` | `EditNodeRequest` | `ChangeResponse` |
| `DeleteNode` | `unary` | `NodeRequest` | `ChangeResponse` |
| `Reset` | `unary` | `ResetRequest` | `ResetResponse` |
| `Setup` | `unary` | `SetupRequest` | `SetupResponse` |

#### `icebath.secrets.v1.SecretService`

- Proto: `proto/icebath/secrets/v1/secrets.proto`
- Summary: Manages external secret store integrations, secret resolution, and profile variable bindings.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Sources` | `unary` | `SourcesRequest` | `SourcesResponse` |
| `Reload` | `unary` | `ReloadRequest` | `SourcesResponse` |
| `Switch` | `unary` | `SwitchRequest` | `ChangeResponse` |
| `Bind` | `unary` | `BindRequest` | `ChangeResponse` |
| `Unbind` | `unary` | `UnbindRequest` | `ChangeResponse` |
| `Reorder` | `unary` | `ReorderRequest` | `ChangeResponse` |
| `Forget` | `unary` | `ForgetRequest` | `ChangeResponse` |
| `Preview` | `unary` | `PreviewRequest` | `PreviewResponse` |

#### `icebath.vault.v1.VaultService`

- Proto: `proto/icebath/vault/v1/vault.proto`
- Summary: Manages encrypted autofill vault items stored locally or in external password managers.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Add` | `unary` | `AddRequest` | `AddResponse` |
| `Item` | `unary` | `ItemRequest` | `ItemResponse` |
| `Change` | `unary` | `ChangeRequest` | `AddResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `SetSource` | `unary` | `SetSourceRequest` | `SetSourceResponse` |
| `MoveKey` | `unary` | `MoveKeyRequest` | `Key` |
| `Unlock` | `unary` | `UnlockRequest` | `UnlockResponse` |
| `Lock` | `unary` | `LockRequest` | `LockResponse` |

#### `icebath.speech.v1.SpeechService`

- Proto: `proto/icebath/speech/v1/speech.proto`
- Summary: Manages speech synthesis, audio transcription, live voice recognition, wake word settings, and active voice provider selection.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Voice` | `unary` | `VoiceRequest` | `VoiceReply` |
| `Speak` | `server-stream` | `SpeakRequest` | `Audio` |
| `Transcribe` | `unary` | `TranscribeRequest` | `Transcript` |
| `Listen` | `server-stream` | `ListenRequest` | `Heard` |
| `Feed` | `unary` | `FeedRequest` | `FeedReply` |
| `Lease` | `unary` | `LeaseRequest` | `LeaseReply` |
| `Arm` | `server-stream` | `ArmRequest` | `Armed` |
| `Disarm` | `unary` | `DisarmRequest` | `WakeReply` |
| `PauseWake` | `unary` | `WakeHolder` | `WakeReply` |
| `ResumeWake` | `unary` | `WakeHolder` | `WakeReply` |
| `FeedWake` | `unary` | `FeedWakeRequest` | `WakeReply` |
| `WakeStatus` | `unary` | `WakeStatusRequest` | `WakeStatusReply` |
| `Direct` | `unary` | `DirectRequest` | `DirectReply` |
| `Talk` | `unary` | `TalkRequest` | `TalkReply` |
| `Converse` | `unary` | `ConverseRequest` | `ConverseReply` |
| `Services` | `unary` | `ServicesRequest` | `ServicesReply` |
| `AddProgram` | `unary` | `AddProgramRequest` | `ProgramReply` |
| `ChangeProgram` | `unary` | `ChangeProgramRequest` | `ProgramReply` |
| `RemoveProgram` | `unary` | `RemoveProgramRequest` | `ProgramReply` |
| `Microphones` | `unary` | `MicrophonesRequest` | `MicrophonesReply` |
| `Values` | `unary` | `ValuesRequest` | `ValuesReply` |
| `Choose` | `unary` | `ChooseRequest` | `ChooseResponse` |
| `SetWake` | `unary` | `SetWakeRequest` | `SetWakeResponse` |

#### `icebath.terminal.v1.ProcessService`

- Proto: `proto/icebath/terminal/v1/terminal.proto`
- Summary: Lists, inspects, tails, and stops profile-scoped background processes started by agent commands.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Kill` | `unary` | `KillRequest` | `KillResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Follow` | `server-stream` | `FollowRequest` | `FollowResponse` |

#### `icebath.terminal.v1.BackendService`

- Proto: `proto/icebath/terminal/v1/terminal.proto`
- Summary: Inspects, prepares, and selects terminal execution backends for command sandboxing.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Backends` | `unary` | `BackendsRequest` | `BackendsResponse` |
| `Prepare` | `server-stream` | `PrepareRequest` | `PrepareResponse` |
| `Use` | `unary` | `UseRequest` | `UseResponse` |

#### `icebath.plugins.web.v1.WebService`

- Proto: `proto/icebath/plugins/web/v1/web.proto`
- Summary: Lists available web search and extraction backends and selects the active backend plan.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Choose` | `unary` | `ChooseRequest` | `ChooseResponse` |

#### `icebath.plugins.generate.v1.GenerateService`

- Proto: `proto/icebath/plugins/generate/v1/generate.proto`
- Summary: Lists and configures image and video generation providers and default generation settings.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Models` | `unary` | `ModelsRequest` | `ModelsResponse` |
| `Choose` | `unary` | `ChooseRequest` | `ChooseResponse` |
| `Videos` | `unary` | `VideosRequest` | `ChooseResponse` |
| `Generate` | `unary` | `GenerateRequest` | `GenerateResponse` |
| `Render` | `unary` | `RenderRequest` | `RenderResponse` |

#### `icebath.install.v1.DaemonService`

- Proto: `proto/icebath/install/v1/install.proto`
- Summary: Installs, starts, stops, restarts, and monitors the background server daemon for the settings directory.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Report` | `unary` | `ReportRequest` | `ReportResponse` |
| `Install` | `unary` | `InstallRequest` | `InstallResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Start` | `unary` | `StartRequest` | `StartResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Restart` | `unary` | `RestartRequest` | `RestartResponse` |
| `Purposes` | `unary` | `PurposesRequest` | `PurposesResponse` |
| `Ticket` | `unary` | `TicketRequest` | `TicketResponse` |

#### `icebath.packages.v1.PackageService`

- Proto: `proto/icebath/packages/v1/packages.proto`
- Summary: Manages shared binary runtimes and Python package sets on the server machine.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Install` | `server-stream` | `InstallRequest` | `Event` |
| `Remove` | `server-stream` | `RemoveRequest` | `Event` |
| `Check` | `server-stream` | `CheckRequest` | `Event` |
| `Updates` | `unary` | `UpdatesRequest` | `UpdatesResponse` |
| `Update` | `server-stream` | `UpdateRequest` | `Event` |
| `Pin` | `server-stream` | `PinRequest` | `Event` |
| `Clean` | `server-stream` | `CleanRequest` | `Event` |
| `Env` | `unary` | `EnvRequest` | `EnvResponse` |
| `History` | `unary` | `HistoryRequest` | `HistoryResponse` |
| `Log` | `unary` | `LogRequest` | `LogResponse` |
| `Verify` | `unary` | `VerifyRequest` | `VerifyResponse` |
| `Environment` | `server-stream` | `EnvironmentRequest` | `Event` |
| `Resolve` | `unary` | `ResolveRequest` | `ResolveResponse` |

#### `icebath.backup.v1.BackupService`

- Proto: `proto/icebath/backup/v1/backup.proto`
- Summary: Creates, verifies, inspects, restores, and deletes signed profile backup archives and snapshots.
- Reach: archives and snapshots hold every profile on the server, and `profiles` in a request is no field the server confines, so every RPC refuses a profile-scoped connection (`server.Scoped`) with `CodePermissionDenied`.
- Guard: `Restore` requires `server.CanLower`. A client connected for every profile uses the whole service wherever it runs, a frontend on another computer included. The `/backup` and `/snapshot` commands keep restoring, removing, pruning, mending, and `create --to` to an icebath client or the command line, and refuse them from a chat app.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Archives` | `unary` | `ArchivesRequest` | `ArchivesResponse` |
| `Create` | `server-stream` | `CreateRequest` | `Event` |
| `Verify` | `server-stream` | `VerifyRequest` | `Event` |
| `Restore` | `server-stream` | `RestoreRequest` | `Event` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Prune` | `unary` | `PruneRequest` | `PruneResponse` |
| `Snapshots` | `unary` | `SnapshotsRequest` | `SnapshotsResponse` |
| `Snapshot` | `unary` | `SnapshotRequest` | `SnapshotResponse` |
| `RemoveSnapshot` | `unary` | `RemoveSnapshotRequest` | `RemoveSnapshotResponse` |
| `PruneSnapshots` | `unary` | `PruneSnapshotsRequest` | `PruneSnapshotsResponse` |
| `Contents` | `unary` | `ContentsRequest` | `ContentsResponse` |
| `Check` | `server-stream` | `CheckRequest` | `Event` |

#### `icebath.migrate.v1.MigrateService`

- Proto: `proto/icebath/migrate/v1/migrate.proto`
- Summary: Scans, previews, and migrates configuration data from external agent tools into icebath profiles.
- Host only: finding, reading from, comparing with, or renaming the other app's files happens on the machine running the server, so `Again`, `Clean`, `Imports` with `look` set, and a `Plan` or `Apply` that reads that machine answer only a caller for which `server.Here(ctx)` holds (an in-process caller, or a local ticketed connection with `PurposeInteractive` and `ScopeHost`), and refuse any other caller with `CodePermissionDenied`. A `Plan` or `Apply` reads nothing there when its `ask` carries pasted `text` for a source with `pasted` set and names no folder in a `values` field whose `folder` is set; any caller may plan and apply such an import, and for a caller that is not `server.Here` every item of it that names a folder or file of that machine (a skill folder the export lists, session files, a project folder for an instruction file) is planned with `state` refused and a `why` naming the path, before anything reads it; a bot skill that lists instructions as well as a folder comes from its instructions for such a caller, and the export is not compared with that machine's copy of the other app either (such as the Grok Bot app's cache of bots it would note as missing from the export). `Sources` lists the sources to any caller; their `places` are the folders found by searching that machine for a caller for which `server.Here` holds, and for any other caller only the places the profile's import record names, so it still sees and can undo what was imported. A place of the record is listed, with `last` its newest import that is not undone, while any import from it is not undone, also when its newest import was undone and the one before it was not. `Imports` without `look` lists the profile's import record to any caller that reaches the profile, and `Undo`, which works from the profile's import record and snapshot, answers any caller that reaches the profile. `Again` of an import of pasted `text` (its `place` is empty) fails with `CodeFailedPrecondition`, since the export is kept nowhere to read again; paste it again instead.
- Reach: `ask.into` names the profile an import goes into outside the request's `profile` field, so `Plan` and `Apply` refuse an `into` the connection does not reach (`server.Reaches`) with `CodePermissionDenied`.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Sources` | `unary` | `SourcesRequest` | `SourcesResponse` |
| `Plan` | `unary` | `PlanRequest` | `PlanResponse` |
| `Apply` | `server-stream` | `ApplyRequest` | `ApplyResponse` |
| `Again` | `server-stream` | `AgainRequest` | `ApplyResponse` |
| `Undo` | `server-stream` | `UndoRequest` | `ApplyResponse` |
| `Clean` | `unary` | `CleanRequest` | `CleanResponse` |
| `Imports` | `unary` | `ImportsRequest` | `ImportsResponse` |

#### `icebath.logs.v1.LogsService`

- Proto: `proto/icebath/logs/v1/logs.proto`
- Summary: Lists available profile log files, reads recent filtered records, and tails live log streams.
- Reach: the shared logs in the settings folder's `logs` folder hold the records of every profile, so a profile-scoped connection (`server.Scoped`) gets only the files inside its profile's folder: `Files` lists only those paths, `Read` and `Follow` read only those paths of a log that has files in both places, and refuse a log with none inside the profile folder (such as `crash`) with `CodePermissionDenied`. `/logs` from a client app on such a connection reads the same files.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Files` | `unary` | `FilesRequest` | `FilesResponse` |
| `Read` | `unary` | `ReadRequest` | `ReadResponse` |
| `Follow` | `server-stream` | `FollowRequest` | `FollowResponse` |

#### `icebath.debug.v1.DebugService`

- Proto: `proto/icebath/debug/v1/debug.proto`
- Summary: Collects masked debug reports, shares report parts to paste services, and manages pending paste deletions.
- Reach: a full report (`Collect` with `full`) for a profile-scoped connection (`server.Scoped`) holds only the logs inside that profile's folder, never the shared logs, crash reports or update log, which hold the records of every profile. `/debug full` and `/debug local` from such a connection give the same report, and `/debug full` from a chat holds only the logs inside the profile's folder as well, as `/logs` reads only those there.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Collect` | `unary` | `CollectRequest` | `CollectResponse` |
| `Share` | `unary` | `ShareRequest` | `ShareResponse` |
| `Delete` | `unary` | `DeleteRequest` | `DeleteResponse` |
| `Pending` | `unary` | `PendingRequest` | `PendingResponse` |

#### `icebath.security.v1.SecurityService`

- Proto: `proto/icebath/security/v1/security.proto`
- Summary: Runs profile security audits, fetches saved reports, repairs findings, and dismisses accepted risks.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Audit` | `unary` | `AuditRequest` | `AuditResponse` |
| `Report` | `unary` | `ReportRequest` | `ReportResponse` |
| `Repair` | `unary` | `RepairRequest` | `RepairResponse` |
| `Dismiss` | `unary` | `DismissRequest` | `DismissResponse` |

#### `icebath.monitoring.v1.MonitoringService`

- Proto: `proto/icebath/monitoring/v1/monitoring.proto`
- Summary: Reports OpenTelemetry export status, in-process metrics, recent telemetry events, test exports, and scrape tokens.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Overview` | `unary` | `OverviewRequest` | `OverviewResponse` |
| `Measures` | `unary` | `MeasuresRequest` | `MeasuresResponse` |
| `Events` | `unary` | `EventsRequest` | `EventsResponse` |
| `Test` | `unary` | `TestRequest` | `TestResponse` |
| `Token` | `unary` | `TokenRequest` | `TokenResponse` |

#### `icebath.shellpath.v1.ShellPathService`

- Proto: `proto/icebath/shellpath/v1/shellpath.proto`
- Summary: Audits and repairs shell PATH entries and CLI completion scripts on the server host. `SetUp` edits that computer's shell
  startup files, which belong to every profile, so it refuses a profile-scoped connection (`server.Scoped`) with
  `CodePermissionDenied`; a client connected for every profile sets it up wherever it runs. `ReportResponse.here` is true when the
  client runs on the server host: in-process, or a local program with a control-channel ticket (`server.Local`).

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Report` | `unary` | `ReportRequest` | `ReportResponse` |
| `SetUp` | `unary` | `SetUpRequest` | `SetUpResponse` |

#### `icebath.uninstall.v1.UninstallService`

- Proto: `proto/icebath/uninstall/v1/uninstall.proto`
- Summary: Plans and executes icebath uninstallation on the server host with hostname confirmation.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Plan` | `unary` | `PlanRequest` | `PlanResponse` |
| `Run` | `server-stream` | `RunRequest` | `Event` |

#### `icebath.prompt.v1.PromptService`

- Proto: `proto/icebath/prompt/v1/prompt.proto`
- Summary: Measures byte and character sizes for system prompts and tool schemas before starting a session.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Size` | `unary` | `SizeRequest` | `SizeResponse` |

### 6.4 Level 3: Optional Plugin, Automation, Companion, and Transport Services

Optional domain plugins, automation runners, companion tools, and messaging transports implement these services. (44 services, 431 RPCs)

#### `icebath.botdesktop.v1.DesktopService`

- Proto: `proto/icebath/botdesktop/v1/botdesktop.proto`
- Summary: Manages profile bot desktop screens, input events, control leases, thumbnails, and live screen streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `Screen` |
| `Start` | `unary` | `StartRequest` | `Screen` |
| `Stop` | `unary` | `StopRequest` | `StopReply` |
| `Thumbnail` | `unary` | `ThumbnailRequest` | `ThumbnailReply` |
| `Take` | `unary` | `TakeRequest` | `Lease` |
| `Release` | `unary` | `ReleaseRequest` | `Lease` |
| `Install` | `server-stream` | `InstallRequest` | `InstallEvent` |
| `Password` | `unary` | `PasswordRequest` | `PasswordReply` |
| `Switch` | `unary` | `SwitchRequest` | `SwitchReply` |
| `Watch` | `server-stream` | `WatchRequest` | `Change` |
| `View` | `bidi-stream` | `ViewInput` | `ViewOutput` |
| `Observe` | `unary` | `ObserveRequest` | `ObserveReply` |

#### `icebath.diagnostics.v1.DiagnosticsService`

- Proto: `proto/icebath/diagnostics/v1/diagnostics.proto`
- Summary: Captures Go heap dumps and CPU profiles on the server process and lists saved dump files.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `HeapDump` | `unary` | `HeapDumpRequest` | `HeapDumpResponse` |
| `Dumps` | `unary` | `DumpsRequest` | `DumpsResponse` |
| `CpuProfile` | `unary` | `CpuProfileRequest` | `CpuProfileResponse` |

#### `icebath.gateway.access.v1.AccessService`

- Proto: `proto/icebath/gateway/access/v1/access.proto`
- Summary: Manages messaging platform pairing codes, approved chat senders, and access policies for a profile.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Approve` | `unary` | `ApproveRequest` | `PersonResponse` |
| `Deny` | `unary` | `DenyRequest` | `DenyResponse` |
| `Add` | `unary` | `PersonRequest` | `PersonResponse` |
| `Revoke` | `unary` | `PersonRequest` | `RevokeResponse` |
| `Block` | `unary` | `PersonRequest` | `PersonResponse` |
| `Unblock` | `unary` | `PersonRequest` | `PersonResponse` |
| `Clear` | `unary` | `ClearRequest` | `ClearResponse` |

#### `icebath.gateway.v1.GatewayService`

- Proto: `proto/icebath/gateway/v1/gateway.proto`
- Summary: Manages chat app gateway connections, runtime controls, and configuration status for a profile.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Reconnect` | `unary` | `ReconnectRequest` | `ReconnectResponse` |
| `Turn` | `unary` | `TurnRequest` | `TurnResponse` |
| `Chats` | `unary` | `ChatsRequest` | `ChatsResponse` |
| `Handoff` | `unary` | `HandoffRequest` | `HandoffResponse` |
| `HandoffState` | `unary` | `HandoffStateRequest` | `HandoffStateResponse` |
| `HandoffFail` | `unary` | `HandoffFailRequest` | `HandoffFailResponse` |
| `Mute` | `unary` | `MuteRequest` | `MuteResponse` |
| `Pause` | `unary` | `PauseRequest` | `PauseResponse` |

#### `icebath.machine.v1.MachineService`

- Proto: `proto/icebath/machine/v1/machine.proto`
- Summary: Reports hardware, OS, and environment facts about the machine hosting the server.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Facts` | `unary` | `FactsRequest` | `FactsResponse` |

#### `icebath.peers.v1.PeersService`

- Proto: `proto/icebath/peers/v1/peers.proto`
- Summary: Configures peer icebath servers, checks peer connectivity, and dispatches or monitors remote peer runs.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Save` | `unary` | `SaveRequest` | `SaveResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Run` | `unary` | `RunRequest` | `RunResponse` |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.batch.v1.BatchService`

- Proto: `proto/icebath/plugins/batch/v1/batch.proto`
- Summary: Starts, monitors, pauses, resumes, and removes batch evaluation runs over dataset rows.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Get` | `unary` | `NameRequest` | `GetResponse` |
| `Rows` | `unary` | `RowsRequest` | `RowsResponse` |
| `Start` | `unary` | `StartRequest` | `BatchResponse` |
| `Stop` | `unary` | `NameRequest` | `ChangeResponse` |
| `Continue` | `unary` | `NameRequest` | `BatchResponse` |
| `Remove` | `unary` | `NameRequest` | `ChangeResponse` |

#### `icebath.plugins.bitwarden.v1.BitwardenService`

- Proto: `proto/icebath/plugins/bitwarden/v1/bitwarden.proto`
- Summary: Manages Bitwarden Secrets Manager integration, token status, and project setup through the `bws` CLI.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Validate` | `unary` | `ValidateRequest` | `ValidateResponse` |
| `SaveToken` | `unary` | `SaveTokenRequest` | `SaveTokenResponse` |
| `Projects` | `unary` | `ProjectsRequest` | `ProjectsResponse` |
| `Setup` | `unary` | `SetupRequest` | `Preview` |
| `Token` | `unary` | `TokenRequest` | `TokenResponse` |

#### `icebath.plugins.bots.v1.BotsService`

- Proto: `proto/icebath/plugins/bots/v1/bots.proto`
- Summary: Manages local and peer bot rosters, bot conversations, asynchronous deliveries, and outbox queues.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Roster` | `unary` | `RosterRequest` | `RosterResponse` |
| `Bot` | `unary` | `BotRequest` | `BotResponse` |
| `Add` | `unary` | `AddRequest` | `AddResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Chat` | `unary` | `ChatRequest` | `ChatResponse` |
| `Fresh` | `unary` | `FreshRequest` | `FreshResponse` |
| `Send` | `unary` | `SendRequest` | `SendResponse` |
| `Messages` | `unary` | `MessagesRequest` | `MessagesResponse` |
| `Message` | `unary` | `MessageRequest` | `MessageResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Resend` | `unary` | `ResendRequest` | `ResendResponse` |
| `Unpause` | `unary` | `UnpauseRequest` | `UnpauseResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |
| `Deliveries` | `unary` | `DeliveriesRequest` | `DeliveriesResponse` |
| `Sync` | `unary` | `SyncRequest` | `SyncResponse` |
| `Drain` | `unary` | `DrainRequest` | `DrainResponse` |
| `Outbox` | `server-stream` | `OutboxRequest` | `OutboxResponse` |
| `Reply` | `unary` | `ReplyRequest` | `ReplyResponse` |
| `Deliver` | `unary` | `DeliverRequest` | `DeliverResponse` |

#### `icebath.plugins.camofox.v1.CamofoxService`

- Proto: `proto/icebath/plugins/camofox/v1/camofox.proto`
- Summary: Reports status and saves the server URL and API key for the `camofox-browser` automation server.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Setup` | `unary` | `SetupRequest` | `SetupResponse` |

#### `icebath.plugins.checkpoints.v1.CheckpointService`

- Proto: `proto/icebath/plugins/checkpoints/v1/checkpoints.proto`
- Summary: Lists, diffs, restores, and prunes workspace file checkpoints recorded during agent sessions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Diff` | `unary` | `DiffRequest` | `DiffResponse` |
| `Restore` | `unary` | `RestoreRequest` | `RestoreResponse` |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Prune` | `unary` | `PruneRequest` | `PruneResponse` |
| `Clear` | `unary` | `ClearRequest` | `ClearResponse` |
| `ClearLegacy` | `unary` | `ClearLegacyRequest` | `ClearLegacyResponse` |

#### `icebath.plugins.codexappserver.v1.CodexAppService`

- Proto: `proto/icebath/plugins/codexappserver/v1/codexappserver.proto`
- Summary: Manages the Codex app server transport backend, binary installation, and Codex authentication state.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Use` | `unary` | `UseRequest` | `UseResponse` |
| `Install` | `unary` | `InstallRequest` | `InstallResponse` |
| `Account` | `unary` | `AccountRequest` | `AccountResponse` |
| `SignIn` | `unary` | `SignInRequest` | `SignInResponse` |
| `SignOut` | `unary` | `SignOutRequest` | `SignOutResponse` |
| `Extras` | `unary` | `ExtrasRequest` | `ExtrasResponse` |

#### `icebath.plugins.computeruse.v1.ComputerUseService`

- Proto: `proto/icebath/plugins/computeruse/v1/computeruse.proto`
- Summary: Reports status, diagnostics, and macOS privacy permissions for the host computer-use driver.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `server-stream` | `StatusRequest` | `Event` |
| `Doctor` | `server-stream` | `DoctorRequest` | `Event` |
| `Permissions` | `server-stream` | `PermissionsRequest` | `Event` |
| `Grant` | `server-stream` | `GrantRequest` | `Event` |
| `Drivers` | `unary` | `DriversRequest` | `DriversResponse` |

#### `icebath.plugins.connector.v1.ConnectorService`

- Proto: `proto/icebath/plugins/connector/v1/connector.proto`
- Summary: Manages relay connector pairing codes, linked chat accounts, and connector link status. The connector admits each account it links before delivery, so the profile's allowlist and pairing do not apply to it: from a chat app, `/connector link` and `/connector unlink` run only for an approver in a direct chat with the bot, as `/pairing` does there.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `RequestLink` | `unary` | `RequestLinkRequest` | `RequestLinkResponse` |
| `LinkState` | `unary` | `LinkStateRequest` | `LinkStateResponse` |
| `Unlink` | `unary` | `UnlinkRequest` | `UnlinkResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.cron.v1.CronService`

- Proto: `proto/icebath/plugins/cron/v1/cron.proto`
- Summary: Manages scheduled cron jobs, job blueprints, run outputs, job notes, job suggestions, and scheduler heartbeat status.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Save` | `unary` | `SaveRequest` | `SaveResponse` |
| `Pause` | `unary` | `JobRequest` | `JobResponse` |
| `Resume` | `unary` | `JobRequest` | `JobResponse` |
| `Remove` | `unary` | `JobRequest` | `JobResponse` |
| `Run` | `unary` | `RunRequest` | `JobResponse` |
| `Cancel` | `unary` | `JobRequest` | `JobResponse` |
| `Outputs` | `unary` | `JobRequest` | `OutputsResponse` |
| `Output` | `unary` | `OutputRequest` | `OutputResponse` |
| `Notes` | `unary` | `JobRequest` | `NotesResponse` |
| `Note` | `unary` | `NoteRequest` | `NotesResponse` |
| `Blueprints` | `unary` | `BlueprintsRequest` | `BlueprintsResponse` |
| `Fill` | `unary` | `FillRequest` | `SaveResponse` |
| `Suggestions` | `unary` | `SuggestionsRequest` | `SuggestionsResponse` |
| `Accept` | `unary` | `SuggestionRequest` | `SaveResponse` |
| `Dismiss` | `unary` | `SuggestionRequest` | `DismissResponse` |
| `Preview` | `unary` | `PreviewRequest` | `PreviewResponse` |
| `Incidents` | `unary` | `IncidentsRequest` | `IncidentsResponse` |
| `Ack` | `unary` | `AckRequest` | `AckResponse` |
| `Lift` | `unary` | `LiftRequest` | `LiftResponse` |
| `Inbox` | `unary` | `InboxRequest` | `InboxResponse` |
| `MarkInbox` | `unary` | `MarkInboxRequest` | `MarkInboxResponse` |
| `Tick` | `unary` | `TickRequest` | `TickResponse` |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Doctor` | `unary` | `DoctorRequest` | `DoctorResponse` |
| `Catalog` | `unary` | `CatalogRequest` | `CatalogResponse` |
| `ClearSuggestions` | `unary` | `ClearSuggestionsRequest` | `ClearSuggestionsResponse` |

#### `icebath.plugins.curator.v1.CuratorService`

- Proto: `proto/icebath/plugins/curator/v1/curator.proto`
- Summary: Curates agent-authored skills by tracking stale entries, archiving expired skills, and consolidating overlaps.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Run` | `server-stream` | `RunRequest` | `RunEvent` |
| `Stop` | `unary` | `StopRequest` | `ChangeResponse` |
| `Pause` | `unary` | `PauseRequest` | `ChangeResponse` |
| `Pin` | `unary` | `PinRequest` | `ChangeResponse` |
| `Lock` | `unary` | `LockRequest` | `ChangeResponse` |
| `Adopt` | `unary` | `SkillRequest` | `ChangeResponse` |
| `Archive` | `unary` | `SkillRequest` | `ChangeResponse` |
| `Restore` | `unary` | `SkillRequest` | `ChangeResponse` |
| `Undo` | `unary` | `UndoRequest` | `ChangeResponse` |
| `Prune` | `unary` | `PruneRequest` | `PruneResponse` |
| `Purge` | `unary` | `PruneRequest` | `PruneResponse` |
| `Changes` | `unary` | `ChangesRequest` | `ChangesResponse` |
| `Revert` | `unary` | `RevertRequest` | `ChangeResponse` |
| `Snapshots` | `unary` | `SnapshotsRequest` | `SnapshotsResponse` |
| `SnapshotDiff` | `unary` | `SnapshotRequest` | `SnapshotDiffResponse` |
| `RestoreSnapshot` | `unary` | `RestoreSnapshotRequest` | `ChangeResponse` |
| `RemoveSnapshot` | `unary` | `SnapshotRequest` | `ChangeResponse` |
| `TakeSnapshot` | `unary` | `TakeSnapshotRequest` | `ChangeResponse` |

#### `icebath.plugins.design.v1.DesignService`

- Proto: `proto/icebath/plugins/design/v1/design.proto`
- Summary: Configures design packs, the Impeccable design engine binary, and Hallmark lint placement.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Pack` | `unary` | `PackRequest` | `PackResponse` |
| `Engine` | `unary` | `EngineRequest` | `EngineResponse` |
| `Lint` | `unary` | `LintRequest` | `LintResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.diskcleanup.v1.DiskCleanupService`

- Proto: `proto/icebath/plugins/diskcleanup/v1/diskcleanup.proto`
- Summary: Tracks temporary artifact paths, previews cleanup actions, and deletes expired directories.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Run` | `unary` | `RunRequest` | `RunResponse` |
| `Track` | `unary` | `TrackRequest` | `TrackResponse` |
| `Forget` | `unary` | `ForgetRequest` | `ForgetResponse` |
| `Delete` | `unary` | `DeleteRequest` | `RunResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.egress.v1.EgressService`

- Proto: `proto/icebath/plugins/egress/v1/egress.proto`
- Summary: Manages the `iron-proxy` TLS-intercepting egress firewall and placeholder token substitutions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Turn` | `server-stream` | `TurnRequest` | `TurnEvent` |
| `Start` | `unary` | `StartRequest` | `StartResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Reload` | `unary` | `ReloadRequest` | `ReloadResponse` |
| `Text` | `unary` | `TextRequest` | `TextResponse` |

#### `icebath.plugins.googlemeet.v1.MeetService`

- Proto: `proto/icebath/plugins/googlemeet/v1/googlemeet.proto`
- Summary: Controls Google Meet call attendance, spoken TTS audio, live transcripts, and Google authentication.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `NodeRequest` | `StatusResponse` |
| `Join` | `unary` | `JoinRequest` | `CallResponse` |
| `Leave` | `unary` | `NodeRequest` | `CallResponse` |
| `Say` | `unary` | `SayRequest` | `SaidResponse` |
| `Transcript` | `unary` | `TranscriptRequest` | `TranscriptResponse` |
| `Calls` | `unary` | `NodeRequest` | `CallsResponse` |
| `SignIn` | `unary` | `ProfileRequest` | `SignInResponse` |
| `SignedIn` | `unary` | `ProfileRequest` | `SignInResponse` |
| `SignOut` | `unary` | `ProfileRequest` | `SignInResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.hooks.v1.HooksService`

- Proto: `proto/icebath/plugins/hooks/v1/hooks.proto`
- Summary: Lists, edits, approves, validates, and test-fires profile shell hooks and outbound hooks.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Add` | `unary` | `AddRequest` | `ChangeResponse` |
| `Edit` | `unary` | `EditRequest` | `ChangeResponse` |
| `Remove` | `unary` | `RemoveRequest` | `ChangeResponse` |
| `Allow` | `unary` | `AllowRequest` | `ChangeResponse` |
| `Revoke` | `unary` | `RevokeRequest` | `ChangeResponse` |
| `Test` | `unary` | `TestRequest` | `TestResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Accept` | `unary` | `AcceptRequest` | `AcceptResponse` |
| `AddWebhook` | `unary` | `AddWebhookRequest` | `ChangeResponse` |
| `EditWebhook` | `unary` | `EditWebhookRequest` | `ChangeResponse` |
| `RemoveWebhook` | `unary` | `RemoveWebhookRequest` | `ChangeResponse` |
| `TestWebhook` | `unary` | `TestWebhookRequest` | `TestWebhookResponse` |
| `AllowFolder` | `unary` | `FolderRequest` | `ChangeResponse` |
| `RevokeFolder` | `unary` | `FolderRequest` | `ChangeResponse` |
| `SwitchFolder` | `unary` | `SwitchFolderRequest` | `ChangeResponse` |
| `TestFolder` | `unary` | `TestFolderRequest` | `TestResponse` |

#### `icebath.plugins.kanban.v1.KanbanService`

- Proto: `proto/icebath/plugins/kanban/v1/kanban.proto`
- Summary: Manages local kanban boards, task cards, comments, agent assignments, and board event streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Boards` | `unary` | `BoardsRequest` | `BoardsResponse` |
| `SaveBoard` | `unary` | `SaveBoardRequest` | `BoardsResponse` |
| `UseBoard` | `unary` | `UseBoardRequest` | `BoardsResponse` |
| `RemoveBoard` | `unary` | `RemoveBoardRequest` | `BoardsResponse` |
| `Tasks` | `unary` | `TasksRequest` | `TasksResponse` |
| `Task` | `unary` | `TaskRequest` | `TaskResponse` |
| `Save` | `unary` | `SaveRequest` | `TaskResponse` |
| `Move` | `unary` | `MoveRequest` | `TaskResponse` |
| `Comment` | `unary` | `CommentRequest` | `TaskResponse` |
| `Assign` | `unary` | `AssignRequest` | `TaskResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Events` | `unary` | `EventsRequest` | `EventsResponse` |
| `WatchEvents` | `server-stream` | `WatchEventsRequest` | `EventsResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.langfuse.v1.LangfuseService`

- Proto: `proto/icebath/plugins/langfuse/v1/langfuse.proto`
- Summary: Configures Langfuse trace export, tests connectivity, and flushes queued telemetry traces.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `ProfileRequest` | `StatusResponse` |
| `Switch` | `unary` | `SwitchRequest` | `ChangeResponse` |
| `Test` | `unary` | `ProfileRequest` | `TestResponse` |
| `Flush` | `unary` | `ProfileRequest` | `ChangeResponse` |

#### `icebath.plugins.lines.v1.LineService`

- Proto: `proto/icebath/plugins/lines/v1/lines.proto`
- Summary: Executes user shell commands prefixed with `!` in the session directory and lists command history.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Run` | `server-stream` | `RunRequest` | `RunEvent` |
| `List` | `unary` | `ListRequest` | `ListResponse` |

#### `icebath.plugins.llamacpp.v1.LocalModelsService`

- Proto: `proto/icebath/plugins/llamacpp/v1/llamacpp.proto`
- Summary: Manages local `llama.cpp` engines, downloaded GGUF models, and local model server lifecycles.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Overview` | `unary` | `OverviewRequest` | `OverviewResponse` |
| `Catalog` | `unary` | `CatalogRequest` | `CatalogResponse` |
| `Refresh` | `unary` | `RefreshRequest` | `ActionResponse` |
| `Search` | `unary` | `SearchRequest` | `SearchResponse` |
| `Files` | `unary` | `FilesRequest` | `FilesResponse` |
| `License` | `unary` | `LicenseRequest` | `LicenseResponse` |
| `Servers` | `unary` | `ServersRequest` | `ServersResponse` |
| `AddServer` | `unary` | `AddServerRequest` | `ActionResponse` |
| `Install` | `unary` | `InstallRequest` | `JobResponse` |
| `Download` | `unary` | `DownloadRequest` | `JobResponse` |
| `Use` | `unary` | `ModelRequest` | `JobResponse` |
| `Choose` | `unary` | `ModelRequest` | `ActionResponse` |
| `Check` | `unary` | `ModelRequest` | `JobResponse` |
| `Load` | `unary` | `ModelRequest` | `JobResponse` |
| `Unload` | `unary` | `ModelRequest` | `ActionResponse` |
| `Delete` | `unary` | `ModelRequest` | `ActionResponse` |
| `Start` | `unary` | `StartRequest` | `JobResponse` |
| `Stop` | `unary` | `StopRequest` | `ActionResponse` |
| `Retry` | `unary` | `RetryRequest` | `ActionResponse` |
| `Jobs` | `unary` | `JobsRequest` | `JobsResponse` |
| `Pause` | `unary` | `JobRequest` | `ActionResponse` |

#### `icebath.plugins.loops.v1.LoopsService`

- Proto: `proto/icebath/plugins/loops/v1/loops.proto`
- Summary: Configures recurring session prompt loops and idle heartbeats across profile sessions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Status` | `unary` | `LoopRequest` | `StatusResponse` |
| `SetLoop` | `unary` | `SetLoopRequest` | `ChangeResponse` |
| `SetHeartbeat` | `unary` | `SetHeartbeatRequest` | `ChangeResponse` |
| `SetWritable` | `unary` | `SetWritableRequest` | `ChangeResponse` |
| `Pause` | `unary` | `LoopRequest` | `ChangeResponse` |
| `Resume` | `unary` | `LoopRequest` | `ChangeResponse` |
| `Stop` | `unary` | `LoopRequest` | `ChangeResponse` |

#### `icebath.plugins.lsp.v1.LspService`

- Proto: `proto/icebath/plugins/lsp/v1/lsp.proto`
- Summary: Manages language server installations and live diagnostic servers running on the server host.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Install` | `server-stream` | `InstallRequest` | `InstallEvent` |
| `Which` | `unary` | `WhichRequest` | `WhichResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Add` | `unary` | `AddRequest` | `AddResponse` |
| `Turn` | `unary` | `TurnRequest` | `TurnResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Trust` | `unary` | `TrustRequest` | `TrustResponse` |

#### `icebath.plugins.mcp.v1.McpService`

- Proto: `proto/icebath/plugins/mcp/v1/mcp.proto`
- Summary: Manages MCP server definitions, catalog installs, OAuth logins, connection cards, and event streams.
- `Callback` hands a pasted browser address to the sign-in `Login` started, which takes it as it would the browser's return to its own listener, and a pasted `skip` (or `cancel`, `no`, `quit`) ends that sign-in. It answers `CodeNotFound` for a sign-in that finished or belongs to another profile, and `CodeInvalidArgument` when the address carries no `code` or `error` parameter, carries the state of another sign-in, or comes when the sign-in is not waiting for it: it has not shown its browser link, it already has the address the browser came back to (or one pasted before), which it goes on with, or its wait ended. A sign-in never reports a pasted address as used when it did not take it.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Catalog` | `unary` | `CatalogRequest` | `CatalogResponse` |
| `Save` | `unary` | `SaveRequest` | `SaveResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Remove` | `unary` | `RemoveRequest` | `RemoveResponse` |
| `Enable` | `unary` | `EnableRequest` | `EnableResponse` |
| `Get` | `unary` | `GetRequest` | `GetResponse` |
| `Logout` | `unary` | `LogoutRequest` | `LogoutResponse` |
| `Probe` | `unary` | `ProbeRequest` | `ProbeResponse` |
| `SetFilter` | `unary` | `SetFilterRequest` | `SetFilterResponse` |
| `SetValue` | `unary` | `SetValueRequest` | `SetValueResponse` |
| `HasValue` | `unary` | `HasValueRequest` | `HasValueResponse` |
| `SaveBearer` | `unary` | `SaveBearerRequest` | `SaveBearerResponse` |
| `SaveKey` | `unary` | `SaveKeyRequest` | `SaveKeyResponse` |
| `InstallConfig` | `unary` | `InstallConfigRequest` | `InstallConfigResponse` |
| `GitInstall` | `unary` | `GitInstallRequest` | `GitInstallResponse` |
| `Login` | `server-stream` | `LoginRequest` | `LoginEvent` |
| `Callback` | `unary` | `CallbackRequest` | `CallbackResponse` |
| `CancelLogin` | `unary` | `CancelLoginRequest` | `CancelLoginResponse` |
| `Reload` | `unary` | `ReloadRequest` | `ReloadResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `Operation` |
| `Respond` | `unary` | `RespondRequest` | `RespondResponse` |
| `Wake` | `unary` | `WakeRequest` | `WakeResponse` |
| `Retry` | `unary` | `RetryRequest` | `RetryResponse` |
| `Snapshot` | `unary` | `SnapshotRequest` | `Operation` |
| `CallTool` | `unary` | `CallToolRequest` | `CallToolResponse` |
| `ServeTools` | `unary` | `ServeToolsRequest` | `ServeToolsResponse` |
| `Bridge` | `unary` | `BridgeRequest` | `BridgeResponse` |
| `Events` | `unary` | `EventsRequest` | `EventsResponse` |
| `EventAction` | `unary` | `EventActionRequest` | `EventActionResponse` |

#### `icebath.plugins.messaging.v1.MessagingService`

- Proto: `proto/icebath/plugins/messaging/v1/messaging.proto`
- Summary: Sends outbound messages to connected chat apps from scripts, scheduled jobs, or other agents.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Send` | `unary` | `SendRequest` | `SendResponse` |
| `Targets` | `unary` | `TargetsRequest` | `TargetsResponse` |
| `React` | `unary` | `ReactRequest` | `ReactResponse` |

#### `icebath.plugins.nemorelay.v1.NemoRelayService`

- Proto: `proto/icebath/plugins/nemorelay/v1/nemorelay.proto`
- Summary: Manages the NeMo Relay service, plugin configurations, service restarts, and relay logs.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `ProfileRequest` | `StatusResponse` |
| `Switch` | `server-stream` | `SwitchRequest` | `SwitchEvent` |
| `Plugins` | `unary` | `ProfileRequest` | `PluginsResponse` |
| `Save` | `unary` | `SaveRequest` | `PluginsResponse` |
| `Keep` | `unary` | `KeepRequest` | `StatusResponse` |
| `Restart` | `unary` | `ProfileRequest` | `StatusResponse` |
| `Reinstall` | `server-stream` | `ProfileRequest` | `SwitchEvent` |
| `Log` | `unary` | `LogRequest` | `LogResponse` |

#### `icebath.plugins.onepassword.v1.OnePasswordService`

- Proto: `proto/icebath/plugins/onepassword/v1/onepassword.proto`
- Summary: Configures 1Password CLI integration, accounts, and service account tokens for resolving `op://` secret references.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Accounts` | `unary` | `AccountsRequest` | `AccountsResponse` |
| `Setup` | `unary` | `SetupRequest` | `SetupResponse` |
| `Token` | `unary` | `TokenRequest` | `TokenResponse` |

#### `icebath.plugins.pet.v1.PetService`

- Proto: `proto/icebath/plugins/pet/v1/pet.proto`
- Summary: Manages companion pets, pet index downloads, hatching, sprite sheets, and pet interactions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Index` | `unary` | `IndexRequest` | `IndexResponse` |
| `Install` | `unary` | `InstallRequest` | `PetResponse` |
| `Choose` | `unary` | `NameRequest` | `PetResponse` |
| `Show` | `unary` | `ShowRequest` | `ShowResponse` |
| `Remove` | `unary` | `NameRequest` | `RemoveResponse` |
| `Rename` | `unary` | `RenameRequest` | `PetResponse` |
| `Export` | `unary` | `NameRequest` | `ExportResponse` |
| `Sheet` | `unary` | `SheetRequest` | `SheetResponse` |
| `Drawn` | `unary` | `DrawnRequest` | `DrawnResponse` |
| `Refetch` | `unary` | `RefetchRequest` | `RefetchResponse` |
| `Quote` | `unary` | `QuoteRequest` | `QuoteResponse` |
| `Hatch` | `unary` | `HatchRequest` | `HatchResponse` |
| `Hatches` | `unary` | `HatchesRequest` | `HatchesResponse` |
| `Follow` | `server-stream` | `HatchIdRequest` | `HatchResponse` |
| `Look` | `unary` | `LookRequest` | `LookResponse` |
| `Pick` | `unary` | `PickRequest` | `HatchResponse` |
| `Another` | `unary` | `HatchIdRequest` | `HatchResponse` |
| `Keep` | `unary` | `KeepRequest` | `KeepResponse` |
| `Discard` | `unary` | `HatchIdRequest` | `HatchResponse` |
| `Resume` | `unary` | `HatchIdRequest` | `HatchResponse` |
| `Scale` | `unary` | `ScaleRequest` | `ScaleResponse` |
| `Cells` | `unary` | `CellsRequest` | `CellsResponse` |
| `Thumb` | `unary` | `ThumbRequest` | `ThumbResponse` |

#### `icebath.plugins.projects.v1.ProjectService`

- Proto: `proto/icebath/plugins/projects/v1/projects.proto`
- Summary: Manages multi-folder workspace projects, active project bindings, file trees, and project sessions.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Create` | `unary` | `CreateRequest` | `ChangeResponse` |
| `Change` | `unary` | `ChangeRequest` | `ChangeResponse` |
| `AddFolder` | `unary` | `FolderRequest` | `ChangeResponse` |
| `RemoveFolder` | `unary` | `FolderRequest` | `ChangeResponse` |
| `MainFolder` | `unary` | `FolderRequest` | `ChangeResponse` |
| `Label` | `unary` | `FolderRequest` | `ChangeResponse` |
| `Archive` | `unary` | `ArchiveRequest` | `ChangeResponse` |
| `Delete` | `unary` | `DeleteRequest` | `ChangeResponse` |
| `Use` | `unary` | `UseRequest` | `ChangeResponse` |
| `Enter` | `unary` | `EnterRequest` | `ChangeResponse` |
| `Bind` | `unary` | `BindRequest` | `ChangeResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |
| `Tree` | `unary` | `TreeRequest` | `TreeResponse` |
| `Sessions` | `unary` | `SessionsRequest` | `SessionsResponse` |
| `Locate` | `unary` | `LocateRequest` | `LocateResponse` |
| `Facts` | `unary` | `FactsRequest` | `FactsResponse` |
| `Repos` | `unary` | `ReposRequest` | `ReposResponse` |
| `Record` | `unary` | `RecordRequest` | `RecordResponse` |

#### `icebath.plugins.relay.v1.RelayService`

- Proto: `proto/icebath/plugins/relay/v1/relay.proto`
- Summary: Manages the local LLM relay server, relay client API keys, and exposed model mappings.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `AddClient` | `unary` | `AddClientRequest` | `KeyResponse` |
| `RenewClient` | `unary` | `ClientRequest` | `KeyResponse` |
| `RemoveClient` | `unary` | `ClientRequest` | `RemoveClientResponse` |
| `Models` | `unary` | `ModelsRequest` | `ModelsResponse` |

#### `icebath.plugins.rooms.v1.RoomsService`

- Proto: `proto/icebath/plugins/rooms/v1/rooms.proto`
- Summary: Orchestrates multi-agent rooms, member reply tasks, room discussions, file transfers, and live room streams.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Capabilities` | `unary` | `CapabilitiesRequest` | `CapabilitiesResponse` |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Log` | `unary` | `LogRequest` | `LogResponse` |
| `Create` | `unary` | `CreateRequest` | `CreateResponse` |
| `Rename` | `unary` | `RenameRequest` | `RenameResponse` |
| `Disband` | `unary` | `DisbandRequest` | `DisbandResponse` |
| `Send` | `unary` | `SendRequest` | `SendResponse` |
| `Upload` | `unary` | `UploadRequest` | `UploadResponse` |
| `Download` | `unary` | `DownloadRequest` | `DownloadResponse` |
| `Stop` | `unary` | `StopRequest` | `StopResponse` |
| `Continue` | `unary` | `ContinueRequest` | `ContinueResponse` |
| `Retry` | `unary` | `RetryRequest` | `RetryResponse` |
| `Discard` | `unary` | `DiscardRequest` | `DiscardResponse` |
| `Approve` | `unary` | `ApproveRequest` | `ApproveResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |
| `Peers` | `unary` | `PeersRequest` | `PeersResponse` |
| `Share` | `unary` | `ShareRequest` | `ShareResponse` |
| `Unshare` | `unary` | `UnshareRequest` | `UnshareResponse` |
| `ReplicaState` | `unary` | `ReplicaStateRequest` | `ReplicaStateResponse` |
| `Promote` | `unary` | `PromoteRequest` | `PromoteResponse` |
| `Work` | `unary` | `WorkRequest` | `WorkResponse` |
| `Settings` | `unary` | `SettingsRequest` | `SettingsResponse` |
| `Configure` | `unary` | `ConfigureRequest` | `ConfigureResponse` |
| `EditMembers` | `unary` | `EditMembersRequest` | `EditMembersResponse` |
| `Demote` | `unary` | `DemoteRequest` | `DemoteResponse` |
| `Watch` | `server-stream` | `WatchRequest` | `WatchResponse` |

#### `icebath.plugins.securityguidance.v1.SecurityGuidanceService`

- Proto: `proto/icebath/plugins/securityguidance/v1/securityguidance.proto`
- Summary: Configures security guidance rules and scans files or inline text for risky patterns.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Rule` | `unary` | `RuleRequest` | `RuleResponse` |
| `Scan` | `unary` | `ScanRequest` | `ScanResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.slack.v1.SlackService`

- Proto: `proto/icebath/plugins/slack/v1/slack.proto`
- Summary: Serves Slack app manifest material and install steps for Slack chat app setup.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Manifest` | `unary` | `ManifestRequest` | `ManifestResponse` |
| `App` | `unary` | `AppRequest` | `AppResponse` |

#### `icebath.plugins.spotify.v1.SpotifyService`

- Proto: `proto/icebath/plugins/spotify/v1/spotify.proto`
- Summary: Manages Spotify OAuth sign-in, device discovery, playback state, and playback controls.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `Player` | `unary` | `PlayerRequest` | `PlayerResponse` |
| `Devices` | `unary` | `DevicesRequest` | `DevicesResponse` |
| `Control` | `unary` | `ControlRequest` | `ControlResponse` |
| `SignIn` | `server-stream` | `SignInRequest` | `SignInEvent` |
| `Paste` | `unary` | `PasteRequest` | `PasteResponse` |
| `CancelSignIn` | `unary` | `CancelSignInRequest` | `CancelSignInResponse` |
| `SignOut` | `unary` | `SignOutRequest` | `SignOutResponse` |
| `Command` | `unary` | `CommandRequest` | `CommandResponse` |

#### `icebath.plugins.teamspipeline.v1.TeamsPipelineService`

- Proto: `proto/icebath/plugins/teamspipeline/v1/teamspipeline.proto`
- Summary: Manages Microsoft Teams meeting transcript pipelines, pipeline jobs, and delivery maintenance.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `ProfileRequest` | `StatusResponse` |
| `Jobs` | `unary` | `JobsRequest` | `JobsResponse` |
| `Job` | `unary` | `JobRequest` | `JobResponse` |
| `Run` | `unary` | `JobRequest` | `JobResponse` |
| `Switch` | `unary` | `SwitchRequest` | `StatusResponse` |
| `Maintain` | `unary` | `ProfileRequest` | `SaidResponse` |
| `Command` | `unary` | `CommandRequest` | `SaidResponse` |

#### `icebath.plugins.verify.v1.VerifyService`

- Proto: `proto/icebath/plugins/verify/v1/verify.proto`
- Summary: Runs project build, test, and startup verification commands on the server host.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Run` | `server-stream` | `RunRequest` | `RunEvent` |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |

#### `icebath.plugins.webhooks.v1.WebhooksService`

- Proto: `proto/icebath/plugins/webhooks/v1/webhooks.proto`
- Summary: Manages inbound webhook endpoints, secret rotation, synthetic test dispatches, and delivery logs.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Save` | `unary` | `SaveRequest` | `SaveResponse` |
| `Remove` | `unary` | `NameRequest` | `RemoveResponse` |
| `Rotate` | `unary` | `NameRequest` | `SaveResponse` |
| `Test` | `unary` | `TestRequest` | `TestResponse` |
| `Deliveries` | `unary` | `DeliveriesRequest` | `DeliveriesResponse` |
| `Renew` | `unary` | `NameRequest` | `RenewResponse` |

#### `icebath.plugins.worktrees.v1.WorktreeService`

- Proto: `proto/icebath/plugins/worktrees/v1/worktrees.proto`
- Summary: Audits, creates, enters, restores, and prunes managed git worktrees for session repositories.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Status` | `unary` | `StatusRequest` | `StatusResponse` |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Audit` | `unary` | `AuditRequest` | `AuditResponse` |
| `Prune` | `unary` | `PruneRequest` | `PruneResponse` |
| `Restore` | `unary` | `RestoreRequest` | `RestoreResponse` |
| `Create` | `unary` | `CreateRequest` | `CreateResponse` |
| `Enter` | `unary` | `EnterRequest` | `EnterResponse` |
| `State` | `unary` | `StateRequest` | `StateResponse` |
| `Settle` | `unary` | `SettleRequest` | `SettleResponse` |
| `Recreate` | `unary` | `RecreateRequest` | `RecreateResponse` |

#### `icebath.runner.v1.RunnerService`

- Proto: `proto/icebath/runner/v1/runner.proto`
- Summary: Lists, monitors, cancels, and manages unattended background runs and dead-letter delivery targets.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `List` | `unary` | `ListRequest` | `ListResponse` |
| `Cancel` | `unary` | `CancelRequest` | `CancelResponse` |
| `Targets` | `unary` | `TargetsRequest` | `TargetsResponse` |
| `Check` | `unary` | `CheckRequest` | `CheckResponse` |
| `Services` | `unary` | `ServicesRequest` | `ServicesResponse` |
| `Control` | `unary` | `ControlRequest` | `ControlResponse` |
| `Wait` | `unary` | `WaitRequest` | `WaitResponse` |
| `Attempts` | `unary` | `AttemptsRequest` | `AttemptsResponse` |
| `RunOf` | `unary` | `RunOfRequest` | `RunOfResponse` |
| `Runs` | `unary` | `RunsRequest` | `RunsResponse` |
| `Deliveries` | `unary` | `DeliveriesRequest` | `DeliveriesResponse` |
| `Resend` | `unary` | `ResendRequest` | `ResendResponse` |
| `Drop` | `unary` | `DropRequest` | `DropResponse` |
| `DeadTargets` | `unary` | `DeadTargetsRequest` | `DeadTargetsResponse` |
| `Revive` | `unary` | `ReviveRequest` | `ReviveResponse` |

#### `icebath.trajectories.v1.TrajectoriesService`

- Proto: `proto/icebath/trajectories/v1/trajectories.proto`
- Summary: Lists, saves, compresses, and uploads redacted session and batch trajectory archives.

| RPC | Mode | Request | Response |
| --- | --- | --- | --- |
| `Files` | `unary` | `FilesRequest` | `FilesResponse` |
| `Save` | `unary` | `SaveRequest` | `ChangeResponse` |
| `Upload` | `unary` | `UploadRequest` | `UploadResponse` |
| `Compress` | `unary` | `CompressRequest` | `JobResponse` |
| `Jobs` | `unary` | `JobsRequest` | `JobsResponse` |
| `Job` | `unary` | `JobRequest` | `JobResponse` |
| `Stop` | `unary` | `JobRequest` | `ChangeResponse` |
| `Continue` | `unary` | `JobRequest` | `JobResponse` |
| `Remove` | `unary` | `JobRequest` | `ChangeResponse` |
