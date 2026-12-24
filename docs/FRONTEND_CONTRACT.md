# Icebath client contract

This document is for a person who writes an icebath client in any language. It says how a client reaches a server, which calls it
makes in which order, and what every message means. Sections 1 to 4 are the protocols a client follows. Section 5 lists every service
and every RPC with its messages, its streaming sides and its method options, generated from the files under `proto/icebath/`.

The `.proto` files are the wire format, and a client generates its code from them. The Go package at the module root implements every
protocol here, and each protocol names the Go helper that does.

The document holds data and order only. A server sends no styles, colors, layouts or key bindings, and it stores no client settings.

## Contents

- [1. Connecting](#1-connecting)
  - [1.1 Transport and routes](#11-transport-and-routes)
  - [1.2 A client on the server's computer: the control channel and tickets](#12-a-client-on-the-servers-computer-the-control-channel-and-tickets)
  - [1.3 A client on another computer: the password, the link, ICEBATH_SERVER_TOKEN](#13-a-client-on-another-computer-the-password-the-link-icebath_server_token)
  - [1.4 Standing, guarded procedures and locality checks](#14-standing-guarded-procedures-and-locality-checks)
  - [1.5 Headers](#15-headers)
  - [1.6 Hello and Declare](#16-hello-and-declare)
  - [1.7 Request kinds, client features and fail-closed delivery](#17-request-kinds-client-features-and-fail-closed-delivery)
  - [1.8 The client's own doctor checks and status sections](#18-the-clients-own-doctor-checks-and-status-sections)
  - [1.9 The device bridge](#19-the-device-bridge)
  - [1.10 Deadlines, repeats and restarts](#110-deadlines-repeats-and-restarts)
  - [1.11 Windows, presence and activity](#111-windows-presence-and-activity)
  - [1.12 Profiles and Attend](#112-profiles-and-attend)
  - [1.13 Hosting, the saved server and moving to another server](#113-hosting-the-saved-server-and-moving-to-another-server)
- [2. Sessions and the agent](#2-sessions-and-the-agent)
  - [2.1 Sessions](#21-sessions)
  - [2.2 Watching a session](#22-watching-a-session)
  - [2.3 Building a transcript](#23-building-a-transcript)
  - [2.4 Send, Run and reply controls](#24-send-run-and-reply-controls)
  - [2.5 Prompts a client answers](#25-prompts-a-client-answers)
  - [2.6 Slash commands and client actions](#26-slash-commands-and-client-actions)
  - [2.7 References](#27-references)
- [3. Settings](#3-settings)
  - [3.1 The schema](#31-the-schema)
  - [3.2 Writing settings](#32-writing-settings)
  - [3.3 Custom settings and domains](#33-custom-settings-and-domains)
  - [3.4 Pickers](#34-pickers)
  - [3.5 Watching settings](#35-watching-settings)
  - [3.6 The value grammar](#36-the-value-grammar)
  - [3.7 First run](#37-first-run)
- [4. Features a client drives](#4-features-a-client-drives)
  - [4.1 Provider sign-in](#41-provider-sign-in)
  - [4.2 Voice](#42-voice)
  - [4.3 Tools and their results](#43-tools-and-their-results)
  - [4.4 The client environment](#44-the-client-environment)
  - [4.5 Archives](#45-archives)
  - [4.6 Streams and followers](#46-streams-and-followers)
  - [4.7 Extensions and widgets](#47-extensions-and-widgets)
  - [4.8 Languages](#48-languages)
  - [4.9 The HTTP API and other HTTP routes](#49-the-http-api-and-other-http-routes)
  - [4.10 Errors and their details](#410-errors-and-their-details)
  - [4.11 Managed programs](#411-managed-programs)
- [5. Catalog](#5-catalog)

## 1. Connecting

### 1.1 Transport and routes

Every icebath service is a ConnectRPC service. A procedure lives at the HTTP path `/<proto package>.<Service>/<Method>`, such as `/icebath.server.v1.ServerService/Hello` or `/icebath.plugins.device.v1.DeviceService/Serve`, and Section 5 lists every route with its messages and its options. The server speaks the Connect, gRPC and gRPC-Web protocols with the binary protobuf and JSON codecs, so a client generated from `proto/icebath/**` by any Connect or gRPC code generator works with it, and so does a plain HTTP client that POSTs JSON to a route under the Connect protocol. A call whose `idempotency_level` is `NO_SIDE_EFFECTS` may also be sent as a Connect GET request.

The listener speaks HTTP/1.1 and HTTP/2 without TLS. HTTP/2 needs prior knowledge (`h2c`): the server does not upgrade an HTTP/1.1 connection. The server never speaks TLS itself, so an `https://` address needs a TLS-terminating proxy in front of it. Connect and gRPC-Web work over either HTTP version. gRPC needs HTTP/2, and so do the four bidirectional streams: `DeviceService.Serve`, `DesktopService.View`, `VoiceService.Duplex` and `McpService.Serve`. The WebSocket routes `/v1/desktop/view` and `/acp` need HTTP/1.1 (Section 4.9). The three client streams, `ProfileService.Upload`, `BackupService.Upload` and `SessionService.Upload`, have unary forms for a client that cannot stream a request body (Section 4.5). The listener allows 10 seconds for the request headers and carries at most 4096 concurrent streams on one HTTP/2 connection. The Connect routes send no CORS headers, so a browser reaches them from the server's own origin, such as a page served through the same proxy.

The listener takes each request through these steps, in this order:

1. `/healthz` and `/livez` answer without authentication, before any ticket is read. Each takes GET or HEAD, and any other method gets HTTP 405 with `Allow: GET, HEAD` and none of the probe's other headers. `/healthz` answers HTTP 200 with the body `ok` and a line feed when the server serves, at an address or inside the program that embeds it, and no component is unhealthy, and HTTP 503 with `unwell` otherwise. `/livez` answers 200 when the server listens on an address. Both answers to GET and HEAD carry `Cache-Control: no-store` and the response header `Icebath-Folder`: the first 16 hexadecimal digits of the resolved settings folder path's SHA-256, which tells the servers of two settings folders apart. With HTTP Basic authentication and the server password (a ticket does not count), the body is JSON with `status` (`ok` or `unwell`, the probe's own answer), `well` (whether the server is ready, also on `/livez`), `serving`, `address`, `since` (RFC 3339, absent while the server listens on no address), `problems` (each with `name`, `title` and `why`) and `remarks` (each with `name`, `title` and `says`). A HEAD answer has no body.
2. A request with HTTP Basic authentication and the server password is authenticated (Section 1.3). Any other request is authenticated by the ticket its connection redeemed earlier, or by the ticket in its `Icebath-Ticket` header (Section 1.2). A ticket the server refuses answers HTTP 401 with the reason as plain text. A ticket minted with `restart_wait` set to `refuse` that arrives while the server stops is spent and answers HTTP 503 with "The server is stopping. Connect again once it restarts.", and while the server stops every request that such a ticket's connection authenticates answers the same HTTP 503, on the plain HTTP routes and the Connect routes alike.
3. The HTTP API and the other plain HTTP routes (Section 4.9) apply their own authentication. They refuse a process the agent started with HTTP 403 and the JSON error code `agent_process`, whatever key or password it presents. A ticketed connection is judged by its ticket's agent mark, and any other connection from this computer, with or without a credential, by the process that owns its socket. A socket whose owner the server cannot find counts as an agent process's socket.
4. A request with neither the password nor a ticket answers HTTP 401 with `WWW-Authenticate: Basic realm="icebath"` and the body "Invalid password. Send /server from a client on the server's computer to see the password, or ask the server's owner, who may set it with ICEBATH_SERVER_TOKEN."
5. A request with the password from a process the agent started gets the read-only standing of such a process (Section 1.4).
6. Every other request reaches its Connect route.

A Connect error carries a Connect code, a message and its error details. The message is in the request's language (Section 1.5) when the server's catalogs translate it, and in English otherwise. A handler error that is not a Connect error reaches the client as `unknown`, with its text as the message, unless it says its request ran out of time or was stopped: then it reaches the client as `deadline_exceeded` or `canceled`. A client branches on the code and on the error details, never on the message text (Section 4.10).

A program that runs the server in its own process reaches it without the network: its own clients make in-process calls, with every capability the server's own process has (Section 1.4). The Go package makes such a client with `Server.Client` (`server.go`).

### 1.2 A client on the server's computer: the control channel and tickets

A client on the server's computer needs no password. It asks the settings folder's private control channel for a single-use ticket and sends the ticket on its connection. The settings folder is `$ICEBATH_HOME`, or otherwise the folder named `icebath` in the user config folder, with the value of `ICEBATH_DATA_DIR_SUFFIX` added to the folder name when that variable is set (`icebath-beta` for `-beta`).

#### Where the control channel is

- On Linux and macOS the channel is the Unix socket `server.sock` in the settings folder, with mode 0600. When the socket path would be longer than 100 bytes, or the settings folder lies on a network file system, the server binds the socket `control.sock` inside a private folder (mode 0700) named `icebath-<hash>`, under `$XDG_RUNTIME_DIR` when that folder is private, otherwise under the temporary folder, otherwise under `/tmp`. It then writes that socket's absolute path into the file `server.sock.path` in the settings folder, with mode 0600.
- A client on Linux or macOS dials `server.sock` when it is a socket and the settings folder is not on a network file system. Otherwise it reads `server.sock.path`, which must be a regular file this account owns with no group or other permission bits, and dials the socket written in it.
- On Windows the channel is the named pipe `\\.\pipe\icebath-<hash>`. The pipe refuses remote clients, and its protected DACL grants only the account that runs the server.
- `<hash>` is the first 16 hexadecimal digits of the SHA-256 of the resolved settings folder path, the same value as `Icebath-Folder`.

#### The line protocol

Each connection to the channel carries one request line and one answer line, each a JSON object ended by a newline. The client has 2 seconds to send its request and 2 seconds to read the answer, and the server closes the connection after the answer. A request is at most 64 KiB, and an answer at most 512 KiB.

```json
{"protocol":1,"verb":"identify","id":1}
{"ok":true,"protocol":1,"id":1,"result":{"protocol":1,"instance":"9f3c...","pid":4242,"state":"ready","version":"3.0.0","commit":"05d7861","folder":"3f2a6c0e9b1d4a77","address":"127.0.0.1:7433","since":"2026-12-21T10:00:00.5Z","supervisor":"systemd","profiles":["default","work"]}}
```

A request has `protocol` (the control protocol, `1`), `verb`, an optional `id` holding any JSON value, which the answer repeats, and `params` for the verb. An answer has `ok`, `protocol`, `id`, `result` when `ok` is true, and `error`, a sentence, when it is false. `code` is `unknown_verb` for a verb the server does not know, and `response_too_large` when the answer would pass 512 KiB.

- `identify` answers `protocol`, `instance` (a random ID for this server run), `pid`, `state` (`starting`, `ready` or `draining`), `version`, `commit`, `folder` (the 16-digit hash above), `address` (absent while the server listens nowhere), `since` (RFC 3339, absent with the address), `supervisor` (`systemd`, `launchd`, `service`, `runit`, `s6` or `task`, absent when no service manager runs the server, and always absent for a server inside a program), `profiles` (every profile in the settings folder) and `embedded`. `embedded` is true while a program that runs an icebath server in its own process hosts the folder for the other clients on this computer, and `address` is then where that program listens.
- `status` answers `protocol`, `state`, `well`, `address`, `since`, `problems`, `answered` (the time of the answer), `pid` and `attaching`. Each problem carries the keys `Name`, `Title` and `Why`. `attaching` is true while a minted ticket waits to be redeemed, and for 30 seconds after a redemption.
- `ticket` mints a ticket (below).
- `yield` is the hand-over between an icebath server that starts for the folder and the program that hosts the folder. A client never sends it, and the server refuses it to every caller but an icebath server for the same settings folder.

The server judges the process at the other end of every connection. On Linux it reads the peer's account and process from `SO_PEERCRED`, and on macOS from `LOCAL_PEERCRED` and `LOCAL_PEERPID`. The account must be the server's own and the settings folder must be private to that account, and the server checks both again on every connection. On Windows the pipe client must run as the server's account. A peer that fails these checks still reads `identify` and `status`, and is refused every ticket. The server then classifies the peer's process for its standing (Section 1.4).

#### Asking for a ticket

The `ticket` request is decoded strictly: the line holds exactly the keys `protocol` (which must be `1`), `verb`, `id` and `params`, nothing after the object, and `params` is a JSON object with exactly these keys:

| Key | Rule |
| --- | --- |
| `profile` | Required. A profile in the settings folder. A profile-scoped ticket binds it, and a host-scoped ticket starts on it. |
| `instance` | Required. The `instance` of the latest `identify`. Another value is refused with "The server instance changed. Identify it again before asking for a ticket." |
| `purpose` | Required. `interactive`, `native-http`, `native-profile-create` or `native-profile-registry` (Section 1.4 lists what each admits). |
| `scope` | `profile` (the default) or `host`. Only an `interactive` ticket takes `host`, which reaches every profile. |
| `subject` | Optional. A login subject `auth:v1:["provider","issuer","user"]` with exactly three JSON strings and at most 256 characters, for a front end with its own sign-in that asks for a ticket on behalf of a user it signed in. |
| `restart_wait` | Optional. When present it must be `refuse`: the connection that redeems the ticket is then refused while the server stops. |

A request that breaks a rule gets an answer with `ok` false and a sentence in `error`. A process the agent started gets only an `interactive` ticket with no subject, which carries `session:read` and nothing more. The server keeps at most 1024 unredeemed tickets, and refuses more with "Too many tickets are waiting to be redeemed. Try again in a few seconds." The result is `{"ticket", "expires_in_seconds": 30, "instance", "profile", "runtime_protocol": 1}`. The ticket is 43 characters of URL-safe base64, and the server keeps only its hash.

#### Connecting with a ticket

1. Send `identify`. Connect only when `state` is `ready` and `address` is set. Send a ticket only to an address on this computer: an unspecified, loopback or own interface address. Dial the loopback address on that port when the host is unspecified (`127.0.0.1`, or `::1` for an IPv6 host).
2. Send `ticket` with the `instance` of step 1.
3. Open one HTTP/2 connection without TLS to the address, and send the ticket in `Icebath-Ticket` on its first request. The server redeems it: the ticket must exist and be unexpired, and its binding must match `Icebath-Profile`. A profile-scoped ticket takes no `Icebath-Profile` header or its own profile, and a host-scoped ticket takes any profile in the settings folder. A binding that does not match leaves the ticket unspent. A refusal answers HTTP 401 with one of "The ticket is not valid. Ask the control channel for a new ticket.", "The ticket expired before it was redeemed. Ask the control channel for a new ticket." and "The ticket binding was rejected. Ask the control channel for a new ticket." A ticket minted with `restart_wait` that arrives while the server stops is spent and answers HTTP 503 with "The server is stopping. Connect again once it restarts."
4. The redeemed grant authenticates the connection: every later request on it is authenticated by that grant, and the server ignores `Icebath-Ticket` there. Keep every call and stream on that connection, since a new connection needs a new ticket. At 4096 open streams, queue the next request instead of opening a second connection.
5. Before opening a stream that cannot be sent twice, redeem the ticket on the connection first. The Go client sends a HEAD request with the ticket to the stream's route, and any answer but HTTP 401 means the connection is granted. For a ticket minted with `restart_wait`, HTTP 503 means the server is stopping: the connection stays ungranted and the call fails as `unavailable`.
6. When the connection drops, start again at step 1.

The Go client also sends `identify` right before and right after it opens a connection, and uses a connection only while `identify` still answers the same `instance` at the same `address`, with `state` `ready`, or `draining` for a program that hosts the folder. That way no request, and no ticket, reaches a process that bound the port after the server released it. A client in another language does the same.

#### Observing the folder's server

A client on the server's computer decides how to reach the folder's server from `identify`, by these rules in this order:

1. No channel answers. A registered server process for the folder that has not opened its channel yet gives `starting` (`starting_unpublished`). Otherwise the folder's installed service decides: a service that is starting gives a wait for it, a running service gives `starting` (`starting_unpublished`), a stopping service gives `draining` (`service_draining`), a failed service gives `inaccessible` (`service_failed`) with what its last run printed, and a stopped service gives the action `start-service`. With no service the client serves the folder in its own process.
2. A channel this account cannot open gives `inaccessible`. No answer in time gives `starting` (`control_timeout`). An answer that is not the control protocol gives `conflict` (`invalid_control_peer`).
3. Another `protocol` gives `incompatible` (`runtime_protocol`), and a server that speaks a lower protocol is stopped once through the service manager or the process registry, so the current one can start. Another `folder` gives `conflict` (`folder_mismatch`).
4. No `instance` or `pid` gives `inaccessible` (`invalid_runtime_identity`), an unknown `supervisor` gives `inaccessible` (`invalid_supervisor`), and an unknown `state` gives `inaccessible` (`invalid_runtime_state`).
5. `ready` at an address that is not unspecified, loopback or an address on one of this computer's network interfaces gives `inaccessible` (`invalid_address`), because a ticket only goes to this computer.
6. `ready` with `embedded` gives `hosted`, which the client attaches to like a ready server.
7. On Unix the settings folder must belong to this account with no write permission for another account (group write for the owner's private group passes), and the socket, the pointer file and the fallback folder must belong to this account with no group or other permission bits. Otherwise the client gets `inaccessible`, with the command that repairs it.

A starting server earns 20 more seconds of waiting whenever it used 100 ms of processor time over the last 15 seconds, up to 5 minutes. A client waits at least 1 minute for a program that closes its embedded server. An update in progress (the installation's update lock) pauses every start. `DaemonService.Report` answers this observation in `observed`: `state`, `reason`, `detail` (sentences), `action` (`attach`, `wait-owner`, `wait-update`, `wait-service`, `start-service`, `serve-here`, `replace-owner`, `reject-version`, `reject-access` or `reject-conflict`), and the `instance`, `pid`, `version`, `commit`, `address`, `embedded`, `outdated` and `protocol` of the server that answered.

#### Tickets for helpers

A client that holds a ticketed connection mints tickets for its helper programs with `DaemonService.Ticket`. `DaemonService.Purposes` answers `protocol` (`1`), the `purposes` that `Ticket` mints (`native-http`, `native-profile-create`, `native-profile-registry` and `interactive`), `expires_in_seconds` (30) and `windows_service_session`. A `TicketRequest` carries `purpose` and an optional `profile`:

- An `interactive` ticket takes no profile and reaches every profile, so a connection held to one profile is refused it with `permission_denied`. A `profile` on an interactive request is `invalid_argument`.
- Any other purpose binds `profile`, or the request's profile when `profile` is absent. A name that is not a profile name is `invalid_argument`, a profile missing from the settings folder is `not_found`, a profile out of the connection's reach is `permission_denied`, and a profile not served by the running server is `failed_precondition`.
- A connection with the password gets `permission_denied`: its helpers use the password too.
- The ticket carries the asking connection's standing: its process, its agent mark and its seat (Section 1.4). A client that nothing proves the user started gets helpers that nothing proves either, and a client that a front end signed a user in for passes that login subject on to its helpers.
- An unknown purpose is `invalid_argument`, and a server that cannot mint answers `unavailable`.

The Go package attaches to the folder's server in `icebath.Local` (`client.go`), and observes and starts it in `icebath.Observe` and `icebath.Ensure` (`observe.go`). Following the folder's server when another process starts hosting it is Section 1.13.

### 1.3 A client on another computer: the password, the link, ICEBATH_SERVER_TOKEN

A client on another computer connects to the server's address over HTTP/1.1 or HTTP/2 and sends HTTP Basic authentication on every request. The server ignores the user name, and the password is the server password. A missing or wrong password answers HTTP 401 (Section 1.1, step 4). A client never follows an HTTP redirect, so the password never reaches a third party: the Go client refuses every redirect.

The standalone server listens on the setting `server.address`, which defaults to `127.0.0.1:7433` and which the variable `ICEBATH_SERVER_ADDRESS` sets. An address that starts with `127.` is reachable only from the server's computer, so a server that other computers reach listens on `0.0.0.0:7433` or on one of its interface addresses. A server that a program runs in its own process listens where that program asks, or on a loopback port.

#### The server password

- The setting `server.token` holds the password. The standalone server generates one at its first start, keeps it in the shared settings as a reference to `ICEBATH_SECRET_SERVER_TOKEN_<digest>`, and writes the value into every profile's keys file. A changed password takes effect at the next start.
- The environment variable `ICEBATH_SERVER_TOKEN` sets the password in place of the saved one. The server reads it from its own environment, from the administrator's `.env` and from the `.env` beside the program, never from a profile's keys file or a secret store. Its value is trimmed and taken as written (`${...}` included), it is never saved, and an empty value counts as unset. While it is set it is the only password the listener accepts: a saved password is refused with HTTP 401.
- While `ICEBATH_SERVER_TOKEN` is set, `ConfigService.Get` and `List` answer `server.token` with `source` `SOURCE_ENVIRONMENT`, `variable` `ICEBATH_SERVER_TOKEN` and the `locked` reason "ICEBATH_SERVER_TOKEN in the server's environment sets this. Change or remove it there, then start the server again." (or the path to the `.env` beside the program). `Set`, `SetAll`, `Put` and `Unset` of `server.token` then answer `permission_denied` with the detail `config_key_locked`, and a keys file never takes the variable's name (Section 3.2).
- A server that a program runs in its own process and publishes for this computer takes the variable, else the saved password, and generates none. Without a password its listener admits tickets alone (Section 1.2).

#### The link

`ServerService.Link` builds the link that lets a client on another computer connect. `LinkResponse` carries `url`, the link with the password as user information (`http://icebath:PASSWORD@192.168.1.20:7433`, which `RemoteService.Set` accepts unchanged), `address` without credentials, `has_password`, `password`, and `problem`. The address is `server.public_url` when that setting is set (an `http` or `https` URL with a host), and otherwise `http://` with the server's listening address. A server that listens on every interface is reached at an address on this computer that other computers reach, IPv4 first. `problem` says in sentences why no link exists, and `url` is then empty:

- the server listens on no network address,
- it listens only on a loopback address (with the change to `server.address` or `server.public_url` that fixes it),
- this computer has no address another computer reaches,
- `server.public_url` is not an address other computers connect to,
- the server has no password.

A connection held to one profile gets `permission_denied` from `Link`, because the password reaches every profile, and a process the agent started cannot call it. A profile's saved server, the move to it and `RemoteService` are Section 1.13.

#### What a password connection may do

A connection with the password passes every capability guard and reaches every profile, so `Icebath-Profile` picks each request's profile freely. It is never on the server's computer for the locality checks (Section 1.4), since a password says nothing about where its client runs. A connection with the password from a process the agent started gets the agent's read-only standing.

The Go package connects with the password in `icebath.Remote` (`client.go`), which takes the password from the address's user information.

### 1.4 Standing, guarded procedures and locality checks

Running under the same account as the server does not prove that the user started a program: the agent's commands, background jobs, tool servers, extensions, hooks and scheduled scripts run under that account too. The server gives every caller a standing from what the operating system shows, and holds each procedure to it.

#### The kinds of caller

| Caller | How the server knows it | Standing |
| --- | --- | --- |
| In process | The call came through the server's own process (a program that embeds the server). | Every capability, on the server's computer, every profile. |
| Password | HTTP Basic authentication with the server password. | Every capability and every profile. Never on the server's computer. |
| Agent process | A process the server started for the agent, or one it cannot tell from such a process. | `session:read` alone, for the procedures every service lists as readable. |
| Proven | A ticketed process with a live controlling terminal the user opened, or a connection that sends the `Icebath-Window` of a live window that declared it answers server requests (Section 1.6). | Everything its ticket carries. |
| Unproven | Any other ticketed process, such as a daemon or a detached job. | Its ticket, minus answering prompts, and a `/confirm` from the user before it lowers a protection. |

The server tells an agent process by its process tree, by the Windows Job Object that the standalone program puts itself in before it starts any process (a program that embeds the server keeps its own process state, so its server relies on the process tree), and by the background commands it tracks. On the control channel, a peer whose process the operating system did not record, or whose ancestry the server cannot read, counts as an agent process, and a peer that is the server's own process counts as proven. On the listener, a connection from this computer (a loopback address, or an address on one of this computer's network interfaces) is checked against the process that owns the client socket when it presents the password to a Connect route, and when it reaches a plain HTTP route without a ticket, with or without a key (Section 4.9). A process the agent started, and a socket whose owner the server cannot find, get the agent's standing. A connection from another computer has its password's standing.

An agent process may call only these procedures, and every other call answers `permission_denied` ("Processes started by the agent can only read sessions through this server, so X was not run. Run this from a client that answers server requests, or from a terminal you opened yourself."). It cannot call `ServerService.Declare` or `Hello`, its `Icebath-Yolo` header is ignored, and the HTTP API refuses it (Section 1.1, step 3).

| Service | Procedures an agent process may call |
| --- | --- |
| `BatchService` | `Get`, `List`, `Rows`, `Watch` |
| `HooksService` | `List`, `Match`, `Watch` |
| `KanbanService` | `Assignees`, `Blackboard`, `Boards`, `Context`, `Diagnostics`, `Download`, `EventKinds`, `Events`, `HomeChannels`, `Inspect`, `Log`, `Run`, `Runs`, `ShowBoard`, `Stats`, `Subscriptions`, `Task`, `Tasks`, `WatchBoards`, `WatchEvents`, `Workers`, `Workflow` |
| `LangfuseService` | `Status`, `Watch` |
| `LoopsService` | `List`, `Status`, `Watch` |
| `NemoRelayService` | `Log`, `Status`, `Watch` |
| `RemoteService` | `Get`, `Watch` |
| `RunnerService` | `Attempts`, `Check`, `DeadTargets`, `Deliveries`, `List`, `RunOf`, `Runs`, `Services`, `Targets`, `Wait`, `Watch`, `WatchServices` |
| `ServerService` | `Busy`, `Capabilities`, `Health`, `Ping`, `Viewers` |
| `SessionService` | `Continue`, `Expand`, `Get`, `List`, `Page`, `Prompts`, `Resolve`, `Search`, `Stats`, `Stored`, `Timeline` |
| `TeamsPipelineService` | `Job`, `Jobs`, `Status`, `Watch` |
| `ToolService` | `ClientEnvRules`, `List`, `Search` |

#### Ticket purposes and capabilities

| Purpose | Capabilities | What the connection may call |
| --- | --- | --- |
| `interactive` | `session:create`, `session:read`, `session:submit`, `session:control`, `session:approve`, `session:respond`, `protections:lower`, `skills:locks` | Every procedure but those guarded by `profiles:create` and `profiles:registry`. |
| `native-http` | `http:owner` | The HTTP API, the MCP endpoint and the editor endpoint, for the profile it binds (Section 4.9). No Connect procedure, and no HTTP API request that needs `protections:lower`. |
| `native-profile-create` | `profiles:create` | `ProfileService.Create`, `Import`, `Install` and `Upload`. |
| `native-profile-registry` | `profiles:registry` | `ProfileService.Rename` and `Delete` of the one profile it binds. |

A connection with a ticket of another purpose than `interactive` that calls a procedure no guard holds gets `permission_denied` ("This connection's ticket allows only native-http requests."). An agent process's ticket carries `session:read` alone.

#### How a ticketed call is held

For every call on a ticketed connection the server applies these steps in order. A call in process or with the password skips them all, except the agent standing of step 1.

1. A process the agent started may call only the readable procedures above.
2. The profile in `Icebath-Profile` must be one the ticket reaches, otherwise `permission_denied` ("This connection's ticket is for profile A, not B."). A profile-scoped connection that sends no `Icebath-Profile` works in its ticket's profile.
3. A guarded procedure needs its capability in the ticket, otherwise `permission_denied` ("This connection's ticket does not allow /package.Service/Method."). The guard is checked before anything else of the call runs.
4. For `session:approve`, an unproven caller gets `permission_denied`: answering a session prompt needs a proven caller.
5. For `protections:lower` and `skills:locks`, an unproven caller waits for the user (below).
6. A procedure no guard holds needs an `interactive` ticket.
7. On a profile-scoped connection, every message the client sends has its top-level `profile` field filled with the ticket's profile when it is empty, and so has the `profile` field of a `scope` message inside it. A message that names another profile is refused with `permission_denied`.

A call from an unproven caller that needs `protections:lower` or `skills:locks` waits for confirmation:

1. When no window is connected that could confirm it (a window of another process with an open stream or within its grace period, or a window of the server's process with an open stream), the call fails at once with `permission_denied`.
2. Otherwise the server makes a 6-character code of the letters A to Z without I and O, and the digits 2 to 9, and queues a notice for the profile of the call: "A local program (NAME, process PID) wants to run PROCEDURE, which lowers a protection, and icebath cannot verify that you started it. Run /confirm CODE to allow it once, or /refuse CODE. It will expire after 2m0s." Windows read the notice with `SessionService.Notices`.
3. `/confirm CODE` (any letter case) in the same profile lets the call run once, and `/refuse CODE` fails it with `permission_denied`. `/confirm` alone lists the waiting requests. Both take only a caller of one of icebath's own clients, not a chat app, with the password, in process or proven, so a program cannot confirm its own request.
4. With no answer within 2 minutes the call fails with `permission_denied`. A call whose context ends first ends with that context's error.

#### Guarded procedures

Each service declares the procedures it holds to a capability. Section 5 does not carry these, so a client learns them here.

`session:approve`:

- `AgentService`: `Answer`, `Approve`, `Confirm`, `Deny`, `Dismiss`
- `RoomsService`: `Approve`

`skills:locks`:

- `CuratorService`: `Adopt`, `Archive`, `Lock`, `Prune`, `Purge`, `RemoveSnapshot`, `Restore`, `RestoreSnapshot`, `Revert`, `Run`, `Undo`
- `SkillsService`: `Import`, `Repair`, `Reset`, `Uninstall`, `Update`

`profiles:create`: `ProfileService` `Create`, `Import`, `Install`, `Upload`. `profiles:registry`: `ProfileService` `Delete`, `Rename`.

`protections:lower`:

- `AccessService`: `Add`, `Approve`, `Clear`, `Unblock`
- `AgentService`: `AddGate`, `RemoveAlias`, `RemovePersonality`, `RemoveQuickCommand`, `SaveAlias`, `SavePersonality`, `SaveQuickCommand`
- `ApprovalsService`: `Allow`, `Change`, `Mode`, `Skip`
- `BackendService`: `Use`
- `BackupService`: `Download`, `Restore`, `Upload`, `UploadPart`
- `BatchService`: `Continue`, `Start`
- `BitwardenService`: `Setup`, `Token`
- `BrowserService`: `Connect`
- `CamofoxService`: `Setup`
- `ChatAppsService`: `Install`
- `CodexAppService`: `Install`, `SignIn`
- `ComputerUseService`: `Grant`
- `ConfigService`: `Put`, `Rename`, `Seed`, `Set`, `SetAll`, `Unset`, `Write`
- `ConnectorService`: `RequestLink`
- `CronService`: `Accept`, `Fill`, `Save`
- `DesktopService`: `Install`, `Switch`
- `EgressService`: `Restart`, `Stop`, `Turn`
- `ExtensionService`: `AllowProject`, `CancelSignIn`, `CompleteSignIn`, `ExportPack`, `ForgetProject`, `Install`, `InstallPack`, `PauseIdleTask`, `RefreshSignIn`, `Remove`, `RemovePack`, `Restart`, `SetProjectSetting`, `SignIn`, `SignOut`, `Turn`, `TurnProject`, `Update`, `UpdateAll`
- `GatewayService`: `Fix`, `Turn`
- `GenerateService`: `Choose`, `Model`, `Videos`
- `HooksService`: `Accept`, `Add`, `AddWebhook`, `Allow`, `AllowFolder`, `Edit`, `EditWebhook`, `SwitchFolder`, `Test`, `TestFolder`
- `KanbanService`: `Attach`, `Command`, `ExportBoard`, `ImportBoard`, `Orchestration`, `Repair`, `Save`, `SaveBoard`, `SetWorkspace`, `Swarm`
- `LocalModelsService`: `AddServer`, `Choose`, `Resume`, `Use`
- `LoopsService`: `SetWritable`
- `LspService`: `Add`, `Install`, `Trust`, `Turn`
- `McpService`: `Add`, `Enable`, `GitInstall`, `InstallConfig`, `Login`, `Probe`, `Reconnect`, `Save`, `SaveBearer`, `SaveKey`, `SetFilter`, `SetTools`, `SetValue`
- `MeetService`: `SignIn`
- `MemoryService`: `Setup`
- `MigrateService`: `Again`, `Apply`, `Undo`
- `MonitoringService`: `Token`
- `NemoRelayService`: `Reinstall`
- `OnePasswordService`: `Setup`, `Token`
- `PackageService`: `Check`, `Clean`, `Environment`, `Install`, `Pin`, `Remove`, `Update`
- `PauseService`: `Unpause`
- `PeersService`: `Save`
- `ProviderService`: `Add`, `Allow`, `AnswerSignIn`, `CancelSignIn`, `Connect`, `KeepKey`, `MoveAccount`, `MoveRetired`, `Remove`, `RemoveAccount`, `RemoveLimit`, `RemoveModelTimeouts`, `Rename`, `RenameAccount`, `SetAddress`, `SetDefaultModel`, `SetEnabled`, `SetLimit`, `SetModelTimeouts`, `SetModels`, `SetOffered`, `SetOnExhausted`, `SetOutside`, `SetPrimary`, `SetTurns`, `SignOut`, `StartSignIn`, `UseAccount`
- `RelayService`: `AddClient`, `RenewClient`, `UpdateClient`
- `RunnerService`: `Control`
- `SecretService`: `Bind`, `Preview`, `Rename`, `Reorder`, `Switch`
- `SecurityGuidanceService`: `Command`, `Rule`
- `SecurityService`: `Dismiss`, `Repair`
- `SetupService`: `ApplyBlank`, `Reset`
- `SignInProxyService`: `Choose`, `Start`
- `SkillsService`: `Commit`, `Tap`, `Toggle`, `Trust`
- `SpeechService`: `AddProgram`, `ChangeProgram`, `Choose`, `InstallEngine`, `RemoveProgram`, `SetWake`
- `SpotifyService`: `Paste`, `SignIn`
- `ToolService`: `Arrange`, `Turn`
- `VaultService`: `MoveKey`, `SetSource`
- `VoiceService`: `StartHere`, `StopHere`
- `WebService`: `Choose`
- `WebhooksService`: `Save`

#### Requests held for some of their values

Some procedures need a capability only for some requests, and the handler holds the caller by the same rules, the `/confirm` wait included:

- `protections:lower` for `AgentService.Approve` with `scope` `APPROVAL_SCOPE_SESSION` or `APPROVAL_SCOPE_ALWAYS`, on top of `session:approve`.
- `protections:lower` for `AgentService.Send` with `yolo` set while the session still asks for approvals.
- `protections:lower` for `SessionService.Create` from a window that sends `Icebath-Yolo: 1`, and for `VerifyService.Run` outside a session with that header.
- `protections:lower` for `CodexAppService.Use`, `LangfuseService.Switch`, `NemoRelayService.Switch` and `TeamsPipelineService.Switch` when they turn something on, and for `DesignService.Pack` when it turns a pack on.
- `protections:lower` for `NemoRelayService.Save` unless it only checks the file, and for `NemoRelayService.Keep` when it lets a plugin run.
- `protections:lower` for `LoopsService.SetLoop` and `SetHeartbeat` when they name writable folders.
- `protections:lower` for `CronService.Run` with `context`, and for `CronService.Note`, when the job has writable folders.
- `protections:lower` for `McpService.ServeTools` with `tools` and `accept_hooks` both set, and for a `McpService.Serve` session whose first message sets `accept_hooks` while the session gets the agent's tools. Over `McpService.Serve` and `McpService.Bridge` the bridge's `permissions_respond` tool needs `session:approve`. The MCP endpoint over HTTP holds neither: the API key and a `native-http` ticket act as the profile's owner there (Section 4.9).
- `protections:lower` for `PackageService.Verify` with `repair`, which a profile-scoped connection is also refused.
- `protections:lower` for `SignInProxyService.Status` with `reveal`, and for `RemoteService.Set`.
- `protections:lower` for every change to the background service and to the installation: `DaemonService.Install`, `Remove`, `Start`, `Stop` and `Restart`, `UpdateService.Apply`, `Channel`, `Settle`, `Restart` and `RestartServer`, `UpdateService.Command` with a verb that changes the installation, `UninstallService.Run`, and `SetupService.Prove` of the step `background` when it starts the stopped service, held after their locality check below. A call sent again with the request ID of one that already ran gets that call's answer without being held again.
- `protections:lower` for the repairs of `DoctorService.Run` that lift the emergency stop, make commands run on this computer, restart an extension or install its update, import again from another app (which also needs `server.Here`), install, repair or link programs, repair a security finding, recover an interrupted update, finish the steps of an update, or restart the servers on an older build.
- `protections:lower` for an HTTP API run that asks for `yolo`, for its approvals answered `session` or `always`, and for security repairs and dismissals through the HTTP API. A request with the API key passes, and a `native-http` ticket, which carries `http:owner` alone, is refused without a `/confirm` wait (Section 4.9).

A slash command a client runs is held the same way (Section 2.6). `SlashService.List` carries each rule's capability in `Who.grant`, and these commands carry one:

- `session:approve`: `/approve`, `/deny`, `/rooms approve`, `/rooms deny`.
- `skills:locks`: `/skills update`, `uninstall`, `reset`, `repair-official` and `snapshot import`, and `/curator drop`, `run`, `undo`, `revert`, `prune`, `purge`, `rollback`, `lock`, `unlock`, `adopt`, `archive` and `restore`.
- `profiles:create`: `/profiles create` and `install`. `profiles:registry`: `/profiles rename` and `delete`.
- `protections:lower`: `/goal gate add`, `/chatapps install`, `/memory setup` and `use`, `/memory approval` and `mode` with any value but `on`, `true` or `yes`, `/bitwarden setup`, `/1password setup`, `/computer grant`, `/images auto` and `model`, `/videos auto`, `on`, `off` and `model`, `/mcp on`, `sign-in`, `sign-in-all`, `add`, `install`, `connect`, `value`, `tools ... on` and `serve on`, `/providers add`, `connect`, `address`, `enable`, `disable`, `timeouts` and `limits`, `/signin-proxy start` and `upstream`, `/secrets on`, `off`, `order`, `set`, `rename` and `sync`, `/setup reset confirm` and `blank apply`, `/vault on`, `off` and `key move`, `/skills install` and `tap` (not `tap list`), `/skills approval` and `mode` with any value but `on`, `true` or `yes`, and `/service install`, `start`, `stop`, `restart`, `remove` and `uninstall`.
- Held inside the command by the same rules: `/yolo` turning approvals off, `/approve session` and `/approve always`, `/approvals` when it asks less, `/skills enable`, `disable`, `trust` and `untrust`, `/lsp install`, `add`, `on` and `trust`, `/browser connect`, `/camofox setup`, `/images SERVICE` and `/videos SERVICE`, `/connector link`, `/meet signin`, `/spotify signin`, `/peers add` and `set`, `/teams-pipeline on`, `/design on`, `/hallmark-install`, `/desktop install`, `switch` and `keep`, `/monitoring token`, `/server connect`, `/programs` operations that change programs, `/security` repairs and dismissals, `/update` with any verb but `check`, `plan`, `channels`, `history`, `show`, `fleet`, `id` and a bare `channel`, `/restart`, `/uninstall` with `--confirm`, and the repairs of `/doctor fix`.

#### Locality checks

Some procedures answer only a caller on the server's computer, or one that reaches every profile, or they answer such a caller more. A check that fails answers `permission_denied` unless the list says otherwise.

`server.Local`, on the server's computer: a call in process, or a connection that redeemed a ticket minted over this computer's control channel, for a process the agent did not start, with no login subject. A password connection is never local.

- `WorktreeService`: every procedure. `SessionService.Create` that asks for an own worktree is refused, and without asking the session starts without one.
- `LspService`: `Add`, `Install`, `Remove`, `Status`, `Stop`, `Trust`, `Turn`.
- `BrowserService`: `CloseProfile`, `Connect`, `Installed`.
- `VerifyService`: `Run`.
- `WorkspaceService`: a `scope` that gives a `folder` without a session needs a local caller and a profile whose commands run on this computer.
- `MessagingService.Send` and the MCP bridge's `messages_send` tool: a message that attaches files of the server's computer needs a local caller.
- `GenerateService.Generate`: only a local caller gets `image` as a path on the server's computer, and every caller gets `image_data`.
- `SpeechService` `Arm`, `Direct`, `Voice` and `WakeStatus`, and `VoiceService` `Open` and `Duplex`: a local caller gets the routes and settings for this computer (Section 4.2).
- `ShellPathService.Report`: `here`. `DaemonService.Report`: `here`. `UninstallService.Plan`: `local`, and which process the uninstall leaves running.
- Slash commands: the caller kind `here` of a `Who` rule, and links that only a browser on the server's computer opens (Section 2.6).

`server.Here`, on the server's computer for the whole settings folder: `server.Local` with an `interactive` ticket of `host` scope, or a call in process.

- `DaemonService`: `Install`, `Remove`, `Start`, `Stop`, `Restart` ("This computer's background service can be changed only from this computer.").
- `DiagnosticsService`: `CpuProfile`, `Dumps`, `HeapDump`.
- `DesktopService`: `Install`, `Password`.
- `UpdateService`: `Apply`, `Channel`, `Restart`, `RestartServer`, `Settle` refuse a ticketed connection without it, and `UpdateService.Command` refuses every verb that changes the installation.
- `SessionService.Save`: without it, a save that is neither an upload nor a dry run takes `output` empty or `-` and no `base`. `SessionService.Adopt` and `Preview`: without it, only files listed in an importer's folder are read. `SessionService.Restore`: a ticketed connection without it is refused, and a password connection restores an export it uploaded, or a file in the profile's exports folder. `SessionService.Upload` and `UploadPart`: a ticketed connection without it is refused. `SessionService.Maintain`: without it, `path`, `output`, `work_dir` and `report` stay empty.
- `MigrateService`: `Again` and `Clean`, `Imports` with `look`, and a `Plan`, `Apply` or `Edit` that reads another app's files. `Sources` searches this computer only for such a caller, and shows the others the places the import record lists.
- `RemoteService.Get` and `Watch`: only such a caller gets the saved address with its password.
- `SetupService`: `here`, and the steps that apply to this computer (Section 3.7).
- `DeclareRequest.desktop_local` counts only for such a caller (Section 1.6).
- Slash commands: `/monitoring token`, `/desktop install`, the `/migrate` verbs that read another app's files, the repair of `/doctor fix` that imports again, and `/restart` on a connection a ticket authenticated.

`server.Scoped`, a ticket that reaches one profile, or an HTTP API request with a profile's API key (Section 4.9):

- `ServerService.Link` is refused.
- `ShellPathService.SetUp` is refused, and `Report` leaves out the items of profiles the ticket does not reach.
- `BackupService`: every procedure is refused.
- `MonitoringService.Token` is refused.
- `PackageService`: `Clean`, `Pin`, `Update`, and `Verify` with `repair`, are refused.
- `SecurityService.Repair`, `/security fix`, `/doctor fix` and the HTTP API's `POST /api/security/repair` fail a vulnerability finding's repair when the finding is about a managed program, a Python set, or a package in the profile's Python environments or Node folders, because that repair runs `PackageService.Update`. The failure is the sentence that ends "Connect for the whole settings folder." An HTTP API request with a profile's API key counts as held to one profile here.
- `SignInProxyService`: `Choose`, `Start` and `Stop` are refused.
- `RunnerService.Control` is refused, and `Services`, `WatchServices` and `Wait` see only the services of the ticket's profile.
- `LogsService` and `DebugService.Collect` read only the logs inside the profile folder, without the shared logs, crash reports and update log.
- `BotsService` acts only for the ticket's profile.
- `DaemonService.Ticket` refuses it an `interactive` ticket.
- Slash commands: a `Who` rule with `host` (Section 2.6).

`server.Reaches(profile)`: a call in process, a password connection and a host-scoped ticket reach every profile, and a profile-scoped ticket and an HTTP API request with a profile's API key reach their own. Step 7 above confines the `profile` fields, and these procedures check a profile given elsewhere, refusing it with `permission_denied` or leaving it out of a list:

- `ProfileService`: the profile a request acts on in `Alias`, `Bundled`, `Create`, `Delete`, `Describe`, `Elsewhere`, `Export`, `Import`, `Info`, `Install`, `Persona`, `Plan`, `Rename`, `SetOpening`, `Settle`, `Show`, `Switch`, `SyncImports` and `Update`. `List` and `Aliases` list only reached profiles, and `Attend` follows a rename only to a reached profile.
- `SessionService`: the profile of every session a request names.
- `AgentService`: `Watch` of a session that moved to another profile, `Depart`, `Parting`, `Live` and `Ongoing`.
- `ServerService.Hello`: each entry of `profiles` (Section 1.6).
- `DaemonService.Ticket`, `RemoteService`, `MigrateService` (the profile an import goes into), `RoomsService` (members and listings), `SkillsService` (the profile of `scope`), `VoiceService` (the conversation's profile), `DesktopService.View`, `ToolService.Saved` and `StatusService` (the profiles section).
- `DeviceService`: a request of a session reaches a window only when the window's connection reaches the session's profile (Section 1.9).

`server.Elsewhere`, not on the server's computer (the reverse of `server.Local`):

- `ProviderService.StartSignIn`: unless `remote` or `here` is set, the sign-in runs for a browser elsewhere when the caller is elsewhere (Section 4.1).
- `CodexAppService.SignIn`: the device-code sign-in runs for a caller elsewhere.

Other checks of the caller:

- `AgentService.Send`: only the server's own process sets `author`, and any other caller is refused.
- `RemoteService` and `ServerService` give the server password to no process the agent started and to no profile-scoped connection.
- `McpService.Endpoint` and `/mcp serve` give the profile's API key to no process the agent started, and to no command sent from a chat app.

### 1.5 Headers

A client sends these headers on every unary and streaming request.

| Header | Value | What the server does with it |
| --- | --- | --- |
| `Icebath-Window` | The window ID: 16 to 64 lowercase hexadecimal characters (`^[0-9a-f]{16,64}$`). The Go client makes 32. | Identifies the window for its declaration, its presence, the sessions it writes and the prompts it gets. An invalid value counts as no header. Any stream that carries it keeps the window live (Section 1.11). |
| `Icebath-Profile` | A profile name. | Picks the profile of the request. The server fills the top-level string field `profile` of every request message that leaves it empty, on every message of a stream. A profile that does not exist answers `not_found`. On a profile-scoped connection another profile answers `permission_denied` (Section 1.4). |
| `Icebath-Language` | A language ID, such as `en` or `ar`. | Picks the language of error messages and of the text the server writes, such as slash command help and setting descriptions. Without it, or with an ID the server does not know, the profile's language setting decides (Section 4.8). Connect requests ignore `Accept-Language`. |
| `Icebath-Yolo` | `1`, or absent. | `SessionService.Create` starts the sessions this window creates with approvals off, and `VerifyService.Run` outside a session approves its ordinary prompts itself, each held to `protections:lower` (Section 1.4). It changes no existing session. An agent process's header is ignored. |
| `Icebath-Ticket` | A ticket from the control channel or `DaemonService.Ticket`. | Redeemed on the first request of a connection, which it then authenticates (Section 1.2). |
| `Authorization` | `Basic` with any user name and the server password. | Authenticates a connection without a ticket (Section 1.3). The HTTP API takes `Bearer` with the profile's API key instead, or a connection that redeemed a `native-http` ticket (Section 4.9). |

The server answers a GET or HEAD request to the probes `/healthz` and `/livez` with the response header `Icebath-Folder` (Section 1.1). Error messages are in the request's language when the server's catalogs translate them, and in English otherwise, so a client branches on the Connect code and the error details only (Section 4.10).

### 1.6 Hello and Declare

A client says hello when it opens a connection and after every reconnect, with its window ID in `Icebath-Window`. `ServerService.Hello` records the window's declaration and answers everything a connecting client needs in one round trip. `ServerService.Declare` records a declaration alone, and a client sends it when its declaration changes, such as a device turned on or off. A server keeps no window record across a restart, so a client says hello again after every reconnect. A `Hello` or `Declare` without `Icebath-Window` records nothing: it answers only what the server offers, and `client_activity` is false.

```protobuf
message HelloRequest {
  DeclareRequest declare = 1;
  map<string, int64> watermarks = 2;
  map<string, string> epochs = 3;
  map<string, string> profiles = 4;
}

message HelloResponse {
  DeclareResponse declared = 1;
  CapabilitiesResponse capabilities = 2;
  HealthResponse health = 3;
  repeated google.protobuf.Any parts = 4;
  repeated Refusal refused = 5;
}

message DeclareRequest {
  optional bool server_requests = 1;
  optional bool desktop_local = 2;
  optional Client client = 3;
  optional Device device = 4;
  repeated string handled_requests = 5;
  repeated string client_features = 6;
}

message DeclareResponse {
  repeated string requests = 1;
  repeated string features = 2;
  bool client_activity = 3;
  bool desktop_local = 4;
  repeated string negotiated_requests = 5;
}
```

#### The steps of a hello

1. The client sends `HelloRequest` with its declaration in `declare`, and for each session it was watching the last event sequence it saw in `watermarks`, that session's epoch in `epochs`, and the owning profile in `profiles` when the session belongs to another profile than the window's (Section 2.2).
2. Each map holds at most 256 entries. A larger map refuses the whole call with `invalid_argument` ("The hello names N sessions in watermarks, more than the 256 allowed.") before anything applies.
3. The server checks `declare` as `Declare` checks it (below). A malformed declaration refuses the whole call with `invalid_argument` ("The client declaration was refused: PROBLEM.") before anything applies.
4. The server applies the declaration, then asks every contributor for its part at the same time. Each part goes into `parts` as a `google.protobuf.Any`, and a client tells the parts apart by their type URL. A contributor that fails, panics or cannot be encoded adds a `Refusal{part, why}` to `refused` with its name in `part`, and the other parts keep their answer.
5. `declared` is the answer `Declare` gives for the same declaration, `capabilities` the answer of `ServerService.Capabilities`, and `health` the answer of `ServerService.Health`.
6. The client then opens what its declaration negotiated: the prompt streams of its request kinds (Section 1.7), the ask streams of its own doctor checks and status sections (Section 1.8), and the device bridge (Section 1.9).

| Part | Type URL | What it holds |
| --- | --- | --- |
| `sessions` | `type.googleapis.com/icebath.plugins.agent.v1.HelloPart` | For each session in `watermarks`, the events after the watermark or why the session was not replayed, and the prompts still open in those sessions, filtered by the kinds the window handles (Section 1.7, Section 2.2). |
| `profiles` | `type.googleapis.com/icebath.profile.v1.ListResponse` | The answer `ProfileService.List` gives, for the profile in `Icebath-Profile` or else the server's active profile (Section 1.12). |

#### The declaration

A field that is absent, and a list that is empty, keeps what the window declared before, so a client can declare one thing at a time. The server checks the whole declaration in this order, and the first problem refuses the call:

| Field | Rule |
| --- | --- |
| `client.name` | 1 to 64 characters of `a-z`, `0-9`, `.`, `_` and `-`, starting with a letter or a digit (`^[a-z0-9][a-z0-9._-]{0,63}$`). |
| `client.version` | Empty, or 1 to 64 printable ASCII characters without spaces (`^[!-~]{1,64}$`). |
| `client.kind` | At most 32 characters. The server keeps `desktop`, `webapp`, `tui`, `mobile` or `cli`, and clears any other kind from the label without refusing it. A window with no kind has its sessions recorded under `local`. |
| `device.device_id` | 8 to 64 characters of `A-Z`, `a-z`, `0-9`, `_` and `-`. |
| `device.mode` | `ask`, `always` or `off`. An `off` device carries `device_id` and nothing else. |
| `device.os` | `windows`, `macos` or `linux`. |
| `device` text fields | `os_version`, `hostname`, `username`, `home`, `shell`, `cwd` and `temp_dir` at most 512 characters each, `arch` at most 32, `app_version` at most 64. |
| `server_requests`, `handled_requests` | `server_requests` false with a non-empty `handled_requests` is refused. |
| `handled_requests`, `client_features` | At most 64 entries each, every entry matching `^[a-z][a-z0-9_.-]{0,63}$`. |

The label in `client` names the client program for attribution: it grants nothing, and other windows see it in `ServerService.Viewers`. `desktop_local` says the client is the desktop app on the server's computer, and counts only on a connection that redeemed an `interactive` ticket of `host` scope over this computer's control channel, for a process the agent did not start (`server.Here`). `DeclareResponse.desktop_local` says whether it counted. A call in process never takes `desktop_local` or a device. Request kinds and client features are Section 1.7, and the device is Section 1.9.

When `Hello` or `Declare` fails with `invalid_argument`, the client sends the call once more without `declare.client`, with every other field unchanged. A label the server refuses then never costs the window its prompts, its catch-up or its device. A second `invalid_argument` means another field is malformed, and its message says which. The Go client also fits a label the server would refuse before it sends it: the name lowercased, each run of other characters turned into one `-` (`client` when nothing is left), the version kept to its printable ASCII characters and its first 64, and a kind of more than 32 characters dropped. It also trims, lowercases and deduplicates the entries of its lists and drops the entries the server would refuse.

#### What the server offers

`CapabilitiesResponse` carries `features`, `requests` (the request kinds the server may send, Section 1.7), `resumed_handshake` (true: the server answers `Hello`) and `client_activity` (the server keeps `ServerService.Activity` reports for the calling window, Section 1.11). `DeclareResponse.features` and `requests` hold the same lists. A server fills `features` from the services it runs, sorted:

| Feature | What it means for a client |
| --- | --- |
| `action.open` | The server may ask a client to open a link in a browser on the client's computer. A client that does declares the client feature `action.open` (Section 1.7, Section 2.6). |
| `bot_mode_protocol` | The server adds the bot teammate protocol to every bot session itself, so a client never writes it into a persona. |
| `canonical_clarify_batch` | Questions arrive as one batch, answered question by question (Section 2.5). |
| `device_bridge` | The server takes a declared device and serves its requests. A client offers its computer only to a server that offers it (Section 1.9). |
| `extension_events_ready` | `ExtensionService.Events` sends an event with `sequence` 0 as soon as it subscribed, which marks the start of live delivery (Section 4.7). |
| `extension_signin_remote` | Extension sign-in takes `SignInRequest.remote` and finishes with `CompleteSignIn` from a browser on another computer (Section 4.7). |
| `per_session_exclusive_submit` | One window writes a session at a time (Section 2.4). |
| `project_sessions_paging` | `ProjectService.Tree` and `Sessions` page each project's sessions with a cursor and keep the sessions a client pinned. |
| `sessions_only` | The server serves sessions only and leaves its chat apps and scheduled jobs to a client attached to it, which runs them in a server of its own (Section 1.13). |
| `widgets` | The server serves `WidgetService`. A client that shows widgets declares the client feature `widgets` (Section 4.7). |

The Go package says hello in `Client.Hello` (`client.go`), which every constructor calls once, over `internal/client` `Hello`.

### 1.7 Request kinds, client features and fail-closed delivery

The server asks a client things only a user can answer. A window declares which kinds of ask it answers, and the server sends each ask only to windows that answer its kind.

| Kind | Offered by | How the ask reaches the window | How the window answers |
| --- | --- | --- | --- |
| `approval` | `AgentService` | `approvals` events of `AgentService.Watch` | `AgentService.Approve`, `Deny` |
| `browser_code` | `BrowserService` | `BrowserService.Codes` | `BrowserService.Code` |
| `clarify` | `AgentService` | `questions` events of `AgentService.Watch` | `AgentService.Answer`, `Dismiss` |
| `doctor` | `DoctorClientService` | `DoctorClientService.Asks` | `DoctorClientService.Answer` (Section 1.8) |
| `secret` | `AgentService`, `SkillsService` | question batches with a `secret` question, and `SkillsService.Secrets` | `AgentService.Answer`, `SkillsService.AnswerSecret` |
| `status` | `StatusClientService` | `StatusClientService.Asks` | `StatusClientService.Answer` (Section 1.8) |
| `sudo` | `SudoService` | `SudoService.Asks` | `SudoService.Answer` |

Section 2.5 describes every prompt in full. The seven kinds above are the core kinds.

#### Declaring the kinds a window handles

- `handled_requests` non-empty: the window handles exactly those kinds. An unknown kind is accepted and never negotiated.
- `server_requests` true with `handled_requests` empty: the window handles every core kind.
- `server_requests` false with `handled_requests` empty: the window handles no kind.
- Both absent: the window keeps its earlier declaration, so a declaration of a device alone changes no kind.
- `DeclareResponse.negotiated_requests` is the sorted set of kinds the server offers and the window handles.
- A window answers server requests, which makes it proven (Section 1.4), when it handles at least one kind.
- A window that never declared its kinds may still open a prompt stream, and asks for that kind by opening it. A window whose declaration leaves a kind out gets `failed_precondition` from that kind's stream: `BrowserService.Codes`, `SkillsService.Secrets`, `SudoService.Asks`, `DoctorClientService.Asks` and `StatusClientService.Asks`.
- The Go client puts `doctor` and `status` first in its list, so a list cut to 64 entries still holds them.

#### Client features

`client_features` says what the client itself does. A non-empty list replaces the window's earlier list, and an empty list keeps it. The server reads two families:

- `action.<name>`: the client performs the client action of that name, which a slash command that runs on the server asks of it. The only action is `open` (open a link in a browser on the client's computer), so a client that does declares `action.open`. A command asks a client action only of a window that declared its feature, and a caller that names no surface is told every action (Section 2.6).
- `widgets`: the client shows the widgets `WidgetService` serves itself, so a widget's slash command answers it with no text and asks it to open the widget (Section 4.7).

The Go package gives the two features as `FeatureOpen` and `FeatureWidgets`, which a program lists in `ClientOptions.Features`.

#### Fail-closed delivery

A prompt never waits for a window that cannot answer it:

1. Before an approval or a question batch waits, the server looks at the windows that watch the session through `AgentService.Watch`. An approval needs a window that handles `approval`, a question batch one that handles `clarify`, and a batch with a `secret` question one that also handles `secret`. A watching window that declared no kinds handles none. When no watching window handles the kinds, and no other watcher such as a chat app follows the session, the prompt settles at once as undeliverable and the agent is told, so the turn goes ahead without waiting for a timeout. In a session no window watches, prompts keep waiting.
2. `HelloPart.open_requests` lists only the prompts whose kinds the calling window handles, after the declaration of the same call applied. Approvals come first, oldest deadline first, and question batches after them. A `Hello` without `Icebath-Window` lists every open prompt.
3. When a later `Declare` or `Hello` changes the kinds a window handles, the server checks every session that window watches again. An approval no watching window can answer ends with `withdrawn` `{kind: "approval", reason: "notify_failed"}`, and a question batch ends with `{kind: "questions", reason: "cancelled"}` followed by an empty `questions` event (Section 2.5). The `SkillsService.Secrets` and `BrowserService.Codes` streams of a window that stops handling `secret` or `browser_code` end, and their prompts stay open for other windows. A window that drops `sudo`, `doctor` or `status` keeps its stream and gets no new asks.

### 1.8 The client's own doctor checks and status sections

A client knows facts the server cannot see: whether the system granted it a permission, what it renders, its own version and its connection. It adds its own checks to every doctor report and its own sections to every status report the server builds for its window. The server asks the client over a stream, and the client answers by RPC.

#### Doctor checks

1. Declare `doctor` in `handled_requests`, or `server_requests` true with no list (Section 1.7), and see `doctor` in `negotiated_requests`.
2. Open `DoctorClientService.Asks` with `Icebath-Window`. A call without a window gets `failed_precondition` ("Only a client that identifies itself can run its own checks."), and a window whose declaration leaves `doctor` out gets `failed_precondition` ("This client did not declare support for doctor requests."). The server sends the response headers once it recorded the stream, so a client that waits for them before it calls `DoctorService` gets its checks in that call. A second `Asks` from the same window replaces the first, which ends. The stream keeps the window live.
3. From then on every `DoctorService.Checks`, `Run` and `Dismiss` call of the same window, and every `/doctor` the window runs, asks the client before it plans:
   - The plan ask: `Ask{id, run: {profile, live: true}, plan_only: true}` with the time limits. The client answers within `timeout` with `AnswerRequest{id, plan}`, where `plan` lists its areas and every check of the profile, each with `client` true. The server applies the call's own filters to the client's checks and its own together.
   - A run ask, one for each client check the call runs: `run` carries `profile`, `live` true and `only` with that check's name. The client answers with one `Result{check, findings, took}`, where `took` is in milliseconds and each finding has `ref` `<check>/<key>` and `repairable` set when the client can repair it.
   - A repair ask: `run` carries `profile`, `live` true, `repair` true and `finding` with the ref to repair. The client runs that check, repairs that finding under `repair_timeout`, records `Repair{ref, said, error}` in the result's `repairs`, and runs the check again.
4. An `Ask` with `ended` true carries the `id` of an earlier ask and nothing else: the call that asked ended, so the client stops that work, a repair included, and answers nothing.
5. The client answers every other ask with `DoctorClientService.Answer`, echoing `id`. `AnswerResponse.gone` is true when the server no longer waits for that answer.
6. When the stream ends, the client opens it again after 3 seconds, and stops for good when the server refuses it with `failed_precondition`, `permission_denied` or `unimplemented`.

The server's rules:

- `Ask.timeout` is the setting `doctor.timeout` (15 seconds by default), `live_timeout` is `doctor.live_timeout` (30 seconds) and `repair_timeout` is `doctor.repair_timeout` (10 minutes). The plan ask waits `doctor.timeout`, and a run or a repair waits its limit plus 5 seconds, so a client that bounds its own work by the limit reports a slow check itself.
- A client check is refused when its name does not match `^[a-z0-9][a-z0-9_-]*(\.[^\s/.]+)+$`, its title is empty, its area is not one of `install`, `system`, `settings`, `storage`, `models`, `network`, `tools`, `programs`, `voice`, `chats`, `automation`, `extensions`, `safety` and `profiles`, it is named like a server check, or it is named `client.checks`.
- Problems become one failing finding of the check `client.checks` (title "Client checks", area `system`): a plan that does not come within `doctor.timeout` (key `late`), an answer with `error` set (key `refused`), and refused checks, which the finding lists (key `unusable`). A run ask answered with `error` gives the check one failing finding with key `refused`, and a stream that closes before the answer fails the check with "the client closed before answering".
- Client checks sort among the server's checks by area and `order`. The server keeps dismissals of client findings like its own.

#### Status sections

1. Declare `status` and see it negotiated, then open `StatusClientService.Asks` with `Icebath-Window`, under the same refusals ("Only a client that identifies itself can provide its own status sections.", "This client did not declare support for status requests."), headers, replacement and reopening rules as the doctor stream.
2. Every `StatusService.Report` and `Dump` of the same window, and every `/system`, sends `Ask{id, report: {profile, depth, section, hidden}, limit}`. `limit` is what is left of the report's time limit: the setting `status.timeout` (10 seconds by default), or the larger `status.check_timeout` (30 seconds) for a deep report.
3. The client answers with `StatusClientService.Answer` `{id, sections, error, late, broken}` within `limit`. It builds only its own sections, keeps only the section whose name is `report.section` when that is set (the server asks again with an empty section when it looks for a title), and counts the sections it left out in `late` and `broken`. It masks its own secrets: a secret shows its first 4 and last 4 characters (`***` when shorter than 12 characters), or `Set` when `hidden` is true.
4. An `Ask` with `ended` true stops the work of that `id`, and the client answers nothing.

The server's rules: a section with no name, or named like a standard section (`icebath`, `computer`, `profiles`, `server`, `models`, `sessions`, `chats`, `automation`, `tools`, `extensions`, `voice`, `media`, `safety`, `settings`, `logs`), is counted broken. An answer with `error` counts as one broken section. A client that does not answer in time counts as one late section. A client that closed its stream meanwhile adds nothing. Otherwise the report adds the client's `late` and `broken` counts, marks its sections `client`, merges them only with other client sections, and sorts every section by `order`.

The Go package takes the checks and sections in `ClientOptions.Own` and `Client.Contribute` (`own.go`), and answers the asks in `internal/client` `Answer`, which opens both streams after each hello and waits up to 2 seconds for the server to record them.

### 1.9 The device bridge

A client on another computer than the server's can offer its own computer to the agent: the agent's tools then run commands and use the apps there, and the user at that computer allows each action. The client is the authority. It mints every grant, checks the grant on every command, and refuses anything else. The server carries the requests and never decides for the client.

#### Offering the computer

1. Offer the computer only to a server whose `features` hold `device_bridge`, over the network: a call in process never takes a device, and a process the agent started cannot declare one.
2. Declare it with `ServerService.Declare` (or in `Hello`) under `Icebath-Window`, with a stable `device_id` kept on the client's computer and `mode` `ask`, `always` or `off` (validation in Section 1.6). With `ask` or `always` the declaration describes the computer: `os`, `os_version`, `arch`, `hostname`, `username`, `home`, `shell`, `shell_available` (a POSIX shell exists), `cwd` and `temp_dir` in the form the shell understands, `computer_use` (the computer can drive its own apps) and `app_version`. With `off` it carries `device_id` alone, so the server learns the device is off and nothing about the computer.
3. Keep `DeviceService.Serve` open while the connection lasts (below).
4. A change of mode is a new declaration. The client forgets every grant it gave when the mode changes, and `off` also stops every command still running and ends the stream.

#### The Serve stream

1. Open `DeviceService.Serve` with `Icebath-Window`. Without it the server answers `failed_precondition`.
2. Send `ServeRequest{open: {device_id}}` first. A first message that is not `open`, or an empty `device_id`, gets `invalid_argument`. A window that has not declared that device, declared it `off`, or declared another device, gets `failed_precondition`.
3. The server answers once with `ServeResponse{ready: {device_id}}`. The stream keeps the window live.
4. The server sends `ask` messages. Each `Ask` carries an `id`, unique on the stream and counting up from 1, the `device_id` it means, the `profile` and `session_id` it acts for, and one request: `authorize`, `exec`, `cancel` or `release`.
5. The client answers each ask by `id`, in any order and concurrently, with `ServeRequest{answer: {id, <result>}}`: the result that matches the request, or `failed{code, message}`. `REFUSAL_DENIED` (4403) means execution is off or the grant is missing, expired or unknown. `REFUSAL_OTHER_DEVICE` (4404) answers an ask for another `device_id`. `REFUSAL_FAILED` (4500) means the client could not run it. The server keeps at most 500 characters of `message`, on one line. A second ask under an `id` still being answered is answered `REFUSAL_FAILED`.
6. `ServeResponse{withdrawn: {id, reason}}` says the server stopped waiting for an ask: `reason` is `cancelled` when the call stopped and `timeout` when its wait ran out. The client takes down a consent prompt it shows for that ask and stops its work. An answer that comes after it is dropped.
7. The stream ends with `aborted` when another `Serve` of the same window took over, when the window turned execution off or declared another device, or when the window's record expired. When the client closes its sending side the stream ends without an error. When the stream ends, every ask still waiting fails at once.
8. When `Serve` fails with `failed_precondition`, as after a server restart, the client declares the device again before the next stream. The Go client waits 1 second before it opens the stream again and doubles the wait up to 1 minute, and starts again at 1 second after a stream that lasted more than a minute, or after a change of mode.

#### The asks

| Request | Fields | The client's answer | The server's wait |
| --- | --- | --- | --- |
| `authorize` | `tool` (at most 64 characters), `summary` (one line, at most 500), `detail` (the whole command, path or input, at most 1,000,000), `tool_call_id` (at most 200), `hidden` | `AuthorizeResult{grant, scope, expires_in_seconds, denied, reason}` | 10 minutes |
| `exec` | `exec_id` (1 to 64 characters), `grant`, `command`, `login`, `timeout_seconds` (1 to 86,400), `stdin` (optional), `cwd` (at most 4,096) | `ExecResult{output, exit_code, truncated}` | `timeout_seconds` plus 30 seconds |
| `cancel` | `exec_id` | `CancelResult{cancelled}` | 10 seconds |
| `release` | `grant` | `ReleaseResult{released}` | 10 seconds |

- `authorize` asks before one tool call acts on the computer. In `always` the client answers at once with a session grant. In `ask` it asks the user, one action at a time, to allow once, allow for this session or deny. The server writes every hidden or control character of `tool`, `summary` and `detail` as a visible escape (`\x1b`, `\U000e0041`) before it cuts them to their limits, and sets `hidden` when it found one. A client reveals them again before it shows them, since a server it cannot trust may skip it, and tells the user when `hidden` is set. A text cut to its limit ends with "[N more characters not shown]".
- A grant is at most 200 characters, and the client binds it to the ask's `profile` and `session_id`. `scope` `SCOPE_ONCE` covers this one tool call, and `SCOPE_SESSION` covers the later calls of the session for `expires_in_seconds` (0 means 12 hours). A denial sets `denied` and leaves `grant` empty, with `reason` empty when the user denied, `off` when execution is off, or another reason of the client (at most 500 characters). The Go client keeps a once grant for 2 minutes and a session grant for 12 hours, and at most 1024 grants.
- `exec` runs `command` with the computer's bash: `bash -c`, or `bash -lc` when `login` is set, in `cwd` (a missing folder fails with exit code 126) or the client's default folder, with `stdin` on its standard input. Standard output and standard error come back together as UTF-8. Past `timeout_seconds` the client stops the command and answers exit code 124, and a cancelled command answers 130. The client keeps the last 1 MiB of output and sets `truncated` when it cut the head. The client refuses an exec whose grant it did not mint, whose grant expired, or whose grant belongs to another profile or session, with `REFUSAL_DENIED`, and refuses an `exec_id` still running on the same stream. Commands get the computer's environment without any variable named like a credential and without icebath's own variables.
- `cancel` stops a running exec and its whole process tree, and only the session that started it on the same stream may stop it.
- `release` drops a once grant, and only the session that holds it may drop it.

#### The server's grants

- The server keeps a session grant for the session's later calls until it expires, at most 7 days, and asks no `authorize` while it lasts.
- When a tool call that got a once grant ends, the server sends `release`, unless a background process the call started still runs. The grant then stays with the session for that process's polls and its kill.
- When the client refuses an exec with `REFUSAL_DENIED`, as after a client restart, the server forgets that grant and asks `authorize` once more for the same call. Work outside any call, such as a poll of a background command, asks for a standing grant with the tool `process_manage` and the summary "Keep checking on a background command already running on your computer". A user who declines it, or lets it lapse, is not asked again until a call brings a grant or the device is declared again.
- An answer to `authorize` with no grant, a grant of more than 200 characters, or `denied` set refuses the call, and the agent is told not to retry it there.

#### Which computer a session uses

Each session has one device, sticky across reconnects:

- When a window that declared a device with execution on starts showing a session with `AgentService.Watch`, a session with no device takes that window's device. A window that declares its device on takes every session it shows that has none yet.
- When the user writes in a session from a window that declared a device (`AgentService.Send`, `Edit` or `Redirect`), the session takes that window's device, also from another computer. Showing a session alone never moves it from another computer.
- A window of the same computer (the same `device_id`) takes the session over across a reconnect, keeping its grants. A request goes to the window that holds the session, else to another window that serves the same device and reaches the profile, preferring one that shows the session.
- A window that goes away does not drop the device: the agent's calls on that computer fail as not connected until a window serves it again. A device turned off keeps the session's device withdrawn, with every grant forgotten, and a call is refused at once. The same device declared on again, from any window, takes the session back with no grants.
- A request reaches a window only for a session of a profile the window's connection reaches. A delegated session reaches the device of the session it was delegated from, up to 16 levels. A session that compacts into a new session hands it its device. A hosted profile never gets one.
- The agent's tools take an argument `device` with `user` for this computer and `agent` for the agent's own machine (Section 4.3). A turn acts only on the device the session had when the turn began.

The Go package offers the computer with `ClientOptions.Device` and changes the mode with `Client.SetDeviceMode` (`device.go`). It keeps the device ID and mode in `device.json` in the client's own settings folder, so a server can neither set nor widen them.

### 1.10 Deadlines, repeats and restarts

Every RPC can carry three method options in its `.proto`, and Section 5 lists them for every RPC. A client decides only from these options how long it waits for a call, whether it may send a call again after a lost answer, and whether it may send a call to the server that took a settings folder over. It never decides from an RPC's name. `proto/icebath/options/v1/options.proto` defines the two icebath options.

| Option | Value | What a client does |
| --- | --- | --- |
| `idempotency_level` | `NO_SIDE_EFFECTS` | The call changes nothing another call or another client can observe. A client may send it again at any time. Under the Connect protocol the server also takes such a unary call as an HTTP GET. |
| `idempotency_level` | `IDEMPOTENT` | A second identical call leaves the same state and gets an answer a client can treat as the first answer. A client may send it again after a lost answer. |
| `idempotency_level` | not set | A second call may do the work again. A client sends it again only when its request carries a non-empty `request_id`, or when the user asks for it. |
| `(icebath.options.v1.call)` | `CALL_CLASS_LONG` | The unary call can run for minutes: an install, a download, a model call, a backup. A client gives it no deadline. |
| `(icebath.options.v1.call)` | not set, `CALL_CLASS_UNSPECIFIED` or `CALL_CLASS_PROMPT` | A prompt call. A client gives it the request wait. |
| `(icebath.options.v1.restartable)` | `true` | The call opens or reads a session. When a settings folder's server on the client's computer restarts before it answers, the client may send the call again, unchanged, to the server that takes the folder over. |

A streaming RPC has no call class. The server never limits how long a call takes. A client that wants a deadline sends `Connect-Timeout-Ms` (Connect protocol) or `Grpc-Timeout` (gRPC and gRPC-Web), and the call then fails with `deadline_exceeded`.

#### The client's waits

A client's waits are the client's own settings, and the server keeps none of them. The Go package reads them from the client process's environment when the program does not set them, and a client in another language does well to use the same values:

- **Request wait**: 2 minutes. `ICEBATH_RPC_TIMEOUT_MS` sets it in milliseconds, and `0`, `none` or `unlimited` take the limit away. Any positive wait is at least 5 seconds.
- **Connect wait**: 15 seconds, how long a client waits for a saved server to answer before it falls back to another server (Section 1.13). `ICEBATH_STARTUP_TIMEOUT_MS` sets it in milliseconds, from 5 seconds to 5 minutes.
- **Quiet wait**: how long a stream stays quiet before the client asks whether the server still answers. It is the request wait, at least 5 seconds, and a client without a request wait never asks.
- **Ping wait**: 15 seconds, how long the client waits for the answer to that question.
- **Restart look**: 5 seconds, the longest pause between two looks at a settings folder's restarting server.

#### A prompt call that times out

1. The client sends a prompt call with the request wait as its deadline. When the caller set an earlier deadline, the client keeps that deadline and never offers the call again.
2. When the wait runs out after the request was sent, the server may have acted on it. Sending it again changes nothing when the call's `idempotency_level` is `NO_SIDE_EFFECTS` or `IDEMPOTENT`, or when the request carries a non-empty `request_id`. Otherwise a second send may repeat the change, and a client warns the user to check whether the change took effect.
3. A client may offer the user to send the call again. The Go package asks the program's `ClientOptions.TimedOut` callback, with `TimedOut.Changes` set for a call whose second send may repeat a change. A call sent again sends the same request.
4. A call the client does not send again fails with `deadline_exceeded`.

#### A stream that goes quiet

A long or streaming call has no deadline. A stream stays open for as long as the client wants what it sends. When a stream has received nothing for the quiet wait, and the connection has not carried an answer in that time either, the client calls `ServerService.Ping`, which the server answers without consulting any subsystem, and waits the ping wait for the answer. A server that does not answer is gone: the client ends the stream (the Go package ends it with `unavailable` and the cause `Silent`) and reconnects. The listener does not send HTTP/2 pings itself, so a client that relies on its transport's pings turns them on in its own transport.

#### Request IDs

A request that has a `request_id` field accepts the same request again under the same ID without applying it twice. A client makes a new random ID for each new action and sends the same ID when it sends that action again. The protos say which requests carry the field. The rules per family:

- `SessionService`: a repeat under a used ID returns the first call's answer (`Create` and `Branch` return the session the first call made). A repeat under a used ID with different parameters is refused. `Create` takes a `request_id` for a top-level session only, and refuses it together with `parent_id`. `Archive` takes no `request_id` with `dry_run`.
- `AgentService.Send`: a send repeated with the same `request_id` after a lost answer finds the message, and the session that a first send with `start` made, and sends nothing twice.
- `AgentService.Run`: a run sent again with the same `request_id` after its stream broke before `result` sends the message once and follows the same turn. The second `started` event is a repeat, and a client drops it. A run is never sent to another server.
- A change that a client sends again after the session fences refused it (Section 1.11) uses a new ID (the Go package appends `:fenced` to the program's ID).

#### Restart recovery

A server that stops or restarts does this in order: its control channel answers `draining`, it sends the last `ServerService.Hosting` event with `leaving` set, it ends every open call and stream, and it forgets its tickets. The next server has a new `instance` and keeps nothing a client declared. A client on the server's computer recovers like this:

1. It asks the control channel `identify` (Section 1.2) until it answers `ready` with an address. While the channel answers `starting` or `draining`, an installation update is in progress, or a service manager is about to start a server for the folder, it waits. Each pause starts at 500 milliseconds and doubles up to the restart look, and half of it is drawn at random so that a folder's clients do not all ask at once.
2. It mints a ticket for the new `instance` with the purposes it asked for before, and dials again.
3. It calls `ServerService.Hello` with its cursors and declaration (Section 1.6), then opens its streams again (Section 4.6).
4. A unary call whose `restartable` option is set, and which failed with `unavailable` while the server restarted, goes again, unchanged, to the new server when its request has no `request_id` field (a read) or a non-empty `request_id`. A request whose `request_id` field is empty never goes again. The client waits for the new server at most 7 minutes (2 minutes for the old server to stop and 5 for the new one to start). Then it gives up with `unavailable`, or with `canceled` when its caller stopped waiting.

The Go package carries a restartable call across a restart this way for a client made with `Local` or `Connect` (`internal/client/restart.go`). A call without the `restartable` option fails with the old server's error, and the client sends it again under the rules above. A ticket minted with `restart_wait` set to `refuse` is refused while the server drains (Section 1.2).

`DaemonService.Restart` and `Stop` refuse a caller that is not on the server's computer with a host-scoped `interactive` ticket (`permission_denied`). While work runs they fail with `failed_precondition` and say what they would interrupt, unless `interrupt` is set.

### 1.11 Windows, presence and activity

#### Window records

The server keeps a record for each window ID it receives in `Icebath-Window`: the window's declaration (Section 1.6), label, device and presence reports.

1. A window is live while at least one streaming call that carries its `Icebath-Window` is open. A unary call keeps nothing open.
2. After its last stream closes, the window stays live for 60 seconds, its grace period. That is twice the 30 second limit on the pause before a client holds its profile again (Section 1.12). A client that reconnects to the same server within that time keeps its record.
3. A record made by `Declare` or `Hello` while no stream is open expires 60 seconds after it was made, unless a stream opens.
4. When the grace ends without a stream open again, the server deletes the record, withdraws the device the window declared, and releases every session the window held for writing. Session views end with the stream that holds them.
5. A restarted server keeps none of the window records, so a client calls `Hello` again after every reconnect.

Every window holds `ProfileService.Attend` open on each server it uses (Section 1.12), which keeps it live while it shows nothing else.

#### Reporting activity

A window says whether the user is at it with `ServerService.Activity`. The server uses the reports to decide where the user is when it sends a notice for a session, and `ServerService.Viewers` reports them.

1. The window sends `ActivityRequest`:
   - `sessions`: every session the window shows right now, at most 16 non-empty IDs, each at most 256 characters long. Each report replaces the window's earlier statement.
   - `idle_seconds`: seconds since the user's last input, a finite number that is not negative.
   - `basis`: `system` when the client measured the computer's idle clock, `window` when it counts input inside its own window only. Every report sets one of the two, a report with `away` included.
   - `can_alert`: whether the client can get the user's attention for these sessions itself. Absent means true.
   - `away`: the user is gone now (the computer locked its display, or is suspending). It clears the window's reports.
2. A report outside these rules fails with `invalid_argument`. A report on a connection without `Icebath-Window` is accepted and kept nowhere, and `CapabilitiesResponse.client_activity` is true only with a window.
3. A client sends its reports one at a time and in order. While one is still being sent it keeps only the newest report waiting and sends it next, so an older report never lands after a newer one. A report equal to the one being sent, or to the last one sent while none is being sent, leaves nothing waiting. After it reached another server it sends its newest report there again.

The Go package sends reports this way through `Client.Presence` (`presence.go`).

#### Viewers

`ServerService.Viewers{profile, session_id}` lists every window with an `AgentService.Watch` stream open on the session. An empty `session_id` fails with `invalid_argument`, and an empty `profile` means the window's profile. Each `Viewer` has the `name` and `kind` the window declared, `idle_seconds` (absent when no input and no report counts for the session), `basis` (`input` for input this server saw, `system` or `window` for a client report, empty when none counts) and `can_alert` (absent while no report from that window counts for the session).

#### Session fences

A change to a session that a client showed carries the session as the client read it, so the server refuses a change made from a stale view:

1. `SessionService.Rename`, `Mark`, `Branch` and `Delete` send `expected_revision` set to `Session.runtime_revision` and `expected_generation` set to `Session.runtime_generation`. `AgentService.SetEdits` sends the revision only.
2. When the store refuses the change with the `sessionsv1.Refusal` reason `revision_conflict` or `stale_generation`, the client reads the session again with `SessionService.Resolve{ref: <id>}`. An ID that now resolves to another session is gone.
3. The client sends the change once more with the new fences, under a new request ID.

The Go package does this in `Client.RenameSession`, `MarkSession`, `BranchSession`, `DeleteSession` and `SetEdits` (`fences.go`).

### 1.12 Profiles and Attend

A settings folder holds profiles, each with its own settings, providers, keys, sessions, skills and extensions. One server serves every profile in its folder, and each call works in the profile that its request or its `Icebath-Profile` header gives (Section 1.5).

#### Listing and switching

1. `ProfileService.List` answers `profiles` (the default profile first), `active` (the calling window's profile, or the server's start profile for a caller without a profile), `unfinished` (deleted names whose cleanup did not finish), `install_id` (the installation that answered, so a client connected to several servers tells them apart), `default_profile` (the permanent default profile) and `opening_profile` (the start profile). A connection whose ticket binds one profile lists that profile only.
2. `ProfileService.Switch{name}` checks that the connection reaches the profile (otherwise `permission_denied`) and that the profile exists and windows can use it. It answers the `Profile` with `active` set and changes nothing on the server.
3. After a switch the client sends the new name in `Icebath-Profile` on every later request, moves its hold (below) to the new profile at once, and reopens from the start every stream that follows the window's profile.
4. A connection whose ticket binds one profile reaches only that profile. To switch, a client on the server's computer mints a ticket for the new profile, or a host-scoped `interactive` ticket, and dials a new connection (Section 1.2).
5. `Profile.unusable` says why no window can use a profile, `Profile.elsewhere` why this server does not run it, and `Profile.served` whether a live icebath process runs its schedules and chat apps. `Profile.windows` counts the other windows that hold the profile.

#### Holding a profile

Every window holds `ProfileService.Attend{profile}` open on each server it uses, for the profile it works in (empty for the server's active profile). While the hold lasts, the server keeps the window's record when no other stream is open, counts the window in `Profile.windows`, never deletes the profile under it unannounced, and tells it when the profile is renamed or deleted.

1. The server sends the response headers once the hold is recorded. When the window asks for a profile that was renamed while the window was away (a name that another profile keeps in `previous_names`), the server holds the window on the new name and sends that rename as the first message.
2. `AttendResponse.renamed`: the profile has a new name. The window works in the renamed profile from now on, and sends the new name in `Icebath-Profile`.
3. `AttendResponse.deleted`: the profile is gone. The window works in `fallback`, the permanent default profile, and never assumes that name.
4. When the server refuses the hold with `not_found`, the window looks for its profile in the `previous_names` of the profiles that `ProfileService.List` answers. It works in the profile that lists it, and otherwise in the default profile.
5. When the hold breaks, the window makes it again after a pause of 1 second, doubled after each break up to 30 seconds. The pause starts over at 1 second after a message arrived, or once a hold lasted longer than the pause. A window that switches profile moves its hold at once. A hold refused with `unimplemented` ends for good.

The Go package holds every window this way (`attend.go`).

### 1.13 Hosting, the saved server and moving to another server

#### Following the host of a settings folder

A client attached to a settings folder's server on its own computer keeps `ServerService.Hosting` open. The first `HostingEvent` gives the process that hosts the folder: `pid`, and `embedded` true when a program runs the server inside its own process. When that process stops hosting the folder, the server sends a last event with `leaving` set, and `replaced` set when an icebath server took the folder over from a program that hosted it. The stream then stays open until the client closes it. A process that does not host its folder for other clients refuses the stream with `failed_precondition`.

1. A stream that breaks while `identify` still answers the same `instance` as `ready`, or does not answer while the host process lives, is opened again after 1 second.
2. A host that answers `unimplemented`, or refuses the stream 3 times in a row before any event while `identify` still reports it, is not followed.
3. After the last event, or after a broken stream once `identify` reports another instance or answers nothing, the client moves to the folder's next server (Section 1.2). It keeps the old stream open until it stopped using the old connection, so the leaving host waits for it before it closes. A client that does not move closes the stream at once, so the host does not wait out its 5 second grace for it.

The Go package follows the host this way (`internal/client/follow.go`).

#### Before leaving a server

`ServerService.Busy` reports the running work the caller may see: `working_sessions`, `waiting_sessions` (sessions waiting for the user), `running_subagents`, `profile_busy` (why no profile folder may move or be deleted right now, empty when every folder is free) and `summary` (a sentence that says what runs and says to stop it or wait, empty when the server is idle). A connection whose ticket binds one profile hears only about work that holds a profile it reaches. A client calls it before it leaves a server and tells the user what keeps running there.

#### A server's link

`ServerService.Link` builds the connection link for a client on another computer. `url` carries the password as user info (as in `http://icebath:PASSWORD@192.168.1.20:7433`), `address` is the same link without credentials, `password` is just the password, and `has_password` says whether the listener requires a password. The address comes from `server.public_url`, and from the address the server listens on when that setting is empty. When no other computer can reach the server, `problem` says why and what to do, and `url` is empty. The link reaches every profile, so a connection whose ticket binds one profile is refused with `permission_denied`.

#### A profile's saved server

A profile can save another icebath server, and that profile's clients on this computer then use it instead of this server. The server keeps it in `<settings folder>/profiles/<profile>/server.json`, a JSON object `{"address": "<url>"}` that only its owner can read, which a client reads itself when no server runs. `RemoteService` manages it:

- `Get{profile}` answers the saved server. A caller on this computer with host scope gets `address` with the password, so it can connect there, and any other caller gets the address without credentials. `shown` is the address without credentials, `has_password` says whether a password is saved, `insecure` says the server is on another computer and reached over plain HTTP, and `problem` says why the file cannot be read. `Watch` streams the same answer at once and again each time any program changes it.
- `Set{profile, address, password, clear}` saves a server or clears it. `address` is a URL with `http` or `https`, or a host with an optional port, which means `http` and port 7433, and a link from `ServerService.Link` is accepted unchanged. `password` replaces a password the address carries. Saving needs `protections:lower` (Section 1.4), because it changes where the profile's clients send their work and credentials. Clearing needs no more than the profile.
- `Check{profile, address, password}` checks within 15 seconds whether the saved server, or the address given, answers and takes its password.

#### The join rule

A client program that serves a user on the server's computer picks its server for a profile in this order. The Go package does it in `icebath.Connect`.

1. The profile's saved server, when it answers within the connect wait (Section 1.10).
2. Otherwise the folder's server on this computer, reached through the control channel (Section 1.2), which a service manager may be asked to start.
3. Otherwise a server that the program starts inside its own process.

While it works on the second or third choice, the client asks the saved server again every 30 seconds, with a 5 second wait, and reports when it answers. Before it leaves a server it started itself, it closes that server's idle sessions (`AgentService.Ongoing`, then `AgentService.Shut{idle: true}`), and it refuses the move while `ServerService.Busy` reports work. It refuses a move back to the saved server while that server lacks a session the client shows, which it checks with `SessionService.List` by ID with every include flag set.

#### Moving

When a client moves to another server (the saved server answers again, the host left, an icebath server took the folder over), it starts over there:

1. It ends every stream it holds on the old server. A Go client made with `Connect` ends them with `unavailable` and the cause `ErrMoved`, and keeps one `*connect.Client` that sends every later call to the new server.
2. It calls `ServerService.Hello` on the new server without the old server's cursors, sends its last activity report again, and holds its profile there (Section 1.12).
3. It opens its streams again at once, with no pause and no cursor, since no cursor from the old server holds on the new one (Section 4.6).

#### Servers that serve sessions only

When `CapabilitiesResponse.features` lists `sessions_only`, the server serves sessions and leaves the folder's chat apps and scheduled jobs to its clients. A client attached to such a server runs them itself, in its own server that publishes nothing, and each profile's schedules lock decides which process runs that profile's schedules.

## 2. Sessions and the agent

### 2.1 Sessions

`SessionService` (`proto/icebath/sessions/v1/sessions.proto`) keeps a profile's stored sessions, and `AgentService` (Sections 2.2 to 2.4) runs them. A session that compression continued is a chain of segments, and a client opens the newest segment.

#### Finding a session

- `List{profile, filter}` lists the sessions that match a `Filter`, newest activity first. `Filter.folder` lists the sessions in a folder's workspace (its git checkout root, otherwise the folder itself), so `List{filter: {folder, limit: 1}}` answers this folder's newest session. `Filter.tree` orders sessions as trees: roots that are not archived come first, then pinned sessions, then sessions held by a live process, then the rest by newest activity. Children follow by newest activity, and every cycle starts its own tree. `Session.depth`, `parent_title`, `source_title`, `relation_title` and `live` describe each tree row, and `ListResponse.archived` counts the archived sessions left out.
- `Resolve{ref}` finds a session by exact ID, unique ID prefix or title. With `lineage` set it also returns the compression chain, oldest first.
- `Continue{profile, folder, named, last}` answers which session a client continues. The server keeps nothing per client, and tries in this order:
  1. `named`, a session the user gave (an ID, a unique ID prefix or a title). When it is set, nothing else is tried. A name without a matching session is refused with `not_found`, and a task board worker's session with `failed_precondition`.
  2. `last`, the session the client showed last in its place, which the client keeps itself, while it exists and no task board worker owns it.
  3. The newest session in the workspace of `folder`.
  4. The profile's newest session.

  Steps 3 and 4 leave out sessions of scheduled jobs, subagents and task board workers. When nothing is found, the answer has no `session` and `from` is `CONTINUED_UNSPECIFIED`.
- `Conditions{profile, use}` lists the conditions a filter takes as text, and `ParseFilter{profile, values, use, base, zone}` reads condition text into a `Filter` with `narrowed`, `problems` (each with `key` and `error`) and a `summary`. The keys are `idle`, `title`, `source`, `folder`, `recent`, `after`, `before`, `model`, `provider`, `branch`, `ended`, `user`, `chat`, `kind`, `messages`, `tokens`, `calls` and `cost`, plus `archived` and `pinned` for the unspecified use and for deletion, or `running` for archiving. Times are days, spans such as `30m`, `5h`, `2d` and `1w`, or dates. Ranges are `10`, `10-200`, `10+` and `-200`. Switches are `true`, `false`, `yes`, `no`, `on` and `off`.

#### Changing sessions

1. `Create{..., request_id, worktree, worktree_name}` starts a session, though a client usually lets `AgentService.Send` create it (Section 2.4). `worktree` true asks for a git worktree that the session owns, false refuses one, and unset follows `tools.worktrees.own_tree`. `Session.worktree` describes such a worktree. `Create` is a long call.
2. `Rename`, `Delete`, `Mark` (pinned, archived, hidden, read) and `Branch` change a session under a receipt. Each takes a `request_id` (Section 1.10) and the session fences (Section 1.11).
3. `Delete` deletes a session with its continuations and subagents. When a session's work blocks the delete, the server refuses it and `Refusal.session_id` gives the blocking session. `clear_blockers` clears the blockers first. A blocked delete's message points to `/queue clear` or `/discard`.
4. `Prune{filter, every, dry_run}` and `Archive{filter, every, dry_run}` delete or archive the sessions that match, or list them on a dry run. A prune without a condition uses the retention default. An archive whose only condition is `idle` is refused with `invalid_argument`.
5. `Save`, `Restore` and `Maintain` are task streams. Each ends with a message whose `done` is set, and its `failed` says whether the task failed. A stream that ends before that message was cut, and the client says that the server stopped before the task finished. `Save` with output `-` returns the files to the client, and `Restore` takes a file on the server's computer in `path` or an export the client sent in `upload` (Section 4.5).
6. `Lost` lists turns that a server crash or stop interrupted, and `Discard` discards them so the session takes new input again.

A refusal from the session store carries `sessionsv1.Refusal{reason, field, detail, session_id}` as an error detail, and a client branches on `reason` (Section 4.10). A store failure that the store classified keeps its own code (Section 4.10). Any other store failure reaches a client as `deadline_exceeded` or `canceled` when the request ran out of time or was stopped, and as `failed_precondition` with a whole sentence otherwise.

#### Following the session list

`SessionService.Watch{}` streams changes to the sessions in the caller's profile: created, updated or deleted session IDs. Every stream's first message sets `opened` and carries an empty `ids`. On that message the client fetches the list it shows, which covers what changed before the stream opened or while it was down. A later message with an empty `ids` asks for the same whole fetch, and no later message sets `opened`. `list_revision` and `list_cookie` let a client tell whether its list is current. `SessionService.Notices` returns the store's one-time notices, each once to each window.

#### Reading a transcript

`Get` returns a session with its display messages. `Page` returns a slice of messages (`active`, `display` or `all`), optionally across the whole compression chain. `Expand` returns the complete content of one display message. `Timeline` lists the user's prompts across a session and its continuations, and `Jump` returns the page around one of them. `Prompts` lists the user's prompts newest first, for rewinding. `Stored` reads stored messages and compaction handoffs straight from the store, by cursor or backwards by page. `Message.result` (51) is a tool message's typed result (Section 4.3), sent on role tool only and never stored.

### 2.2 Watching a session

`AgentService.Watch` (`proto/icebath/plugins/agent/v1/agent.proto`) is the one stream that shows a session. A client builds what it shows from it (Section 2.3) and never polls storage.

#### Opening the stream

1. The client opens `Watch{session_id, profile}`. An empty `profile` means the window's profile, and otherwise the server's active profile. A session in another profile does not match.
2. After a break on the same server, the client adds `after_sequence` and `epoch`: the last numbered event's sequence number and epoch, and only when it holds both. After a move to another server, or a profile switch, it sends neither.
3. The first event is `cursor`, before any state or message. Only `continued` may come before it, and a stream that moves from a stored session to its live run sends a `cursor` again.
4. A stream that opens fresh then sends the snapshot: the session's `state`, its messages, the pending prompts (`approvals`, `questions`), the `queue`, the staged attachments (`attached`), the `activity`, the task list (`todos`), the reply's whole subagent fan-out (a running subagent as `start`, a queued one as `spawn_requested`, a finished one as `complete`), and every kept notice as `notice` text. It ends the snapshot with `snapshot_end{busy, live}`. Events in the snapshot carry `sequence` 0.
5. A stream that resumes from a cursor the run still covers skips the snapshot: it gets only the events it missed, and then live events.
6. After the snapshot, events are live and in sequence.

The server refuses the watch with `resource_exhausted` when the window has as many sessions open as `sessions.max_open_per_window` allows, and with `not_found` when the session is gone. The stream ends with `aborted` when this process released the session, and the client then opens it again at once.

#### Cursors and epochs

`Cursor{epoch, sequence, resumed}` gives the stream's position. An empty `epoch` means the session's events are not numbered (a stored session without a running reply).

1. A `cursor` with `resumed` false, a `cursor` whose epoch differs from the client's epoch, or a `cursor` that arrives before the client has a number, sets the client's number to `Cursor.sequence`.
2. A resumed `cursor` on the client's epoch keeps the client's own number, and the missed events follow it.
3. A live event whose `sequence` is not above the client's number is a duplicate, and the client drops it. Otherwise the client takes it and keeps its `sequence` as the number.
4. After a reconnect the client sums up its cursors in `ServerService.Hello` (Section 1.6): `watermarks[session]` is the client's number, `epochs[session]` its epoch, and `profiles[session]` the session's profile. `HelloPart` answers the events after each watermark and the prompts still open.
5. `AgentService.Events{session_id, after, epoch}` returns the events after a cursor together with the prompts still waiting, for a client that catches up without a stream. An empty `epoch` skips the epoch check.

#### Every event

`WatchResponse.sequence` is the event's position in the session's event sequence, 0 in an opening snapshot. The event is one of these fields:

| Field | What it is |
| --- | --- |
| `cursor` | The stream's position (above). |
| `snapshot_end` | The end of an opening snapshot. `busy` says whether a reply runs, and `live` is false for a stored session without a running reply. Anything the snapshot did not send is empty. |
| `state` | The session's state: provider, model, effort, profile, context use, cost, goal, folder, project, account, owner, `holder` and `mine` (whether this window may write to the session), `columns` and `rows`, and the rest of `State`. |
| `message` | A transcript message (`icebath.sessions.v1.Message`). |
| `changed` | An existing message that was edited or retracted, matched by `id`. |
| `delta` | A piece of the reply's text and reasoning, sent while the model produces it. `restart` starts the live text over. |
| `rewind` | The transcript lost every message after the first `messages` ones. |
| `busy` | Whether a reply runs. |
| `activity` | A background operation's label, such as compaction, empty when it ends. |
| `progress` | A running tool's progress, by `tool_call_id`. |
| `approvals` | The pending approvals, the whole list (Section 2.5). |
| `questions` | The pending question batch, cleared by a batch with an empty `id` (Section 2.5). |
| `withdrawn` | A prompt that stopped waiting: `id`, `kind` and `reason` (Section 2.5). |
| `title` | The session's new title. |
| `continued` | The session that replaced the watched session after compaction closed it. |
| `renewed` | The session that replaced the watched session when it ended for a new session (`/new`). It is the stream's last event. |
| `subagent` | A subagent in the session's spawn tree changed. |
| `queue` | The pending messages, after any change. |
| `attached` | The attachments staged for the next message, after any change. |
| `todos` | The task list, when the agent writes it, and when a stream opens on a session with a task list. |
| `control` | The goal and automation snapshot, when its revision changes. |
| `turn_started` | A turn that started. `StopRequest.turn_id` set to its ID stops only that turn. |
| `turn` | A finished turn: its ID, the user message row it answers (0 when unstored), its exit reason and `summary`, one line that sums it up (empty for a quiet turn under two seconds). |
| `stopped` | A reply stopped before it finished: `cause` (`StopCause`) and the `notice` words, sent in place of the stop notice. |
| `failure` | A turn failure with `words` (the whole sentence to show) and `remedies`. |
| `sign_in` | The turn failed because the session's provider needs a new sign-in, with `words` and `remedies`. |
| `exhausted` | The provider account ran out of quota and did not rotate, with `words` and `remedies`. |
| `noted` | A typed `Notice{kind, text, steered, command}` (below). |
| `notice` | Notice text without a kind. An opening snapshot sends every kept notice this way. |
| `tool_risk` | A finding on a tool's output, by `tool_call_id`. |
| `mixture` | A mixture-of-agents step's progress. |
| `side` | A side question's answer or a background task's result, by `task_id`. |
| `extension_event` | An event an extension published to the session's watchers, kept in the sequence (Section 4.7). |

`Notice.kind` is one of these: `QUEUED` (a message sent while a reply ran waits for the reply to end), `STOPPING` (the reply stops and the message goes next), `STEERED` (the agent reads `steered` at its next step), `REDIRECTED` (the running model call restarted with a correction), `FAILED` (the turn failed, and a `failure` event has the details), `ANSWERED` (what a slash command sent with `Send` said: `command` is the command and the text starts with it), `WARNING` (something the user should heed, such as a fallback model taking over) and `REFUSED` (input the session refused: `command` is what was refused). `text` is translated for the watching window and never starts with a mark: a client chooses its own look for each kind.

Each `Remedy{kind, label, about, line, at, provider, account}` in a failure, sign-in or exhaustion event is one thing the user can do. A client offers `label` (with `about`), and on a choice sends `line` with `Send` (such as `/retry`, `/compress` or `/model`). When `line` is empty it does what the kind asks: `SIGN_IN` starts `ProviderService.StartSignIn` for `provider` and `account` (Section 4.1), and `RETRY_AT` waits until `at`. A subagent's failure has `Subagent.failure_words`.

#### Following a session across breaks

- `continued` and `renewed`: the client follows the new session ID, forgets its epoch and number, and the next stream opens the new session from its start. `renewed` resets the whole transcript, and the client reopens at once.
- `aborted`: the client reopens at once.
- `resource_exhausted` and `not_found` end following.
- `State.profile` gives the session's profile, which later streams use, so a window that switches profile keeps following the session in that session's profile.
- Every other end of the stream is a break, and the client reopens it under the rules in Section 4.6.

The Go package follows a session this way in `Client.FollowSession` (`watch.go`), which keeps the transcript described in Section 2.3.

#### Closing a view

Ending the `Watch` stream closes the client's session view. When it was the session's last view and the window still holds other streams, the server releases the session's run after half a second, unless something in it runs or waits. A window that disconnects keeps its sessions for its grace period (Section 1.11).

### 2.3 Building a transcript

A client builds the transcript it shows from `Watch` events, one at a time and in order:

1. A `cursor` with `resumed` false starts over: the client drops its entries, its prompts (approvals and questions), the queue, the live reply text, the task list, the subagent fan-out and the tool risks. It keeps busy, activity, progress, state and title until the snapshot ends.
2. `snapshot_end{busy, live}`: busy becomes `busy`, and false clears the live reply text, the progress, the activity, the mixture step and the running turn. After a snapshot that started over, the client clears the activity, the staged attachments and the exhausted account when the snapshot did not send them. A resumed stream's `snapshot_end` clears nothing.
3. `message` clears the live reply text, drops the progress kept for its `tool_call_id`, and is appended. A user message starts a new reply number (1 for the first). A tool call waits for its result, and a message with role `ROLE_TOOL` pairs with the first call with that `tool_call_id` that still waits (first in, first out). A paired result that did not fail makes its call the newest successful call to that tool in the reply: the tool is the first label's `name`, otherwise the call's name. For a tool whose `ToolLabel.latest_only` is set, a client shows only that newest successful result between two user messages.
4. `notice`, `noted` and `stopped` (its `notice`) are appended as notice entries between the messages.
5. `changed` replaces every entry that holds the message with that `id`. It never matches by `uid`.
6. `rewind{messages: N}` keeps every notice and the first N messages and drops the rest. It gives back the text of the first user message it dropped, which a client may offer the user to edit and send again. Reply numbers and pairs are built again.
7. `delta`: `restart` clears the live reply text, then the text and the reasoning are appended to it.
8. `progress` is kept by `tool_call_id`. `questions` with an empty `id` clears the questions. `approvals` replaces the pending list. `withdrawn` removes the approval with that ID, or the questions with that ID.
9. `state` is merged into the client's state. The merge keeps the earliest `started` and the highest `cost` and `compressions`. When the new state has neither project nor folder, the merge keeps the project, folder, goal, cache hit, owner, relation, parent and conversation. When the new `context_max` is 0, it keeps the context maximum and marker. When the new model is empty, it keeps model, provider and provider title, and the account under the same provider. When the new profile is empty, it keeps the profile. While no reply runs, it keeps the last reply's latency and tokens per second when a state omits them.
10. `busy` true after false starts a reply and drops the failure, the sign-in and the exhausted account from the reply before.
11. `turn_started` sets the turn that runs. `turn` clears it when the IDs match, and is kept on the user message it answers (`user_row`, otherwise the last user message).
12. `todos`: the client keeps the task list with the highest `revision`.
13. `subagent` is merged into the fan-out by `id`, otherwise by `delegation_id` and `task_index`. An event for a subagent outside the fan-out starts a new entry only when its kind is `spawn_requested` or `start`. `spawn_requested` makes it queued and `start` makes it running unless it ended, and `thinking`, `progress` and `tool` never revive an ended subagent. `complete` takes the event's `status` in lower case when it is a known status, otherwise `completed`, and the summary. Each field set in the event is merged, and the fan-out is ordered by depth, then by task index.
14. `title`, `activity`, `queue`, `control`, `attached`, `mixture`, `exhausted`, `sign_in` and `failure` replace what the client held. `tool_risk` is kept by `tool_call_id`, and `side` by `task_id`.

### 2.4 Send, Run and reply controls

#### Sending a message

1. A client sends what the user typed with `AgentService.Send`. `text` holds a message, a slash command, or both. A client without a session sends an empty `session_id` and `start` (`NewSession{directory, title, worktree, worktree_name}`). The server then creates the session as `SessionService.Create` would (in `start.directory`, otherwise the profile's working folder, with its title and worktree, and this send's client environment), sends the message to it and answers `SendResponse{session_id, profile}`.
2. `request_id` makes the send safe to repeat after a lost answer (Section 1.10).
3. `client_env` and `client_host` go with a session's first message: the client's own environment variables that `ToolService.ClientEnvRules` says a session keeps, and the client's host name (Section 4.4). The session freezes them with its first message. `launched` says that icebath started the client's process.
4. `media` carries images (PNG, JPEG, GIF or WebP, at most 20 MB each). A message with images always waits in the queue and never steers a running reply. `staged` lists the staged attachments to send (empty sends every staged attachment), and `keep_staged` sends the message without them and leaves them staged. `AgentService.Attach`, `Detach` and `Attached` manage the staged attachments, and `DetectDrop` recognizes file paths dropped at the start of typed text.
5. `surface` claims the session for a surface (such as `webapp`, `desktop`, or `cli` and `oneshot` for a client that runs single queries), which applies that surface's guidance, tools and approvals to the session's later turns. Empty keeps the session's surface, and a new session records the kind the window declared.
6. `yolo` turns approvals off for the session and needs `protections:lower` (Section 1.4). `overrides` sets session overrides that stay. `finite` keeps the turn to itself: prompts nobody would see are not shown, and background work stays within the turn. `hidden` sends model-facing text that no client shows as a user message. `known` lists the client's own slash commands, offered when the message is a mistyped command. `voice`, `interrupted` and `heard` belong to voice (Section 4.2).
7. The session's busy handling decides what happens to a message sent while a reply runs, and a `noted` event says which: `QUEUED`, `STOPPING` or `STEERED`. `AgentService.Redirect` corrects the running reply in one step.
8. `SendResponse.ui_action` carries a client action that a slash command asked for (Section 2.6).

#### Running one message to its end

`AgentService.Run(RunRequest)` runs one message to its end for a client that waits for the result, such as a script.

1. The request picks the session (`session_id`, `ref`, `continue_latest`, `continue_title`, or none for a new session in `directory`, with `create_if_missing`), and carries the `text` and `media`, and optionally `provider`, `model`, `effort`, `overrides` and `worktree`. `client_env`, `client_host` and `launched` mean what they mean for `Send`.
2. The stream sends `started{session_id, profile, provider, model, created}`, then every session event as `watched` (none with `quiet`), then `result`.
3. `RunResult` gives `verdict`, `reply`, `failure`, `failure_code`, `retryable`, `exit`, `usage`, `helpers`, `helpers_total`, `tier`, `duration_ms`, `waiting_on`, `halted`, `provider`, `model` and `ended`. `verdict` is `COMPLETED`, `PARTIAL` (output truncated or stream dropped), `UNFINISHED` (step limit or time budget), `FAILED`, `INTERRUPTED`, `WAITING_FOR_INPUT` (the reply waits for the answer that `waiting_on` describes, and the session stays open for a client to give it) or `EMPTY`.
4. `unattended` approves every prompt in that one turn, and only a client on the server's computer may ask for it. `yolo` turns approvals off for the session (with `protections:lower`). A command that would ask a question during a run asks nothing and runs as the user sent it.
5. A client sends a `request_id` (a random ID when the program leaves it empty). When the stream breaks before `result`, it sends the same request again: the server sends the message once and follows the same turn, and the client drops the second `started`. A run never goes to another server. These codes end the run for good: `invalid_argument`, `not_found`, `already_exists`, `permission_denied`, `resource_exhausted`, `failed_precondition`, `out_of_range`, `unimplemented`, `unauthenticated` and `data_loss`.

The Go package runs a message this way in `Client.Run` (`watch.go`).

#### Reply controls

| What the user does | What the client calls |
| --- | --- |
| Stop the reply | `Stop{session_id, turn_id}`: an empty `turn_id` stops the running reply, and a `turn_id` from `turn_started` stops only that turn and fails when it already ended or a later turn started |
| Steer, queue or redirect while a reply runs | `Send` (the busy handling decides), `Steer`, `Redirect` |
| Answer a prompt | `Approve`, `Deny`, `Answer`, `Dismiss`, `Confirm` (Section 2.5) |
| Edit a sent message | `Edit` (with `heard` when it follows a cut spoken reply) |
| Edit the queue | `ListQueue`, `EditQueued`, `RemoveQueued`, `MoveQueued`, `SteerQueued`, `ReleaseQueue`, `ClearQueue` |
| Pick a model, an effort, a speed, a busy handling, a mixture | `SetModel`, `SetEffort`, `SetSpeed`, `SetBusy`, `SetMixture`, or the slash commands with an argument |
| Ask whether the next message can be answered | `Chat{profile}`: `ready`, and when not ready `unready` (what to do) and `unready_provider`, plus `efforts` (weakest first). `Changes{topics: ["readiness"]}` signals when to ask again. |
| Take back messages | `/undo [n]`, `/rewind N new text`, `/rewind clone N` |
| See subagents | `Subagents`, `Tail`, `Trees`, `LoadTree`, `CompareTrees`, `Interrupt`, `Pause` |
| Sum up a span of the session | `Visit{session_id, since, until}`, whose `line` is the same one-line summary as `TurnBoundary.summary` |
| Report the size of the view that shows command output | `Resize` (only the window that holds the session) |
| Leave a session | `Leave` |
| Close the client | `Parting{}`, then `Depart{reason}` |

#### Leaving

Before it exits, a client calls `Parting{}` to learn what keeps running in each session the window holds or wrote to: `phase` (`replying` or `waiting`), `subagents`, `background`, `resumes_within_seconds`, `words`, and a `visit` that sums up what happened since the window first wrote to the session. Then it calls `Depart{reason}` to leave every such session. The answer has `Departed{session_id, profile, ended, pending, messages}` for each session, where `messages` is what the session's end hooks said. `Leave` does the same for one session: the server ends it when no other client watches it and nothing in it runs or waits.

### 2.5 Prompts a client answers

While work runs, the server asks the user things through the windows that declared they answer them (Section 1.7). Each prompt has an ID, a stream or event that shows it, an RPC that answers it, and a way it ends. A window answers only the kinds it declared, and the server never waits for a window that cannot answer: Section 1.7 gives the fail-closed delivery rules.

| Kind | Shown by | Answered with | Declared kind |
| --- | --- | --- | --- |
| Approval | `Watch` event `approvals` (Section 2.2) | `AgentService.Approve`, `Deny` | `approval` |
| Question batch | `Watch` event `questions` | `AgentService.Answer`, `Dismiss` | `clarify` (and `secret` for a batch with a secret question) |
| Sudo password | `SudoService.Asks` | `SudoService.Answer` | `sudo` |
| Browser one-time code | `BrowserService.Codes` | `BrowserService.Code` | `browser_code` |
| Skill secret | `SkillsService.Secrets` | `SkillsService.AnswerSecret` | `secret` |
| MCP connection prompt | `McpService.Watch` | `McpService.Respond`, `Retry`, `Callback` | none: any window may answer |
| Confirming a client's own command | `AgentService.Confirm` (asked by the client) | the session's approval prompt | `approval` |

`AgentService.Approve`, `Deny`, `Answer`, `Confirm` and `Dismiss` need `session:approve` (Section 1.4).

#### Approvals

1. The `approvals` event carries `Approvals.pending`, the whole list of pending approvals. Each `Approval` has `id`, `command` (the command or the change, with secrets masked and hidden characters shown), `reason` (why the action needs approval), `choices` (each `Choice{value, label}`, with `value` one of `once`, `session`, `always` and `deny`, and `deny` last), `keys` (the permission rule keys a lasting choice grants), `smart_denied` (the smart reviewer flagged the action as dangerous), `deadline` (after which the prompt resolves as denied), `title` (its own heading, for a command confirmation) and `edits` (the file edits the action makes, each with the contents before and after).
2. A client may call `AgentService.Acknowledge{session_id, id}` when it shows the prompt. The answer's `pending` says whether the prompt still waits.
3. The user answers with `Approve{session_id, id, scope}`, where `scope` is `APPROVAL_SCOPE_ONCE`, `SESSION` or `ALWAYS`, or with `Deny{session_id, id, reason}`, whose `reason` goes to the agent. An empty `id` answers the oldest pending prompt, and `all` answers every pending prompt.
4. The prompt ends with a `withdrawn{id, kind: "approval", reason}` event. `reason` is `answered`, `timeout`, `cancelled`, `replaced`, or the reason the approval host settled it with (`notify_failed` when no window that watches the session can answer it, Section 1.7). A new `approvals` event replaces the list.

#### Question batches

1. The `questions` event carries `Questions{id, questions, answers, from}`. `from` is the source's label (an extension name), empty for the agent. Each `Question` has `id` (its key in the batch), `text`, `choices` (the recommended choice first, empty for free text), `multi_select`, `secret` (mask the input and never echo it) and `closed` (only the listed choices are accepted).
2. The user answers one question at a time with `Answer{session_id, id, question_id, answer: {values}}`, where `id` is the batch ID. The batch resolves once every question has an answer, and `Questions.answers` carries the answers recorded so far.
3. `Dismiss{session_id, id}` ends the batch and keeps the answers recorded so far.
4. The batch ends with `withdrawn{id, kind: "questions", reason}` and a `questions` event whose `id` is empty.

#### Confirming a client's own command

A client that performs a command itself, which destroys or resets something, asks the server to confirm it with `AgentService.Confirm{session_id, command, detail}`. The server puts an approval prompt into the session with the command as its title, and answers `ConfirmResponse{ok, note}` once the user answered it: `ok` says whether to proceed, and `note` says why not, or that confirmations are off for good. When confirmations are on and no client that answers approval prompts shows the session, the call answers at once with `ok` false and a note that says to open the session and send the command again. `AgentService.Observe{session_id, command, alias, args}` tells the profile's `pre_command` hooks about a command a client performed itself.

#### Sudo passwords

1. A window that declared `sudo` opens `SudoService.Asks{profile, shown}`. The stream sends every pending prompt as `ask`, then each new prompt when it opens, and `settled` with a prompt's ID once it was answered or cancelled.
2. Each `SudoAsk` has `id`, `profile`, `session` (empty for a prompt outside a session), `command` (with secrets masked), `at` (Unix milliseconds) and `again` (the last password was wrong).
3. The user answers with `SudoService.Answer{id, password, profile}`, and an empty `password` declines. `AnswerSudoResponse.gone` says the prompt was already settled.
4. After a break, the window reopens the stream with `shown` set to the prompt IDs it still shows, and the server at once sends `settled` for each prompt that no longer waits. The window drops an `ask` equal to a prompt it already shows. After a move to another server, it settles every prompt it holds and reopens without `shown`. A window whose declaration leaves out `sudo` is refused with `failed_precondition`, which ends following for good.

#### Browser one-time codes

1. A window that declared `browser_code` opens `BrowserService.Codes{session, profile}` for a session it shows. While the stream stays open, the window is the session's prompt for the one-time codes requested by the session's browser vault.
2. Each `CodeAsk` has `id`, `session`, `profile`, `site` (the host of the page that asks), `hint` (where the page says it sent the code, possibly empty), `deadline` (Unix seconds) and `ended`. A `CodeAsk` with `ended` set says the request ended (answered, timed out or cancelled), and the window withdraws its prompt.
3. The user types the code, and the client sends `BrowserService.Code{id, code, profile}`. The code goes straight to the waiting browser vault and is never stored or shown. `CodeReply.accepted` is false when the request already ended or the code was empty.
4. The requests waiting on a stream that ends move to the session's other prompts, so before it reopens, the window ends every request it held, as if it had received `ended`. `failed_precondition` and `invalid_argument` end following for good.

#### Skill secrets

1. A window that declared `secret` opens `SkillsService.Secrets{scope, shown}`. The stream sends every open prompt and each new prompt as `ask`, and `settled` with a prompt's ID once it was answered, skipped or expired.
2. Each `SecretAsk` has `id`, `profile`, `session`, `skill` (the skill that declared the variable), `variable` (the environment variable the answer is stored under), `prompt`, `help`, `required_for`, `at` and `expires` (Unix milliseconds).
3. The user answers with `SkillsService.AnswerSecret{scope, id, value, request_id}`, and an empty `value` skips the prompt. A repeat with the same `request_id` gets the first answer. `AnswerSecretResponse.gone` says the prompt was already settled.
4. After a break, the window reopens with `shown` set to the IDs it still shows, so the server settles at once the prompts settled while it was away.

#### MCP connection prompts

When the agent asks to connect MCP servers, plugins or skills, the server opens a connection prompt in the session.

1. A client opens `McpService.Watch{profile, session}` (an empty `session` follows every session in the profile), which also starts the profile's servers connecting. The stream sends every prompt open when it begins, then a frame with `Operation.listed` set and no other field, then a frame each time a prompt changes or opens.
2. An `Operation` has `id`, `session`, `action`, `deadline` (when the agent continues with the servers that are connected), `settled` (`all_resolved`, `continue`, `deadline` or `interrupt`, empty while open), `seq`, `targets`, `tool_call`, `settled_at`, `timeout_seconds`, `display` (set on a prompt that offers servers, which has no rows) and `change`. Each `Target` row has `name`, `action`, `state` (`pending`, `initiated`, `connected`, `skipped`, `failed` or `not_connected`), `detail`, `instructions`, `connect_url`, `required` (values it needs), `tools`, `discovery_error`, `signin`, `kind` (`mcp`, `plugin` or `skill`), `resolved`, `launch` and `phase`.
3. The client keeps each prompt by `id`. It drops a frame whose `seq` is not above the kept frame's `seq`, and a frame with `settled` set ends the prompt.
4. At the `listed` mark the client has every open prompt. It ends each prompt it held from an earlier stream that this stream did not send before the mark, because that prompt ended while the stream was down. `McpService.Snapshot` reads how such a prompt ended, and the client keeps the held frame when the server forgot the prompt. A frame that the new stream sent again counts as sent, even when its `seq` is not above the kept frame's `seq`.
5. The user answers with `McpService.Respond{id, answers, settle, said, session, request_id}`. Each `TargetAnswer{name, status, env, detail}` approves (`approved`) or skips (`skipped`) a row and gives the values it needs. `settle` ends the prompt at once, and the agent continues with the servers that are connected. `said` carries words the user typed instead of answering a prompt that offers servers. `RespondResponse.settled` says whether the answer ended the prompt. `Retry{id, names}` runs rows again.
6. A row with `connect_url` waits for a sign-in. A client opens the link on the user's computer (Section 4.1), and when the browser lands on an address the server cannot hear, the client sends that address with `McpService.Callback{id: <Target.signin>, pasted}`.

`Respond`, `Retry` and `Callback` take a `request_id` (Section 1.10). The Go package follows the prompts in `Client.FollowConnections` (`watch.go`).

### 2.6 Slash commands and client actions

The server lists and runs every slash command it offers. A client keeps its own commands: the server neither lists nor runs them.

#### Listing and completing

1. `SlashService.List{profile, surface, folder}` returns the commands offered to the caller, for its surface, its window's declaration, the connection it came over and its folder. `ListResponse.commands` comes in this order: icebath's own commands, skills and bundles, extension commands, the profile's own commands, project commands.
2. One command holds each name. When a later command's name, or one of its aliases, equals an earlier command's name in any letter case (with `_` read as `-`), the later command loses it, and the doctor check `slash.names` reports each name left out.
3. A `Command` has `name`, `aliases`, `usage`, `help`, `group`, `argument_mode` (`options`, `text`, `mixed`, or empty for none), `argument_required` (the usage needs an argument, and a client may send a completed command at once when its usage takes no argument), `busy` (what happens when it is sent while a reply runs: `run` at once beside the reply, `idle` refused until the reply ends, or `stop` the reply first), `needs_session` (it runs inside a session, otherwise with a profile and a folder alone), `local_only` (offered to icebath's own clients only, never to a chat platform), `read_only` (it changes nothing in the session, so a window that watches a session held by another window may run it there), `needs` (client features a client must declare to be offered it), `verbs` and `who` (below), `ui_action` (what the bare command asks, below), and `skill`, `bundle`, `bundled`, `uses`, `extra` and `forms`.
4. `Command.who` says who may run the bare command: `callers` (the kinds of caller), `host` (only on a connection that reaches every profile) and `grant` (a ticket capability such as `protections:lower`, and a caller that nothing proves the user started waits for `/confirm`, Section 1.4). `Command.verbs` lists each verb the caller may run, spelled the way the usage spells it, and each verb has its own `who`.
5. `CallerKind` is `HERE` (an icebath client on the server's computer: in its process, or with a ticket that this computer's control channel minted), `AWAY` (an icebath client that nothing shows is on the server's computer: another computer, a password), `CHAT` (a chat app sender, and every other source: a code editor, a webhook, a scheduled job, a command a chat sender set) and `AGENT` (a process the agent started).
6. `SlashService.Complete{profile, line, session, folder, surface}` returns ranked completions for a typed line, and `Suggest` returns the single best continuation. Both leave out the verbs the caller may not run.

#### Running a command

- A client sends a command typed in a session with `AgentService.Send` (Section 2.4). The command's answer comes back as a `noted` event of kind `ANSWERED`, and `SendResponse.ui_action` carries the client action it asks for.
- `AgentService.Command{session_id, line, known, surface, folder, notify, request_id}` runs one command and returns what it said instead of posting it to the session: `outcome` (`ran`, `failed`, `blocked` by a `pre_command` hook, or `unknown` with the nearest names in `output`), `command`, `argument`, `output`, `queued` (it queued a message for the model), `released` (it gave the session to another owner), `renewed` (the session that replaced this one) and `ui_action`. `notify` also posts the output to the session.
- A command refuses a caller that its rules keep out before it does anything, in a sentence that gives the command and the verb and says why.

#### Client actions

A `UiAction{kind, target, argument, extension}` comes in the answer to a command that ran on the server, and in a listed command (`Command.ui_action`, what the bare command asks). The answer's text is complete without it, so a client that does not act on it loses nothing.

| Kind | What the server asks | What the client does | Feature the window declares | Without the feature |
| --- | --- | --- | --- | --- |
| `UI_ACTION_KIND_OPEN_VIEW` | Show, in the client's own view, the server's data that the command `target` owns, narrowed to the part `argument` gives (an `@profile`, a verb, a name) | Reads that data from the RPCs the view table below gives | none: every caller is asked | The text holds the same facts |
| `UI_ACTION_KIND_OPEN_AREA` | Show the settings section `target` | Reads the section from `ConfigService.List`, and changes go through `ConfigService` (Section 3) | none | The text |
| `UI_ACTION_KIND_OPEN_SETTING` | Show the setting `target` for editing | Reads it with `ConfigService.Get`, saves it with `ConfigService.Set` | none | The text |
| `UI_ACTION_KIND_CLIENT_ACTION` with `target` `open` | Open the link in `argument` in a browser on the client's computer, such as a service's sign-in page | Opens it, after any consent step the client wants. Nothing is sent back: the sign-in reaches the server its own way | `action.open` | The text holds the link and what to do with it |
| `UI_ACTION_KIND_OPEN_WIDGET` | Show the widget `target` of the extension `extension`, opened with `argument` | `WidgetService.Open` with the argument, then `WidgetService.Watch` and the widget RPCs (Section 4.7) | `widgets` | The widget is answered once as text |

The server sends a client action only to a window that declared its feature `action.<target>`, and `DeclareResponse.features` lists `action.open` among the features the server offers. `open` is the only client action. A command sends it where opening a link is the client's work: `/mcp sign-in <server> [browser|code]`, `/mcp add` and `/mcp install` when a sign-in waits, `/spotify signin`, and `/extensions signin <extension>:<client>`. A link that returns to a loopback address on the server's computer (the browser sign-in in `/mcp`, `/extensions signin`) goes only to a client on the server's computer. A link with a code, and the Spotify link, go to any client. `/mcp sign-in-all` gives one link per server in its text and does not send the action.

The `target` of `OPEN_VIEW` is the name of the command that owns a set of the server's own data, and the argument narrows it:

| View | The server's data a client shows for it |
| --- | --- |
| `agents` | The session's running subagents and whether new ones pause (`AgentService`) |
| `approvals` | The approval mode, the allowlist and suggestions (`ApprovalsService`) |
| `autoprune` | Session pruning at startup (`SessionService` and its settings) |
| `backup`, `snapshot` | Signed archives and quick snapshots (`BackupService`) |
| `batch` | Batch runs and their rows (`BatchService`) |
| `bots` | The bot roster, messages and deliveries (`BotsService`) |
| `browser` | The agent's browser and its connection (`BrowserService`) |
| `chatapps` | Chat apps with status and what needs attention, and the catalog (`ChatAppsService`, `GatewayService`) |
| `computer` | Computer use: driver, permissions, state (`ComputerUseService`) |
| `connections` | What the session's MCP connection prompt waits for (`McpService`) |
| `cron` | Scheduled jobs (`CronService`) |
| `curator` | Agent-created skills under curation (`CuratorService`) |
| `debug` | The diagnostic report and its shares (`DebugService`) |
| `design` | Design skill packs and their engine (`DesignService`) |
| `desktop` | The agent desktop and who holds it (`DesktopService`) |
| `disk-cleanup` | The agent's tracked temporary files (`DiskCleanupService`) |
| `doctor` | Doctor checks, findings and repairs (`DoctorService`, `DoctorClientService`) |
| `egress` | The key proxy (`EgressService`) |
| `extensions` | Extensions, packs, project extensions, the catalog (`ExtensionService`) |
| `goals` | Standing goals across sessions, and their criteria (`AgentService`) |
| `hatch` | A pet hatch and its picks (`PetService`) |
| `hooks` | Shell hooks, their folders and events (`HooksService`) |
| `images`, `videos` | Image and video generation services (`GenerateService`) |
| `insights` | Usage and activity in recent sessions (`SessionService`) |
| `journey` | What the agent learned: skills and notes over time (`MemoryService`) |
| `kanban` | The task board, tasks and runs (`KanbanService`) |
| `langfuse` | Langfuse trace export (`LangfuseService`) |
| `language` | The languages icebath speaks and the session's language (`LanguageService`) |
| `logs` | Masked logs and their filters (`LogsService`) |
| `loops` | Loops and heartbeats in the profile's sessions (`LoopsService`) |
| `lsp` | Language servers and what they report (`LspService`) |
| `mcp`, `mcp-events` | MCP servers, sign-ins, values and serving, and event subscriptions (`McpService`) |
| `meet` | The meeting bot and its calls (`MeetService`) |
| `memory` | Note changes waiting for approval, and memory services (`MemoryService`) |
| `migrate` | Imports from other agent apps and their plans (`MigrateService`) |
| `model` | The session's model and the models it may switch to (`ProviderService`, `AgentService`) |
| `monitoring` | What icebath exports to a collector (`MonitoringService`) |
| `nemorelay` | NeMo Relay and its plugins (`NemoRelayService`) |
| `pairing` | Chat app users waiting, approved and blocked (`AccessService`) |
| `peers` | Remote icebath peers and the runs on them (`PeersService`) |
| `pet` | The companion pets the server keeps (`PetService`) |
| `processes` | The session's background processes (`ProcessService`) |
| `programs` | Managed programs (`PackageService`) |
| `projects` | Projects and their folders (`ProjectService`) |
| `providers` | Providers and accounts (`ProviderService`) |
| `queue` | Messages queued after the current reply (`AgentService`) |
| `relay` | The relay transport and its clients (`RelayService`) |
| `resume` | Earlier sessions to continue (`SessionService`) |
| `rollback` | File checkpoints (`CheckpointService`) |
| `rooms` | Rooms, their members and logs (`RoomsService`) |
| `runs` | Unattended runs and their deliveries (`RunnerService`) |
| `sandbox` | Where commands run: the execution environments and the one in use (`BackendService`) |
| `search` | Matching session messages (`SessionService.Search`) |
| `secrets` | Secret stores and what they load (`SecretService`) |
| `security` | The security audit and its fixes (`SecurityService`) |
| `security-guidance` | Dangerous-code warnings for the agent (`SecurityGuidanceService`) |
| `server` | The profile's local and remote server connections (`RemoteService`) |
| `services` | Health and background services (`RunnerService`) |
| `settings` | The profile's settings (`ConfigService`), with `OPEN_AREA` and `OPEN_SETTING` for a section or a key |
| `setup` | The first-run plan and its steps (`SetupService`) |
| `size` | The size of a new session's prompt, part by part (`PromptService.Size`) |
| `skills` | Installed skills, the hub, changes waiting (`SkillsService`) |
| `spotify` | Spotify playback and sign-in (`SpotifyService`) |
| `storage` | Session storage: stats, exports, repairs (`SessionService`) |
| `system` | The installation status report (`StatusService`, `StatusClientService`) |
| `teams-pipeline` | Teams meeting summaries (`TeamsPipelineService`) |
| `tools` | Tools, toolsets and places (`ToolService`) |
| `trajectory` | Saved trajectories and compression jobs (`TrajectoriesService`) |
| `update` | Updates, channels and history (`UpdateService`) |
| `vault` | Vault items, password managers, the vault key (`VaultService`) |
| `verify` | Building, testing and starting the project in the folder (`VerifyService`) |
| `voice` | Speech services, voice mode and wake words (`SpeechService`, `VoiceService`), also asked by `/speech`, `/recognition` and `/wake` with the argument `speech`, `recognition` or `wake` |
| `web` | Web search and page reading services (`WebService`) |
| `webhooks` | Webhooks and their deliveries (`WebhooksService`) |

### 2.7 References

A message can carry `@`-references, which the server reads when it sends the message: `@file:<path>` and the other prefixes a profile has.

- `ReferencesService.Prefixes{profile}` lists the prefixes in registration order, each with a description.
- `ReferencesService.Complete` completes an `@`-reference that the user is typing, with matching prefixes or values (such as workspace paths after `@file:`).
- `ReferencesService.Reference` writes a path as the reference that attaches it, quoted the way the server reads references back, for a client that inserts a dropped or picked file or folder into a message.
- `ReferencesService.PullRequest` and `Issue` preview the GitHub pull request or the Linear issue a link points to: title, state and a short excerpt, and for a pull request its branches, author and change counts, for an issue its priority, team, assignee and labels.

All five only read.

## 3. Settings

### 3.1 The schema

`ConfigService` (`proto/icebath/config/v1/config.proto`) describes and writes the server's settings. Every call takes `profile`, and an empty `profile` means the window's profile, otherwise the server's active profile. The server does not keep any settings for a client: a client keeps its own settings itself.

#### Keys

1. A key is a section key and a setting name joined by a dot, such as `agent.max_steps`. A segment that holds a dot writes it as `\.`.
2. After a table setting's key come an entry name, then a declared field, and a field inside a group is `group.field`: `providers.openai.base_url`, `api.prod\.eu.oauth.client_id`.
3. Declared segments match in any letter case and are stored in their declared spelling. An entry name matches exactly, unless the table's `Entry.ignore_case` is set.
4. A bare upper-case name such as `OPENAI_API_KEY` is a variable in the profile's `.env` file.

#### Listing

`ConfigService.List{profile, bare, entries}` answers `ListResponse{sections, settings, profile, groups, mask, scopes}`. `entries` adds each table entry's declared fields after its table, keyed with escaped entry names. `mask` is the text the server sends in place of a secret's value, and `scopes` gives the titles of the two scopes.

Each `Section` has `key`, `parent` (a section inside a section), `title`, `description`, `global`, `group`, `area` (a section that groups others), `into` (the section whose settings it joins), `area_of`, `scope`, `domain` (Section 3.3), `total` (how many settings it has), `changed` (how many differ from their defaults) and `trail` (the titles above it).

Each `Setting` has:

- **What it is**: `key`, `section`, `place` (the section it is listed with), `title`, `description`, `help`, `kind` (`KIND_TEXT`, `NUMBER`, `TOGGLE`, `CHOICE`, `LIST`, `TABLE` or `DURATION`), `secret`, `internal`, `advanced`, `skill` (the skill that declared it), `scope` (`SCOPE_PROFILE` for one profile, `SCOPE_GLOBAL` for every profile in the folder) and `apply` (`APPLY_NEXT_MESSAGE`, `APPLY_NEW_SESSIONS` or `APPLY_RESTART`).
- **Its value**: `value` (single-line YAML that a client edits and sends back, and the mask for a secret that is set), `shown` (the value in words), `default_value`, `default_shown`, `changed`, `invalid` (the file or environment value is invalid and the default applies), `source` (`SOURCE_DEFAULT`, `FILE`, `ENVIRONMENT` or `MANAGED`), `variable` (the environment variable that sets it), `env` (the variables that can set it), `locked` (why a client cannot change it, empty when it can), `from` (the key prefix it falls back to when unset, or `computer`), `input` and `input_tag` (a number or duration in the form a user types, and its unit, Section 3.6).
- **The rules it takes**: `options` (a choice setting's choices), `unit`, `counts` (the noun a count counts), `least`, `most`, `bounds`, `starts` (the prefixes allowed for a text value), `path`, `empty`, `nullable`, `unlimited`, `ordered`, `entry` (the fields in a table's entries, with `names`, `ignore_case` and `groups`), `entry_of`, `need` (every table entry must fill this field), `consent` (a confirmation the user gives before a toggle turns on), `custom` (Section 3.3), `picks` and `picker` (Section 3.4), `covered_by` (Section 3.4), `slash` (the slash command that manages it) and `domain` (Section 3.3).

`ConfigService.Get{key, profile}` returns one setting, or a table entry's declared field, described like `List` describes it, with its `place`, `changed` and `covered_by`, and the `mask`. `ConfigService.Find{query}` searches sections and settings: sections first, then an exact title (`rank` 0), a title that holds the words (1), a description that holds them (2), and other words (3: section titles above it, the key, the help, the shown value, variables, the slash command, and the words in the settings a picker sets beside it). Internal settings and entry fields are never hits. `ConfigService.Value` resolves a setting key, any config key or a profile environment variable. `Files` gives the settings file paths, the administrator's managed settings and the active sources, `Check` checks required and optional variables and reports inactive or stray settings, and `Show` sums up a profile's keys, chat platforms and skill values.

### 3.2 Writing settings

Every write (`Set`, `SetAll`, `Rename`, `Put`, `Unset`, `Write`, `Seed`) needs `protections:lower` (Section 1.4). A refused write writes nothing.

1. `Set{key, value, profile, tag, consented}` saves a single-line YAML value (Section 3.6) to a setting, a table entry, an entry's field, a section (a mapping from its setting names to values) or a `.env` variable.
2. `SetAll` saves several keys in one write. Every value passes the rules `Set` applies, the keys go in request order, and the server refuses a key given twice (in any letter case) and a key inside another key's value. Nothing is saved when one value is refused, and the `.env` variables are put back. It answers like `Set` for all the keys. A client saves several settings in one `SetAll` and reads them back from its answer.
3. `Put` saves typed text, which the server parses by the setting's kind. `Unset` removes a value or a `.env` variable.
4. `Rename{key, to}` renames a table entry, keeping every field and secret. `key` is the table key and the escaped entry name, and `to` has no escapes and no dot. A taken name is refused with `already_exists` (a change of letter case of the same entry is allowed), an unlisted name and a missing entry with `not_found`.
5. `Validate` checks a `value` (as `Set` would), a `text` (as `Put` would) or a new entry `name` with `from` (as `Rename` would), and writes nothing. It answers `problem`, `refusal` (the error detail `Set` would attach), `value` (what `Set` would store, with secrets masked) and `shown`. Only a missing input or an unknown profile is an error.
6. `Read`, `Write` and `Seed` work on the three files `Files` gives: the shared settings, the profile's own settings and the `.env` file. `Read` of the `.env` file masks the value of each secret variable and keeps references. `Write` keeps a masked value, refuses launch-only variables, variables the administrator holds and masked copies, and answers `changed`, `changed_names` and a `problem` for each line that is not `NAME=value`. `Seed` creates a missing settings file with commented-out defaults, or an empty `.env` file with mode 0600.

`SetResponse.settings` holds every setting written, read back the way `Get` builds it, then the table that holds a written entry or field. `note` says where an extracted secret went and when the change applies: "Saved X.", "effective from your next message", "in new sessions", "after icebath restarts", "but the environment variable V overrides it", or "but your administrator's value overrides it". A `.env` variable answers `note` alone.

#### Refusals

Each refusal is a whole sentence, and most carry an error detail a client branches on (Section 4.10):

| Refusal | Code | Error detail |
| --- | --- | --- |
| A value outside the kind, bounds, options, prefixes or path rules. Inside an entry the sentence starts with "<Table> <name>: ". | `invalid_argument` | none |
| An unlisted entry name, a blank entry name, or a blank `need` field ("<Table> <name>: <Field> is required.") | `invalid_argument` | none |
| A custom setting, custom field or custom table entry | `failed_precondition` | `config_custom` |
| Turning on a consent toggle without `consented` (the message is the consent text and " Confirm to enable it.") | `failed_precondition` | `config_consent` |
| A locked key or variable, such as `server.token` while `ICEBATH_SERVER_TOKEN` sets the password (Section 1.3) | `permission_denied` | `config_key_locked` |
| A setting the server ignores for this run | `failed_precondition` | `config_ignored` |
| A masked copy of a secret sent as a new value | `invalid_argument` | `config_masked` |
| A key that a dotted sibling shadows | `invalid_argument` | `config_phantom` |
| A settings file that cannot be read or does not parse | `failed_precondition` | `config_unreadable` |
| A profile folder that is gone | `not_found` | `config_profile_gone` |
| An unknown key ("Did you mean ...?") | `not_found` | none |

A setting whose environment variable is a launch variable is locked the same way while the variable is set: `server.token` with `ICEBATH_SERVER_TOKEN`, and `general.storage.backend` with `ICEBATH_CONFIG_BACKEND`. `Set` of the bare name `ICEBATH_SERVER_TOKEN`, and a `Write` of a keys file that sets it, are refused.

### 3.3 Custom settings and domains

A setting with `custom` set is managed by the feature that owns it. `ConfigService.Set` refuses it with `config_custom`, and a client leaves it out of ordinary setting lists. Such a setting carries a `Domain`, and so does a setting that a feature's service manages beside `ConfigService`:

- `domain`: the domain identifier, such as `providers` or `speech.tts`.
- `service`: the full name of the Connect service that manages it, such as `icebath.provider.v1.ProviderService`.
- `rpcs`: that service's methods that manage this setting or section.
- `resource`: what the setting is about within the domain, such as the name of one server.
- `label`: the name of what the service manages, in the request's language.
- `config_write`: on a setting, true exactly when the setting is not custom, so `ConfigService.Set` edits it. On a section, true when the section holds a setting that is not custom.

A client edits a custom setting through the RPCs its domain lists, and every other setting through `ConfigService`. Every domain gives a service the server serves and methods that service has, and a test checks this on the composed server.

### 3.4 Pickers

A setting with `picks` set takes its choices from a picker. `picks` is the picker kind, with an optional parameter after `:`, and `Setting.picker` describes it:

- `kind` and `param`: the two parts of `picks`.
- `allow_custom`: a typed value that is not listed is accepted.
- `multi`: the setting is a list and several choices are picked.
- `searchable`: the list is long.
- `locality`: `PICKER_LOCALITY_SERVER` (or unspecified) when the choices are server state, and `PICKER_LOCALITY_CLIENT_PREFERRED` when the choices are devices or programs on the server's computer. A client on another computer lists its own devices or programs when the choice is about the client's side.
- `beside`: the keys that a choice sets together with this setting, such as the provider a model choice belongs to. The values only hold together: a client saves them with the setting in one `SetAll` and resets them with it, and each of those settings gives this setting's key in `covered_by`.

A client lists the choices with `ConfigService.Options{profile, key, picks, query}`: the values the setting holds that nothing else lists, the options the setting declares, and the choices the picker gives. `picks` without a `key` asks about a picker kind with no setting in mind, and `picks` beside a key presents that setting with this kind. `query` keeps only the options that hold every word, in any letter case. The answer gives `options` (in the order a client lists them), `allow_custom`, `note` (why the list is not whole), `picks`, `multi` and `locality`. Each `Option` has `value`, `title`, `description`, `group`, `badge` (a short tag), `current`, `unavailable` and `sets`, which maps each `beside` key to the single-line YAML value the choice saves there. A picker choice is saved with its own value and each entry of `Option.sets`, and reset by sending `null` for each key.

#### Picker kinds

This repository's features and plugins own these kinds. The table gives each kind's `allow_custom`, `searchable` and `locality`, and `ConfigService.Options` answers them for each question.

| Kind | `param` | `allow_custom` | `searchable` | `locality` | Owner | Choices |
| --- | --- | --- | --- | --- | --- | --- |
| `model` | provider kinds or IDs, comma-separated | true | true | `SERVER` | `ProviderService` | Each matching provider's kept and configured models. A setting inside a provider's own section lists that provider, and a model setting beside a provider setting lists the provider chosen there. Each choice sets the provider beside it. |
| `provider` | none | false | true | `SERVER` | `ProviderService` | The configured providers, with `badge` `Ready`, `Needs setup` or `Off` (`unavailable` when off). |
| `account` | none | false | true | `SERVER` | `ProviderService` | The ways of choosing among accounts that the setting declares, then the accounts under the setting's provider, each with its state in `description`. Each choice sets the provider beside it. |
| `effort` | none | false | false | `SERVER` | `ProviderService` | The reasoning efforts that the governed model offers: the model given by the settings beside it, or the model new sessions start on. The setting's declared options are left out. |
| `chat` | an app, such as `telegram` | true | true | `SERVER` | `GatewayService` | The chats the app can reach, by their address inside that app. Without `param`, every connected app's chats, by full target. `badge` is `Home` on a home chat. |
| `deliver` | none | true | true | `SERVER` | `RunnerService` | `origin`, `local` and `all`, then each registered delivery target, then each chat a connected chat app reaches, as `<app>:<chat>`. A target that needs the rest of its address ends in `:` for the user to complete. An address the server cannot deliver to right now is `unavailable` and says why, and `all` is `unavailable` while no target has a home chat. No setting gives this kind: a client asks for it with `picks` set to `deliver` when it edits where a scheduled job or a webhook delivers. |
| `image-model` | a service | true | true | `SERVER` | `GenerateService` | The given service's image models, or every image service's models. `badge` is `Default` on the default model. |
| `video-model` | a service | true | true | `SERVER` | `GenerateService` | The given service's video models, or every video service's models. `badge` is `Default` on the default model. |
| `speech.microphone` | none | true | true | `CLIENT_PREFERRED` | `SpeechService` | The default microphone, then the audio inputs on the server's computer. |
| `speech.speaker` | none | true | true | `CLIENT_PREFERRED` | `SpeechService` | The default speaker, then the audio outputs on the server's computer. |
| `browser place` | none | false | false | `SERVER` | `BrowserService` | Local and cloud browsers, with their state in `badge`, and `unavailable` when not ready. |
| `browser program` | none | true | true | `CLIENT_PREFERRED` | `BrowserService` | The browsers installed on the server's computer. |
| `browser profile` | none | false | true | `CLIENT_PREFERRED` | `BrowserService` | The most recent profile, then the profiles in the user's own browser on the server's computer. |
| `onepassword-account` | none | true | true | `CLIENT_PREFERRED` | `OnePasswordService` | The accounts that the 1Password `op` program on the server's computer knows. |
| `tool-pattern` | none | true | true | `SERVER` | `HooksService` | `*`, then every registered tool by group and name. |
| `language` | none | false | true | `SERVER` | `LanguageService` | The profile's languages under the names their speakers use, with the English name in `description`. |
| `project` | none | false | true | `SERVER` | `ProjectService` | The projects that are not archived, with the main folder in `description`. Only these choices count. |
| `shell` | none | true | true | `SERVER` | `LineService` | The empty value (the login shell, or the command interpreter on Windows) first, then the interactive shells on the server's computer. |

A setting that gives a kind without an owner, such as `method` on `delegation.backend`, is answered from its declared options: `allow_custom` is true only when the setting has no declared options and is not a toggle, `searchable` is true, and `locality` is `SERVER`. The time zone setting has no picker kind: it declares the IANA zone names as suggestions, which `ConfigService.Options` returns for its key with `allow_custom` true.

### 3.5 Watching settings

`ConfigService.Watch{profile, keys}` streams the values of the keys it names.

1. Every stream's first message carries the value of every watched key, each key once, when the watch starts. A key the request names twice is watched once.
2. Later messages carry the keys whose values changed, whichever client or file edit changed them.
3. Each `ValueChange` has `key`, `found` (the key has a value) and `json` (the value, JSON-encoded).
4. A client reopens a broken watch under the rules in Section 4.6, and the new stream's first message brings every value again. Only `unimplemented` ends following for good.

The Go package follows settings in `Client.FollowSettings`.

### 3.6 The value grammar

A value is one line of YAML:

1. Text is sent quoted (`'yes'`, `"on"`, `'50'`): an unquoted `yes` is a toggle and an unquoted `50` a number. A client writes text double-quoted with YAML escapes, so it stays text.
2. `null` resets the key to its default and removes it from the settings file. An entry whose field was reset this way stays, empty. `''` stores empty text.
3. A list is a flow list `[a, b]`, a table or an entry a flow mapping `{name: {field: 1}}`, and a section a mapping from its setting names to values. A client writes mappings with sorted keys.
4. A duration is its text, such as `90s` or `1h`.
5. `${NAME}` references are kept as written.
6. When a client sends the mask back in place of a secret, the server keeps the stored secret, wherever the mask appears inside a value. A new literal secret is moved to the `.env` file and a reference is stored. A whole table sent back as listed keeps every masked secret, and an entry renamed in it keeps its secrets.
7. `tag` (on `SetRequest`, `KeyValue`, `PutRequest` and `ValidateRequest`) is the unit a bare number counts in, as `Setting.input_tag` gives it: `3` with `GiB` is 3221225472, `50` with `%` is 0.5, and `2` with `min` is 120 in a setting counted in seconds. Without a tag, a YAML number counts in the setting's own unit (a share as a fraction), and so does a number sent as text, except that a share sent as text counts in percent.

The Go package encodes values this way in `values.go` (`SettingKey` escapes a segment's own dots as `\.`, and `EntryKey` builds `<table>.<escaped entry>[.<field>]`).

### 3.7 First run

`SetupService` (`proto/icebath/setup/v1/setup.proto`) runs first-run setup. The server decides which steps a caller sees and keeps the progress, and a client drives the run step by step:

1. On every start the client calls `State{}` (an empty `profile` means the window's profile). `due` says whether setup is due for this caller, and `ready` whether the agent can reply. `attention` says what setup needs from the user now: `ATTENTION_RUN` (run setup), `ATTENTION_STEP` (take the step `attention_step` alone, through its `Step.setting` when the step has a setting) or `ATTENTION_UNSPECIFIED` (nothing). `here` says the caller is on the server's computer and connected for the whole settings folder, so it also sees the steps for the computer and the backup paths. `desktop_local` says the window proved it is the desktop app on that computer.
2. To run it, the client calls `Start{fresh_launch, rerun, way}`, which returns the plan. `Plan{after}` returns every step the caller may see, with `state`, `found`, `needed`, `proves`, `proved`, `scope`, where it is configured (`setting`, `area`, `slash`), the `current` step, the `next` step after `after`, `way_step` (the step the chosen mode starts with), `ways` with their titles, `needs` and `revision`.
3. The client records each action with `Mark{about, action}`: `MARK_ACTION_VIEW` (the step was opened), `GONE` (the user came back from its settings), `SKIP` (only for a step that is configured or reviewed), `UNSKIP`, `WAY` (a mode was chosen), `FINISH`, `AGAIN` and `OFFERED` (the agent offered setup at the first contact). When an action takes the last waiting step, the server finishes the run itself.
4. `Prove{step}` runs a step's live check, such as asking the configured model for a short reply.
5. `PreviewBlank` lists what the blank slate would turn off, and `ApplyBlank` turns it off after copying the settings file. `Reset` copies the profile's settings file beside itself, restores the defaults and starts over. `ApplyBlank` and `Reset` need `protections:lower`.
6. `Skip` ends the open run, skipping every step still waiting.
7. `Watch{}` streams the state at once and again each time it changes. On the message a run ended with, `ended` is `finished`, `skipped` or `replaced`.

The slash command is `/setup [status|start|next [step]|modes|quick|full|blank [apply]|import|<step>|test <step>|skip [step]|unskip <step>|reviewed <step>|finish|again|reset [confirm]]`.

## 4. Features a client drives

### 4.1 Provider sign-in

Every provider sign-in (a browser sign-in, a device code, a setup token, credentials another tool keeps) runs on the server, and the server saves the account. A client does not need any provider code and never receives a credential. It does on the user's computer only what the server cannot: it opens links in the user's browser, catches the browser's return at a loopback address, picks a file, and shows the steps and questions. `ProviderService` (`proto/icebath/provider/v1/provider.proto`) drives every sign-in, and `StartSignIn`, `AnswerSignIn` and `CancelSignIn` need `protections:lower` (Section 1.4).

#### Choosing a way

`ProviderService.SignInMethods{profile, spec | provider, account}` lists the ways to sign in, in the order the server offers them. Each `SignInMethod` has:

- `name`, `type`, `title` and `about`: the way and its description. `kind` is `SIGN_IN_KIND_SIGN_IN`, `API_KEY` or `KEY_ENV`.
- `outside`: the way runs outside the server, and `elsewhere` says how. A client shows `elsewhere` and does not start it.
- `reads_computer`: the way reads the server's computer (a file or a program there). A client on another computer tells the user so.
- `needs_name`: the client asks the user for a title for the new account.
- `attended`: the way needs the user present, and a client never picks it for a run nobody attends.
- `through`, `browser`, `exclusive`, `loopback` and `asks_file` say how the way runs: through another provider kind, with which browser, whether it is the only way, whether its browser return lands on a loopback address, and whether it asks for a file.

#### Where the browser is

The client decides where the user's browser is, and the Go package does it this way in `Client.SignIn` (`signin.go`):

1. The client runs in a remote session without its own browser when any of `SSH_CLIENT`, `SSH_TTY`, `CLOUD_SHELL`, `CODESPACES`, `CODESPACE_NAME`, `GITPOD_WORKSPACE_ID`, `REPL_ID` or `STACKBLITZ` is set in its environment: the browser is away.
2. Otherwise, when the server is on another computer (its address is not one of this computer's addresses, or the host that `ConfigService.Files` gives is not this computer's name), the browser is on the client's computer.
3. Otherwise the browser is on the server's computer.

A program may also say where the browser is itself.

#### The sign-in, step by step

1. **Start.** The client calls `StartSignIn{profile, provider | spec, method, settings, account, title, timeout_seconds, remote, here, relay}`. `provider` is a configured provider that gets the account, or `spec` a provider kind for which the server adds a provider. `method` is a way's `name`, `type` or `title`, and empty means the kind's OAuth way, otherwise its first way. `settings` holds provider settings and flow options by name, such as `base_url`. `account` signs an existing account in again, and empty saves a new account. `title` is the new account's title. `timeout_seconds` sets the length of each wait in the flow, and zero keeps the flow's own waits. The client sets the place fields from where the browser is: on the server's computer `here` and `relay`, on the client's computer `remote` and `relay`, away `remote` alone. Without them, the server decides: an in-process client and a client with a local ticket are on the server's computer (unless the server runs in a remote session), and a client with the password is elsewhere. Every later `AnswerSignIn` and `CancelSignIn` carries the same profile.
2. **Errors before any step.** `invalid_argument`, `not_found`, and `failed_precondition`, whose message is the way's outside instructions.
3. **The first step** carries `id` alone, the flow ID.
4. **Each step**, read in this order (the client reads the stream apart from the questions, so a last step that arrives while a question is open ends the sign-in at once and withdraws the question):
   - `say`: lines to show, with control characters and escapes removed.
   - `redirect`: the loopback return address. A new `redirect` stops what the client ran for the one before (its listener and its paste offer). When `relay` is set and the browser is on the client's computer, the client catches the return (step 5). A `redirect` without `relay` and without a `code` gets the paste offer (step 6), unless the browser is on the server's computer.
   - `link` and `code`: a link and a code to show, shown again only when they changed.
   - `open`: the client opens `link` once in the user's browser when the browser is on its computer, and only when `link` is an absolute `http` or `https` URL with a host and without surrounding spaces, exactly as sent. A link that does not open stays shown.
   - `ask`, `question`, `secret` and `file`: a question (step 7). A new question closes the question open before.
   - `done`: the last step (step 9).
5. **Catching the return (relay).** The client listens at a loopback address only, at the port of `redirect`: for a name such as `localhost` at `127.0.0.1`, which must be free, and at `::1` when it can, and for an address literal at that address. For `https` it uses a self-signed certificate for `127.0.0.1`, `::1` and `localhost`. It waits at most 10 seconds for request headers. A `GET` of the redirect's path sends `AnswerSignIn{profile, id, relayed: <path and query>}` and answers the browser with `AnswerSignInResponse.page` as `text/html; charset=utf-8`, with `Cache-Control: no-store` and status 200. When that call fails, the browser gets status 502 with a plain sentence. Any other method or path gets 404. Once a return was `accepted`, later returns get the same page and are not sent again. A return whose `state` differs from the `state` in the flow's link is not accepted (`accepted` false, and a page that says it belongs to another sign-in), and the flow keeps waiting for its own. The client stops listening when the stream ends, when a later step gives another `redirect`, when the sign-in is cancelled, or after the listen wait (15 minutes, and never shorter than the sign-in's own wait), and then offers the paste. A client that cannot listen offers the paste at once. A relayed redirect does not hold a port on the server's computer.
6. **The paste.** The client asks the user for the address the browser ended on, and sends `AnswerSignIn{profile, id, pasted}`. On `invalid_argument` (a paste with neither a code nor an error, or a `state` that belongs to another sign-in) or `failed_precondition` (the flow waits for no browser), it asks again with the server's message. On `not_found` it stops, and the stream says how the sign-in went. After a success, or an empty answer, it stops asking. The offer ends with the step's `redirect` or with the stream.
7. **Questions.** The client sends `AnswerSignIn{profile, id, question, text}`. A `secret` question is masked. For a `file` question the user picks a file on the client's computer: the client reads at most 1 MiB from it, refuses a folder, a missing file and a larger file, and sends UTF-8 text unchanged and anything else in standard base64. The contents are never shown. A user who does not pick a file answers like any question, with the contents or a path on the server's computer. A question stays open while `say`, `link` and `open` steps arrive, and closes when it is answered, when a step opens the next question, or with the last step. The server drops answers to a closed question. `not_found` means the sign-in ended while it was answered, and the client reads on to the last step.
8. **Cancelling.** When the program stops the sign-in, or something the client does for it fails, the client stops listening, withdraws the question and the paste, sends `CancelSignIn{profile, id}`, reads the stream on to its last step for at most 10 seconds (failure `CANCELLED`), and closes the stream. Closing the stream also cancels. A sign-in that has not sent a step yet ends when the stream closes. A sign-in that already got its credential saves the account anyway, and its last step reports that. A second `StartSignIn` for the same profile and provider replaces the first, whose last step has failure `REPLACED`.
9. **The end.** A `done` step with `account` saved the account: `provider`, `account`, `identity`, `added` (a new account) and `again` (an account signed in again). A `done` step without `account` did not save it: `failure` (`SIGN_IN_FAILURE_FAILED`, `CANCELLED`, `UNREACHABLE`, `EXPIRED`, `REPLACED` or `UNSAVED`), `error`, and `advice` lines, which together are what to tell the user. No step carries a credential. When the stream ends before a `done` step, the outcome is unknown, and the provider's accounts show whether one was saved.

`AnswerSignIn` fails with `not_found` once the flow ended, with `invalid_argument` for a paste that has neither a code nor an error, and with `failed_precondition` for a paste while the flow waits for no browser. The page a returning browser gets says "You are signed in to <name>.", "Sign-in to <name> failed.", or that the sign-in is no longer waiting for the browser.

#### Other sign-in links

MCP servers, extensions and Spotify sign in through links in a slash command's answer. A window that declared `action.open` gets them as the `open` client action (Section 2.6): it opens `argument` in the user's browser with the check of step 4, and sends nothing back. The command's text holds the link either way. An MCP server's sign-in that waits for the browser's return also shows as a row in the session's connection prompt (Section 2.5), whose address `McpService.Callback` takes. An extension's sign-in is in Section 4.7.

### 4.2 Voice

The server does the work of voice: endpointing, barge-in, the echo filter, transcription, speech and the conversation's stages. A client captures from the user's microphone, plays to the user's speakers, reports what it played, and shows the stage the server reports. `VoiceService` (`proto/icebath/speech/v1/voice.proto`) carries voice conversations, and `SpeechService` (`proto/icebath/speech/v1/speech.proto`) carries dictation, streamed speech and wake detection. The Go package does each feature in `Client.PushToTalk`, `HandsFree`, `WakeWord`, `Dictate`, `ReadAloud` and `ListenForWake` (`voice.go`).

#### A conversation: opening it

1. The client opens `VoiceService.Duplex` and sends `DuplexRequest{start: VoiceStart}` first. `VoiceStart` has:
   - `input`: the `AudioFormat{encoding, sample_rate, channels, container}` the client sends. Any encoding works at any rate and channel count: `ENCODING_PCM_S16LE` (the default, 16 kHz mono), `PCM_F32LE`, `MULAW` or `ALAW`. `ENCODING_FILE` needs `client_vad` and sends one whole recording between `BEGIN` and `END`.
   - `output`: the formats the client plays, preferred first. The server converts speech to the first PCM format listed, or passes files in a listed container, and decodes to PCM when no file format is listed.
   - `trigger`: `TRIGGER_PUSH`, `OPEN`, `WAKE_SERVER` or `WAKE_CLIENT` (below), with `continuous` for hands-free listening.
   - `reports_playback`: true when the client will report what sounded on its speaker (below).
   - `profile`, `session_id`, `surface`, `endpointing`, `barging`, `speak`, `speak_scope`, `client_vad`, `fresh` and `resume`: the optional overrides, and `resume` to take a conversation back.
2. The first event is `ready` (`VoiceReady`), which gives the `conversation` ID and the values in force: `input`, `output`, `endpointing`, `barging`, `recognizer`, `live`, `voice`, `streams`, `phrase`, `wake_engine`, `session_id`, `frame_ms`, `trigger`, `continuous`, `speak`, `wake_capture`, `profile`, `stop_phrases`, `speak_scope` and `resumed`. Then a `state` event gives the stage.
3. The stage (`VoiceStage`) is `IDLE`, `WAITING_WAKE`, `LISTENING`, `HEARING` (speech confirmed), `TRANSCRIBING`, `THINKING`, `SPEAKING` or `PAUSED`. A client shows it and decides from it when to stream audio.

When the `Duplex` call is answered over HTTP/1 (status 505, which the server answers when it refuses a request stream over HTTP/1, or a 200 over HTTP/1 from a proxy), the client opens `VoiceService.Open(VoiceStart)` for the events and sends every part with `Push{conversation, request, sequence}`. The sequence runs 1, 2, 3 and on per conversation ID, kept across a stream that took the same conversation back, and starts from 1 again for a new conversation ID. The client sends one push at a time and joins the audio that waits while a push is in flight. A push waits up to 2 seconds for the pushes before it, and is refused with `PUSH_REFUSAL_OUT_OF_ORDER` after that. A push that failed in transit is sent again with the same sequence, and `PUSH_REFUSAL_OUT_OF_ORDER` then means the server took it before. `PUSH_REFUSAL_UNKNOWN` means the server no longer knows the conversation, and the client opens it again. `ENDED` and `NOT_ALLOWED` end it. A client remembers the HTTP/1 finding per server and tries `Duplex` again on another server.

#### Sending audio

The client streams `audio` parts of any length:

- while the last stage is `LISTENING` or `HEARING`;
- while it is `THINKING` or `SPEAKING` when `ready.barging.enabled` is set;
- while it is `WAITING_WAKE` when the trigger is `TRIGGER_WAKE_SERVER` and `ready.wake_capture` is `client`;
- from a `BEGIN` control or a `woke` part until the next `state` event.

At all other times it does not send audio. The server's endpointing counts audio frames, so audio must be continuous while the server needs it, silence included. On a release, the client sends the audio captured up to the release first, then `control{END}`. A recorder that only delivers whole recordings records from the press and sends the recording before `END`, for push to talk only.

#### Playing the reply and reporting it

1. The server sends `sentence{index, text, reply, offset}`, then `audio{sentence, format, data, last}` for that sentence, in order. An `audio` event with `format` starts a new clip of `audio.sentence`. The client plays clips in order.
2. A client that set `reports_playback` sends `played{sentence, ms}` while a sentence plays (the Go package: every `ready.frame_ms` of newly sounded audio). `ms` is how much of the sentence has sounded on the speaker, all its clips added up, not what was written to the device.
3. Once a sentence's last clip (after `audio.last`) sounded to its end, the client sends `played{sentence, ms, done: true}`, in playback order. A sentence without audio is reported done once every sentence before it is.
4. A sentence whose clip stopped before its end other than by a cut (nothing could play it, the device refused it, it failed to start) is reported `played{sentence, ms, done: false}`, where `ms` is the part that sounded, in its place in the order, and never done, so it does not count as heard whole.
5. The server tells the model, from these reports, the words the user heard before talking over a reply (`cut.heard`, `submitted.heard`). A client that set `reports_playback` is taken at its word for every reply, and it sets `reports_playback` again on a stream that takes the conversation back. A client that cannot tell what sounded does not set `reports_playback`, does not send `played`, and the server reckons playback from the audio's length.
6. `control{PLAYING, on}` tells the server that the speaker plays a sound the client makes itself.

#### Cuts

On `cut` and on `ended`, the client stops playback at once, drops the reply's queued clips, and stops reporting its sentences. `Cut` has `phase` (`CUT_PHASE_PLAYBACK` or `GENERATION`), `sentence`, `heard`, `played_ms`, `by_client` and `hushed`. For `control{HUSH}`, the client stops playback itself first, then sends the control. A client with its own barge-in detector stops playback and sends `interrupt{sentence, played_ms}`: the first sentence not reported done and how much of it sounded, or `sentence` -1 when no sentence waits.

#### Each trigger

- **Push to talk** (`TRIGGER_PUSH`). The stage is `IDLE`. On a press the client sends `control{BEGIN}` (stage `LISTENING`, then `HEARING` once speech is confirmed) and streams audio, and on the release it sends `control{END}`, unless the server ended the capture on silence first. Then come `TRANSCRIBING`, `transcribed`, `submitted` (with the session, and `new_session` the first time), `THINKING`, `SPEAKING` with the reply's events, and `IDLE` again. `CANCEL` drops the capture. An empty press counts as a silent try (`voice.silent_limit`), and too many end the conversation with `ended{SILENT}`.
- **Hands-free** (`TRIGGER_OPEN`, always listening, or `PUSH` or a wake trigger with `continuous`, see `voice.hands_free`). The server listens again 300 milliseconds after each reply played. Talking over a reply cuts it (`cut{by_client: false}`). The server captures from 1.2 seconds before the interruption, drops the speaker's echo (`transcribed{echo}`), and otherwise submits with `interrupted`. `HUSH` cuts the reply without the interruption mark, `PAUSE` and `RESUME` pause and resume listening, and `STOP` ends the conversation (`ended{STOPPED}`). A stop phrase ends it with `ended{STOP_PHRASE, said}`, and `VoiceService.StopPhrase{conversation, text}` checks typed text for one.
- **Wake word, captured by the client** (`TRIGGER_WAKE_SERVER` with `ready.wake_capture` set to `client`). The client streams audio all the time, the server detects the phrase in it (`woke`), listens, and returns to `WAITING_WAKE` after the exchange. Stop phrases and the silent limit return there too.
- **Wake word, detected by the client** (`TRIGGER_WAKE_CLIENT`). The client runs its own detector on 30 millisecond frames of 16 kHz audio while the stage is `WAITING_WAKE`, `THINKING` or `SPEAKING`. On a hit, it stops playback when a reply plays and sends `woke{phrase, profile}` (an empty `profile` for the conversation's own profile), then streams audio as after a press. A `woke` part also cuts a reply it hears over.
- **Wake word, captured by the server** (`TRIGGER_WAKE_SERVER` with `ready.wake_capture` set to `local`). The server's microphone listens. The client does not send audio until `woke`, then streams until the stage leaves `LISTENING` and `HEARING`.

`VoiceStart.fresh`, or `wake_word.start_new_session`, decides whether a wake starts a new session, and a phrase that belongs to another profile (`profile_routing`) moves the conversation to that profile.

#### Controls, breaks and the end

- The controls `BEGIN`, `END`, `CANCEL`, `HUSH`, `PAUSE`, `RESUME`, `STOP` and `PLAYING` go in the order the user gave them, in order with the audio.
- **A broken stream.** The client stops playback, drops the audio and playback reports it did not send, and keeps the controls it did not send for the next stream. A conversation whose stream closed waits 30 seconds. Within that time the client opens a stream with `VoiceStart.resume` set to the conversation ID: `ready` comes with `resumed` set, then `state`, and the old stream, when still open, gets `ended{REPLACED}`. When the server answers `failed_precondition` (the conversation is no longer open, as on another server) or 30 seconds passed, the client starts a new conversation with `session_id` set to the conversation's session, when `SessionService.Get{id, profile}` finds it on the server it reaches now. It tries again after 250 milliseconds, doubling to 5 seconds, and at once after it moved to another server.
- **The end.** The client sends `control{STOP}` and waits for `ended{STOPPED}` before it closes the stream (the Go package waits up to 2 seconds). A stream that closes without it leaves the conversation parked for 30 seconds. `VoiceEnded` has `reason` (`END_REASON_STOPPED`, `STOP_PHRASE`, `SILENT`, `REFUSED`, `FAILED`, `REPLACED` or `UNAVAILABLE`), `said` and `error`.

`VoiceService.Conversations` lists the open conversations, and `VoiceService.Watch` lets a window follow a conversation it does not hold: every stream sends the ready event and the stage first, the client drops a ready event or a stage equal to the last one shown, `ended` completes following, and `not_found` ends it.

#### Voice mode on the server's computer

`VoiceService.StartHere{persist}`, `StopHere{persist}` and `HereStatus` run voice mode with the server computer's own microphone and speaker, under the settings `voice.here.*`. `HereState.conversation` gives the conversation for `Watch` (the conversation's events, with audio dropped for a slow watcher) and `Push` (controls only: `BEGIN` and `END` for the push trigger, `STOP` and `PAUSE`). The sessions it writes have surface `voice-here`.

#### Live dictation

1. The client opens `SpeechService.Listen{profile, rate, speaking, endpoint, session, surface}`. `session` and `surface` route an install prompt for the recognizer. A profile that cannot transcribe is refused with `failed_precondition`, in a sentence that says why and what fixes it.
2. The first event is `opened{id, provider}`. Every recognizer opens a dictation. One that does not stream (or `stt.streaming` off, or a live session that failed to open) does not send partials, keeps up to two hours of the audio, and transcribes the whole recording at the end.
3. The client sends `SpeechService.Feed{id, pcm}` one at a time, joining audio while a feed is in flight. `Feed{speaking}` adds text the client plays, so the server can drop it as echo.
4. The stream sends `partial` events while the recognizer streams. `ended` says the server heard the user stop (the recognizer's end of speech, or the server's endpointing with `endpoint`): the client stops the microphone, drops the audio it did not send, and sends `Feed{id, end: true, timeout}`. When the user ends, the client sends the audio captured so far, then `Feed{end, timeout}`. `timeout` 0 waits 20 seconds for a streaming recognizer, and until the transcription ends for a whole recording.
5. `final` is the last event, with `stop_phrase`, and `echo` set when the text was cleared because it matched what the client said it plays. `Feed{cancel: true}` drops the dictation, and the final transcript then has the error `cancelled`. `install` says the user declined a program the recognizer needs.
6. A dictation lives on one stream, and a break ends it.

#### Streamed speech

`SpeechService.Speak{profile, text, live, session, surface}` streams speech: `clip{format, rate}` starts a clip (`pcm` is 16-bit mono PCM at `rate`, and any other value is a file container), and `data` chunks follow. `install` says the user declined a program the voice needs. The Go package gives up when its speaker does not take audio for 30 seconds.

#### Wake detection outside a conversation

1. `SpeechService.Arm{profile, surface, persist, client_capture, session, holder}` arms the wake listener. The first event is `started` (`Arming`), and a refusal carries `reason`, `hint` and `readiness`.
2. When `Arming.capture` is `client`, the client sends `SpeechService.FeedWake{holder, pcm, sample_rate: 16000}` one at a time, at most 2 seconds each, keeping the newest audio when feeds lag.
3. After `detected`, the listener pauses: the client stops feeding until it calls `ResumeWake{holder}`. `PauseWake{holder}` pauses it on the client's word.
4. After a break, the client calls `Arm` again with `holder` to take the listener over.
5. `Disarm{holder, profile, persist}` ends it, and the stream then sends `stopped`.

`SpeechService.Services` lists the speech services with their `engines` (each with its standing and a fix such as `/wake install`, `/wake key` or `/wake provider`), and `InstallEngine{engine, session, surface}` streams `step` events, then `install` when the user declined a program, then `done` or `error`.

### 4.3 Tools and their results

Every tool describes itself, so a client does not need a table of tool or group names. `ToolService` (`proto/icebath/tools/v1/tools.proto`) lists them.

#### Describing a tool

`ToolService.List` returns the tools and their groups. Each tool has a `ToolDisplay`, and every tool call in a transcript has a `ToolLabel` (`proto/icebath/sessions/v1/sessions.proto`). Both are data a client maps to its own look:

- `icon` (`ToolIcon`): the kind of thing the call does: `READ`, `WRITE`, `EDIT`, `FIND`, `SEARCH`, `SHELL`, `OUTPUT`, `KILL`, `FETCH`, `AGENT`, `RECORD`, `PLAN`, `SERVER` or `ASK`.
- `badge`: a short tag for the kind of call (the icon kind, or `tool` when the tool has no icon kind).
- `view_kind` (`ToolViewKind`) and `view_hint`: the kind of result the call returns (below), and a finer kind for a view kind that has finer kinds.
- `subject_arg` and `line_arg`: the argument keys that give the call's main target (such as `path`) and its starting line (such as `offset`).
- `latest_only`: each call's result replaces the one before it, so only the newest result is current (Section 2.3, step 3).
- `carries_tasks`: the result updates the session's task list.
- `returns`: the JSON Schema for the object in a successful result (`ToolResult.data`), unset when the result is text. A string field with format `icebath-saved-file` is the path to a file the call saved on the server, which `ToolResult.saved` lists and `ToolService.Saved` reads.

`ToolLabel` also has `origin` (`ToolOrigin`), `app` (the tool, MCP server or extension title, translated), `action` (the specific action, empty when `app` says it all), `text` (`app` and `action` joined), `name` (the model-facing tool name), `preview` (the call's main argument on one line, clipped to 120 characters) and `group`.

#### Groups

Every tool gives its group in `Tool.group`, and every `Group` describes itself: `title`, `state`, `note`, `blocked`, `total`, `on`, `management`, `managed_state`, `managed_note`, `link` and `section_refs`.

- `management` is `GROUP_MANAGEMENT_INLINE` when the group's tools are turned on and off with `ToolService.Turn`, and `GROUP_MANAGEMENT_EXTERNAL` when they are managed where the group's link leads (`ToolService.Turn` skips them). `managed_state` and `managed_note` describe that outside management.
- `link` (`GroupLink`) gives `config_section` (the settings section that manages the group), `resource_id` (the one resource in that section the group is about, such as a server name, empty for the whole section), `label`, `guidance` (a sentence saying where the group is managed, for a client that does not show settings) and `slash_command` (the command that manages it from a chat).
- `section_refs` lists the related settings sections, each with `key` and `title`.

`ToolService.Turn` turns tools on and off, `Arrange` changes toolsets and places, and `Search` finds tools. `ListResponse.recorded` lists tools that a transport runs on its own, which are never offered to the model.

#### Typed results

Every tool result message carries `Message.result` (`ToolResult`), in `AgentService.Watch`, in `SessionService` pages, `Expand` and `Stored`, and as `tool_result` in the HTTP API's message JSON and its session chat stream, as protobuf JSON with the `.proto` file's field names (such as `mime_type`), enum values as full names, and zero values left out. The server never stores it. `ToolResult` has:

- `kind` (`ToolViewKind`): the kind of result, which says which typed parts it carries:
  - `DIFF`: a change to files. `Message.shown` holds the unified diff, and `diff` its lines, each `DiffLine{kind, text}` with `kind` one of `HEADER`, `HUNK`, `CONTEXT`, `ADDED`, `REMOVED` and `NOTE`.
  - `TERMINAL`: a command's output and exit code, in `data`.
  - `CONTENT_BLOCKS`: an MCP `CallToolResult` (content blocks, `structuredContent`, `isError`) in `Message.shown`, and the same typed in `blocks` and `structured`.
  - `MEDIA_IMAGE` and `MEDIA_VIDEO`: an image or a video the call made or looked at.
  - `TASK_LIST`: the session's whole task list: a JSON object with a `todos` array and a `revision`.
  - `SEARCH_RESULTS`: a search's ranked matches.
  - `CONNECTIONS`: the connections that an MCP server or another service has.
  - `DELEGATION`: work given to subagents, which `delegation` describes.
  - `CLARIFY`: a question put to the user, and the answer.
  - `FILE_READ`: the contents of a file, a page or a document.
- `text`: the readable output, when it differs from `Message.text`.
- `outside`, `error` and `notes`: whether the result came from outside the server, the error, and text after the result.
- `repeats`: the `tool_call_id` of an earlier identical result.
- `data`: the JSON value of a structured result, described by the tool's `ToolDisplay.returns`.
- `saved`: the files the result saved (below).
- `cut`: a live event left the large parts out, and `SessionService.Expand` returns them.

#### Reading a saved output

A result's large output, a repeated result and a declared or media file are saved on the server, and `ToolResult.saved` lists each one: `SavedFile{path, kind, field, chars, preview}`, where `kind` is `SAVED_KIND_OUTPUT`, `REPEATED`, `DECLARED` or `MEDIA`, `field` the result field it belongs to, `chars` its length and `preview` its start.

1. The client calls `ToolService.Saved{profile, session_id, message, path, offset, limit}`, where `message` is the tool result's `Message.id`, `path` is exactly `SavedFile.path`, and `offset` and `limit` are bytes (`limit` 0 reads to the end).
2. The stream sends parts of at most 64 KiB, each with `data`, `offset`, `size` (the whole file) and `mime_type` (from the first 512 bytes). The last part sets `done`.
3. A file that was removed answers one message with `expired` (and `done`).
4. `permission_denied` refuses a path the result does not give, a path with `..`, a file outside the folders where tools save output, and a link out of its folder. `not_found` refuses a session or message the caller cannot see, and `failed_precondition` a sandbox file the sandbox cannot give.

The folders where tools save output are the terminal's cache folders and those that plugins register: `cache/mcp`, `meet/calls`, `cache/browser-use/workspace` and `cache/browser-use/tmp`.

### 4.4 The client environment

A session runs its commands with some variables from the client's own environment: the variables that change the agent's behaviour, and for a client on the server's computer its toolchain variables. The server says which. The capture runs in the client process, because only the client reads its own environment. The Go package does it in `Client.Environment` (`environment.go`).

1. Before the first `SendRequest`, `CreateRequest` or `RunRequest` of a session, the client calls `ToolService.ClientEnvRules{profile, client_host}` with its computer's host name. Any caller may ask it, an agent process included.
2. The answer gives `local` (the client is on the server's computer), `behaviour`, `names`, `prefixes`, `secret`, `max_names`, `max_chars`, `launched` and `any_case`.
3. From its own environment the client keeps a variable whose name is in `behaviour`. It drops any other variable whose name, upper-cased in full Unicode, contains a fragment from `secret`, or whose name starts with `ICEBATH_`. It keeps the rest when the name is in `names` or starts with one of `prefixes` (both empty for a client that is not `local`).
4. The client compares names, prefixes and `ICEBATH_` in any letter case when its own system takes names that differ only in case for one variable (Windows) or when `any_case` is set (the server's system does), and exactly otherwise. It sends a name that a list gives spelled the way the list spells it, and a name that a prefix covers with the prefix spelled the way the rules spell it and the rest unchanged. When it compares in any case and two variables have names that differ only in case, it sends a single variable: the variable whose own name is already the name it is sent under, otherwise the first in byte order. Sent this way, a server of either kind keeps every variable sent.
5. When the kept variables number more than `max_names`, or their names and values hold more than `max_chars` code points in all (a lone UTF-16 surrogate counts once), the client sends an empty environment, because the server would refuse all of it.
6. It sends the variables as `client_env` (`CreateRequest.client_env.values`, set even when empty), its host name as `client_host`, and `launched` true when any name in `launched` is set in its environment, with any value (`SendRequest`, `RunRequest`).
7. The session freezes the environment with its first message and applies the same rules again. On a Windows server, names match in any letter case, and a variable the client sends replaces the server's variable in any spelling, so a command sees one `PATH`.

### 4.5 Archives

The server never reads or writes the client's disk. Over streams, a client downloads an archive the server builds, and uploads an archive the user has.

#### Downloading

`ProfileService.Export` (a profile), `BackupService.Download` (a backup) and `SessionService.Save` with `output` set to `-` (session exports) send files the same way:

1. The client sends `ExportRequest{name}` (empty for the caller's profile), `DownloadRequest{path}` (an archive path on the server's computer, its file name in the archive folder, or its number in `BackupService.Archives`) or `SaveRequest{..., output: "-"}`.
2. A file begins with a message that gives its name and has no bytes: `name` and `file_name` (a base name ending in `.tar.gz`) for a profile, `file_name` (a base name ending in `.zip`) and `archive` for a backup, `file` for a session export.
3. The file's bytes follow in order, in `chunk` (at most 1 MiB each) or `data`.
4. A message with `size` and `sha256` (lowercase hexadecimal) and no bytes ends the file. Only that message marks the file complete: a stream that ends without it, or with an error, left a partial file, which the client discards. A session export sends this message after each file's data, and ends with `done`, where `failed` and `line` say why it failed.
5. The client saves each file under a temporary name beside its final path, readable only by the client's own account (a backup has every profile's settings and, unless made bare, their keys), compares the size and SHA-256 it received with the last message, then renames the file into place. It replaces a file only when the user asked for it, and removes the temporary file on any failure.

A profile archive is a `.tar.gz` with one top-level folder named for the profile, without its credential stores, installs, tools, cache and host-local trees, with the secrets in text files masked. `BackupService.Download` refuses a snapshot folder and a file that is not an icebath backup archive with `failed_precondition`.

#### Where a download goes

1. When the user gives a path: the client expands `~`, cleans the path and makes it absolute. An existing folder takes the server's file name. A profile archive's name ends in `.tar.gz` (a trailing `.tar.gz` or `.tgz` is dropped first) and a backup's in `.zip`. A session export always goes into a folder.
2. Otherwise the client takes the first of these folders that is not inside a git checkout: `<settings folder>/<kind>`, `~/.icebath-<kind>`, `<temporary folder>/icebath-<kind>-<numeric user ID>`, where `<kind>` is `profile-exports`, `backups` or `session-exports`, and a backup skips the settings folder. A folder is inside a checkout when it or a folder above it, after resolving links, holds `.git`, and a path that cannot be resolved counts as inside. When every folder is inside one, the client refuses and asks for a path outside the repository.
3. The client makes the folder with mode 0700, and refuses it when it is a symbolic link or, on POSIX, when another account owns it. It refuses a file name that is not a local base name.

The Go package saves downloads this way in `Client.SaveExport`, `SaveBackup` and `SaveSessions` (`archive.go`).

#### Uploading

1. The client sends the archive to `ProfileService.Upload` or `BackupService.Upload`, or a JSONL session export to `SessionService.Upload` (client streams), as `UploadRequest{chunk}` messages in order (1 MiB pieces are a good size), and closes the stream.
2. The answer gives `upload` (the upload ID), `size`, `sha256`, `expires` and, for a backup, `archive` (the same description `BackupService.Archives` gives: signer, profiles, problem). The client compares `size` and `sha256` with the bytes it sent.
3. The client gives the upload ID in `ImportRequest.upload`, `PlanRequest.upload` or `InstallRequest.upload` (a profile), in `VerifyRequest.upload` or `RestoreRequest.upload` of `BackupService` (a backup), or in `RestoreRequest.upload` of `SessionService` (a session export). A request takes exactly one of its sources (`archive` or `upload`, for a backup `path`, `snapshot` or `upload`, and for a session export `path` or `upload`), otherwise it fails with `invalid_argument`.
4. An upload lives until `expires` (an hour after its last bytes) or until a request that names it succeeds. A profile `Plan` and a backup `Verify` keep it, so the usual flow is Upload, Plan, Install with the same ID. A backup `Restore` that stops for `untrusted` or `windows` keeps it for the request sent again, and a session `Restore` that failed keeps it for another try.
5. An upload holds at most 8 GiB, and not more than the free space on the server's disk. Refusals: `invalid_argument` (empty, too large, not an icebath backup archive, or an ID no upload has), `not_found` (used or expired, and for a session export also an ID no upload has), and `permission_denied` (a ticket without `profiles:create` for a profile, a connection held to one profile for a backup, and for a session export a ticketed connection that is not on the server's computer for the whole settings folder, Section 1.4). A failed read ends the stream, and the server keeps nothing.

A client that cannot send a client stream, such as a browser, sends a profile archive whole in `ImportRequest.archive`, `PlanRequest.archive` or `InstallRequest.archive`, and a backup or a session export in parts with `BackupService.UploadPart` or `SessionService.UploadPart`: the first call sends `{offset: 0, chunk}` and is answered with the `upload` ID, each next call sends `{upload, offset, chunk}` with `offset` the bytes sent so far, and the last call sets `last` and is answered as `Upload` is. A part sent again after its answer was lost (a part that ends where the stored bytes end) is answered without being stored twice. Any other offset is refused with `invalid_argument`, which says the offset expected.

A distribution from the client's own folder is a `.tar.gz` of every file and folder below it, at the archive's root, with relative names in forward slashes, permission bits and modification times, without owners, and without `.git` at the root. A link, a junction or a special file is refused. The client sends it as the `upload` (or `archive`) of `PlanRequest` or `InstallRequest`, and the installed manifest's `source` is then `uploaded:<sha256>`.

`BackupService.Download`, `Upload`, `UploadPart` and `Restore` need `protections:lower`. The Go package uploads in `Client.UploadProfile`, `UploadBackup`, `UploadDistribution` and `UploadSessions`.

### 4.6 Streams and followers

A client keeps a stream open for as long as it shows what the stream sends, and opens it again after a break. These rules hold for every stream a client follows, and each stream's own rules below add to them. The Go package follows every stream this way through one follower (`follow.go`) under its typed followers.

#### Following any stream

1. **Breaks.** When a stream ends with a code that is not final, or the server closes it, the client opens it again after a pause. The pause starts at 1 second and doubles after every break that brought nothing new, up to 1 minute. It starts over at 1 second once a stream brought something new or stayed open longer than the pause, and when the computer woke from sleep (the wall clock ran more than 2 seconds ahead of the monotonic clock during the wait). A client may draw each pause at random between half the pause and the full pause, so that when a server comes back its many clients do not all reopen at once. A stream whose own rules give exact waits (logs, a pet hatch) takes those waits.
2. **Final codes.** `unimplemented` (the server has no such stream), `not_found` (what the stream follows is gone) and `permission_denied` (the caller may not follow it) end following for good, together with the codes each stream's rules add below. A client that closes ends its streams. Every other end is a break.
3. **Moves.** A client that changes server (Section 1.13) reopens its streams at once, with no pause, starting over: no cursor from the old server holds on the new one. A Go client made with `Connect` ends its streams with `unavailable` and the cause `ErrMoved` when it moves.
4. **Profile switches.** A stream that follows the window's profile (its request leaves the profile empty, and the server reads `Icebath-Profile` when the stream opens) is reopened at once, from the start, when the window switches profile.
5. **Telling the user.** A client tells the user each break and each resume. A resume is the first message on a reopened stream.

#### The kinds of stream

- **Cursor streams** (`LogsService.Follow` with offsets and marks, `RoomsService.Follow` with `after`, `KanbanService.WatchEvents` with its cursor, `ProcessService.Follow` with its offset, `AgentService.Watch` with `after_sequence` and `epoch`): the client reopens with the last taken message's cursor, drops a message at or before that cursor, and starts over without a cursor after a move or a profile switch.
- **Snapshots with an end mark** (`AgentService.Watch` with `snapshot_end`, `RoomsService.Follow` and `Watch` with `snapshot_end`, `BotsService.Watch` with `snapshot_end`, `MigrateService.Watch`, `PeersService.Watch`, `TrajectoriesService.Watch`, `ProcessService.Watch` with `listed`, `McpService.Watch` with `listed`): every reopen sends the items again, then the mark. The client keeps what the snapshot sends apart until the mark, then replaces what it held with it, so nothing that ended while the stream was down survives. After the mark it applies each change.
- **Whole answers** (every `Watch` that sends its whole answer at once and again each time the answer changes: pause, runner, gateway, setup, chat apps, saved server, bot desktop, hooks, batch, NeMo Relay, Langfuse, local models, cron, disk cleanup, kanban boards, webhooks, security guidance, Teams pipeline, loops, `AgentService.Ongoing`, `BotsService.Outbox`, `ExtensionService.Watch`, `WidgetService.Watch`, a pet hatch, a local model job): every stream's first message is the whole answer. A client shows a message only when it differs from the last one shown (protobuf equality), so a resent answer is not news. `ChatAppsService.Watch` compares `ChatAppsResponse.signature` instead. `SetupService.Watch` always shows a message whose `ended` is set, and leaves `ended` out of the comparison.
- **Change signals** (`AgentService.Changes`, `SessionService.Watch`, `ExtensionService.Events`): every stream opens with a message that marks it open (`Change.sequence` 0 without a topic, `sessionsv1.WatchResponse.opened` set without IDs, `ExtensionEvent.sequence` 0). On that message the client fetches again everything it lists, which covers every change made while the stream was down. Signals are never resent.
- **Asks a window answers** (`SudoService.Asks`, `BrowserService.Codes`, `McpService.Watch`, `SkillsService.Secrets`): Section 2.5.
- **Tasks**: a task run from start to end. A client does not follow a task stream: a task whose stream broke is sent again by the user, or ends as cut.
- **Pipes**: two-way streams whose break starts the exchange over.

#### Every stream

| RPC | First message | Resume | Kind, and the Go helper |
| --- | --- | --- | --- |
| `AgentService.Watch` | the cursor, the snapshot, `snapshot_end` | cursor (`after_sequence`, `epoch`) | cursor and snapshot, `FollowSession` (Section 2.2) |
| `AgentService.Run` | `started` | the same `request_id` | task that survives a lost stream, `Run` (Section 2.4) |
| `AgentService.Ongoing` | the whole list | whole | whole answer, `FollowOngoing` |
| `AgentService.Changes` | the sequence 0 mark | signals | signals, `FollowChanges` |
| `BackendService.Prepare` | the first line | no | task |
| `BackupService.Create`, `Verify`, `Restore`, `Check` | the first event | no | task |
| `BackupService.Download` | the file | no | task, `SaveBackup` (Section 4.5) |
| `BackupService.Upload` | the client sends | no | client stream, `UploadBackup` (Section 4.5) |
| `BatchService.Watch` | the whole list | whole | whole answer, `FollowBatches` |
| `BotsService.Outbox` | the counts | whole | whole answer, `FollowOutbox` |
| `BotsService.Watch` | roster and bot, `snapshot_end` | snapshot | snapshot, `FollowBots` |
| `BrowserService.Connect` | the first step | no | task |
| `BrowserService.Codes` | the pending requests | none: they move to other prompts | asks, `FollowCodes` |
| `ChatAppsService.Watch` | the whole list | whole | whole answer, `FollowChatApps` |
| `ConfigService.Watch` | every key's value | whole per key | `FollowSettings` (Section 3.5) |
| `CronService.Watch` | the whole list | whole | whole answer, `FollowCron` |
| `CuratorService.Run` | the first event | no | task |
| `DesktopService.Install` | the command | no | task |
| `DesktopService.Watch` | the whole state | whole | whole answer, `FollowBotDesktop` |
| `DesktopService.View` | RFB bytes | no | pipe: an RFB session, which a viewer starts over with its own handshake by opening `View` again |
| `DeviceService.Serve` | `ready` | reopen | pipe: the device bridge, opened again on every server (Section 1.9) |
| `DiskCleanupService.Watch` | the whole status | whole | whole answer, `FollowDiskCleanup` |
| `DoctorClientService.Asks` | headers | reopen | answered by the client's own checks (Section 1.8) |
| `DoctorService.Run` | the plan | no | task |
| `EgressService.Turn` | the first line | no | task |
| `ExtensionService.Watch` | the whole list | whole | whole answer, `FollowExtensions` (Section 4.7) |
| `ExtensionService.SignIn` | the address to open | no | task (Section 4.7) |
| `ExtensionService.Events` | the sequence 0 mark | signals | signals, `FollowExtensionEvents` (Section 4.7) |
| `GatewayService.Watch` | the whole list | whole | whole answer, `FollowChatAppConnections` |
| `GatewayService.Fix` | the first line | no | task |
| `GenerateService.Preview` | the picture | no | task: one preview downloaded |
| `HooksService.Watch` | the whole listing | whole | whole answer, `FollowHooks` |
| `KanbanService.WatchBoards` | the whole list | whole | whole answer, `FollowBoards` |
| `KanbanService.WatchEvents` | the events after the cursor, or the starting cursor, with the board's `history`, or a `missed` message | cursor with `resume` and `history` | cursor, `FollowBoardEvents` (below) |
| `LangfuseService.Watch` | the whole status | whole | whole answer, `FollowLangfuse` |
| `LineService.Run` | the first output | no | task |
| `LocalModelsService.WatchOverview` | the whole overview | whole | whole answer, `FollowLocalModels` |
| `LocalModelsService.WatchCatalog` | the whole catalog | whole | whole answer, `FollowModelCatalog` |
| `LocalModelsService.Follow` | the job | whole, ends when the job is done | whole answer, `FollowModelJob` (below) |
| `LocalModelsService.WatchJobs` | the whole list | whole | whole answer, `FollowModelJobs` |
| `LogsService.Follow` | offsets and marks | cursor (offsets, marks) | cursor, `FollowLog` (below) |
| `LoopsService.Watch` | the whole list | whole | whole answer, `FollowLoops` |
| `LspService.Install` | the first event | no | task |
| `McpService.Add`, `Login` | the first event | no | task |
| `McpService.Watch` | the open prompts, then a frame with only `listed` | snapshot, frames by `seq` | asks, `FollowConnections` (Section 2.5) |
| `McpService.Serve` | the MCP answers | no | pipe: one MCP session lives on one server, `ServeMCP` (Section 4.9) |
| `MigrateService.Apply`, `Again`, `Undo` | the first line | no | task |
| `MigrateService.Watch` | every import and folder, then `listed` | snapshot | snapshot, `FollowMigrations` (below) |
| `NemoRelayService.Watch` | the whole status | whole | whole answer, `FollowNemoRelay` |
| `NemoRelayService.Switch`, `Reinstall` | the first step | no | task |
| `PackageService.Install`, `Remove`, `Check`, `Update`, `Pin`, `Clean`, `Environment` | the first event | no | task (Section 4.11) |
| `PauseService.Watch` | the whole state | whole | whole answer, `FollowPause` |
| `PeersService.Watch` | every run, then `listed` | snapshot | snapshot, `FollowPeerRuns` (below) |
| `PetService.Follow` | the hatch | whole, ends when the hatch ended | whole answer, `FollowHatch` (below) |
| `ProcessService.Follow` | output from the offset | cursor (offset) | cursor, `FollowProcess` (below) |
| `ProcessService.Watch` | every process, then `listed` | snapshot | snapshot, `FollowProcesses` (below) |
| `ProfileService.Export` | the file name | no | task, `SaveExport` (Section 4.5) |
| `ProfileService.Upload` | the client sends | no | client stream, `UploadProfile` (Section 4.5) |
| `ProfileService.Attend` | a rename or a deletion, the rename first for a window back on a renamed profile | reopen | the window's hold (Section 1.12) |
| `ProviderService.StartSignIn` | the first step | no | task, `SignIn` (Section 4.1) |
| `RemoteService.Watch` | the saved server | whole | whole answer, `FollowSavedServer` |
| `RoomsService.Watch` | every room, `snapshot_end` | snapshot | snapshot, `FollowRooms` (below) |
| `RoomsService.Follow` | state, log, uploads, `snapshot_end` | cursor (`after`) | cursor and snapshot, `FollowRoom` (below) |
| `RunnerService.Watch` | the whole list | whole | whole answer, `FollowUnattendedRuns` |
| `RunnerService.WatchServices` | the whole list | whole | whole answer, `FollowBackgroundServices` |
| `SecurityGuidanceService.Watch` | the whole status | whole | whole answer, `FollowSecurityGuidance` |
| `ServerService.Hosting` | the host | no | host following (Section 1.13) |
| `SessionService.Save`, `Restore`, `Maintain` | the first line | no | task, `SaveSessions`, `RestoreSessions`, `MaintainSessions` (Section 2.1) |
| `SessionService.Upload` | the client sends | no | client stream, `UploadSessions` (Section 4.5) |
| `SessionService.Watch` | a message with `opened` set and no ID | signals | signals, `FollowSessions` (Section 2.1) |
| `SetupService.Watch` | the whole state | whole | whole answer, `FollowSetup` (Section 3.7) |
| `SkillsService.Browse`, `Inspect`, `Stage`, `Commit`, `Update`, `Audit`, `Publish`, `Import` | the first result | no | task |
| `SkillsService.Secrets` | the open prompts | `shown` | asks (Section 2.5) |
| `SpeechService.Speak` | the audio for one text | no | task, `ReadAloud` (Section 4.2) |
| `SpeechService.Listen` | the dictation | no | task, `Dictate` (Section 4.2) |
| `SpeechService.Arm` | the start outcome | arm again | `ListenForWake`, which arms again after a break (Section 4.2) |
| `SpeechService.InstallEngine` | the first step | no | task |
| `SpotifyService.SignIn` | the sign-in link | no | task |
| `StatusClientService.Asks` | headers | reopen | answered by the client's own sections (Section 1.8) |
| `SudoService.Asks` | the pending prompts | `shown` | asks, `FollowSudo` (Section 2.5) |
| `TeamsPipelineService.Watch` | status and jobs | whole | whole answer, `FollowTeamsPipeline` |
| `ToolService.Saved` | the file | no | task: one saved file downloaded (Section 4.3) |
| `TrajectoriesService.Watch` | every job, then `listed` | snapshot | snapshot, `FollowTrajectoryJobs` (below) |
| `UninstallService.Run` | the first event | no | task |
| `UpdateService.Apply` | the first line | no | task |
| `UpdateService.Watch` | the standing state (below) | events, offers by version, `none` as state | `FollowUpdates` (below) |
| `VerifyService.Run` | the first event | no | task |
| `VoiceService.Duplex` | `ready` | `VoiceStart.resume` within 30 seconds | pipe (Section 4.2) |
| `VoiceService.Open` | `ready` | `VoiceStart.resume` | a conversation's events, for parts sent with `Push` (Section 4.2) |
| `VoiceService.Watch` | `ready`, then the stage | snapshot (ready and stage again) | `FollowConversation` (Section 4.2) |
| `WebhooksService.Watch` | the whole list | whole | whole answer, `FollowWebhooks` |
| `WebhooksService.WatchDeliveries` | the whole list | whole | whole answer, `FollowWebhookDeliveries` |
| `WidgetService.Watch` | the whole list | whole | whole answer, `FollowWidgets` (Section 4.7) |
| `WorkspaceService.Stream` | the first chunk | no | task: one file read |

#### Rooms

1. **Following a room.** The client opens `RoomsService.Follow{profile, room, after, tail, disbanded}`. It gathers every message up to the one with `snapshot_end`: the last `state`, the last `uploads`, and the events in `seq` order. It takes the room's ID from `state.room.id` and replaces what it held with the gathered snapshot. Its cursor is the last event's `seq` or the message's `cursor`, whichever is larger.
2. After the snapshot, it keeps a `state` or `uploads` that differs, appends each event whose `seq` is above the cursor and moves the cursor, drops the rest, and ends on `gone` with `gone_words`.
3. After a break it reopens with `{profile, room: <ID>, after: <cursor>, disbanded: true}`, and the program's `tail` only while the cursor is 0. The snapshot then carries the events it missed, applied as changes. A resumed open refused with `not_found` or `permission_denied` means the room went while the client was away. One refused with `invalid_argument` means the log no longer reaches the cursor: the client starts over with the program's request on the room's ID. After a move or a profile switch it starts over the same way.
4. **Earlier events.** `RoomsService.Log{room: <ID>, after: max(0, first - 1 - n), limit, disbanded: true}`, with `limit` at most `CapabilitiesResponse.page_limit`, read page by page from each page's `cursor` up to the event before the first one held. Sequence numbers have no gap, and `Log` reads forward from `after`.
5. **The room list.** `RoomsService.Watch` starts every stream with a whole snapshot that ends at `snapshot_end`. The client keeps the summaries by room ID and replaces them at every snapshot, and after a reopen tells only the difference: a changed summary, and a room it held that is now missing as gone. Later messages: `gone` drops a room, and a summary replaces the summary held.
6. **Room files.** An upload reads `CapabilitiesResponse.file_bytes`, refuses a missing path, a folder, a file that is not regular and an empty file, reads at most `file_bytes + 1` bytes, and sends `RoomsService.Upload{room, name: <base name>, data}`. The server makes the upload ID, cleans the name and reads the media type. Saving calls `RoomsService.Download` and writes into the chosen folder under the server's file name, with `<>:"/\|?*` and control characters replaced, `file` for a name that is not local, created exclusively, and `name-2.ext`, `name-3.ext` and on when the name is taken. The Go package does it in `Client.UploadRoomFile` and `SaveRoomFile`.

#### Bots

`BotsService.Watch{profile, bot, messages}`: the client keeps the latest roster and bot, and drops a part that a reopen sends again unchanged. `not_found` (an unknown or removed bot) is final. `BotsService.Outbox` is a whole answer. A relaying client calls `BotsService.Drain` while `pending` or `stopping` is above zero.

#### Logs

1. The client reads the log with `LogsService.Read` and keeps its records within a bound (5000 by default, dropping the oldest).
2. It follows with `LogsService.Follow{profile, file: <read.file.name>, filter: <read.filter>, offsets: <read.offsets>, marks: <read.marks>}`, keeps the `offsets` and `marks` of every response (a response without records included), and appends records within the bound.
3. After a break it reopens with the last points, waiting 1 second doubled up to 30 seconds without any random part, and back to 1 second after any response.
4. `invalid_argument` on a resumed follow, a move and a profile switch read the log again and follow from the new points. `not_found` is final, and so is a `Read` refused with `invalid_argument` (the filter does not fit).

The log stays readable across its rotation: the offsets and marks follow a file that was rotated.

#### Processes

- **Output.** `ProcessService.Follow{profile, id, offset}`: the client keeps the `offset` of every response and reopens from it. `truncated` says earlier output is lost, `closed` or `hidden` completes the follow, and `not_found` is final. A move or a profile switch starts over from the program's offset, and the program drops what it shows.
- **The list.** `ProcessService.Watch{profile, session_id}`: every stream sends `started` for each process (then `ended` for one that ended) and `listed`. The client gathers until `listed` and replaces what it held, and after a reopen tells only the difference (`started` for a new process, `moved` when its `session_id` changed, `ended` when it went from running to exited, `removed` for one that left). Then it applies each event.

#### Listed lists

`MigrateService.Watch`, `PeersService.Watch` and `TrajectoriesService.Watch` send every item, then `listed`, on every open. The client collects the items by ID until `listed`, replaces the list it held with them, and tells the program only when it is the first list or differs. After that, an item adds or replaces one with the same ID, and is dropped when equal to the item held. A removal deletes a held item, and is ignored when the client does not have that item.

- Migrations: imports by `Imported.id`, removed by `removed`. Renamed folders by `source`, `from`, `to` and `at` together, never removed. The list keeps record order.
- Peer runs: by `target` and `run`, removed by `forgotten` (the run's last record). Newest first, so a new run goes to the front.
- Trajectory jobs: by `Job.id`, removed by `removed`. Newest first.

#### Board events

`KanbanService.WatchEvents` follows a task board's events:

1. Every message carries `cursor` and the board's `history`. The client shows the events whose `id` is above the last one shown, in order, keeps the largest cursor seen once a whole batch was shown, and keeps the last `history`.
2. The first message on a stream opened with `after` 0 and without `resume` carries the starting cursor, even without events.
3. After a break, the client reopens with `after` set to the kept cursor, `history` set to the kept history, and `resume` true when it took a message. Otherwise it reopens with the program's request.
4. A message with `missed` set says the events after the cursor can no longer all be read: the board pruned some, the cursor lies past the newest event, or it counts in another history because the board was deleted and made again or replaced by an import. Such a message has no events and carries the board's newest cursor. The client takes that cursor and that history unchanged (it does not keep the larger cursor, since another history's IDs may run lower), takes the last event shown as that cursor, and tells the program, which reads the board again (`KanbanService.Tasks`, `Task`) before it applies the events that follow from that cursor.
5. A message whose `history` differs from the kept one counts as `missed` too, so a gap is never passed over in silence. A program that keeps the cursor for a later follow keeps the history with it.
6. After a move or a profile switch, the client forgets the cursor, the history and the last event, and reopens with the program's request. `invalid_argument` is final.

#### Update notices

`UpdateService.Watch{mine}` streams update notices:

1. The kinds `step` and `status` are progress, not notices.
2. Every stream opens with the standing state: for a stream that is not `mine` the standing offer as `offered`, for a `mine` stream another process's standing notice as `heard`, and otherwise a message of kind `none`. A check that finds the offer gone sends `none` live too.
3. `none` is state and never a notice. It withdraws the offer and the other process's notice that the client keeps, so a client stops showing an offer that the update installed, and the same version offered again later is announced again.
4. An `offered` version is announced once while the offer lasts, so the standing offer each new stream sends again is not news. A `heard` without text, or equal in `text` and `until` to the last one shown, is dropped. Every other kind, a kind the client does not know included, is shown as sent.
5. The stream's request has no profile, so a window's profile switch does not reopen it.

#### Local models and pet hatches

- `LocalModelsService.Follow` follows one job: a clean end after a job state other than `running` completes the follow, and a clean end while the job runs reopens it.
- `PetService.Follow{profile, id}` follows a hatch: the client drops a hatch equal to the last one, reopens after exactly 2 seconds while the hatch has not ended, and stops once it ended or the server answers `not_found` (the hatch is gone). `PetService.Install{profile}` installs a pet the client gives: an `http` or `https` `address`, or a pet file (at most 32 MiB) read into `data` and `file`, or a catalog `entry`. The Go package does it in `Client.FollowHatch` and `InstallPet`.

#### Teams pipeline

`TeamsPipelineService.Watch` is a whole answer, and `invalid_argument` is final.

### 4.7 Extensions and widgets

`ExtensionService` (`proto/icebath/extensions/v1/extensions.proto`) installs, runs and follows a profile's extensions, and `WidgetService` (`proto/icebath/extensions/v1/widgets.proto`) serves the widgets they bring. The server runs every extension: a client does not need any extension code.

#### Following the extensions

- `ExtensionService.List` lists the installed extensions, ordered by title in any letter case, then by name. Each `Extension` has `standing`, `standing_label` and `severity`: the server's verdict on the extension (broken, off, safe mode, failed, needs values, outdated, running, on), in that order of precedence.
- `ExtensionService.Watch` streams the same list at once and again whenever an extension is turned on or off, installed, updated or removed, changes its run state, or a settings or keys file changes. It never sends a list equal to the last one. A client reopens a broken stream under the rules in Section 4.6, at once after a move or a profile switch, stops on `unimplemented`, and drops a list equal to the last one shown.
- `ExtensionService.Events` streams the events that extensions send to connected clients. Its first message has `ExtensionEvent.sequence` 0, which marks the stream open, and on it the client fetches again what it lists (Section 4.6).
- `ExtensionService.Catalog` lists the catalog's entries, grouped by category in the catalog's category order, with installable entries first. `Presence` and `Onboarding` say whether the program a catalog extension drives is on the server's computer before it is installed.

The Go package follows them in `Client.FollowExtensions`, `FollowWidgets` and `FollowExtensionEvents` (`extensions.go`).

#### Installing

1. `ExtensionService.Inspect{source, ref, request_id}` fetches an extension without installing it. `source` is a catalog name, `owner/repo`, a git URL, or a folder on the server's computer, with `#subdir` and `@ref` suffixes. It answers a `Review` with a `token`, what the extension is and asks for (`grants`, `missing` values, `notes`), the security scan (`report`, `dangerous`, `caution`), and `widened`, `replaces` and `replaced_version` for an update. `Update` answers the same review for an installed extension.
2. The user reviews it. `ExtensionService.Install{token, values, anyway, request_id}` installs it, saving `values` (the required environment variables) in the profile's keys file. `anyway` installs despite dangerous findings. `Cancel{token}` discards the review.
3. `ShowPack`, `InstallPack` and `CancelPack` do the same for an extension pack. `Validate` checks a folder or a pack file against the install rules without changing the profile, and answers `verdict` and `findings`, most serious first.

`ExtensionService.Turn` is the only way to change the setting `extensions.<name>.enabled`: `ConfigService` refuses it, and a settings file edit acts as `Turn`.

#### Extension sign-in

An extension can declare OAuth clients. `ExtensionService.SignIns` lists them with the state of each sign-in.

1. The client calls `ExtensionService.SignIn{profile, extension, id, remote}`. `remote` says the user's browser is on another computer and cannot reach the server's loopback return address.
2. The stream sends `open` (`SignInOpen`): the address to open in a browser, with the flow ID and what the sign-in sends where. The client opens it on the user's computer. `keepalive` messages follow while the server waits for the browser's return.
3. When the browser's return cannot reach the server, the user pastes the address the browser was sent to, and the client sends it with `ExtensionService.CompleteSignIn{profile, flow_id, pasted, request_id}`. `pasted` must carry a `code` or `error` parameter, and a bare authorization code is refused.
4. The stream ends with `done` (`ExtensionSignIn`), the sign-in's final state. `CancelSignIn{profile, flow_id}` cancels it, `RefreshSignIn` refreshes the stored grant now, and `SignOut` removes it.

`/extensions signin <extension>:<client>` sends the same link as the `open` client action (Section 2.6), and only to a client on the server's computer, because the link returns to a loopback address on the server's computer.

#### Extension messages in a session

Extensions put two kinds of message into a session:

- **Cards.** A card is stored as a `ROLE_USER` message with `display` set to `extension_card`. `Message.text` carries a reference line the model reads, and `Message.shown` a JSON object with `extension` and `id`, and `title`, `text`, `directive` and `attrs` (a string map) when they are not empty. A client reads `Message.shown`, titles the card `title` (or `extension` when `title` is empty), and uses `text` when it does not know `directive`, or `Message.text` when `shown` is not valid JSON. A card is refused in a group or channel chat and in a session without a reply yet. While a reply runs, the card waits and lands after the reply.
- **Messages edited in place.** `WatchResponse.extension_event` (`ExtensionEvent{extension, name, event, payload, at}`) with `name` set to `<extension>.message` carries a message: `payload` has `id` (of the form `message-` and 16 random characters), `text` and `edited`. A client keys these messages by extension and `id`, and replaces the text of a message it has when one with the same `id` arrives or `edited` is set. Extension events are numbered and kept with every other session event, so a client that resumes from its cursor gets the posts and edits it missed, in order. An opening snapshot does not carry extension events, so a client that reopens without a cursor shows only the messages posted or edited after its stream opens.

#### Widgets

A widget is a small live view that an extension or the server serves, which a client that shows widgets draws. A client that shows widgets declares the client feature `widgets`, and the server lists `widgets` in `CapabilitiesResponse.features`. It drives a widget like this:

1. **List.** `WidgetService.Watch{profile}` streams `WidgetsResponse` at once and again each time the list changes, and `List` answers once. Built-in widgets come first, under the extension `icebath`. Every spec arrives normalized: `help` and `usage` are one plain line, `usage` has neither `Usage:` nor the command, `mode` is ambient when unspecified, and `refresh` is at least 100 milliseconds or unset. A client closes a widget it shows when the widget leaves the list or its `mode` changes.
2. **Open.** The widget's slash command `/<spec.id> <argument>` answers with `UiAction{kind: UI_ACTION_KIND_OPEN_WIDGET, target: <key>, extension, argument}` (Section 2.6). A client that declared `widgets` does not get text, and any other client gets the widget rendered once as text. The client calls `WidgetService.Open{profile, extension, id: <key>, argument}` and keeps the returned state. When `open` is false, the argument is not one the widget takes, and the client shows `OpenWidgetResponse.usage` (`Usage: /<id> <usage>`) instead.
3. **Render.** `WidgetService.Render{state, cols, rows}` gives the size, in character cells, the client shows the widget at (both at least 1, otherwise `invalid_argument`). The client renders again whenever the state or that size changes. A view's span text is one line without escape or control characters, and each picture carries `picture_mime`. A span's role says what the span is, and bold, italic and underline mark emphasis: a client maps each to its own look.
4. **Ticks.** Only when `spec.tick` and `spec.refresh` are set: the client calls `WidgetService.Tick{state}` once per refresh, never more often than every 100 milliseconds, and renders the new state. A view equal to the view shown does not need a redraw. `Tick` on a widget that does not tick answers `failed_precondition`, which ends the ticks while renders keep their pace.
5. **Keys.** Only when `spec.input` is set: the client sends `WidgetService.Press{state, key}`, one key at a time, each with the state the call before it returned, and does not send a tick while a key is on its way. Keys queued behind a key that failed are dropped. `Key{name, text, ctrl, alt, shift, paste}`: the server gives the key's name from its vocabulary (`esc`, `enter`, `tab`, `backspace`, `delete`, `insert`, `space`, `up`, `down`, `left`, `right`, `home`, `end`, `pgup`, `pgdn`, `f1` to `f24`, or one lower-case character). It accepts aliases, keypad names, `ctrl+`, `alt+` and `shift+` prefixes and raw control characters, turns an upper-case letter into the lower-case letter with `shift`, gives a printable key without text its text, and refuses anything else with `invalid_argument`. A paste is one key with `paste` set and the whole text, without a name. `Press` on a widget without input answers `failed_precondition`.
6. **Close.** The client closes the widget when any call returns `open` false, when the user closes it (a widget without input never sees the key that closes it), or when it leaves the list. A failure is shown once, until a later call succeeds, and the view is shown again after the failure once a call succeeds. `not_found` means the widget is no longer registered, and ends it. `unavailable` means its extension cannot run, and the message says why.

The Go package drives a widget in `Client.OpenWidget` (`extensions.go`), for a window that declared `FeatureWidgets`.

### 4.8 Languages

The server writes its own words (errors, notices, slash command answers, settings copy, doctor and status text) in the language each call asks for in `Icebath-Language` (Section 1.5). A client can also carry its own catalogs to the server, which then merges them with the server's catalogs for that client. `LanguageService` (`proto/icebath/languages/v1/languages.proto`) does both.

1. **Hello.** The window says Hello with a client name in `DeclareRequest.client` (Section 1.6). `Carry` needs it.
2. **Pick.** The client calls `LanguageService.Pick{profile, own, computer}`. `own` is the window's own choice, and `computer` the user's languages, most preferred first: the client reads `LC_ALL`, `LC_MESSAGES`, each entry in `LANGUAGE` and `LANG`, then its system's list, as tags or locale strings such as `pt_BR.UTF-8`. The answer gives `id`, `by` and `language`: `own` when the profile has the window's choice (`by` is `own`), otherwise the profile's `language.use` (`profile`), otherwise the first of `computer` the profile has (`computer`), otherwise `en` (`english`). `language` carries the names, the direction and the coverage. The client sends `id` as `Icebath-Language` on every later call, and keeps a language across servers only when `by` is `own`.
3. **Carry.** A client with translation catalogs for its own words calls `LanguageService.Carry{languages, texts}` once per window after Hello, and on every server it reaches. `languages` holds `CarriedLanguage{language, entries, endonym, rtl}` and `texts` the English keys that no language translates yet. A key is the English text, byte for byte. A plural key is `<singular> ⟨plural⟩ <plural>`, with forms by CLDR name (`zero`, `one`, `two`, `few`, `many`, `other`: exactly the integer forms the language uses). A text told apart by context is `<text> ⟨<context>⟩`. `endonym` and `rtl` describe a language unknown to icebath.
4. The server leaves out an English catalog, a language that is not a BCP 47 tag, an entry whose placeholders (`%s`, `%[2]d` and the like) differ from the key's placeholders, a plural entry with forms other than the language uses, and a form name outside the six, each as one translated sentence in `CarryResponse.problems`. `languages` and `texts` count the languages and texts the server keeps. A call takes at most 256 languages and 16 MiB of keys and translations (`invalid_argument` above that). A window without a declared client name is refused with `failed_precondition`. Carrying the same catalogs again changes nothing, and a call without languages and texts drops the client's catalogs.
5. **Catalog.** The client calls `LanguageService.Catalog{language: <id>}` and builds its own words from the entries: the extension packs first, then the profile's catalogs, then the bundled catalogs, the catalogs bundled by the program that runs the server, and the client's carried catalogs. A bundled word wins over a carried word, and an extension pack never overrides a word that a carried catalog translates. A plural form is picked by the language's CLDR plural rules. Keys missing from the catalog show in English.
6. **Changes.** `AgentService.Changes` with the topic `languages` (its ID is the client name whose catalogs changed) says to fetch `Catalog` again. `ConfigService.Watch` on `language.use` says to call `Pick` again. A client knows it reached a server by the opening message (sequence 0) of `AgentService.Changes`, and carries its catalogs there.
7. **Lifetime.** The server keeps a client's catalogs in memory only, until every window that carried catalogs is gone (Section 1.11).
8. **Scope.** A call from a window that declared a client name covers the bundled catalogs, the catalogs bundled by the program that runs the server, and the catalogs that client carried, never another client's catalogs. A call from a window without a client name, and everything the server does for itself, covers every client's carried catalogs.
9. **Translators.** `LanguageService.List` from one of the client's windows counts that client's texts in each language's `said` and `texts`. `LanguageService.Export` from such a window also writes the client's untranslated texts to the profile's `locales/<id>/untranslated.yaml` for a translator, and a profile catalog with the client's translations then serves them to the client through `Catalog`.

`LanguageService.Resolve` resolves a language name or tag. A client's catalogs may be laid out like an embedded server's catalogs (`ServerOptions.Locales`): `locales/<id>/*.yaml` or `*.yml`, or `locales/<id>.yaml`, with `locales/domains.yaml` holding no words. The Go package does this in `Client.PickLanguage`, `Carry`, `Words` and `FollowLanguage` (`language.go`).

### 4.9 The HTTP API and other HTTP routes

The server's listener serves plain HTTP routes beside the Connect routes, on the same address and under the same transport rules (Section 1.1): the HTTP API with the routes features add to it, the MCP endpoint, the public status, the metrics, the agent desktop viewer, the editor endpoint, and the probes `/healthz` and `/livez`. The HTTP API is compatible with the OpenAI chat completions and Responses APIs, and adds icebath's own routes for runs, sessions and features. It runs the profile's agent and tools on the server's computer. An embedded server that listens on no address has no plain routes.

#### Reaching a plain route

The listener takes a request for a plain route through these steps, which sit between steps 2 and 4 of Section 1.1:

1. `/healthz` and `/livez` answer first (Section 1.1, step 1).
2. A request with HTTP Basic authentication and the server password counts as a password request. Any other request redeems the ticket in its `Icebath-Ticket` header, or carries the grant its connection redeemed earlier (Section 1.2). A ticket the server refuses answers HTTP 401 with the reason as plain text. A ticket minted with `restart_wait` set to `refuse` that arrives while the server stops is spent and answers HTTP 503 with "The server is stopping. Connect again once it restarts.", and while the server stops every request that such a ticket's connection authenticates answers the same HTTP 503, before any plain route.
3. A request whose path a plain route claims goes to that route, with or without credentials, and never reaches a Connect route. The HTTP API claims every path under `/v1/`, `/api/`, `/p/` and `/health/`, and `/health` itself, with any method, and `/metrics` and `/acp` claim their paths with any method too.
4. The route refuses a process the agent started, with HTTP 403 and the body `{"error":{"message":"Processes started by the agent cannot use this server's HTTP routes, even with a valid key, password or ticket. The server also refuses a request from this computer when it cannot tell which program sent it. Send the request from a terminal you opened outside icebath.","type":"invalid_request_error","param":null,"code":"agent_process"}}`. The server judges a ticketed request by the agent mark in its ticket, and any other request from this computer (a loopback address, or an address on one of its network interfaces) by the process that owns its client socket. It treats a socket whose owner it cannot find as an agent process's socket. It never refuses a request from another computer this way.
5. The route then applies its own authentication (below).

#### Profiles and paths

The server mounts every HTTP API route twice: at its path, where it acts for the server's active profile, and under `/p/<profile>`, where it acts for that profile. `GET /v1/models` lists the active profile's agent and models, and `GET /p/work/v1/models` lists those that `work` offers. This section gives each route by its path without the prefix.

Before a route runs, the server checks the profile:

| Status | `code` | Message | When |
| --- | --- | --- | --- |
| 404 | `profile_not_found` | "Profile NAME not found." on a keyed route, "Profile NAME does not exist." on an open route | The path gives a profile that does not exist. |
| 409 | `profile_runs_elsewhere` | The reason the server gives for the profile | The path asks a keyed route for a profile that a plugin runs on another machine. |
| 404 | `api_disabled` | "Profile NAME has the HTTP API disabled. Enable it in /settings api." | The profile's setting `api.enabled` is off. It is on by default. |

#### Authentication

A route is keyed or open. A keyed route takes one of these credentials, and every route below is keyed unless it says it is open:

| Credential | Accepted when | Owner |
| --- | --- | --- |
| `Authorization: Bearer <key>` | `<key>`, trimmed of spaces, equals the profile's API key. | The profile and the key. |
| A connection that redeemed a ticket of purpose `native-http` (Section 1.2) | The grant carries `http:owner` and reaches the profile. A profile-scoped ticket reaches only the profile it binds, so its client sends the `/p/<profile>` paths unless that profile is the active one. | The profile and the account that asked for the ticket. |

Runs and idempotency keys belong to their owner (below). A request with the API key acts only for its profile, like a ticket for one profile: the Section 1.4 checks that ask `server.Scoped` and `server.Reaches` hold it to that profile. The server password does not authenticate a keyed route, and neither does a ticket with another purpose: such a request falls through to the key check.

The API key is the profile's variable `API_SERVER_KEY`, and a value in the profile's keys file wins over one in the server's environment. When a profile has no key, the server makes one of 64 lowercase hexadecimal characters and saves it in the profile's keys file: for the server's active profile when the listener starts, and for another profile the first time a request reaches one of its keyed routes. A profile that a plugin runs elsewhere never gets a key from this server. `McpService.Endpoint` gives the key to a client (below), and no command the agent runs gets it in its environment.

| Status | `code` | Message | When |
| --- | --- | --- | --- |
| 401 | `api_key_unset` | "Profile NAME is missing an API key. Set API_SERVER_KEY to at least 16 characters in its .env file." | The profile's key is shorter than 16 characters, or the server could not save the key it made. |
| 401 | `invalid_api_key` | "Invalid API key. Check API_SERVER_KEY in the profile .env file." | The request sends no `Bearer` key, or another key. |

Both answers carry `WWW-Authenticate: Bearer realm="icebath"`. A keyed route translates the words it writes, such as tool titles, into the language in `Accept-Language`, or into the profile's language without that header (Section 4.8).

#### Errors

An HTTP API error is JSON: `{"error":{"message","type","param","code"}}`. `type` is `invalid_request_error`, `not_found_error`, `rate_limit_error` or `server_error`. `param` is the request field at fault, or null. `code` is one of the codes this section gives, or null when the error has no code. The message is a sentence with secrets masked. A refusal by the session store adds `field` and `detail`, and takes its status from its code:

| Status | `code` |
| --- | --- |
| 400 | `invalid_params` |
| 403 | `permission_denied` |
| 404 | `not_found` (type `not_found_error`) |
| 410 | `session_deleted` |
| 429 | `queue_full` (type `rate_limit_error`) |
| 503 | `storage_unavailable` and `chain_moved` (type `server_error`, with `Retry-After: 1`) |
| 409 | every other store code, such as `admission_conflict`, `session_busy`, `revision_conflict` or `stale_generation` |

A store that cannot be read answers HTTP 503 `storage_unavailable` with `Retry-After: 1`, and a missing record HTTP 404 `not_found`. An error with a Connect code, from a store, the runner or the agent, answers with the status the code means and the code's name as `code`:

| Status | Connect code |
| --- | --- |
| 400 | `invalid_argument`, `out_of_range` |
| 403 | `permission_denied` |
| 404 | `not_found` (type `not_found_error`) |
| 409 | `already_exists`, `failed_precondition`, `aborted` |
| 429 | `resource_exhausted` (type `rate_limit_error`, with `Retry-After: 1`) |
| 501 | `unimplemented` (type `server_error`) |
| 503 | `unavailable` (type `server_error`, with `Retry-After: 1`) |
| 504 | `deadline_exceeded` (type `server_error`) |

Any other failure answers HTTP 500 `internal_error`, with the error's message.

A route that starts agent work refuses it first, before it makes or reads a session:

| Status | `code` | Message | When |
| --- | --- | --- | --- |
| 503 | `gateway_draining` | "The server is shutting down and does not take new requests. Retry shortly." | The server is stopping. The answer carries `Retry-After: 1`. |
| 503 | `profile_paused` | The reason | Emergency Stop holds the profile. |
| 429 | `rate_limit_exceeded` | "Profile is already handling N concurrent requests. Try again shortly." | The profile already runs `api.max_concurrent_runs` turns through the HTTP API (10 by default). The answer carries `Retry-After: 1`. |

#### Browsers, OPTIONS and unknown paths

Every HTTP API answer carries `Content-Security-Policy: default-src 'none';frame-ancestors 'none'`, `Permissions-Policy: camera=(), microphone=(), geolocation=()`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `X-XSS-Protection: 0` and `Referrer-Policy: no-referrer`.

The setting `api.cors_origins` lists the web origins a browser may call the API from, and `*` allows any origin. It is empty by default, and an answer then has no CORS header. When the request's `Origin` is in the list, or the list contains `*`, the answer carries `Access-Control-Allow-Origin` (the origin with `Vary: Origin`, or `*`), `Access-Control-Allow-Methods: GET, POST, PUT, PATCH, DELETE, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type, Idempotency-Key, Last-Event-ID, X-Icebath-Session-Id, X-Icebath-Session-Key`, `Access-Control-Expose-Headers: X-Icebath-Session-Id, X-Icebath-Session-Key, X-Icebath-Completed, X-Icebath-Partial, X-Icebath-Error, Idempotency-Replayed, Retry-After` and `Access-Control-Max-Age: 600`. An `OPTIONS` request to any path the HTTP API claims answers HTTP 204 with these headers and without authentication. A path under `/p/<profile>`, preflight or unknown, takes them from that profile's `api.cors_origins`, like its routes, and any other path takes the active profile's origins.

A path the HTTP API claims that no route serves answers without authentication: HTTP 405 `method_not_allowed` with `Allow` when a route serves the path with another method ("PATH requires METHODS, not METHOD."), and otherwise HTTP 404 `route_not_found` ("No route matches PATH. Check /v1/capabilities for available endpoints.").

#### Limits

- A request body is at most 10,000,000 bytes, and a larger one answers HTTP 413 `request_too_large`. A body that is not JSON answers HTTP 400 ("Request body must be a valid JSON object matching this route's schema."), and a field with the wrong JSON type answers HTTP 400 ("A request field has the wrong JSON type for this route. Send each field with its documented type.").
- `X-Icebath-Session-Id` and `X-Icebath-Session-Key` are at most 256 characters, without a carriage return, a line feed or NUL, and `X-Icebath-Session-Id` without `/` or `\` and other than `.` and `..`. Another value answers HTTP 400 ("HEADER contains invalid characters." or "HEADER exceeds the 256 character limit.").
- A route whose body is optional takes an empty or blank body as no body, also when the request does not give its length.
- An idle stream sends the comment `: keepalive` every 10 seconds.

#### Idempotency keys

A non-streamed `POST /v1/chat/completions`, a `POST /v1/responses` and a `POST /v1/runs` take `Idempotency-Key`: 1 to 255 printable ASCII characters without spaces, otherwise HTTP 400 `invalid_idempotency_key` ("Invalid Idempotency-Key. Send 1 to 255 printable ASCII characters without spaces."). A key belongs to its route and to its owner. The server keeps each 2xx answer given under a key for 24 hours, at most 1000 answers per profile with the oldest dropped first, in the profile's folder, so a retry in another process or after a restart finds it.

1. A retry with the same body (as compact JSON) and the same `X-Icebath-Session-Key` gets the kept answer, with its status, its headers and `Idempotency-Replayed: true`, and nothing runs again. For `/v1/responses` the server compares the bodies without `stream`, and a streamed retry gets a kept buffered response as one sequence of events.
2. A request with a key that a request in this process is still answering waits for that request to finish.
3. An answer outside 2xx is not kept, and the key stays free for a retry.
4. For `/v1/responses` and `/v1/runs`, a key used for a different body answers HTTP 409: "The Idempotency-Key was already used for a different request. Use a new key for this request.", with the code `admission_conflict` for responses and `idempotency_key_conflict` for runs. These two routes record the key before any work starts, and a key whose request started without keeping an answer (it runs in another process, or its process stopped) answers HTTP 409 `unknown_execution`: "An earlier request with this Idempotency-Key started and did not store a reply, so it may have run. It is not run again. Read the session to see what happened, or send the request with a new key."
5. For `/v1/chat/completions`, a key used for a different body runs that body and keeps its answer in place of the first. A streamed chat completion ignores the key.

`/v1/capabilities` gives the retention as `runs_idempotency` and `responses_idempotency` (`retention_seconds` 86400).

#### Messages and their content

`POST /v1/chat/completions` takes `messages`, and `POST /v1/responses` and `POST /v1/runs` turn `instructions` and `input` into the same list. Each message has `role` and `content`:

- `system` and `developer` messages join, with a blank line between them, into instructions the turn adds to the agent's instructions. They change nothing in the session.
- The last `user` message is the prompt. Its content must carry text or an attachment, otherwise HTTP 400: "Messages must include a user message with content, ending with the prompt to answer." A prompt with attachments and no text gets the text "Inspect the attached content."
- The `user` and `assistant` messages before the prompt are the earlier messages, and the server reads only their text. It keeps the last of consecutive `assistant` messages, and drops an `assistant` message after the prompt and every message with another role.
- The first `user` message gives a new session its title.

A message's content is a string, or an array of parts. A part is a string, or an object with `type`:

| `type` | What it carries |
| --- | --- |
| `text`, `input_text`, `output_text` | `text`. |
| `image_url`, `input_image` | `image_url`: a string or `{"url"}`, either a `data:image/...;base64,...` URL or an `http` or `https` URL that the server downloads. |
| `file`, `input_file` | `file_data` (base64, or a data URL) or `file_url` (`http` or `https`), and `filename`, either in the part itself or in its `file` object. |

1. The prompt's text parts join with line breaks. An earlier message keeps its text parts and drops every other part.
2. A part of another type in the prompt answers HTTP 400 `unsupported_content_type`. A `file_id` answers HTTP 400 `invalid_content_part` ("file_id is not supported. Send the file inline via file_data (data URL or base64) or via file_url."), and a file part with neither `file_data` nor `file_url` answers the same code.
3. An image is PNG, JPEG, GIF or WebP, or BMP, TIFF, HEIC, AVIF or ICO, which the server turns into PNG. Another format answers HTTP 400 `unsupported_content_type`, and an image too large in pixels answers HTTP 400 `image_too_large`. A file whose type is an image other than SVG counts as an image.
4. The prompt carries at most 10 images (HTTP 400 `too_many_images`), and their bytes together stay within the setting `gateway.max_inbound_media_bytes`, 128 MiB by default (HTTP 400 `images_too_large`).
5. Any other file is saved in the profile's media cache, and its place in the prompt gets the line `[Attached file NAME saved at PATH]` followed by the file's text, cut at 65,536 characters with the note `[Truncated. Read the saved file for the remainder.]`. A file whose text cannot be extracted gets a note that tells the agent to read the saved file.
6. The server downloads a URL only when its web safety rules allow the address, within 1 minute and at most 50 MiB. A blocked address answers HTTP 400 `invalid_file_url` ("URL points to a blocked private network address."), a failed download HTTP 400 `file_fetch_failed`, a larger file HTTP 400 `file_too_large`, and an image URL whose answer is not an image HTTP 400 `invalid_image_url`. Empty or undecodable file data answers HTTP 400 `invalid_file_data`, and content that is neither a string nor an array answers HTTP 400 `invalid_content`.
7. The server checks every part of a message before it saves any file, so a refused message leaves nothing behind.

A request may also carry `author`, an object with `id`, `name`, `is_bot`, `hops` and `origin` that names the sender the turn is labelled with for memory. Any other value answers HTTP 400 `invalid_author` with `param` `author`.

#### Choosing the model

A request picks its turn's model with `model`, `provider` and the reasoning fields:

1. `model` empty, or the agent's name, keeps the session's model. The agent's name is the setting `api.model_name`, otherwise the profile name, and `icebath-agent` for the profile `default`.
2. A name in the setting `api.model_routes` is an alias: the turn takes its provider, model, reasoning effort and speed, and a `provider` in the request replaces the alias's provider.
3. `moa/<preset>`, or `provider` `moa` with the preset as `model`, picks an enabled mixture-of-agents preset. A preset that is not enabled keeps the session's model.
4. A `provider` in the request is always honoured, with `model` as the model. Without `provider`, another `model` is honoured on `POST /v1/runs` always, and on the chat completions and Responses routes only when the setting `api.direct_model_requests` is on (it is off by default): `<provider>/<model>` whose prefix is one of the profile's provider instances picks that provider and model, and any other name is the model, with the provider left unset. Otherwise the session's model stays.
5. `reasoning_effort`, or `reasoning.effort`, sets the reasoning effort: `none`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max`, and another value answers HTTP 400 `invalid_reasoning_effort` with `param` `reasoning_effort`. `reasoning.enabled` false sets `none`.
6. `service_tier` sets the speed: `priority`, `fast` or `on` give `fast`, `ultrafast` or `ultra` give `ultrafast`, and `default`, `normal`, `standard` or `off` give `normal`. Another value is ignored. Without `service_tier`, a boolean `fast` gives `fast` or `normal`.
7. The same reasoning and speed fields inside `model_options` win over the top-level ones, and an effort or speed in the request wins over the alias's effort or speed.

The `model` in an answer is the request's `model`, or the agent's name when the request leaves `model` empty.

#### Discovery routes

| Route | Name | Answer |
| --- | --- | --- |
| `GET /health`, `GET /v1/health` | `health`, `health_v1` | Open. `{"status":"ok","platform":"icebath-agent","version"}`. |
| `GET /v1/models` | `models` | `{"object":"list","data"}`. The agent comes first: `id` (its name), `object` `model`, `created` (now, in Unix seconds), `owned_by` `icebath`, `permission` (empty), `root` (its name) and `parent` null. Each alias in `api.model_routes` follows in name order, with `root` the alias's model, or its name for an alias without a model, and `parent` the agent's name. With `api.direct_model_requests` on, every ready provider's models follow as `<provider>/<model>`, with `owned_by` the provider. |
| `GET /v1/capabilities` | `capabilities` | What the server offers (below). |
| `GET /v1/skills` | `skills` | `{"object":"list","data"}`, an entry per skill with `name` (the name that loads it), `description` (one line), `category` (null for a skill without a category, `plugin` for a plugin's skill) and `enabled` (whether the API's sessions may use it). |
| `GET /v1/toolsets` | `toolsets` | `{"object":"list","data"}`. A toolset entry has `name`, `label`, `description`, `enabled` (one of its tools is on for the API's sessions), `configured` (every tool that is on has what it needs), `tools` (the names) and `details`, an entry per tool with `name`, `title`, `description`, `enabled`, `available` and `lacks` (what it needs, empty when nothing). A composite toolset follows with `composite` true, `members`, `own` and `problems`. |
| `GET /api/model/options` | `model_options` | The providers and models a caller picks from (below). |
| `GET /health/detailed` | `health_detailed` | The profile's readiness (below). |

`GET /v1/capabilities` answers `object` `icebath.api_server.capabilities`, `platform` `icebath-agent`, `version`, `model` (the agent's name), `profile`, `auth` (`{"type":"bearer","required":true}`), `runtime` (`mode` `server_agent`, `tool_execution` `server`, `split_runtime` false and a `description`), `features` and `endpoints`. `endpoints` maps the name of every route to `{"method","path"}`, the path without the prefix, and adds each endpoint that a feature serves beside the API, such as the MCP endpoint (below), as that feature describes it. `features` has these keys:

- true when the route that serves it is mounted: `chat_completions`, `chat_completions_streaming`, `responses_api`, `responses_streaming`, `conversation_history`, `run_submission`, `run_status`, `run_events_sse`, `run_stop`, `run_steer`, `run_approval_response`, `run_clarify_response`, `run_unknown_resolution`, `sessions`, `session_resources`, `session_chat`, `session_chat_streaming`, `session_fork`, `session_model_lock`, `model_options`, `skills_api`, `toolsets_api`, `jobs`, `jobs_admin` and `platform_events`;
- from the profile's settings: `tool_progress_events` (`api.tool_progress_events`), `direct_model_requests` (`api.direct_model_requests`) and `cors` (true when `api.cors_origins` lists an origin);
- `bot_chat_delivery`: true when the bots plugin is loaded (below);
- always true: `approval_events`, `reasoning_streaming`, `profile_prefix`, `turn_author` and `runs_owner_scope`;
- always false: `admin_config_rw`, `memory_write_api`, `audio_api` and `realtime_voice`;
- `session_continuity_header` (`X-Icebath-Session-Id`) and `session_key_header` (`X-Icebath-Session-Key`);
- `runs_idempotency` and `responses_idempotency`: `{"supported":true,"durable":true,"retention_seconds":86400}`.

`GET /api/model/options` takes the query parameters `refresh` (fetch every catalog live, false by default) and `include_unconfigured` (list providers that are not set up, true by default). It answers `object` `icebath.model_options`, `provider` and `model` (the profile's main provider and model as written, `${VAR}` references kept), `agent` (the agent's name), `routes` (each alias with `name`, `provider`, `model`, `reasoning_effort` and `service_tier`), `direct_model_requests` and `providers`. A provider entry has `slug`, `name`, `kind`, `description`, `is_current`, `is_user_defined`, `authenticated`, `state`, `api_url`, `api_mode`, `default_model`, `local`, `aggregator`, `key_env`, `aliases`, `models`, `total_models`, `featured_models`, `source` (`provider`, `models.dev` for a listing from that catalog, or `unconfigured`) and `warning` (a sentence, or null). A ready provider adds `capabilities` (per model: `context`, `max_output`, `abilities`, `efforts`, `mandatory_reasoning` and `reasoning`), `pricing` (per model: `input`, `output`, `cache` and `free`), `notes` (per model), `limit` (`{"scope":"account","resets_at"}`, or `{"scope":"models","models"}` with a time per limited model) and `usage`. `usage` is `{"windows"}`, each window with `label`, `used_percent`, `resets_at` and `scope` (`account` or `model`), or for a provider with several accounts `{"accounts"}`, each with `id`, `label`, `windows`, `state` (`ready`, `limited`, `unknown` or `unavailable`) and `resets_at`. Account usage older than 15 minutes is not shown, and the server refreshes it in the background. When a mixture-of-agents preset is enabled, the provider `moa` comes first, with the presets as its models and `source` `virtual`. A provider listing that fails answers HTTP 500 `model_options_failed`. Times are RFC 3339.

`GET /health/detailed` answers `status` (`ok`, or `degraded` with a problem), `readiness` (`status` and `problems`, sentences), `platform`, `version`, `profile`, `pid`, `updated_at`, `gateway_state` (`running` when this server runs the profile's chat apps and schedules, `elsewhere` otherwise), `gateway_drainable`, `gateway_busy`, `active_agents` (the profile's live runs), `active_by_source`, `services` (each with `name`, `title`, `wanted`, `up`, `ready`, `state`, `starts`, `deaths` and `problem` when it is unwell), `platforms` and `api_server`. `platforms` maps each wanted chat app to `title`, `state` (`elsewhere` when another server runs it, `disconnected` when it has no state), `updated_at`, `error_message`, `note`, `retry_at` and `identity` (`id`, `name`), each present when known, and adds `api_server` with `title` `API`, `state` `connected` and `metrics`. `api_server` has `active_runs`, `stored_runs`, `last_request_at`, `last_heartbeat`, `metrics_today` (`day`, `requests`, `messages`, `tokens` and `latency_p95_ms`, null before the day's first turn), `state` `connected`, `enabled`, `max_runs`, `tracked_runs`, `model`, `started_at` and `uptime_seconds`. The top level repeats `metrics_today` and `last_heartbeat`.

#### Chat completions

`POST /v1/chat/completions` (name `chat_completions`) runs one agent turn. It takes `messages` (required, otherwise HTTP 400 "Request is missing messages. Send them as a list under messages."), `model`, `provider`, `stream`, `author` and the reasoning fields above. `stream` is a boolean, a number, or one of the strings `1`, `true`, `yes`, `on`, `0`, `false`, `no` and `off`.

The session: a request with `X-Icebath-Session-Id` continues the profile's session with that ID or alias. Another value is a conversation name, and the request continues that conversation's latest session, or starts its first. Without the header, the server derives a conversation key from `X-Icebath-Session-Key`, the system text and the first user message, and binds a numbered series of sessions to the key. When a session's visible user and assistant turns equal the request's earlier messages, the request continues it. Otherwise the server makes a new session, seeds it with those messages and binds it as the next in the series. A client that sends the whole conversation each time stays in one session, and a client that changes an earlier message starts another. A new session has the source `api_server` and works in the profile's folder for new sessions, and its peer's user ID is the `X-Icebath-Session-Key`.

A buffered request (no `stream`) runs unattended: a reply that stops to ask for an approval or an answer ends instead of waiting. The answer is HTTP 200:

```json
{"id":"chatcmpl-...","object":"chat.completion","created":1766400000,"model":"icebath-agent",
 "choices":[{"index":0,"message":{"role":"assistant","content":"...","reasoning_content":"..."},"finish_reason":"stop"}],
 "usage":{"prompt_tokens":1200,"completion_tokens":80,"total_tokens":1280}}
```

- `finish_reason` is `stop` for a reply that completed, `cancelled` for a reply that was stopped, and `error` for any other reply. A buffered reply that stops because it meets an approval or a question ends with `error`. A Bot Session delivery that was cancelled ends with `cancelled` too (below). `reasoning_content` is present when the reply reasoned.
- `usage` counts the turn's tokens over every session it entered, compactions included: the prompt with its cache reads and writes, and the output with its reasoning.
- A reply that did not complete adds `icebath`: `completed`, `partial` (some text came), `failed`, `stopped`, `waiting` (it stopped for input it could not get), `error` and `finish_reason`. The answer then carries `X-Icebath-Completed: false`, `X-Icebath-Partial` (`true` or `false`) and, for a failure, `X-Icebath-Error`: the error on one line, cut at 200 characters.
- A reply that did not complete and has no text answers HTTP 502 `agent_incomplete`, with the failure (or "The agent finished without a response. Try again.") as the message and `icebath` inside `error`.
- A run that the stopping server never started answers HTTP 503 `gateway_draining`.
- An image the reply writes as a `MEDIA:` tag, when it is a readable file on the server's computer of at most 20 MiB, comes as a Markdown image with a data URL.
- The answer carries `X-Icebath-Session-Id` (the session the reply ended in, or the value the request sent) and `X-Icebath-Session-Key` when the request sent one.

A streamed request answers HTTP 200 with a server-sent event stream once its turn starts. The stream carries `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `X-Accel-Buffering: no` and the session headers, and a refusal before the turn starts answers with its own status. The events:

1. A `data:` line with a `chat.completion.chunk` (`id`, `object`, `created`, `model`, `choices`) whose `delta` is `{"role":"assistant"}`.
2. Chunks whose `delta` has `content` (reply text) or `reasoning_content`.
3. `event: approval.request` with `{"run_id","approvals"}`, each approval with `id`, `command`, `reason`, `title`, `choices` (each `value` and `label`) and `deadline` (Unix seconds, when the approval has a deadline). The client answers it with `POST /v1/runs/{run_id}/approval` (below).
4. `event: icebath.status` with `{"status":"restarted"}` when the reply starts over, which discards the text streamed so far, or `{"status":"notice","message"}`.
5. With `api.tool_progress_events` on (the default), `event: icebath.tool.progress`: for a call that starts, `tool`, `title`, `label`, `emoji`, `icon`, `badge`, `view_kind`, `view_hint`, `origin`, `group`, `toolCallId`, `status` `running` and `arguments`, where `icon`, `view_kind` and `origin` are the enum names of Section 4.3 without their prefixes. A call that reports progress sends `tool`, `toolCallId`, `status` `running` and `label`. A result sends `tool`, `toolCallId` and `status` `completed` or `failed`.
6. The reply text in one chunk when no text was streamed.
7. A last chunk with an empty `delta`, `finish_reason`, `usage`, and for a reply that did not complete `icebath` and, for a failure, `error` (`{"message","type":"agent_error"}`).
8. `data: [DONE]`.

A client that disconnects stops the turn.

#### Responses

`POST /v1/responses` (name `responses`) speaks the OpenAI Responses API and runs one agent turn. It takes:

| Field | Meaning |
| --- | --- |
| `input` | Required (HTTP 400 "Request is missing input."). A string, the prompt, or an array of items, of which the server takes each item with a `role` whose `type` is empty or `message`. |
| `instructions` | System text for the turn. |
| `conversation` | A conversation name, as a string or `{"id"}`. |
| `previous_response_id` | A stored response whose session the turn continues. With `conversation` it answers HTTP 400 ("Cannot specify both conversation and previous_response_id. Provide only one."). |
| `conversation_history` | An array of `{role, content}` messages that seeds a new session, in place of the earlier messages in `input`. A wrong shape answers HTTP 400. |
| `truncation` | `auto` keeps the newest 100 earlier messages, and every compaction summary among them. |
| `store` | Keep the response for later reads and `previous_response_id`, true by default. |
| `stream` | Stream the answer, as for chat completions. |
| `model`, `provider` and the reasoning fields | As above. |

The session is chosen by the first of these that applies:

1. `conversation_history`: a new session seeded with it, which becomes the latest session of `conversation` when the request gives `conversation`.
2. `previous_response_id`: that stored response's session, or HTTP 404 `response_not_found` ("Previous response ID was not found.").
3. `conversation`: that conversation's latest session, or its first.
4. An `Idempotency-Key` without `X-Icebath-Session-Key`: one session per key, so a retry after a failed attempt continues where that attempt stopped.
5. Otherwise the conversation key derived from `X-Icebath-Session-Key`, the system text and the first user message, with the whole-history rule of chat completions.

The answer carries `X-Icebath-Session-Id` and, when sent, `X-Icebath-Session-Key`. A buffered request runs unattended and answers HTTP 200 with the response:

- `id` (`resp_` and 28 hexadecimal characters), `object` `response`, `status`, `created_at`, `model`, `output`, `usage` (`input_tokens`, `output_tokens`, `total_tokens`) and, when `status` is `failed`, `error` (`{"code":"agent_error","message"}`).
- `status` is `completed`, `failed` (a reply without text whose chat completion `finish_reason` would be `error`), or `incomplete` (any other reply that did not complete, a stopped reply included).
- `output` lists items in order: `reasoning` (`id`, `status`, `summary` with one `summary_text`), `message` (`id`, `status`, `role` `assistant`, `content` with one `output_text` that has `text` and `annotations`), `function_call` (`id`, `status`, `name`, `call_id`, `arguments`) and `function_call_output` (`id`, `call_id`, `status`, `output` with one `input_text`). The text of a tool's output is cut at `api.history_tool_output_max_chars` characters (20000 by default) with the line `[N characters omitted]`. The last item is the reply's message, whose text is the failure, or "The agent finished without a response. Try again.", when the reply has no text.

A streamed request sends events named by their `type`, each with a JSON object that carries `type` and `sequence_number` (from 0): `response.created` (the response with `status` `in_progress` and no output), `response.output_item.added` and `response.output_item.done` (`output_index`, `item`), `response.reasoning_summary_part.added`, `response.reasoning_summary_text.delta`, `response.reasoning_summary_text.done` and `response.reasoning_summary_part.done` (`item_id`, `output_index`, `summary_index`, and `part`, `delta` or `text`), `response.output_text.delta` and `response.output_text.done` (`item_id`, `output_index`, `content_index`, `delta` or `text`, `logprobs`), and last `response.completed`, `response.incomplete` or `response.failed` with the whole response. A client that leaves the stream stops the turn, and the server still keeps what ran.

The server keeps a response in the profile's folder until the profile keeps `api.max_stored_responses` newer responses (100 by default). Any caller with the profile's key or a ticket for the profile reads it:

- `GET /v1/responses/{response_id}` (name `response`) answers the stored response, or HTTP 404 `response_not_found` ("Response ID was not found.").
- `DELETE /v1/responses/{response_id}` (name `response_delete`) removes it and answers `{"id","object":"response","deleted":true}`, or HTTP 404 `response_not_found`.

#### Runs

A run is a turn that keeps running after the server answers its request. A client starts it, then reads its state and events, and answers its approvals and questions:

| Route | Name | What it does |
| --- | --- | --- |
| `POST /v1/runs` | `runs` | Starts a run. |
| `GET /v1/runs/{run_id}` | `run_status` | Answers the run object. |
| `GET /v1/runs/{run_id}/events` | `run_events` | Streams the run's events. |
| `POST /v1/runs/{run_id}/approval` | `run_approval` | Answers approvals. |
| `POST /v1/runs/{run_id}/clarify` | `run_clarify` | Answers a question. |
| `POST /v1/runs/{run_id}/steer` | `run_steer` | Adds guidance to the running reply. |
| `POST /v1/runs/{run_id}/stop` | `run_stop` | Stops the run. |
| `POST /v1/runs/{run_id}/resolve-unknown` | `run_unknown_resolution` | Answers an ended run with `resolved` true. |

A run belongs to its owner: the profile with the API key, or with the account that asked for the `native-http` ticket. Every other caller gets HTTP 404 `run_not_found` ("Run ID was not found."), so the key does not reach a run that a ticket started, and the reverse. A changed API key loses the runs started with the old key. A run ID is `run_` and 24 hexadecimal characters, or 32 for a run the Bot Session answers (below).

`POST /v1/runs` takes these fields:

| Field | Meaning |
| --- | --- |
| `input` | Required (HTTP 400 "Request is missing input."). As for `POST /v1/responses`. |
| `instructions`, `conversation_history`, `previous_response_id`, `author`, `model`, `provider` and the reasoning fields | As above. |
| `effort` | A reasoning effort, checked as `reasoning_effort` is, with `param` `effort`. With a different `reasoning_effort` it answers HTTP 400 `invalid_reasoning_effort` ("effort and reasoning_effort name different efforts. Send one of them."). |
| `session_id` | The session to send to: an ID, the start of one, or a title. |
| `session_ref` | The same, or `latest` for the newest session in `directory`. |
| `continue_latest` | Send to the newest session whose folder lies in `directory`, leaving out the sessions of scheduled jobs, subagents and task boards. |
| `continue_title` | Send to the session with this title. |
| `create_if_missing` | With `continue_title`, make a session with that title when none has it. |
| `directory` | The folder a new session works in: an absolute path, or on a remote terminal backend a path that starts with `/` or `~`. Empty is the profile's folder for new sessions. Another value answers HTTP 400 `invalid_directory`. |
| `overrides` | Session overrides, applied as `AgentService.Send` applies them: `skills` (names), `max_turns`, `run_budget`, `pass_session_id`, `ignore_rules`, `ignore_user_config`, `safe_mode` and `checkpoints`. |
| `yolo` | Skip approval prompts for the rest of the session (below). |

A request picks its session one way at most. Any two of `session_id`, `previous_response_id`, `session_ref`, `continue_latest`, `continue_title` and `X-Icebath-Session-Key` answer HTTP 400 `invalid_session_choice`. So do `create_if_missing` without `continue_title`, and `conversation_history` with `session_ref`, `continue_latest` or `continue_title`. `directory` with `X-Icebath-Session-Key` answers HTTP 400 `invalid_directory`, and so does a `directory` beside a session that already exists, given by `session_id`, `previous_response_id`, a `session_ref` other than `latest`, or `continue_title` without `create_if_missing`, unless the request sends `conversation_history`. A `continue_title` over 100 characters, or one with no visible text, answers HTTP 400 `invalid_title` with `param` `continue_title`. The session is the first of these that applies:

1. `conversation_history` with `X-Icebath-Session-Key`: a new session seeded with the history, which becomes the latest session in the key's conversation.
2. `conversation_history`: a new session in `directory`, seeded with the history.
3. `session_id`, resolved in the profile, a title also in its stored form, or HTTP 404 `session_not_found`.
4. `previous_response_id`: that stored response's session, or HTTP 404 `response_not_found`.
5. `continue_latest` or `session_ref` `latest`: the newest session in `directory`, or HTTP 404 `session_not_found` ("No session works in FOLDER, so there is none to continue. Start a new session instead."). Another `session_ref` resolves as `session_id` does.
6. `continue_title`: the session with that title, compared in the form the server stores a title in (control characters dropped, spaces collapsed, secrets masked), a new session in `directory` with that title when `create_if_missing` is set, or HTTP 404 `session_not_found` ("No session has the title TITLE. Set create_if_missing to start a session with that title."). When two requests make the same title at once, the second joins the session the first made. With the bots plugin loaded, `create_if_missing` with the title `Bot Session` has the bots plugin make the Bot Session, and a `directory` beside it answers HTTP 400 `bot_chat_parameters_unsupported`.
7. `X-Icebath-Session-Key`: the latest session in the key's conversation, or its first.
8. Otherwise a new session in `directory`, seeded with the earlier messages in `input`.

Into an existing session the run sends the prompt alone. The server checks `yolo` before it reserves or runs anything, and the answer depends on the credential. A request with the API key gets it at once. A `native-http` ticket carries `http:owner` alone, so such a request answers HTTP 403 `yolo_refused` ("This connection's ticket does not allow this request."). No request through the HTTP API waits for `/confirm`.

The answer is HTTP 202 `{"run_id","status","replayed"}`, with `status` usually `queued`, `X-Icebath-Session-Key` when the request sent one, and `Idempotency-Replayed: true` on a replay, whose `status` is the run's status now. The run keeps running when the client disconnects. A run waits for each of its approvals until `/approval` answers it.

The run object (`GET /v1/runs/{run_id}`) is `{"object":"icebath.run","run_id","status","created_at","updated_at","session_id","model","last_event"}`, with times in Unix seconds, `approvals` while approvals wait (each as in `approval.request` above), and `delivery_id` for a run the Bot Session answers. An ended run adds `completed`, `partial` (some output came), `interrupted` (it was cancelled), `output`, `usage`, `helpers` and `helpers_total` (what helper models used, by task), `service_tier`, `error` (the failure, with secrets masked) and `turn_exit_reason` (why a run that did not complete ended), each when it applies. `usage` has `input_tokens` (cache reads and writes included), `output_tokens` (reasoning included), `total_tokens`, `cache_read_tokens`, `cache_write_tokens`, `reasoning_tokens`, `api_calls`, `cost_status`, `cost_source` and `estimated_cost_usd` when known, or only the first three when the agent counted nothing for the run.

| Status | Meaning |
| --- | --- |
| `queued` | Waiting for its turn. |
| `running` | Running. |
| `waiting_for_approval` | An approval waits for an answer. A question does not change the status. |
| `stopping` | A stop was asked for. |
| `completed` | The reply completed. |
| `failed` | The reply failed. |
| `cancelled` | The reply was stopped. |

`GET /v1/runs/{run_id}/events` streams the run's events from the start, or after the sequence number in `Last-Event-ID` (or in the query parameter `last_seq` without the header). The stream opens with the comment `: open`. Each event is `id: <seq>` and one `data:` line with the event object, without an `event:` line: `{"event","run_id","timestamp","seq",...}`, where `timestamp` is in Unix seconds with milliseconds. The server keeps a run's last 5000 events. When the asked sequence is older than the oldest kept event, the stream first sends `{"event":"replay.truncated","run_id","timestamp","oldest_retained_seq","requested_seq"}` without an `id`. Once the run ended and every event is sent, the stream sends `: stream closed` and ends. The run routes also follow the runs that chat completions, responses and session chats start, whose `run_id` comes in `approval.request` and in the session chat stream's `run.started`, while they run, and answer them from the runner's records once they ended. A client that leaves ends its stream without stopping the run.

| Event | Fields |
| --- | --- |
| `run.queued`, `run.started` | `session_id`, `delivery_id` and `rerun` (true for a run that runs again after a restart), each when it applies. |
| `message.delta`, `reasoning.delta` | `delta`. |
| `message.restart` | None: the reply starts over, and the text streamed so far is discarded. |
| `message.interim` | `text` and `already_streamed`: the text of an assistant message that also calls tools. |
| `reasoning.available` | `text`: an assistant message's reasoning. |
| `tool.started` | `tool`, `tool_call_id`, `arguments`, `title`, `label` and `emoji`. |
| `tool.progress` | `tool`, `tool_call_id`, `message`, `progress`, and `total` when known. |
| `tool.completed` | `tool`, `tool_call_id`, `failed` and `result`, with secrets masked and cut at `api.history_tool_output_max_chars` characters. |
| `approval.request` | `approvals`, as above. |
| `clarify.request` | `request_id`, `questions` (each `id`, `text`, `choices`, `multi`, `secret`), and `from` when known. |
| `run.continued` | `session_id`: the run continued in a new session after a compaction. |
| `run.notice` | `message`. |
| `subagent.start` | `subagent_id`, `goal`, `preview` and `depth`, and `task_index`, `task_count`, `delegation_id`, `parent_id` and `child_session_id` when known. |
| `subagent.complete` | `subagent_id`, `goal`, `status`, `tool_count`, `duration_seconds`, `preview`, `files_read`, `files_written`, `depth`, `input_tokens`, `output_tokens`, `reasoning_tokens`, `api_calls` and `output_tail` (the last 8 tool results, each `tool`, `preview`, `is_error`), and `summary`, `failure_reason`, `child_session_id`, `cost_usd`, `model`, `task_index`, `task_count` and `delegation_id` when known. |
| `approval.responded`, `clarify.responded`, `run.steered`, `run.stopping` | What the controls below did. |
| `run.completed`, `run.failed`, `run.cancelled` | The fields an ended run adds to the run object. This is the last event. |

`/approval`, `/clarify` and `/steer` take a run that runs in this server process. An ended run answers HTTP 409 `run_not_active` ("Run ID has already finished. Start a new run."), a run the Bot Session answers HTTP 409 `run_in_bot_chat`, and a run in another server process on this computer HTTP 409 `run_elsewhere`.

- `POST /v1/runs/{run_id}/approval` takes `choice` (`once`, `session`, `always` or `deny`, or one of the words `approve`, `approved`, `allow`, `yes`, `y`, `denied`, `reject`, `rejected`, `no` and `n`, otherwise HTTP 400 `invalid_approval_choice`), `request_id` (an approval's `id`, at most 256 characters, otherwise HTTP 400 `invalid_approval_request`), and `all` or `resolve_all` for every waiting approval. Without these it answers the oldest. With no approval waiting it answers HTTP 409 `approval_not_active`. The answer is `{"object":"icebath.run.approval","run_id","choice","resolved"}`, where `resolved` counts the approvals the agent took, with `unresolved` (how many it refused) and `error` (why it refused the first) when it refused some. When the agent refuses every approval, the route answers with the refusal: HTTP 403 `approval_refused` when the caller may not give that answer, HTTP 409 `approval_not_accepted` for any other refusal, such as an approval answered meanwhile, and a session store refusal or outage with its own status. `session` and `always` lower a protection: the API key passes, and the agent refuses them to a `native-http` ticket with HTTP 403 `approval_refused`.
- `POST /v1/runs/{run_id}/clarify` takes `question_id` (the first waiting question without it) and `answer`, a string or an array with the chosen choices (otherwise HTTP 400 `invalid_clarify_answer`). With no question waiting it answers HTTP 409 `clarify_not_active`, for another question HTTP 404 `question_not_found`, and for an answer the agent does not take, such as one to questions answered meanwhile, HTTP 409 `clarify_not_accepted` with the agent's reason. The answer is `{"object":"icebath.run.clarify","run_id","question_id","accepted":true}`.
- `POST /v1/runs/{run_id}/steer` takes the guidance in `input`, `message` or `text`, in any letter case (otherwise HTTP 400 `invalid_steer_input`). A run that has not started (`queued`) answers HTTP 409 `run_not_started`, a run that is stopping HTTP 409 `run_stopping`, and a refusal by the agent HTTP 409 `steer_not_accepted`. The answer is `{"object":"icebath.run.steer","run_id","accepted":true}`.
- `POST /v1/runs/{run_id}/stop` stops a run in this process, a run in another server process on this computer, or a run the Bot Session answers, and answers `{"run_id","status":"stopping"}`. For an ended run it answers the run object.
- `POST /v1/runs/{run_id}/resolve-unknown` answers the run object with `resolved` true for an ended run, and HTTP 409 `run_not_unknown` for a run that still runs. A run whose server process exited ends as `cancelled` with the error "The server exited before the run finished. Submit a new request to retry."

The server keeps an ended run in memory for an hour, up to 500 runs, and answers it from the runner's records after that, while those records last. It keeps a run's owner for 24 hours, at most 5000 per profile, and answers HTTP 404 after that. For a run of `POST /v1/runs` the owner record also keeps the status the run ended with, which a replay answers once the runner's records dropped the run. When the server stops, a run that started gets `runner.finish_floor` (30 seconds by default) to finish, and then stops as `cancelled`. A run that had not started runs once in the next server process, which follows it under the same ID and sends `run.queued` with `rerun` true. A run counts against `api.max_concurrent_runs` from its start to its end, like every other HTTP API turn.

#### Sessions

These routes read and change the profile's sessions, every session in the profile and not only those the HTTP API made:

| Route | Name | What it does |
| --- | --- | --- |
| `GET /api/sessions` | `sessions` | Lists sessions. |
| `POST /api/sessions` | `session_create` | Makes a session. |
| `GET /api/sessions/{session_id}` | `session` | Answers a session. |
| `PATCH /api/sessions/{session_id}` | `session_update` | Changes a session. |
| `DELETE /api/sessions/{session_id}` | `session_delete` | Deletes a session. |
| `GET /api/sessions/{session_id}/messages` | `session_messages` | Pages its messages. |
| `GET /api/sessions/{session_id}/messages/{message}` | `session_message` | Answers one message in full. |
| `GET /api/sessions/{session_id}/timeline` | `session_timeline` | Pages its timeline. |
| `GET /api/sessions/{session_id}/prompts/{message}/page` | `session_prompt_page` | Answers the page that holds a prompt. |
| `GET /api/sessions/{session_id}/transcript` | `session_transcript` | Pages its transcript. |
| `POST /api/sessions/{session_id}/fork` | `session_fork` | Branches the session. |
| `POST /api/sessions/{session_id}/chat` | `session_chat` | Runs a turn and answers it. |
| `POST /api/sessions/{session_id}/chat/stream` | `session_chat_stream` | Runs a turn and streams it. |
| `POST /api/sessions/{session_id}/model` | `session_model_lock` | Locks the session to a model, or clears the lock. |
| `GET /api/analytics/usage` | `usage_analytics` | Answers the profile's usage. |

`{session_id}` is a session ID, the start of one, or a title, in the profile, and a title is also looked up in the form the server stores it in. A session in another profile, or none, answers HTTP 404 `session_not_found` ("Session ID was not found."). Reads follow a compressed session to its newest part.

The session object is `{"object":"icebath.session","session"}` for one session, where `session` has `id`, `source`, `surface`, `user_id`, `title` (null when empty), `profile`, `directory`, `model` and `provider` (from the lock, when the session has a lock), `started_at`, `ended_at`, `last_active`, `end_reason`, `message_count`, `tool_call_count`, `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens`, `reasoning_tokens`, `estimated_cost_usd`, `actual_cost_usd`, `api_call_count`, `parent_session_id` (or null), `preview`, `pinned`, `archived`, `hidden`, `unread`, `turn_running`, `has_system_prompt`, `has_model_config` (a lock exists), `reasoning_effort` and `service_tier` (from the lock), `is_internal_child` (a subagent's session), `relation`, `status`, and `runtime_revision` and `runtime_generation`, the values of the fences below. Times are Unix seconds with milliseconds, or null.

A message has `id`, `session_id` (the session asked for), `role` (`user`, `assistant`, `tool` or `system`), `content`, `timestamp`, `token_count`, `finish_reason` and `display_kind`, and when set `reasoning`, `display_content`, `display_reasoning`, `display_commentary`, `tool_call_id`, `tool_name`, `tool_result`, `compacted`, `content_truncated` with `content_bytes` and `content_chars`, `compacted_messages`, and `media` (each `mime_type`, and `url` as a data URL). `tool_calls` lists `{id, type:"function", function:{name, arguments}, labels}`, where each label has `origin`, `app`, `action`, `icon`, `badge`, `text`, `name`, `preview`, `view_kind`, `view_hint`, `group`, `carries_tasks` and `latest_only`, the enum values in lower case without their prefix. `tool_result` is the call's `ToolResult` (Section 4.3) as protobuf JSON with the field names of the `.proto` file, such as `mime_type` and `delegation_id`, the enum values as full names such as `TOOL_VIEW_KIND_DIFF`, and zero values left out.

- `GET /api/sessions` takes `limit` (50 by default, from 1 to 200, and 0 counts as 1), `offset` (at most 1,000,000), `source`, `user_id`, `title`, `search`, and the flags `include_children`, `include_hidden` and `include_archived`. It answers `{"object":"list","data","limit","offset","has_more"}`, the sessions by last activity, newest first.
- `POST /api/sessions` takes an optional body with `id` (1 to 256 letters, digits, `.`, `:`, `-` or `_`, starting with a letter or digit, otherwise HTTP 400 `invalid_session_id`), `title` (at most 100 characters, a taken title gets ` #N`), `system_prompt`, `directory` (an absolute path, or on a remote terminal backend a path that starts with `/` or `~`, and the profile's folder for new sessions when empty, otherwise HTTP 400 `invalid_directory`), `model`, `provider`, `model_options` and `user_id`. A field with the wrong type answers HTTP 400 with its code (`invalid_title`, `invalid_system_prompt`, `invalid_directory`, `invalid_model`, `invalid_provider` or `invalid_user_id`), the first in the order `id`, `session_id`, `title`, `system_prompt`, `directory`, `model`, `provider` and `user_id`, and an ID that exists answers HTTP 409 `session_exists`. `X-Icebath-Session-Key` wins over `user_id`. A model lock that fails deletes the new session again. It answers HTTP 201 with the session.
- `PATCH /api/sessions/{session_id}` takes `title`, `pinned`, `archived`, `hidden`, `unread`, `end_reason` and `system_prompt` (null or blank clears it), and the fences `request_id`, `expected_revision` and `expected_generation`. Another field answers HTTP 400 `unsupported_session_fields`, and a flag that is not a boolean HTTP 400 `invalid_session_field`. A stale fence answers HTTP 409 `revision_conflict` or `stale_generation`, and a request sent again with its `request_id` gets the first answer. It answers the session.
- `DELETE /api/sessions/{session_id}` takes the fences as query parameters and the flag `keep_pinned` (a pinned session then answers HTTP 409 `session_pinned`). It deletes the session with its line and descendants, and answers `{"object":"icebath.session.deleted","id","deleted":true,"sessions"}`, or `deleted` false with `already_absent` true for an ID that exists nowhere.
- `GET .../messages` takes `limit` (100 by default, at most 1000), `offset`, `order` (`asc`, `desc`, `oldest` or `latest`), `before` (a cursor), `latest`, `include_compacted`, `include_lineage` (true by default) and `tool_preview_chars`. It answers `{"object":"list","session_id","profile","data","pagination"}`, where `pagination` has `limit`, `offset`, `order`, `latest`, `returned`, `has_more` and `next_cursor`, which pages toward older messages. A bad parameter answers HTTP 400 `invalid_params` with `field` and `detail`.
- `GET .../messages/{message}` takes the message's row ID and answers `{"object":"icebath.session.message","session_id","profile","message"}` with everything a live event left out. An unknown message answers HTTP 404 `not_found`.
- `GET .../timeline` takes `limit` (500 by default) and `after_row_id`, and answers `{"object":"icebath.session.timeline","session_id","profile","entries","pagination"}`, each entry with `row_id`, `session_id`, `role`, `preview`, `timestamp`, `display_kind`, `summary` and `slot`.
- `GET .../prompts/{message}/page` takes `limit` (at most 120) and `tool_preview_chars`, and answers the page around that prompt: `{"object":"list","session_id","profile","data","pagination"}`, with `has_older`, `has_newer` and `next_cursor`.
- `GET .../transcript` takes `order` (`oldest` or `latest`), `limit` (1 to 500, 100 by default), `cursor` and the flag `inline_images`. It answers `{"object":"icebath.session.transcript","session_id","profile","rows","next_cursor","reset","has_more","revision"}`, each row a message with `row_kind` (`message` or `compaction`), at most 2 MiB per page.
- `POST .../fork` takes an optional `title`, `before_message_id` and the fences, copies the messages before the cutoff into a new session, and answers HTTP 201 with it.
- `POST .../model` takes `model`, `provider` and the reasoning fields. Both empty answer HTTP 400 `missing_model`. The agent's name clears the lock. A lock the agent refuses answers HTTP 409 `model_lock_unavailable`. It answers `{"object":"icebath.session.model_lock","session_id","runtime","locked_at"}`, where `runtime` has `provider`, `model`, `reasoning_effort`, `service_tier` and `route_source` (`global`, `request` or `model_route`).
- `GET /api/analytics/usage` takes `days` (1 to 365, 30 by default) and the flag `model_rows_only`, and answers `{"object":"icebath.analytics.usage","profile","period_days","totals","daily","by_model","routes","route_tool_calls","call_routes","by_task"}`.

`POST .../chat` and `POST .../chat/stream` run a turn in the session. They take `message` (content, or `input` without it), `system_message` or `instructions` (otherwise the session's own system prompt), `model`, `provider`, `author` and the reasoning fields. A message without content answers HTTP 400 `invalid_message`. A session locked to a model fails its turn when that model fails, without falling back.

`POST .../chat` runs unattended and answers `{"object":"icebath.session.chat.completion","status","session_id","message","usage","runtime","error"}`: `status` `completed` or `incomplete`, `message` `{"role":"assistant","content","reasoning_content"}`, `usage` with `input_tokens`, `output_tokens` and `total_tokens`, and `runtime` with `provider` and `model`. It carries `X-Icebath-Session-Id` with the session the reply ended in. A reply that did not complete and has no text answers HTTP 502, with the code `cancelled` for a reply that was stopped and `agent_incomplete` otherwise. A client that disconnects stops the turn.

`POST .../chat/stream` waits for approvals, which the client answers with `POST /v1/runs/{run_id}/approval`, and sends these events, each named:

1. `run.started` with `run_id`, `session_id` and `user_message`.
2. `message.started` with `message` (`id`, `role` `assistant`).
3. As the reply goes: `assistant.delta` and `assistant.reasoning` (`message_id`, `delta`), `assistant.restart` (`message_id`), `approval.request`, `tool.progress` (`message_id`, `tool_name`, `delta`), `assistant.commentary` (`message_id`, `text`, `already_streamed`), `tool.started` (`message_id`, `tool_name`, `tool_call_id`, `title`, `preview`, `emoji`, `icon`, `badge`, `view_kind`, `view_hint`, `origin`, `group`, `args`), and `tool.completed` or `tool.failed` (`message_id`, `tool_name`, `tool_call_id`, `failed`, `tool_result`).
4. `error` with `message`, for a reply that carries a failure, which a stopped reply does too.
5. `assistant.completed` with `content`, `runtime`, `session_id`, `message_id`, `completed`, `partial` and `interrupted`.
6. `run.completed`, `run.failed` or `run.cancelled` with `session_id`, `message_id`, `completed`, `partial`, `interrupted`, `messages` (the turn's messages) and `usage`.
7. `done`.

A client that disconnects, or a keepalive that fails, stops the turn.

#### The Bot Session

When the bots plugin is loaded, the profile's Bot Session (the session titled `Bot Session`, or one of its continuations) takes its messages as bot deliveries, through the bots plugin's queue and loop guard. A chat completion, a session chat or a run aimed at it reaches it as text: an attachment answers HTTP 400 `bot_chat_media_unsupported`. A chat completion's model, instructions and reasoning fields are left out. A session chat or a run that sets instructions, a model or provider, overrides, a reasoning effort, a service tier or `yolo` answers HTTP 400 `bot_chat_parameters_unsupported`, with a message that lists what it set. `POST /api/sessions` titled `Bot Session` without an ID answers HTTP 201 with the Bot Session, or HTTP 400 `bot_chat_parameters_unsupported` for the fields it cannot take.

- A buffered chat completion waits up to 5 minutes. It answers the reply with `delivery_id`, HTTP 504 `bot_chat_queued` while the delivery is still open, or HTTP 502 with the delivery's reason code. A streamed one sends keepalives meanwhile and ends with the reply or an `error` in the last chunk, and with `finish_reason` `cancelled` for a cancelled delivery.
- A session chat answers the reply with `delivery_id`, or HTTP 202 `{"object":"icebath.session.chat.queued","session_id","status","delivery_id","message"}` while the delivery is still open after 5 minutes. A streamed session chat sends `run.started` with `delivery_id`, then `message.started`, `assistant.completed` and `run.completed`, or `run.queued`, or `error` with `code`, and `done`.
- A run follows the delivery: `queued` until the Bot Session takes it, `running`, then the delivery's outcome. Its object carries `delivery_id`, `/stop` cancels the delivery, and the run is followed again from its delivery after a restart.

#### Feature routes

Features add these routes to the HTTP API, keyed unless the table says otherwise. Every feature but Microsoft Graph answers its refusals in the error shape above, with secrets masked, the codes the table gives, and `code` null for the other refusals.

| Feature | Routes | Refusals |
| --- | --- | --- |
| Security audit | `GET /api/security` (`security_report`), `POST /api/security/audit` (`security_audit`), `POST /api/security/repair` (`security_repair`), `POST /api/security/dismiss` (`security_dismiss`) | HTTP 400 for a bad `fail_on` or no `ids`, HTTP 403 for a refused repair or dismissal. |
| Scheduled jobs | `GET /api/jobs` (`jobs`), `POST /api/jobs` (`job_create`), `GET`, `PATCH` and `DELETE /api/jobs/{job_id}` (`job`, `job_update`, `job_delete`), `POST /api/jobs/{job_id}/pause`, `/resume` and `/run` (`job_pause`, `job_resume`, `job_run`) | HTTP 404 for an unknown job, HTTP 400 otherwise. |
| Task boards | Under `/api/kanban/`: `GET boards`, `GET` and `POST tasks`, `GET tasks/{task_id}`, `POST tasks/bulk`, `POST command`, `POST estimate`, `POST tasks/{task_id}/estimate`, `GET workers/active`, `GET runs/{run_id}`, `GET runs/{run_id}/inspect`, `POST runs/{run_id}/terminate`, `GET home-channels`, `POST` and `DELETE tasks/{task_id}/home-subscribe/{platform}`, `GET workflow`, `GET` and `PUT orchestration`, `GET` and `POST tasks/{task_id}/attachments`, `GET` and `DELETE attachments/{attachment_id}`, `GET events` | HTTP 400, also for a `/kanban` line that answers in words instead of JSON, HTTP 413 for an attachment over 25 MB, HTTP 404 for a missing attachment. |
| Batches | `GET` and `POST /api/batches` (`batch_list`, `batch_start`), `GET` and `DELETE /api/batches/{name}` (`batch_show`, `batch_remove`), `GET /api/batches/{name}/rows`, `POST /api/batches/{name}/stop` and `/continue`, `POST /api/batch/command` | HTTP 404 for an unknown batch or a name that is not a batch name, HTTP 503 when the batches service is down, HTTP 409 for a state or name conflict, HTTP 400 otherwise. |
| Bots | `GET /api/bots` (`bots_list`), `GET /api/bots/messages`, `GET /api/bots/deliveries`, `GET /api/bots/messages/{id}`, `POST /api/bots/messages/{id}/stop`, `POST /api/bots/{bot}/messages`, `POST /api/bots/{bot}/messages/{id}/settle`, `POST /api/bots/command` | `no_bot` and `not_found` HTTP 404, `taken` and `refused` HTTP 409, `invalid` HTTP 400, `closed` and `busy` HTTP 503, `denied` HTTP 403. |
| Rooms | Under `/api/rooms`: `GET` and `POST` the list, `GET {room_id}`, `GET {room_id}/log`, `POST {room_id}/messages`, `POST {room_id}/stop`, `GET` and `POST {room_id}/settings`, `POST {room_id}/members`, `GET` and `POST {room_id}/uploads`, `DELETE {room_id}/uploads/{upload_id}`, `GET {room_id}/files`, `GET {room_id}/files/{file_id}`, and `POST /api/rooms/command` | The room refusal's status: 400, 403, 404, 409, 410, 500, 503 or 507. |
| Room members, for the members another icebath seats | Under `/v1/room-members/`: `POST invitations` (keyed), and open routes that take `Authorization: IcebathRoom <grant>` in place of the key: `GET capabilities`, `POST grants/refresh`, `POST grants/revoke`, `POST files`, `PUT files/{file_id}`, `GET files/{file_id}`, `POST runs`, `GET runs/{run_id}`, `GET tries/{task_id}/{generation}`, `POST runs/{run_id}/stop` and `POST runs/{run_id}/approval`. Also `POST /v1/rooms/sync` (keyed). | HTTP 401 `invalid_room_grant` without a grant, HTTP 400 `invalid_room_request` for a request the member cannot serve as sent (an `Idempotency-Key` other than the task attempt's key, an approval choice other than `once` or `deny`, or an invitation while no other icebath can reach this profile), and the codes the room links give. |
| Google Meet | `POST /api/meet/join` (`meet_join`), `GET /api/meet`, `GET /api/meet/calls`, `GET /api/meet/calls/{id}`, `GET /api/meet/transcript`, `POST /api/meet/say`, `POST /api/meet/leave` | `invalid` HTTP 400, `no_call` HTTP 404, `refused` HTTP 409, `failed` HTTP 500. |
| Microsoft Graph | Open: `POST` and `GET /api/msgraph/notify`, `GET /api/msgraph/health` | Empty bodies, following the Graph webhook protocol. |

Each route is listed in `/v1/capabilities` under its name, and `/v1/capabilities` gives the names this table leaves out. The rules a client needs beyond the table:

- `GET /api/security` answers the saved report, or runs and saves a full audit first when there is none or the flag `audit` is set, with `skip` (check names) and `offline`. The report has `profile`, `at`, `checks`, `findings` (each `id`, `check`, `check_title`, `severity` and more), `failed` (an open finding at or above `fail_on`, `critical` by default) and `standing` (open findings by severity). `POST /api/security/repair` takes `ids` (empty repairs every finding that has a repair) and answers `{"repaired","report"}`. `POST /api/security/dismiss` takes `ids` and `restore`. A repair and a dismissal lower a protection: the API key passes and a `native-http` ticket is refused. A repair that updates managed programs, Python sets, Python environments or Node folders fails for a request with the API key, which acts for one profile, with the sentence that ends "Connect for the whole settings folder." (Section 1.4).
- The job routes take a job ID of at most 64 letters, digits, `_` and `-`. A job body has `name` (at most 200 characters), `prompt` (at most 5000), `schedule`, `deliver` (`local` by default), `skills` or `skill`, `repeat`, `enabled` or `paused`, `paused_reason` (the reason for a job that `enabled` false or `paused` true pauses), `model`, `provider`, `speed` and `pinned`, and a field sent as null changes nothing. `PATCH` takes only `name`, `schedule`, `prompt`, `deliver`, `skills`, `skill`, `repeat`, `enabled`, `paused`, `paused_reason`, `model`, `provider`, `pinned` and `speed`. Every answer is `{"job"}`, `{"jobs"}` or `{"ok":true}`.
- The task board routes take `board` (a board name, the current board when empty) and run the `/kanban` verbs with JSON output. `GET /api/kanban/events` is an event stream that sends `event: events` with `{"events","cursor","history","missed"}` (each event `id`, `task_id`, `title`, `kind`, `payload`, `assignee`, `run_id`, `created_at`) and `event: error`. It takes `board`, `task`, `assignee`, `tenant`, `kinds`, `after`, `recent`, `resume` and `history`, and Section 4.6 gives its rules for board events. It has the API's stream headers and keepalive comments, and `event: error` carries the failure as a JSON string with secrets masked. An attachment goes up as `multipart/form-data` in the field `file`.
- A batch body is the batch options (`run_name`, `dataset_file`, `batch_size`, `num_workers`, `distribution` and more), over the profile's defaults, and answers HTTP 201 `{"batch"}`. `started_by` and `started_in` in the body are ignored: only `/batch` run from a chat sets them, and a batch started over the HTTP API belongs to the profile's owner. `POST /api/batches/{name}/stop` waits up to 45 seconds.
- The bot routes act only for the profile in the path. A room route with the API key reaches only a room whose members all run in that profile or were seated through it, like a `native-http` ticket. A message ID is 32 to 64 lowercase hexadecimal characters. `POST /api/bots/{bot}/messages` takes `{id, text, from, wait}` (`wait` at most 60 seconds), answers HTTP 201 with the receipt for a new message and HTTP 200 for the same message sent again, and HTTP 409 `taken` for another message under the same ID. A receipt has `id`, `status` (`queued`, `running`, `settled`, `failed`, `cancelled`, `refused` or `ambiguous`), `to`, `from`, `category`, `created_at`, and `reason`, `reason_words`, `error`, `reply` and `silent` when they apply.
- A room upload is the file's bytes (not JSON), at most 15,000,000, with the query parameters `name`, `upload` and `mime`. A room download answers the bytes with `Content-Disposition`.
- The Meet routes take a Google Meet URL in `url` and a `mode` of `transcribe` or `speak`. `GET /api/meet/calls` answers `{"calls"}`, an empty list when there are no calls, and `POST /api/meet/say` answers `{"said"}`.
- The Microsoft Graph routes take notifications only from the addresses in `msgraph.allowed_sources` (HTTP 403 otherwise), echo a `validationToken` as plain text, and answer HTTP 202 for accepted notifications.

#### Chat app events

`POST` and `GET /api/platforms/{platform}/events`, and the same under `.../events/{rest...}`, are open. They pass the request to the profile's connection to that chat app, which checks the platform's signature and answers it. The chat app name matches in any letter case without `_`, `-` and spaces. An unknown chat app answers HTTP 400 `invalid_platform`, a chat app the profile is not connected to HTTP 503 `platform_unavailable`, and one that does not take HTTP events HTTP 503 `platform_http_events_unsupported`. These routes serve chat platforms, not clients, and the chat apps that receive their events on separate listeners are below.

#### The MCP endpoint

The MCP endpoint lets an MCP client in any language use a profile's chat app tools, and the agent's tools when the session asks for them, over the MCP specification's Streamable HTTP transport. It answers at `/p/<profile>/v1/mcp`, and at `/v1/mcp` for the server's active profile, on the server's listener:

1. `POST`, `GET` and `DELETE` are keyed: the profile's API key or a `native-http` ticket, as above. `api.enabled` does not apply to them.
2. A profile whose setting `tools.mcp.serve.enabled` is off (the default) answers HTTP 404: "Profile NAME does not answer MCP clients. Turn it on with /mcp serve on, or set tools.mcp.serve.enabled to true."
3. A request with an `Origin` header passes only when `api.cors_origins` lists that origin or `*`, and is answered HTTP 403 otherwise. An allowed answer carries `Access-Control-Allow-Origin` with the origin, `Vary: Origin` and `Access-Control-Expose-Headers: Mcp-Session-Id`.
4. `OPTIONS` is open. It answers HTTP 204, with `Access-Control-Allow-Methods: GET, POST, DELETE, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID` and `Access-Control-Max-Age: 600` for an allowed origin, HTTP 403 for another origin, and HTTP 404 with no body for an unknown profile.

Every transport refusal is JSON-RPC: `{"jsonrpc":"2.0","id":null,"error":{"code","message"}}`, with the refusal's HTTP status.

- **POST** carries one JSON-RPC message or a batch, as `Content-Type: application/json` (HTTP 415 otherwise), from a client whose `Accept` takes `application/json` (HTTP 406 otherwise), at most 4 MiB (HTTP 413). A body that is not JSON answers HTTP 400 with code -32700, and JSON that is not a JSON-RPC message or a batch of messages, such as an empty batch or a batch with a null element, answers HTTP 400 with code -32600. `initialize` starts a session: it must come alone, as a request, and without `Mcp-Session-Id` (HTTP 400 otherwise), and its answer carries `Mcp-Session-Id`. An `initialize` the server refuses, such as one whose parameters do not decode (-32602), is answered HTTP 200 with the error, without `Mcp-Session-Id`, and does not start a session. Every later request sends that header (HTTP 400 without it) and may send `MCP-Protocol-Version`, which must be a revision the server speaks (HTTP 400 otherwise). The answer is HTTP 200 `application/json`, the answer object, or an array for a batch, or HTTP 202 with no body when the POST has only notifications or responses, or when the client cancelled every request in it. A POST answers HTTP 404 with code -32001 when its session ended before it answered any of its requests, and in a batch that has other answers, each request the end of the session stopped is answered with -32001. `notifications/cancelled` cancels the request it names, and a request whose ID is still running in the session is answered with -32600. A client that hangs up leaves its requests running.
- **GET** opens the session's event stream, from a client whose `Accept` takes `text/event-stream` (HTTP 406 otherwise): HTTP 200 `text/event-stream` with `Cache-Control: no-cache`, each event `id: <n>`, `event: message` and one `data:` line. A session has one stream, and a new GET ends the stream before it. The stream carries `notifications/tools/list_changed`, only for a session with the agent's tools and only after the client listed them. It replays the last 64 events after a numeric `Last-Event-ID`. It never sends a keepalive.
- **DELETE** ends the session and answers HTTP 204.
- A request for a session that is unknown, ended, expired or another owner's answers HTTP 404 with code -32001: "The MCP session ended or was never started here. Start a new one with initialize." The client then starts a new session.

The server speaks the revisions `2024-11-05`, `2025-03-26`, `2025-06-18` and `2025-11-25`, and answers `initialize` with the client's revision when it speaks it, `2025-11-25` otherwise. It answers `initialize`, `ping`, `tools/list` and `tools/call`, and -32601 for any other method, and it never sends a request. A session belongs to the profile and the key, or the ticket's account, that opened it. It ends on DELETE, after 1 hour with no request running and no open stream, and when the server stops. The server keeps at most 256 sessions and ends the one idle the longest to make room, or answers HTTP 503 when none is idle.

The query parameters on the `initialize` POST choose what the session gets, and later requests ignore them:

| Parameter | Meaning |
| --- | --- |
| `tools` | `1` or `0`, or another boolean spelling such as `true`: the agent's tools besides the chat app tools. Absent is the setting `tools.mcp.serve.tools`, off by default. |
| `accept_hooks` | `1` or `0`: the profile's hooks run without asking during the agent's tools. Absent is `tools.mcp.serve.accept_hooks`, off by default. |
| `directory` | The folder on the server's computer where the agent's tools work: an absolute path to a folder that exists. Absent is the profile's folder for new sessions. |

A bad parameter answers HTTP 200 with a JSON-RPC error for `initialize`, and no session starts. The endpoint holds neither `accept_hooks` nor the `permissions_respond` tool to a capability: the API key and a `native-http` ticket act as the profile's owner there.

A session offers the chat app tools `conversations_list`, `conversation_get`, `messages_read`, `attachments_fetch`, `events_poll`, `events_wait`, `messages_send`, `channels_list`, `permissions_list_open` and `permissions_respond`, and with `tools` the agent's tools the profile offers from `web_search`, `web_extract`, the browser tools, `vision_analyze`, `image_generate`, `image_upscale`, `skill_view`, `skills_list` and `text_to_speech`. The agent's tools run with no one to approve: an approval is refused and a question goes unasked. A tool result that reports an error, a JSON object with an `error` key, reaches the client with `isError` true, from a chat app tool and from one of the agent's tools alike, and `McpService.Bridge` sets `failed` for it, like `McpService.CallTool`. `messages_send` sends files on the server's computer only for a `native-http` ticket, never for the API key. `McpService.Endpoint` answers `enabled`, `tools`, `accept_hooks`, `key_variable` (`API_SERVER_KEY`), `sessions`, `local_url`, `url` or `problem`, and `key`, or `withheld` with the reason the caller does not get the key.

#### The MCP relay

`McpService.Serve` carries one MCP session over a bidirectional stream, for an MCP client that speaks MCP over standard input and output and a relay that the client program runs for it. It needs HTTP/2 (Section 1.1).

1. The first `ServeRequest` chooses the session: `profile` (empty is the window's profile, then the server's active profile), `tools`, `accept_hooks` and `directory`, as the query parameters above, with the settings for the fields it leaves unset. It may carry the first MCP message in `message`, or none. Later requests are read for `message` alone.
2. Each `ServeRequest.message` is one JSON-RPC message or a batch, as text. The session needs no `initialize`. A frame that is not JSON is answered with code -32700, and JSON that is not a JSON-RPC message or a batch of messages, such as an empty batch or a batch with a null element, with code -32600. The stream stays open after either, and a blank frame is skipped.
3. Each `ServeResponse.message` is one JSON-RPC message. The answers to a batch come one per frame, in any order. A cancelled request is never answered.
4. The client closes its sending side when its MCP client ends. The server answers the requests still running and then ends the stream.

A session with the agent's tools whose first request sets `accept_hooks` true is held to `protections:lower` (Section 1.4), and its refusal ends the stream before any answer, with the code `permission_denied`. `permissions_respond` needs `session:approve`. A profile that does not exist answers `not_found`, and a bad `directory` answers `invalid_argument`. The HTTP endpoint's limits do not apply to a relay session, which never expires while its stream lasts. It lives on one server, so a relay that loses its stream ends the MCP session and does not open it again on another server.

A relay that an MCP host starts as a stdio server reads the lines the host writes to it and sends each as one `ServeRequest.message`, without its trailing carriage returns and line feeds, skipping blank lines. It writes each `ServeResponse.message` back to the host as one line. When the host closes the relay's input, the relay closes its sending side and reads the answers until the stream ends. A stream that ends first ends the relay with an error.

#### Other plain routes

| Route | Feature | Authentication | What it serves |
| --- | --- | --- | --- |
| `GET /api/status` | Status | None. | The public health. |
| `/metrics` | Monitoring | Its own token. | Prometheus metrics. |
| `GET /v1/desktop/view` | Agent desktop | A viewer ticket in the query. | The agent desktop as a WebSocket. |
| `/acp`, `/p/<profile>/acp` | Editors | Keyed for `GET`. | The Agent Client Protocol as a WebSocket. |

`GET /api/status` answers HTTP 200 JSON with `Cache-Control: no-store`, and with the HTTP API's CORS headers for an origin the active profile's `api.cors_origins` allows: `gateway_running`, `gateway_state` (`starting`, `running` or `draining`), `gateway_exit_reason`, `gateway_platforms` (by chat app, or `profile:app` for another profile, each with `state`, `error_code`, `needs_attention`, `retrying_since` and `updated_at`), `version`, `memory` and `disk`. `StatusService.Health` with `public` set answers the same cut. The HTTP API's preflight and JSON 405 answer the path's other methods.

`/metrics` answers `GET` and `HEAD`, and HTTP 405 with `Allow: GET, HEAD` for any other method. With the setting `monitoring.scrape.enabled` off (the default) it answers HTTP 404. The setting `monitoring.scrape.access` decides who reads it: `token` (the default) asks for `Authorization: Bearer <token>`, or HTTP Basic with the token as the password, `local` admits a loopback peer, and `open` admits anyone. The token is `ICEBATH_METRICS_TOKEN`, made and saved the first time it is needed, and `MonitoringService.Token` gives it. When the token cannot be saved, a request that needs it answers HTTP 503: "The /metrics token could not be saved, so /metrics refuses requests that need it. Check the server's log for why, or set ICEBATH_METRICS_TOKEN where the server starts." A wrong token answers HTTP 401 with `WWW-Authenticate: Bearer realm="icebath metrics"`, and a token shorter than 16 characters refuses every request. The answer is `text/plain; version=0.0.4` with `Cache-Control: no-store`. `MonitoringService.Overview` gives the URL a scraper reads in `scrape_at`, and `/monitoring` shows it too: under `server.public_url` when that is set, otherwise for a server on every interface an address on this computer that other computers reach, or loopback when none reaches it, and for any other server its listening address. `scrape_at` is empty while the server listens on no address.

`GET /v1/desktop/view?ticket=<ticket>` is the WebSocket form of `DesktopService.View`, for a client that cannot add headers to a WebSocket, such as a browser. `DesktopService.Observe{profile, viewer, request_id}` gives the ticket (43 characters, single use, 30 seconds) and the path. The upgrade needs HTTP/1.1, never selects a subprotocol, and admits a request with no `Origin`, an `Origin` that is not `http` or `https`, or one whose host is the request's host. Both directions carry raw RFB in binary messages of at most 1 MiB. The server closes with 4401 for a ticket that is missing, expired or used, 4001 when the desktop is not running or ends, 1003 for a text message or input the gate refuses, and 4000 `control-taken` when another viewer takes control. A viewer that closes with 1000 or 1001 gives its control back to the agent.

`GET /acp` is the editor endpoint, for the profile in the path or the server's active profile. It needs the setting `acp.enabled` (HTTP 404 otherwise), refuses a browser `Origin` that is not loopback with HTTP 403, and answers HTTP 426 to a request that is not a WebSocket upgrade, which an HTTP/2 request never is, with "This endpoint uses the Agent Client Protocol over WebSocket, one message per frame. Open it as a WebSocket over HTTP/1.1." Over HTTP/1.x the 426 carries `Upgrade: websocket` and `Connection: Upgrade`, or `Connection: Upgrade, close` for a request that closes its connection. These refusals are `{"error":{"message"}}`. Another method on `/acp` or `/p/<profile>/acp` answers without authentication with the HTTP API's JSON 405: `Allow: GET` and `method_not_allowed` ("PATH requires GET, not METHOD."). Each WebSocket message carries one Agent Client Protocol message in JSON-RPC 2.0, at most 50 MiB.

#### Separate listeners

These features open listeners beside the server's listener, with their own addresses and credentials:

| Listener | Address | Who calls it |
| --- | --- | --- |
| The listener an embedded server publishes (Section 1.13) | The program's choice, or a loopback port | Clients, with every route in this section. |
| The sign-in proxy | `signin_proxy.address` (`127.0.0.1:8653`), when `signin_proxy.enabled` | Other programs, with `ICEBATH_SIGNIN_PROXY_KEY` on an address that is not loopback. `SignInProxyService.Status` gives the address and the key. |
| The relay transport | `relay.address` (`127.0.0.1:8652`) | Other programs, with a client key from `RelayService.AddClient`. |
| The webhooks listener | `webhook_listener.address` (`127.0.0.1:8644`) | Webhook senders, at `/p/<profile>/webhooks/<name>`. |
| The A2A agent server | `gateway.a2a.host` and `.port` (`127.0.0.1:9900`) | Other A2A agents. |
| Chat app receivers (Feishu, Google Chat, BlueBubbles, Mattermost actions, Telegram, SMS, LINE, WeCom, WhatsApp Cloud, Teams, Raft) | Each chat app's own setting, on `127.0.0.1` | The chat platform. |
| Provider, extension and MCP server sign-in returns | A loopback port for the length of one sign-in | The browser on the server's computer. |

A client that relays a sign-in to the user's computer opens the return address itself (Section 4.1).

The Go package relays an MCP session over `McpService.Serve` in `Client.ServeMCP` (`mcp.go`).

### 4.10 Errors and their details

A call that fails ends with a Connect error: a code, a message and a list of details. A client branches on the code and on the details, never on the message text. A detail says what failed in a form a program reads: a protobuf message, or a code that is the detail's type alone.

#### How an error reaches a client

| Protocol | Code | Message | Details |
| --- | --- | --- | --- |
| Connect, unary call | `code` in a JSON body (`Content-Type: application/json`), under the HTTP status that follows from the code (below) | `message` | `details` |
| Connect, streaming call | `error.code` in the JSON message that ends the stream (envelope flag `0x02`), under HTTP status 200 | `error.message` | `error.details` |
| gRPC and gRPC-Web | the `grpc-status` trailer, the code's number | the `grpc-message` trailer, percent-encoded | the `grpc-status-details-bin` trailer, sent only when the error has details: unpadded base64 of a `google.rpc.Status` whose `details` are `google.protobuf.Any` values |
| In process (`Server.Client`) | the code in the `*connect.Error` that the handler returned | its message | its details |

A gRPC-Web answer that wrote neither a message nor a header before the error carries these trailers as HTTP headers. On the Connect protocol each detail is a JSON object with `type`, the detail's type name, and `value`, the detail's bytes in base64 without padding (a reader takes padded and unpadded base64). The server also adds `debug`, the message detail in protobuf JSON, when it can decode the detail itself, and a client reads `type` and `value` only. On gRPC and gRPC-Web each detail is a `google.protobuf.Any` whose `type_url` is `type.googleapis.com/` followed by the type name and whose `value` is the detail's bytes, and a client takes the type name from after the last `/` in `type_url`.

The message is text for the user. It is in the request's language (Section 1.5) when the server wrote it from its catalogs and they translate it, and in English otherwise: the server translates the text of an error that a refusal wraps, and sends a message written as an English sentence unchanged. A handler error that says its request ran out of time reaches the client as `deadline_exceeded` with "The request ran out of time before the server answered it. Try again.", and a handler error that says its request was stopped as `canceled` with "The request was stopped before the server answered it." Any other handler error that is not a Connect error reaches the client as `unknown`. Its message is the error's text, with each part that the server's catalogs translate in the request's language.

#### Message details and code details

- A message detail is a protobuf message. Its type name is the message's full name, such as `icebath.sessions.v1.Refusal`, and its bytes are the message in binary protobuf. The server builds it with `connectproto.NewErrorDetail`.
- A code detail is a type name with empty bytes, such as `config_key_locked`, and the name says what failed. The server attaches it as `connect.ErrorDetail{Type: <code>}` with no `Value`: a code is not packed in any wrapper message, and `connectproto.NewErrorDetail` builds message details only. On the Connect protocol a code detail arrives as `{"type": "config_key_locked", "value": ""}` without `debug`, and on gRPC and gRPC-Web as an `Any` with the `type_url` `type.googleapis.com/config_key_locked` and an empty `value`.

The agent codes, such as `icebath.agent.NeedsModel`, look like message names, and no such messages exist: a client reads them as codes. An error carries its details in order, and may carry more than one. A client decodes a known message detail from its bytes, takes a known code detail without reading the bytes, and passes over an unknown type and bytes that do not decode.

The server attaches 16 kinds of detail: the 3 message details and the 13 code details below. Every other error has no details, and a client branches on its code only.

#### The session store refusal

`icebath.sessions.v1.Refusal{reason, field, detail, session_id}` comes with every session store refusal, under its reason's code. `SessionService` passes every store refusal on with its detail, and so does `AgentService.Send` for the session it starts.

- `reason`: why the store refused the request, from the table below. A client branches on it, and handles a reason it does not know by the code.
- `field`: the request field or the check that failed, such as `session_id`, `generation`, `admission_id` or `target_message_id`, as one printable line of at most 80 characters, or empty.
- `detail`: a short English explanation, as one printable line of at most 160 characters, or empty. An `invalid_params` refusal whose `detail` starts with `compacted:` refuses a rewind to a user message that a summary folded away.
- `session_id`: the session whose work caused the refusal, or empty. It is set on `session_busy` when a session has queued or running work, and on `unknown_execution` when a session has a turn that stopped without a known outcome, such as a session in a deletion tree (Section 2.1).

The message is the reason's sentence, and `SessionService.Delete` words a blocked delete for its own case (Section 2.1).

| Reason | Code | What it means and what a client does |
| --- | --- | --- |
| `admission_conflict` | `already_exists` | A different input already used this request ID. The client sends the input again under a new request ID. |
| `admission_started` | `failed_precondition` | The queued input already started, so it can no longer be changed or withdrawn. |
| `invalid_params` | `invalid_argument` | The request is invalid, and `field` gives what failed. With `detail` starting `compacted:`, the client picks a message after the summary. |
| `not_found` | `not_found` | The session or record does not exist. |
| `permission_denied` | `permission_denied` | The request is not allowed for this session. |
| `queue_full` | `resource_exhausted` | The session's input queue is full. The client sends the input again after the queue drains. |
| `revision_conflict` | `aborted` | The session changed since the client read it. The client reads it again (Section 1.11). |
| `runtime_coordination_required` | `failed_precondition` | Only the icebath process that runs the session can make this change. |
| `session_busy` | `failed_precondition` | A turn or a summary runs in the session. The client tries again once it finished. |
| `session_idle` | `failed_precondition` | The session has no running turn for this input. The client sends it as a new message. |
| `session_pinned` | `failed_precondition` | The session is pinned, and a pinned session is never deleted. The client unpins it first. |
| `stale_epoch` | `aborted` | This server lost its lease on the session store, so nothing was written. The client tries again. |
| `stale_generation` | `aborted` | The session moved on to a newer turn, and the late write was dropped. The client reads the session again (Section 1.11). |
| `storage_unavailable` | `unavailable` | The session store is unavailable now. The client tries again shortly. |
| `unknown_execution` | `failed_precondition` | A turn in the session stopped without a known outcome. `/continue` or `/discard` settles it first. |
| `producer_not_started` | `failed_precondition` | The input has not started running, so its worker cannot report on it. |
| `unsupported_producer` | `unimplemented` | The session cannot run that kind of worker. |
| `chain_moved` | `aborted` | The conversation moved to another session during the call. The client tries again. |
| `session_deleted` | `already_exists` | The ID belongs to a deleted session and is never used again. The client starts a new session. |

The proto also lists `ownership_conflict` and `worker_not_live` (each `failed_precondition`), which no server path sends.

#### Import problems

`icebath.sessions.v1.ImportErrors{problems}` comes with `invalid_argument` when `SessionService.Import` refuses a batch. The server checks every entry before it writes anything, and one problem refuses the whole import. Each `ImportProblem` has `index` (the entry's place in the batch, from 0), `error` (what is wrong, with the field that failed) and `session_id` (the entry's session ID, empty when the entry has no session ID). The message is "Import aborted: session ID cannot be imported as provided. ERROR" for one problem with a session ID, "Import aborted: a session cannot be imported as provided. ERROR" for one problem without one, and "Import aborted: N sessions cannot be imported as provided. See details for each session." for more. A batch of more than 500 sessions and a transcript without a session are refused with `invalid_argument` and no detail.

#### MCP connection refusals

`icebath.plugins.mcp.v1.Refusal{reason}` comes when `McpService.Snapshot`, `Respond`, `Wake` or `Retry` refuses a request about a connection prompt (Section 2.5). The message is an English sentence.

| Reason | Code | When |
| --- | --- | --- |
| `unknown_operation` | `not_found` | No open connection operation has the request's `id`, in all four RPCs. |
| `invalid_answer` | `invalid_argument` | A `Respond` answer whose `status` is neither `approved` nor `skipped`, or an answer the operation refused. |
| `invalid_params` | `invalid_argument` | A `Retry` that names targets of more than one kind. |
| `unknown_target` | `not_found` | A `Retry` that names a target the operation does not have, or a `Retry` on a prompt that offers servers and has no targets to run again. |
| `link_still_valid` | `failed_precondition` | A `Retry` of a target that has not failed. The client opens the stored link again. |
| `reissue_refused` | `failed_precondition` | A `Retry` on an operation that settled, or on a target that cannot run again. |
| `connectors_unavailable` | `permission_denied` | A `Retry` where the session cannot manage connections: in safe mode, or in a session whose tools leave out `manage_connections`. |

#### Settings codes

Every `ConfigService` write (`Set`, `SetAll`, `Put`, `Unset`, `Rename`, `Write`, `Seed`) attaches a code to each refusal it answers, and `ValidateResponse.refusal` gives the code that `Set`, `Put` or `Rename` would attach (Section 3.2). `config_consent` comes from `Set`, `SetAll` and `Put`, and `config_custom` from those and `Rename`.

| Code detail | Code | When | What a client does |
| --- | --- | --- | --- |
| `config_key_locked` | `permission_denied` | Managed, remote or declarative configuration, a package manager or a launch variable sets the key or the variable. | It shows the message, which says where the value is set. |
| `config_ignored` | `failed_precondition` | The server ignores the user's settings files for this run. | It shows the message, which gives the variable to leave out at the next start. |
| `config_masked` | `invalid_argument` | The value is the masked copy of a secret. | It sends the real value, or leaves the setting alone. |
| `config_phantom` | `invalid_argument` | The write would put a key beside a dotted key that lookups would shadow. | It escapes the dots in the key name with a backslash. |
| `config_unreadable` | `failed_precondition` | A settings file cannot be read, is not a YAML mapping of named settings, or has a formatting error. | It shows the message, which gives the file and the fix. |
| `config_profile_gone` | `not_found` | The profile folder no longer exists. | It lists the profiles again (Section 1.12). |
| `config_custom` | `failed_precondition` | The setting, field or entry is custom, and only the feature that owns it changes it. | It shows the message, which gives the service or slash command that changes it (Section 3.3). |
| `config_consent` | `failed_precondition` | The write turns on a toggle that asks for consent, without `consented`. | The message is the consent text and "Confirm to enable it." The client asks the user and sends the write again with `consented` set. |

#### Agent codes

`AgentService.Send` and `AgentService.Run` attach these codes to a message for the model, before anything is queued, when the request's `surface` is a client surface (`tui`, `web`, `webapp`, `desktop`, `gui`, `mobile` or `local`, in any letter case). A `Run` without a `surface` sends as `cli` or `oneshot` and never gets them. Outside a subagent and a mixture, `icebath.agent.NeedsModel` comes when the session's route has no model. The four provider codes come only while no reply runs in the session, the session is not a subagent, no mixture is active, no model set for one reply waits to be taken, and the profile has no fallback models or runs in safe mode. A provider code's message is the server's sentence with secrets masked. A client keeps the text, shows the message, and sends the text again once the user fixed what it says. `AgentService.Chat` says beforehand whether a message can be answered (Section 2.4).

| Code detail | Code | When |
| --- | --- | --- |
| `icebath.agent.NeedsModel` | `failed_precondition` | No model is set for the session's provider: "No model is set for PROVIDER, so your message was not sent." |
| `icebath.agent.ProviderNotConfigured` | `failed_precondition` | No provider route can serve the message: no provider is set up, no account can sign in, or the plan leaves out the model. |
| `icebath.agent.ProviderCredentialsExhausted` | `resource_exhausted` | Every provider account is out of credit. |
| `icebath.agent.ProviderRateLimited` | `resource_exhausted` | Every provider account waits out a rate limit. |
| `icebath.agent.ProviderSignIn` | `unauthenticated` | The provider needs a new sign-in (Section 4.1). |

#### Session store failures

A session store failure that is not a refusal has no detail, and its code says what kind of failure it is:

| Code | Failure |
| --- | --- |
| `not_found` | The store has no matching record, or a session was deleted while a write to it ran. |
| `already_exists` | Another session already has the title, or the session is already linked to another topic. |
| `failed_precondition` | A JSON export over `sessions.max_export_messages`, a database file replaced while icebath had it open, an old write-ahead log that another process still has open, a session that a summary closed (the message gives the session to continue in), a delete that a running turn or summary blocks, moving a session with admission or worker history to another profile, a session over the reopen limit, renaming a bot's session, and a session that another process runs (the message says to clone it). On `SessionService`, a store failure the store did not classify too. |
| `aborted` | Another writer changed the same records first, a summary lost its lease or another process summarizes the session, another process took the session over or the session does not run here, a rewind whose target or history changed, a maintenance task that other processes block (`force` overrides them), and the other write races. The client reads the session again before it sends the change again. |
| `unavailable` | The database could not finish a write, another writer has it locked, or it cannot be reached or opened. Trying again may work. |
| `resource_exhausted` | The disk under the database is full. |
| `data_loss` | The database, its schema or its search index is damaged, and `/storage repair` repairs it. |
| `internal` | A store failure that trying again does not fix, or a database that misses tables or columns. The default message points to `/storage repair`. |
| `unimplemented` | The active session storage does not support the request. |
| `deadline_exceeded` | A listing of recent sessions over its time limit, and on `SessionService` a request that ran out of time before the store answered. |
| `canceled` | On `SessionService`, a request that was stopped before the store answered. |

#### How the server uses each code

| Code | Number | HTTP status (Connect, unary) | What it means from this server |
| --- | --- | --- | --- |
| `canceled` | 1 | 499 | The request or its task was stopped before it finished: a handler error that reports it (above), a session store request, a doctor run, a backup, a migration or a sign-in. In the Go client, a restartable call whose caller stopped waiting (Section 1.10). |
| `unknown` | 2 | 500 | A handler failed with an error that is neither a Connect error nor the end of its context (above), or an extension method failed with an unknown extension protocol code (`AgentService.Call`). |
| `invalid_argument` | 3 | 400 | The request is malformed, or a value in it breaks a rule: `invalid_params`, `ImportErrors`, a settings value, `config_masked`, `config_phantom`. |
| `deadline_exceeded` | 4 | 504 | The call ran out of time: the deadline the client sent (Section 1.10), a handler error that reports a deadline that passed (above), the Go client's own request wait (`TimedOut`, below), a session store that did not answer in time, or a repeated request whose first request still ran. |
| `not_found` | 5 | 404 | What the request names does not exist, or the caller cannot see it: an unknown profile in `Icebath-Profile` or a `profile` field, a session in another profile, the store refusal `not_found`, `config_profile_gone`. On a stream it is final (Section 4.6). |
| `already_exists` | 6 | 409 | A name or an ID is taken, or a request ID was used for a different request: `admission_conflict`, `session_deleted`, a taken entry name in `ConfigService.Rename`. |
| `permission_denied` | 7 | 403 | The caller may not make the call, or the request may not do this: the standing, ticket and locality rules (Section 1.4), the store refusal `permission_denied`, `config_key_locked`, `connectors_unavailable`. On a stream it is final (Section 4.6). |
| `resource_exhausted` | 8 | 429 | A limit ran out: a session's input queue (`queue_full`), the disk under the session store, every provider account out of credit or waiting out a rate limit, a room quota. |
| `failed_precondition` | 9 | 400 | The request is valid, and the present state of the server, a session or a setting refuses it. Most store refusals, `config_custom`, `config_consent`, `config_ignored`, `config_unreadable`, `icebath.agent.NeedsModel` and `icebath.agent.ProviderNotConfigured` come with it. |
| `aborted` | 10 | 409 | Another change won a race: the session fences (`stale_epoch`, `stale_generation`, `revision_conflict`, `chain_moved`) and store write conflicts. The client reads the state again (Section 1.11). |
| `out_of_range` | 11 | 400 | `WorkspaceService.Stream` with an offset outside the file. |
| `unimplemented` | 12 | 501 | The server has no such procedure, the session storage cannot do the request (`unsupported_producer`), or extensions do not run on this server (`AgentService.Call`). On a stream it is final (Section 4.6). |
| `internal` | 13 | 500 | The server failed at its own work: a file on its computer it could not read or write, an answer it could not encode, a saved change it could not reload, or a store failure that trying again does not fix. |
| `unavailable` | 14 | 503 | Something the call needs cannot be reached or is not running now: the session store, a remote settings store, an extension, a chat app, a provider account, and "icebath is shutting down." from `AgentService` while the server stops. In the Go client, `ErrMoved`, `ErrClosed` and `Silent` (below). A restartable call that fails with it while a settings folder's server restarts goes again (Section 1.10). |
| `data_loss` | 15 | 500 | Stored data is damaged: the session database, a room's stored state (`RoomsService`), a pet's look (`PetService`). |
| `unauthenticated` | 16 | 401 | A provider or an account the call uses needs a new sign-in: `icebath.agent.ProviderSignIn`, `AgentService.OneShot`, `SpotifyService`. A Connect handler never refuses the caller itself with it: the listener refuses a caller with HTTP 401 before any route (below). |

#### Errors the Go client makes for itself

The Go package makes these errors on the client's side, without an answer from a server, and a client in another language may make the same ones.

| Error | Code and cause | What happened |
| --- | --- | --- |
| `TimedOut{Procedure, Wait, Changes}` | `deadline_exceeded`, with the `TimedOut` as its cause | A prompt call was not answered within the request wait (Section 1.10). `Changes` is set when sending the call again may repeat a change. The message is "TITLE timed out after WAIT.", then "Check whether the change took effect before retrying." when `Changes` is set, then "If this persists, check the server logs.", where TITLE is the procedure in words (`Title`). |
| `Silent{Procedure, Wait}` | `unavailable`, with the `Silent` as its cause | A stream stayed quiet for the quiet wait, and the server did not answer the ping that followed (Section 1.10). The message is "TITLE was idle for WAIT. The server did not respond. Reconnecting." |
| `ErrMoved` | `unavailable`, with `ErrMoved` as its cause | A stream ended because a client made with `Connect` moved to another server (Section 1.13). A unary call finishes on the server it went to. |
| `ErrClosed` | `unavailable`, with `ErrClosed` as its cause | The client was closed before the call, or while the call ran. |
| A restart without an end | `unavailable` with "icebath did not come back from its restart in time. Nothing was opened.", or `canceled` with "Stopped waiting for icebath to restart. Nothing was opened." | A restartable call waited for a settings folder's next server (Section 1.10). |
| `UnreachedError{Address, Rejected, Fix}` | On a call: the call's code, `unavailable` when the server did not answer and `unauthenticated` when it refused the password, with the `UnreachedError` as its cause. From `Remote`: the `UnreachedError` without a code. | A server reached over the network did not answer, or refused the password (`Rejected`). The message is "icebath cannot reach the server at ADDRESS." or "The server at ADDRESS rejected the password.", then `Fix`. |
| `ErrCut` | no code | A task stream ended before the message that sets `done` (Section 2.1): the server stopped before the task finished, and the task may have done part of its work. `Through` returns it. |
| `HeldError{Observation}` | no code | `Start`, or `Connect` after it failed to attach, found another process that serves the settings folder now or soon. The program attaches to it with `Local` or `Connect`. |
| `BlockedError{Block}` | no code | `Switch` or `Move` would cut off work running on the embedded server the client uses. The client stays on that server, and `Block` counts the work. |
| `AttachError{Verdict}` | no code | `Local` did not find a server it could attach to for the settings folder. |
| `DeclinedError{Program, About}` | no code | `ReadAloud` ended because `SpeechService.Speak` sent `install`: the user declined to install a program the voice needs (Section 4.2). |
| `ErrNoMessage` | `internal` | A stream gave neither a message nor an error. A follower counts it as a break and opens the stream again (Section 4.6). |

#### Refusals before a Connect route

The listener may refuse a request with a plain HTTP answer before it reaches its Connect route (HTTP 401 and 503, Sections 1.1 and 1.2). Such an answer is not a Connect error and has no details. A Connect client reads it by its HTTP status: 401 as `unauthenticated`, 503 as `unavailable`, and 404, a route the server does not serve, as `unimplemented`.

The Go package reads every error this way in `RefusalOf` (`refusal.go`): `Refusal` gives `Code`, `Message`, `Kinds` (the type name of every detail, in order), and the decoded `Session`, `Import` and `MCP` details, `Marked` finds a code detail by its type with a constant for each code (`DetailConfigConsent`, `DetailAgentNeedsModel` and the others), and `RefusalOf` reports false for an error without a code. `pkg/rpcerr` does the same for any Go program with `Typed`, `Detail`, `Kinds` and `Marked`.

### 4.11 Managed programs

`PackageService` (`proto/icebath/packages/v1/packages.proto`) manages the programs and Python package sets that the server downloads, installs and runs on its computer, such as `node`, `git` or a feature's Python set, and lists the files that some features keep there, such as a tokenizer. The server does every operation itself. A client lists the programs, asks questions that change nothing, starts runs and follows what each run sends. `/programs` runs the same operations and answers in text.

#### Shared and per-profile state

All profiles in a settings folder share the installed programs, their pins, the Python sets' environments and the download caches: a program installs once, and a pin or an update moves it for every profile. Each profile keeps its own choices (the default programs it removed, and the programs and Python sets it uses), its last 30 runs and any older run still in progress, its last 20 failure logs, the Python environments that `Environment` prepares for it, and the Node folders its features track. `Remove` deletes a program's files only when no other profile uses it. `Pin`, `Update`, `Clean` and `Verify` with `repair` change what every profile uses, so a connection held to one profile is refused them.

#### Listing

`List{profile}` answers `programs`: every program, Python set and kept file, ordered by `feature`, then by `title` in any letter case. A `Program` has:

- `name`: the identifier every call and `/programs` take. A call matches a program name exactly. A Python set also answers to its aliases, and to its name with `-`, `_` and `.` in any mix and any letter case. A kept file's name works in `Install`, `Remove` and `Check`.
- `title`, `about` and `feature`: what it is called, what it does, and the title of the feature that uses it.
- `section`: the settings section key for that feature, empty when no section configures it or the server does not know that section. A client links the program to that section (Section 3), and `/settings <key>` shows it.
- `state` (below), and `unsupported`: why this computer cannot run it.
- `python`: true for a Python set. A set has packages instead of one version, so `Pin` only resets it to the build's packages.
- `version`, `pinned` and `build`: the installed version, the pin in force, and the version this build pins. `build` is empty for a program that follows the Termux repository on Android.
- `optional`, `default` and `removed`: installed only on demand or by name, installed with the required programs unless the profile removed it, and removed by the profile.
- `used`, `shared` and `needed_by`: the profile uses it (it is required, a default the profile kept, installed by name, or used by a feature), another profile uses it, and the titles of the installed programs and Python sets that need it, which keep it from being removed.
- `updated`: a Python set resolved to newer packages than the build pins.
- `provided`: the Nix package that installed icebath supplies the program, so the server does not install it.
- `kept` and `size`: files a feature keeps itself, which the feature downloads again after `Remove`, and their bytes on disk.
- `actions` and `note`: below.

| `state` | Meaning |
| --- | --- |
| `STATE_ABSENT` | Not installed. |
| `STATE_CURRENT` | Installed at its pin. Kept files are always current. |
| `STATE_OUTDATED` | Installed at another version or from other downloads than the pin, or a Python set built with older package versions. |
| `STATE_BROKEN` | Recorded as installed, but files it needs are missing, or its program file is not executable. |
| `STATE_UNSUPPORTED` | This computer cannot run any build of it, and `unsupported` says why. |

`actions` lists what the user can do to the program now, in the order a client offers it, worked out from the program's state and the profile's choices. Each `Action` has `verb`, `about` (one sentence without a final period) and `confirm`: a question a client asks before it acts, set when the action deletes files or changes the program for every profile. `note` is one sentence about the program's state that gives the `/programs` verb to run, empty when nothing needs doing. A client runs each verb with one call:

| `verb` | Call |
| --- | --- |
| `install` | `Install` with `names` set to the program's name |
| `check` | `Check` with that name |
| `update` | `Update` with that name |
| `pin` | `Pin{name, version}` with the version the user gives |
| `reset` | `Pin{name}` with `version` empty |
| `remove` | `Remove` with that name |
| `env` | `Env` with that name |

#### Questions that change nothing

`Updates` and `Verify` are long calls, and the other questions are prompt calls (Section 1.10). Every question but `Verify` is `NO_SIDE_EFFECTS`, and `Verify` is `IDEMPOTENT`.

- **Updates.** `Updates{profile, names}` asks upstream which programs have newer versions. With `names` empty it covers every pinned program in `List` that this computer supports, and `uv`, together with the outdated and broken Python sets, the Python packages that the profile's own Python environments require, and the profile's Node folders. Each `Newer` in `programs` has `name`, `pinned`, and either `newest` (with `rebuilt` set when upstream published the pinned version again with other downloads) or `failure`, the reason the lookup failed. `sets` gives the titles of the Python sets an update resolves again or reinstalls (every named set, or the outdated and broken sets), `environments` and `node` give the names of the Python and Node packages that an update upgrades, and `held` gives `name@version` for each Node package that the minimum release age (`packages.release_age`) keeps back.
- **Env.** `Env{names}` answers `env`: the environment variables that the named installed programs and their dependencies set, or that every installed pinned program sets when `names` is empty. `PATH` lists only their folders, joined with the server's path list separator. A name the server does not know, or a program that is not installed, adds nothing. The answer is the same for every profile.
- **History.** `History{profile}` answers in `runs` the profile's last 30 runs and any older run still in progress, newest first. A `Run` has `kind` (`KIND_INSTALL`, `KIND_REMOVE`, `KIND_CHECK`, `KIND_UPDATE`, `KIND_PIN` for a pin or a reset, or `KIND_CLEAN`), `started`, `finished` (unset while the run is in progress, and for a run cut short when its server process stopped), `running` (a live server process still runs the run), `ok`, `names` (the names in the request, empty when the run covered every program), `steps` in order (each a `Step` with `log_tail` empty), `warnings` and `refusal`. A run with `finished` unset and `running` false was cut short, and its `steps` say how far it got. `History` does not record `Environment` runs.
- **Log.** `Log{profile, path}` answers `text`: the whole failure log at `path`, a path from one of the profile's `Step.log` values, with invalid UTF-8 replaced by U+FFFD. A path outside the profile's program logs, a log the profile no longer keeps, and a log the server cannot read answer `not_found`.
- **Verify.** `Verify{profile, repair}` checks every pinned program against its pin and against the digest recorded when it was installed, without changing any program, and checks the shared uv cache, deleting its corrupt entries when `repair` is set. `programs` has one `Verified{name, verdict, version, detail, optional}` for each pinned program, internal programs included, and `optional` says that the program being absent or outdated does not fail the check. `cache` is the uv cache folder, `corrupt` lists the packages with corrupt cache entries left, `repaired` lists the packages whose corrupt entries `repair` deleted, and `cache_error` says why checking or repairing the cache failed. `ok` is true when no program is broken, tampered or unreadable, no required program is absent or outdated, and the cache has neither a corrupt entry nor an error.
- **Resolve.** `Resolve{profile, command, program}` reports where a command resolves for the profile, without installing or starting anything. An absolute path is checked as given. Otherwise the server checks the profile's `PATH` up to the first usable file, then the program store, where it checks `program`, or the program whose commands include `command` when `program` is empty, then the folders where tools install outside `PATH`: the icebath link folders, `~/.local/bin`, Homebrew's folders on macOS, `~/.cargo/bin`, the npm, Bun and Volta folders, the Windows per-user program folders, `/snap/bin` and the Flatpak export folders. `candidates` lists every place checked, in that order, each `Candidate{value, source, present, excluded}` with `source` `explicit`, `PATH`, `store` or `known_dir:<folder>`, and `excluded` set on a present file the server does not use, such as a file inside a Windows app package, which starts only through its app execution alias. `found` and `path` come from the first candidate that is present and not excluded. A `command` with a path separator that is not absolute is never found.

| `verdict` | Meaning |
| --- | --- |
| `VERDICT_OK` | Installed at its pin, it works, and its files match the recorded digest. A program built into a container image is `VERDICT_OK`, and `detail` says where it is. |
| `VERDICT_ABSENT` | Not installed. |
| `VERDICT_OUTDATED` | Installed at another version, or from downloads other than the pinned downloads. |
| `VERDICT_BROKEN` | Installed but its check fails, or its files are missing, or a program the container image bundles is missing. |
| `VERDICT_TAMPERED` | Its files no longer match the digest recorded at install time. |
| `VERDICT_UNREADABLE` | Its files cannot be read. |
| `VERDICT_UNSUPPORTED` | This computer cannot run any build of it. |
| `VERDICT_PROVIDED` | The Nix package that installed icebath supplies it. |
| `VERDICT_STAGED` | Recorded for this computer, and its files verify, but this computer's glibc is older than the build needs, so it cannot run them. |

| `found` | Where the first usable candidate is |
| --- | --- |
| `FOUND_EXPLICIT` | The absolute path given. |
| `FOUND_PATH` | On the profile's `PATH`. |
| `FOUND_STORE` | In the program store. |
| `FOUND_KNOWN_DIR` | In a folder where tools install outside `PATH`. |
| `FOUND_MISSING` | Nowhere, and `path` is empty. |

#### Runs

`Install`, `Remove`, `Check`, `Update`, `Pin`, `Clean` and `Environment` are runs: each streams `Event` messages from its start to its end. Every request takes `profile`, which defaults to the window's profile (`Icebath-Profile`) and then to the server's active profile.

| RPC | Fields | The run |
| --- | --- | --- |
| `Install` | `names`, `without`, `target`, `trust` | Installs the named programs and Python sets, reports a named kept file as already there, and records that the profile uses what it installed. With `names` empty it installs the required programs, skipping those the Nix package supplies, and fails when a required program is still missing or not at its pin, then installs each default the profile did not remove, one at a time, where a default that fails gives a warning instead of failing the run. `without` lists optional defaults to leave out of this and later default installs, and needs `names` empty. Installing such a program by name takes it back. `target` stages the named programs and their dependencies for another system, without recording them as installed. `trust` takes each installed program's recorded digest instead of hashing its files again. |
| `Remove` | `names`, required | Stops the profile's use of each name, and deletes the files when no other profile uses them. A default program is also marked removed, so later default installs skip it. A required program, a program that an installed program needs, and a program the container image pins stay, each with a `TONE_BAD` line, and the run fails. A kept file is deleted, and its feature downloads it again when it needs it. |
| `Check` | `names` | Checks each named program, Python set and kept file, and reinstalls a program or set that is broken, outdated or changed since it was installed, and a set whose modules no longer import. With `names` empty it checks every pinned program, where a missing required program is a failed step, checks every Python set, rebuilds the profile's broken Python environments, deletes corrupt cached Python downloads, and ends with the line "Everything works." when nothing failed. |
| `Update` | `names` | Looks up the newest version of each named program, pins it for every profile and installs it, and resolves each named Python set to newer compatible packages, reinstalling the set when it is installed. With `names` empty it pins every pinned program that has a newer version to that version for every profile, and installs the new version only for the programs installed on this computer, including broken ones. A program that is not installed gets only its new pin, with a `TONE_GOOD` line and a successful step that gives the version. Then the run reinstalls the outdated and broken Python sets, upgrades the profile's Python environments, and runs `npm update` in the profile's Node folders. A program the container image pins keeps its version. |
| `Pin` | `name`, required, and `version` | Pins the program to `version` for every profile, and reinstalls it when it is installed. An empty `version` resets a program to the build's pin, and a Python set to the build's packages, which is the only pin a set takes. Pinning `python` resolves the Python sets again for its minor version, and when that fails the previous pin comes back and the run fails. A `version` with spaces, an internal program and a program the container image pins are refused in a `TONE_BAD` line. On Android an empty `version` pins a Termux program to the repository's current version. |
| `Clean` | none | Deletes the store entries that no pin keeps, the pins kept for icebath installations that no longer exist, partial downloads older than 6 hours, the Termux repository indexes when no Termux program is installed, and Python environment generations older than 24 hours that are not selected, then prunes the uv cache. One line says how many downloads and environments it deleted and how many installed programs it kept. |
| `Environment` | `name`, required, and `sets`, `requirements`, `project`, `extras`, `groups` | Prepares or reuses an isolated Python environment for the profile and gives its interpreter in `done.result`. `name` starts with a letter or a digit, followed by letters, digits, `.`, `_` and `-`. The environment installs the named Python sets' requirements and the PEP 508 `requirements`, or with `project` the Python project's locked dependencies, from `pyproject.toml` and `uv.lock` in that folder on the server's computer, without the project itself, together with its `extras` and dependency `groups`. A change to these inputs, or to either project file, builds a new generation. An invalid `name`, an unknown set, `sets` or `requirements` beside `project`, and `extras` or `groups` without `project` end the run with `done.error`. The last line says "Python environment NAME is ready at PATH." |

A `target` is one of `win32-x64`, `win32-arm64`, `linux-x64`, `linux-arm64`, `linux-x64-musl`, `linux-arm64-musl`, `linux-arm64-bionic`, `darwin-x64`, `darwin-arm64`, `linux-arm-bionic`, `linux-x64-bionic` and `linux-x86-bionic`. Staging needs program names, and refuses an unknown target, this computer's own target, Python sets and `without`, each in a `TONE_BAD` line. An unknown name in any run is a `TONE_BAD` line, and the run fails.

#### Following a run

1. The client calls the RPC. A call the server refuses before the run starts (a guard, a missing field, a connection held to one profile, a profile that does not exist) ends without any event, with a code from Errors below.
2. The events come in the order the run makes them: lines, progress, step results, warnings and refusals. A `step` or a `warning` comes after the line that says the same in words.
3. One `done` ends the stream, and nothing follows it.

| Kind | Fields | What it is |
| --- | --- | --- |
| `line` | `Line{text, tone}` | One line of the run in words. `tone` is `TONE_STEP` (a step header), `TONE_GOOD` (a step or check that succeeded), `TONE_WARN` (a problem that did not stop the run), `TONE_BAD` (a failure), `TONE_DETAIL` (a detail, such as a path) or `TONE_UNSPECIFIED` (a plain line). |
| `progress` | `Progress{stage, program, done, total, text}` | Progress that replaces the progress before it. `stage` is `STAGE_STEP` (a labelled step, such as waiting for another install), `STAGE_DOWNLOAD` (`done` and `total` count bytes, at most one update every 100 milliseconds), `STAGE_UNPACK` or `STAGE_VERIFY`. `program` is the program or Python set, empty for a step that covers the whole run. `text` says the update in one line, such as "Downloading node: 42%, 12 MB of 29 MB", and an empty `text` clears the progress. |
| `step` | `Step{name, ok, detail, log, at, log_tail}` | One step's result, sent when the run records it: a program, a Python set, an environment, a Node folder, or a part of the store such as `Downloads` or `Python package cache`. `detail` is the version or the outcome for a success, and the reason for a failure. `log` is the failure log's path on the server's computer, which `Log` reads, and `log_tail` is its end: at most 30 lines from its last 8 KiB. |
| `warning` | text | A problem that did not fail the run: an optional default program that an `Install` with `names` empty could not install. |
| `refusal` | text | Why the run refused to install a program it needed but was not asked to install: downloads when needed (`packages.allow_lazy_installs`) are off, or nothing could approve the download. `History` keeps it in `Run.refusal`. |
| `done` | `Done{ok, error, result, failed}` | The end of the run (below). |

`done.ok` says whether the run did everything it was asked to do, and a run can succeed with warnings. When `ok` is false, `error` says why when no line said it, `failed` repeats every failed step with its `log_tail`, so a client that showed no `step` events still shows why, and the `TONE_BAD` lines say the rest. `result` is the value the run produced, which only `Environment` sets: the prepared environment's interpreter path.

Text in lines, steps, warnings, refusals and logs comes from the programs, their download sources and their tools, and the server does not take control characters out of it. `/programs` takes them out before it answers, and a client that shows such text does the same.

A stream that ends before `done` (the client closed it, the connection broke, or the server stopped) says nothing about how the run ended. The server writes the run's record when the run starts, again after each step, warning and refusal, and a last time when the run stops, also when its stream is gone. So `History` shows every run but `Environment` from its start: a run in progress has `running` set, a finished run has `finished` set and `ok` says whether it succeeded, and a run cut short when its server process stopped has neither `running` nor `finished`, and keeps the steps it recorded. A run that stops on a fault in icebath while the server keeps running ends as finished and not `ok`, with a failed step whose detail starts with "The run stopped unexpectedly". A client does not open a run's stream again (Section 4.6).

A client cancels a run by cancelling the call. The server then stops the run at its next check. A wait for a lock that another run keeps while it changes the program store, builds a Python environment or resolves Python sets ends at once, a download stops and keeps the bytes it fetched, which the next run that needs the file resumes, and a command the run started ends with its whole process tree. A run other than `Environment` keeps its recorded steps and its end in `History`.

Every run is `IDEMPOTENT`, none has a call class or `restartable`, and no request carries a `request_id` (Section 1.10). A client sends a run again only when the user asks. A run the user sends again does not redo finished work: an installed program that matches its pin and digest is kept, a removed program is reported as not installed, an unchanged Python environment comes back at once, and a second `Clean` finds nothing more to delete.

Runs never refuse each other. Every run that installs, removes, stages or deletes programs takes the program store's lock, which other profiles, and other icebath processes that use the same store, also take. A run that waits more than 2 seconds for it sends the progress text "Waiting for another icebath install to finish..." and keeps waiting until the lock is free or its call ends. A Python set or environment builds under its own lock, so a second run that needs it waits for the first, until its own call ends. Resolving Python sets again (an `Update` that names a set, or a `Pin` of `python`) and resetting a set take one lock for all sets, so they run one at a time. A pin that another process changed while the run worked fails the run with `done.error` "Another icebath process changed the NAME pin meanwhile. Try again." `Clean` skips a Python environment whose lock it cannot take within 10 seconds, and fails when its call ends during that wait.

#### Standing and guards

| RPC | Capability | A connection held to one profile |
| --- | --- | --- |
| `List`, `Updates`, `Env`, `History`, `Log`, `Resolve` | none | answered for its profile |
| `Verify` | none, and `protections:lower` with `repair` | refused with `repair` |
| `Install`, `Remove`, `Check`, `Environment` | `protections:lower` | answered for its profile |
| `Update`, `Pin`, `Clean` | `protections:lower` | refused |

On a ticketed connection, a call without a capability still needs an `interactive` ticket (Section 1.4). A caller that nothing proves the user started waits for `/confirm` before a guarded call runs. Every call is refused to a process the agent started, reads included, because none of these procedures is readable.

A connection held to one profile gets its ticket's profile in every empty `profile` field, and a request for another profile is refused (Section 1.4). It sees every program with its own profile's choices, and `shared` says that another profile uses a program without saying which. When it calls `Update`, `Pin`, `Clean`, or `Verify` with `repair`, the answer is `permission_denied` before anything runs, in a sentence that ends "Connect for the whole settings folder." `Verify` resolves the profile first, then refuses such a connection, then demands `protections:lower` under the name "Repairing the shared uv cache".

No call checks where its caller runs. A password connection from another computer has every capability and reaches every profile (Section 1.4), so it may make every call, and it reads paths on the server's computer in `Step.log`, `Log`, `Env`, `Resolve` and `Verify`.

#### Settings

| Key | `scope` | Default | What it does |
| --- | --- | --- | --- |
| `packages.allow_lazy_installs` | `SCOPE_PROFILE` | `true` | A feature that needs a missing program may download it after the user approves (below). When it is off, the download is refused, and the refusal says to turn the setting on, and for a program `List` shows, also to install it with `/programs install`. The environment variable `ICEBATH_LAZY_INSTALLS` overrides it. |
| `packages.release_age` | `SCOPE_PROFILE` | `14` days | Node package versions published fewer days ago are held back when features install Node packages and when `Update` updates the profile's Node folders. `0` turns the hold off. |
| `packages.release_exempt` | `SCOPE_PROFILE` | empty | Exact `name@version` entries, with several versions joined by `||`, that the hold lets through. After it updates the Node folders, `Update` drops each version that no tracked Node folder's lock has any more, and an entry left with no version. |
| `packages_path.link_programs` | `SCOPE_GLOBAL` | `false` | Links installed program commands into the icebath bin folder, so other programs find them. A container image always links them. |
| `packages_path.store_first` | `SCOPE_GLOBAL` | `false` | In the commands icebath runs, the program store's folders come ahead of the user's own `PATH` entries instead of after them, so the managed programs win over other copies. |
| `packages_downloads.mirrors` | `SCOPE_GLOBAL` | empty | Mirrors tried in order when a download's own source fails, each serving a file at `<mirror>/<sha256>`. Every download is checked against its pinned digest. |

`packages_path` and `packages_downloads` list their settings under the section `packages`, titled "Programs". A program's `section` links to the settings section of the feature that uses it.

#### Prompts while features work

A feature that needs a missing program while it works downloads it only after the user approves. A run of `PackageService` or `/programs` installs what it is asked for without asking. In a session the server asks with an approval (Section 2.5): `reason` is "Install NAME", `command` says what the download is (for a program: the name, the download size when the server knows it, and what the program does), and `keys` lists `install:NAME`, so a lasting answer covers that program's later downloads. With approvals off, or with `install:NAME` already allowed, nothing is asked. `SpeechService.Speak`, `Transcribe`, `Listen` and `InstallEngine` take `session` and `surface` to route this prompt, and report a declined program in `install` (Section 4.2). Without a session nothing can approve the download, and the feature fails with a sentence that says to install the program with `/programs install`.

When `node` installs on Linux but cannot load `libatomic.so.1`, the server installs the distribution's libatomic package once per server process, through `sudo` when it does not run as root. A `sudo` that needs a password takes the run's profile's `terminal.sudo_password` when it is set, then the password last answered for that profile outside a session, and otherwise asks with a sudo prompt for the run's profile, outside any session (`SudoService.Asks`, with `SudoAsk.profile` that profile and `SudoAsk.session` empty, Section 2.5).

#### `/programs`

`/programs` (Section 2.6) runs every operation above as text, for the call's profile, or for the `@profile` given before the verb, which the connection must reach. It is offered only to icebath's own clients (`local_only`), runs without a session, and is refused to a process the agent started. `help`, `-h`, `--help` or `?` answers its usage.

| Verb | Call |
| --- | --- |
| `list` or `ls`, or no verb | `List` |
| `show <program>`, or the program's name alone | `List`, for one program |
| `install [<program>...] [without <program>...] [for <target>] [trusted]` | `Install` with `names`, `without`, `target` and `trust` |
| `remove <program>...` or `uninstall` | `Remove` |
| `check [<program>...]` or `repair` | `Check` |
| `updates [<program>...]` | `Updates` |
| `update [<program>...]` or `upgrade` | `Update` |
| `pin <program> [<version>]` | `Pin` |
| `reset <program>` | `Pin` with `version` empty |
| `clean` | `Clean` |
| `history` or `runs` | `History` |
| `log [<path>]` | `Log`, at most the last 200 lines, for the last failed step that left a log when no path is given |
| `env [<program>...]` or `variables` | `Env` |
| `verify [repair]` | `Verify` |
| `resolve <command> [<program>]` or `which` | `Resolve` |
| `environment <name> [<set or requirement>...] [project <folder> [extras <extra>...] [groups <group>...]]` | `Environment` |

The verbs that change programs (`install`, `remove`, `check`, `update`, `pin`, `reset`, `clean`, `environment` and `verify repair`) are held like the RPCs: a chat app's sender is refused, the caller needs `protections:lower`, a caller that nothing proves the user started waits for `/confirm`, and `update`, `pin`, `reset`, `clean` and `verify repair` are refused to a connection held to one profile. `log`, `env`, `resolve` and `verify` show the server's files and folders, so they run only from an icebath client. A run answers with its lines, without its progress, and a failed run ends with a line that points to `/programs history` and `/programs log`. `list`, `show` and a program's name alone also send `UI_ACTION_KIND_OPEN_VIEW` with `target` `programs` and the argument as typed, and the bare command's listing asks the same view (Section 2.6).

#### Reports and other services

The doctor checks of managed programs are in the area `programs` (title "Programs"). Each finding's `ref` is `<check>/<key>`, and a repair runs only for a caller that may lower a protection (Section 1.4), never for a chat app's sender.

| Check | Title | Findings by key | Repair |
| --- | --- | --- | --- |
| `packages.programs` | Programs | For each program the profile uses or another program needs: `broken:<name>`, `outdated:<name>` and `unsupported:<name>` | `Check` of that program, for `broken` and `outdated` |
| `packages.path` | Programs on PATH | `lost:<name>` for a program the container image bundles that is missing, `unlinked:<problem>` for a command that could not be linked | links the commands again |
| `packages.commands` | Core commands | `commands:git`, `commands:rg` and `commands:node` when the command is not found, `commands:git-stub` for the macOS placeholder `git` | installs the managed program that provides the command |
| `packages.termux` (Android only) | Programs from Termux | `termux:<name>` for a program that failed to run, `termux-wanted:<name>`, `termux-stranded:<name>` | `Check` of that program, for `termux:<name>` |

A status report of depth `DEPTH_FULL` or `DEPTH_DEEP` adds rows to the section `tools`: `Programs` (how many programs are installed, broken or outdated, with a row for each installed program), `On PATH` (when linking is on or commands are linked), `Pinned by the image` (inside a container image) and `Termux` (on Android, when programs come from Termux). A report of depth `DEPTH_UNSPECIFIED` adds none of them. `LogsService` lists the profile's last three failure logs among its files, each titled "Failed step" and the file name, and the diagnostic report (`DebugService.Collect`) includes them.

The security audit (`SecurityService`) has the check `packages.store`, which finds a program store that other accounts can write or replace, and it checks the managed programs, the packages in the Python sets and in the profile's Python environments, and the profile's Node packages against known vulnerabilities. A vulnerability finding about one of them gives `/programs update <name>` in `slash`, or `/programs update` when no single program or Python set owns the package, and its repair runs `Update` with that name, or with `names` empty. For a connection held to one profile, and for an HTTP API request with a profile's API key, that repair fails with the sentence that ends "Connect for the whole settings folder."

`RunnerService.Services` lists the background service `programs`, titled "Programs on PATH": at start and every minute it links program commands onto `PATH` when linking is on, and installs the programs a container image bundles. A backup keeps the profile's choices, run history and tracked Node folders under the title "Programs chosen", snapshots included, and never the installed programs or the Python environments, which a restore does not overwrite. The uninstall plan lists "Package command links" and each "Package manager folder" among what an uninstall removes.

A client that offers its computer (Section 1.9) declares `computer_use` when it finds `cua-driver`. The Go package asks the server that serves the settings folder on the client's own computer `PackageService.Resolve{command: "cua-driver"}` for at most 2 seconds, takes `path` when it is a file, and otherwise looks for `cua-driver` on its own `PATH` (`DeviceOptions.Driver` in `device.go`). No picker kind lists managed programs (Section 3.4).

#### Errors

| Code | When |
| --- | --- |
| `invalid_argument` | `Remove` without `names`, `Pin` without `name` ("Give a program to pin."), `Environment` without `name` ("Give the environment a name.") or with nothing to install ("Give the Python sets, requirements, or locked project the environment installs."), and `Resolve` without `command` ("Give a command to resolve."). |
| `not_found` | A `profile` that does not exist. A program name that `Updates` or `Resolve` does not know ("Unknown program NAME. /programs lists the programs."). A `Log` path outside the profile's program logs, gone, or unreadable. |
| `permission_denied` | The guards and refusals above and in Section 1.4. |
| `failed_precondition` | `List`, `Updates`, `Verify` or `Resolve` stopped by a failure the server explains in a sentence, such as an unreadable choices file or a program store this account cannot write. |
| `unavailable` | The profile's remote settings store cannot be read. |
| `canceled`, `deadline_exceeded` | A call stopped or out of time before it answered, such as `Updates` or `Verify`, and a run whose call ended before its first event, such as during a `/confirm` wait (Section 4.10). |
| `unknown` | Any other failure in a call that is not a run (Section 4.10). |

Once a run has started, a failure never ends its stream with a code: it comes in `done`. `PackageService` errors come without details, so a client branches on the code (Section 4.10). For managed programs a Go client calls the generated client in `pkg/gen/icebath/packages/v1/packagesv1connect`, because the module root package exports none.

## 5. Catalog

Every service the server mounts and every RPC it serves. `python3 -I scripts/contract/catalog.py docs/FRONTEND_CONTRACT.md` writes this
section again from the `.proto` files, and a test fails when it and the server disagree.

<!-- catalog:begin -->

| Count | Number |
| --- | ---: |
| proto files | 92 |
| services | 92 |
| unary RPCs | 940 |
| server stream RPCs | 109 |
| client stream RPCs | 3 |
| bidirectional stream RPCs | 4 |
| RPCs | 1,056 |

| Service | File | RPCs |
| --- | --- | ---: |
| [`icebath.approvals.v1.ApprovalsService`](#icebathapprovalsv1approvalsservice) | `proto/icebath/approvals/v1/approvals.proto` | 8 |
| [`icebath.backup.v1.BackupService`](#icebathbackupv1backupservice) | `proto/icebath/backup/v1/backup.proto` | 15 |
| [`icebath.botdesktop.v1.DesktopService`](#icebathbotdesktopv1desktopservice) | `proto/icebath/botdesktop/v1/botdesktop.proto` | 12 |
| [`icebath.config.v1.ConfigService`](#icebathconfigv1configservice) | `proto/icebath/config/v1/config.proto` | 18 |
| [`icebath.debug.v1.DebugService`](#icebathdebugv1debugservice) | `proto/icebath/debug/v1/debug.proto` | 4 |
| [`icebath.diagnostics.v1.DiagnosticsService`](#icebathdiagnosticsv1diagnosticsservice) | `proto/icebath/diagnostics/v1/diagnostics.proto` | 3 |
| [`icebath.doctor.v1.DoctorClientService`](#icebathdoctorv1doctorclientservice) | `proto/icebath/doctor/v1/doctor.proto` | 2 |
| [`icebath.doctor.v1.DoctorService`](#icebathdoctorv1doctorservice) | `proto/icebath/doctor/v1/doctor.proto` | 3 |
| [`icebath.extensions.v1.ExtensionService`](#icebathextensionsv1extensionservice) | `proto/icebath/extensions/v1/extensions.proto` | 36 |
| [`icebath.extensions.v1.WidgetService`](#icebathextensionsv1widgetservice) | `proto/icebath/extensions/v1/widgets.proto` | 6 |
| [`icebath.gateway.access.v1.AccessService`](#icebathgatewayaccessv1accessservice) | `proto/icebath/gateway/access/v1/access.proto` | 8 |
| [`icebath.gateway.v1.GatewayService`](#icebathgatewayv1gatewayservice) | `proto/icebath/gateway/v1/gateway.proto` | 11 |
| [`icebath.install.v1.DaemonService`](#icebathinstallv1daemonservice) | `proto/icebath/install/v1/install.proto` | 8 |
| [`icebath.languages.v1.LanguageService`](#icebathlanguagesv1languageservice) | `proto/icebath/languages/v1/languages.proto` | 6 |
| [`icebath.logs.v1.LogsService`](#icebathlogsv1logsservice) | `proto/icebath/logs/v1/logs.proto` | 3 |
| [`icebath.machine.v1.MachineService`](#icebathmachinev1machineservice) | `proto/icebath/machine/v1/machine.proto` | 1 |
| [`icebath.memory.v1.MemoryService`](#icebathmemoryv1memoryservice) | `proto/icebath/memory/v1/memory.proto` | 12 |
| [`icebath.migrate.v1.MigrateService`](#icebathmigratev1migrateservice) | `proto/icebath/migrate/v1/migrate.proto` | 9 |
| [`icebath.monitoring.v1.MonitoringService`](#icebathmonitoringv1monitoringservice) | `proto/icebath/monitoring/v1/monitoring.proto` | 5 |
| [`icebath.packages.v1.PackageService`](#icebathpackagesv1packageservice) | `proto/icebath/packages/v1/packages.proto` | 14 |
| [`icebath.pause.v1.PauseService`](#icebathpausev1pauseservice) | `proto/icebath/pause/v1/pause.proto` | 4 |
| [`icebath.peers.v1.PeersService`](#icebathpeersv1peersservice) | `proto/icebath/peers/v1/peers.proto` | 11 |
| [`icebath.plugins.agent.v1.AgentService`](#icebathpluginsagentv1agentservice) | `proto/icebath/plugins/agent/v1/agent.proto` | 94 |
| [`icebath.plugins.batch.v1.BatchService`](#icebathpluginsbatchv1batchservice) | `proto/icebath/plugins/batch/v1/batch.proto` | 8 |
| [`icebath.plugins.bitwarden.v1.BitwardenService`](#icebathpluginsbitwardenv1bitwardenservice) | `proto/icebath/plugins/bitwarden/v1/bitwarden.proto` | 5 |
| [`icebath.plugins.bots.v1.BotsService`](#icebathpluginsbotsv1botsservice) | `proto/icebath/plugins/bots/v1/bots.proto` | 20 |
| [`icebath.plugins.browser.v1.BrowserService`](#icebathpluginsbrowserv1browserservice) | `proto/icebath/plugins/browser/v1/browser.proto` | 8 |
| [`icebath.plugins.camofox.v1.CamofoxService`](#icebathpluginscamofoxv1camofoxservice) | `proto/icebath/plugins/camofox/v1/camofox.proto` | 2 |
| [`icebath.plugins.checkpoints.v1.CheckpointService`](#icebathpluginscheckpointsv1checkpointservice) | `proto/icebath/plugins/checkpoints/v1/checkpoints.proto` | 7 |
| [`icebath.plugins.codexappserver.v1.CodexAppService`](#icebathpluginscodexappserverv1codexappservice) | `proto/icebath/plugins/codexappserver/v1/codexappserver.proto` | 7 |
| [`icebath.plugins.computeruse.v1.ComputerUseService`](#icebathpluginscomputerusev1computeruseservice) | `proto/icebath/plugins/computeruse/v1/computeruse.proto` | 5 |
| [`icebath.plugins.connector.v1.ConnectorService`](#icebathpluginsconnectorv1connectorservice) | `proto/icebath/plugins/connector/v1/connector.proto` | 5 |
| [`icebath.plugins.cron.v1.CronService`](#icebathpluginscronv1cronservice) | `proto/icebath/plugins/cron/v1/cron.proto` | 28 |
| [`icebath.plugins.curator.v1.CuratorService`](#icebathpluginscuratorv1curatorservice) | `proto/icebath/plugins/curator/v1/curator.proto` | 19 |
| [`icebath.plugins.design.v1.DesignService`](#icebathpluginsdesignv1designservice) | `proto/icebath/plugins/design/v1/design.proto` | 5 |
| [`icebath.plugins.device.v1.DeviceService`](#icebathpluginsdevicev1deviceservice) | `proto/icebath/plugins/device/v1/device.proto` | 1 |
| [`icebath.plugins.diskcleanup.v1.DiskCleanupService`](#icebathpluginsdiskcleanupv1diskcleanupservice) | `proto/icebath/plugins/diskcleanup/v1/diskcleanup.proto` | 7 |
| [`icebath.plugins.egress.v1.EgressService`](#icebathpluginsegressv1egressservice) | `proto/icebath/plugins/egress/v1/egress.proto` | 7 |
| [`icebath.plugins.generate.v1.GenerateService`](#icebathpluginsgeneratev1generateservice) | `proto/icebath/plugins/generate/v1/generate.proto` | 7 |
| [`icebath.plugins.googlemeet.v1.MeetService`](#icebathpluginsgooglemeetv1meetservice) | `proto/icebath/plugins/googlemeet/v1/googlemeet.proto` | 10 |
| [`icebath.plugins.hooks.v1.HooksService`](#icebathpluginshooksv1hooksservice) | `proto/icebath/plugins/hooks/v1/hooks.proto` | 19 |
| [`icebath.plugins.kanban.v1.KanbanService`](#icebathpluginskanbanv1kanbanservice) | `proto/icebath/plugins/kanban/v1/kanban.proto` | 58 |
| [`icebath.plugins.langfuse.v1.LangfuseService`](#icebathpluginslangfusev1langfuseservice) | `proto/icebath/plugins/langfuse/v1/langfuse.proto` | 5 |
| [`icebath.plugins.lines.v1.LineService`](#icebathpluginslinesv1lineservice) | `proto/icebath/plugins/lines/v1/lines.proto` | 2 |
| [`icebath.plugins.llamacpp.v1.LocalModelsService`](#icebathpluginsllamacppv1localmodelsservice) | `proto/icebath/plugins/llamacpp/v1/llamacpp.proto` | 26 |
| [`icebath.plugins.loops.v1.LoopsService`](#icebathpluginsloopsv1loopsservice) | `proto/icebath/plugins/loops/v1/loops.proto` | 9 |
| [`icebath.plugins.lsp.v1.LspService`](#icebathpluginslspv1lspservice) | `proto/icebath/plugins/lsp/v1/lsp.proto` | 8 |
| [`icebath.plugins.mcp.v1.McpService`](#icebathpluginsmcpv1mcpservice) | `proto/icebath/plugins/mcp/v1/mcp.proto` | 35 |
| [`icebath.plugins.messaging.v1.MessagingService`](#icebathpluginsmessagingv1messagingservice) | `proto/icebath/plugins/messaging/v1/messaging.proto` | 3 |
| [`icebath.plugins.nemorelay.v1.NemoRelayService`](#icebathpluginsnemorelayv1nemorelayservice) | `proto/icebath/plugins/nemorelay/v1/nemorelay.proto` | 9 |
| [`icebath.plugins.onepassword.v1.OnePasswordService`](#icebathpluginsonepasswordv1onepasswordservice) | `proto/icebath/plugins/onepassword/v1/onepassword.proto` | 4 |
| [`icebath.plugins.pet.v1.PetService`](#icebathpluginspetv1petservice) | `proto/icebath/plugins/pet/v1/pet.proto` | 19 |
| [`icebath.plugins.projects.v1.ProjectService`](#icebathpluginsprojectsv1projectservice) | `proto/icebath/plugins/projects/v1/projects.proto` | 19 |
| [`icebath.plugins.relay.v1.RelayService`](#icebathpluginsrelayv1relayservice) | `proto/icebath/plugins/relay/v1/relay.proto` | 6 |
| [`icebath.plugins.rooms.v1.RoomsService`](#icebathpluginsroomsv1roomsservice) | `proto/icebath/plugins/rooms/v1/rooms.proto` | 30 |
| [`icebath.plugins.securityguidance.v1.SecurityGuidanceService`](#icebathpluginssecurityguidancev1securityguidanceservice) | `proto/icebath/plugins/securityguidance/v1/securityguidance.proto` | 5 |
| [`icebath.plugins.skills.v1.SkillsService`](#icebathpluginsskillsv1skillsservice) | `proto/icebath/plugins/skills/v1/skills.proto` | 33 |
| [`icebath.plugins.slack.v1.SlackService`](#icebathpluginsslackv1slackservice) | `proto/icebath/plugins/slack/v1/slack.proto` | 2 |
| [`icebath.plugins.spotify.v1.SpotifyService`](#icebathpluginsspotifyv1spotifyservice) | `proto/icebath/plugins/spotify/v1/spotify.proto` | 9 |
| [`icebath.plugins.teamspipeline.v1.TeamsPipelineService`](#icebathpluginsteamspipelinev1teamspipelineservice) | `proto/icebath/plugins/teamspipeline/v1/teamspipeline.proto` | 8 |
| [`icebath.plugins.verify.v1.VerifyService`](#icebathpluginsverifyv1verifyservice) | `proto/icebath/plugins/verify/v1/verify.proto` | 2 |
| [`icebath.plugins.web.v1.WebService`](#icebathpluginswebv1webservice) | `proto/icebath/plugins/web/v1/web.proto` | 2 |
| [`icebath.plugins.webhooks.v1.WebhooksService`](#icebathpluginswebhooksv1webhooksservice) | `proto/icebath/plugins/webhooks/v1/webhooks.proto` | 9 |
| [`icebath.plugins.workspace.v1.WorkspaceService`](#icebathpluginsworkspacev1workspaceservice) | `proto/icebath/plugins/workspace/v1/workspace.proto` | 8 |
| [`icebath.plugins.worktrees.v1.WorktreeService`](#icebathpluginsworktreesv1worktreeservice) | `proto/icebath/plugins/worktrees/v1/worktrees.proto` | 13 |
| [`icebath.profile.v1.ProfileService`](#icebathprofilev1profileservice) | `proto/icebath/profile/v1/profile.proto` | 24 |
| [`icebath.prompt.v1.PromptService`](#icebathpromptv1promptservice) | `proto/icebath/prompt/v1/prompt.proto` | 2 |
| [`icebath.provider.v1.ProviderService`](#icebathproviderv1providerservice) | `proto/icebath/provider/v1/provider.proto` | 39 |
| [`icebath.proxy.v1.SignInProxyService`](#icebathproxyv1signinproxyservice) | `proto/icebath/proxy/v1/proxy.proto` | 4 |
| [`icebath.references.v1.ReferencesService`](#icebathreferencesv1referencesservice) | `proto/icebath/references/v1/references.proto` | 5 |
| [`icebath.remote.v1.RemoteService`](#icebathremotev1remoteservice) | `proto/icebath/remote/v1/remote.proto` | 4 |
| [`icebath.runner.v1.RunnerService`](#icebathrunnerv1runnerservice) | `proto/icebath/runner/v1/runner.proto` | 17 |
| [`icebath.secrets.v1.SecretService`](#icebathsecretsv1secretservice) | `proto/icebath/secrets/v1/secrets.proto` | 9 |
| [`icebath.security.v1.SecurityService`](#icebathsecurityv1securityservice) | `proto/icebath/security/v1/security.proto` | 4 |
| [`icebath.server.v1.ServerService`](#icebathserverv1serverservice) | `proto/icebath/server/v1/server.proto` | 10 |
| [`icebath.sessions.v1.SessionService`](#icebathsessionsv1sessionservice) | `proto/icebath/sessions/v1/sessions.proto` | 42 |
| [`icebath.setup.v1.ChatAppsService`](#icebathsetupv1chatappsservice) | `proto/icebath/setup/v1/chatapps.proto` | 3 |
| [`icebath.setup.v1.SetupService`](#icebathsetupv1setupservice) | `proto/icebath/setup/v1/setup.proto` | 10 |
| [`icebath.shellpath.v1.ShellPathService`](#icebathshellpathv1shellpathservice) | `proto/icebath/shellpath/v1/shellpath.proto` | 2 |
| [`icebath.slash.v1.SlashService`](#icebathslashv1slashservice) | `proto/icebath/slash/v1/slash.proto` | 3 |
| [`icebath.speech.v1.SpeechService`](#icebathspeechv1speechservice) | `proto/icebath/speech/v1/speech.proto` | 26 |
| [`icebath.speech.v1.VoiceService`](#icebathspeechv1voiceservice) | `proto/icebath/speech/v1/voice.proto` | 9 |
| [`icebath.status.v1.StatusClientService`](#icebathstatusv1statusclientservice) | `proto/icebath/status/v1/status.proto` | 2 |
| [`icebath.status.v1.StatusService`](#icebathstatusv1statusservice) | `proto/icebath/status/v1/status.proto` | 3 |
| [`icebath.terminal.v1.BackendService`](#icebathterminalv1backendservice) | `proto/icebath/terminal/v1/terminal.proto` | 3 |
| [`icebath.terminal.v1.ProcessService`](#icebathterminalv1processservice) | `proto/icebath/terminal/v1/terminal.proto` | 5 |
| [`icebath.terminal.v1.SudoService`](#icebathterminalv1sudoservice) | `proto/icebath/terminal/v1/terminal.proto` | 2 |
| [`icebath.tools.v1.ToolService`](#icebathtoolsv1toolservice) | `proto/icebath/tools/v1/tools.proto` | 6 |
| [`icebath.trajectories.v1.TrajectoriesService`](#icebathtrajectoriesv1trajectoriesservice) | `proto/icebath/trajectories/v1/trajectories.proto` | 10 |
| [`icebath.uninstall.v1.UninstallService`](#icebathuninstallv1uninstallservice) | `proto/icebath/uninstall/v1/uninstall.proto` | 2 |
| [`icebath.update.v1.UpdateService`](#icebathupdatev1updateservice) | `proto/icebath/update/v1/update.proto` | 14 |
| [`icebath.vault.v1.VaultService`](#icebathvaultv1vaultservice) | `proto/icebath/vault/v1/vault.proto` | 9 |

### `icebath.approvals.v1.ApprovalsService`

`proto/icebath/approvals/v1/approvals.proto`

Command approval rules of a profile: the allowlist, the approval mode of the profile and of each session, suggestions from past approvals, and a dry run of the rules against a command. What loosens the rules (Allow, Change, Mode, Skip) is held to the user's own standing: an agent process never calls it, and a program not known to be the user's waits for the user's word.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.approvals.v1.ApprovalsService/Test` | `TestRequest` | `TestResponse` | `IDEMPOTENT` | prompt | no | Evaluates the approval rules, the self-protection guard included, for a command without running it. |
| `/icebath.approvals.v1.ApprovalsService/Suggest` | `SuggestRequest` | `SuggestResponse` | `NO_SIDE_EFFECTS` | prompt | no | Proposes allowlist entries from the risky commands the user approved most often in the session history. |
| `/icebath.approvals.v1.ApprovalsService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the allowlist entries, the risky action kinds, the profile's and the session's approval modes, and the modes a session may take. |
| `/icebath.approvals.v1.ApprovalsService/Allow` | `AllowRequest` | `AllowResponse` | `IDEMPOTENT` | long | no | Adds entries to the allowlist. |
| `/icebath.approvals.v1.ApprovalsService/Disallow` | `DisallowRequest` | `DisallowResponse` | `IDEMPOTENT` | prompt | no | Removes entries from the allowlist, and fails when none of them is on it. |
| `/icebath.approvals.v1.ApprovalsService/Change` | `ChangeRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Replaces an existing allowlist entry with a new command or pattern. |
| `/icebath.approvals.v1.ApprovalsService/Mode` | `ModeRequest` | `ModeResponse` | `IDEMPOTENT` | long | no | Sets the approval mode of the profile, which every session follows unless it has a mode of its own. |
| `/icebath.approvals.v1.ApprovalsService/Skip` | `SkipRequest` | `SkipResponse` | `IDEMPOTENT` | long | no | Sets a session's own approval mode, or turns approval prompts off or on for it. |

### `icebath.backup.v1.BackupService`

`proto/icebath/backup/v1/backup.proto`

Installation backup service for signed profile archives, quick snapshots, verification, restoration, and database checks.

Every text this service sends that can carry a name an archive chose (member names, the paths members map to, a manifest's ID, version, host or key, and every sentence built around one) is one line with no escape sequences, control characters, bidirectional controls or hidden tags, because an archive can come from anywhere. The fields that name a file on the server's computer for a later call (Archive.path, Parked.path, Parked.staged) are sent as they are, and a client removes control characters before it shows them.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.backup.v1.BackupService/Archives` | `ArchivesRequest` | `ArchivesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists archives in the archive directory (newest first), along with storage location and schedule status. |
| `/icebath.backup.v1.BackupService/Create` | `CreateRequest` | stream `Event` | `IDEMPOTENCY_UNKNOWN` | stream | no | Creates a full signed backup archive, streaming progress events and ending with the resulting archive. |
| `/icebath.backup.v1.BackupService/Verify` | `VerifyRequest` | stream `Event` | `NO_SIDE_EFFECTS` | stream | no | Verifies an archive, an upload or a snapshot: its signature, file digests, and database integrity. |
| `/icebath.backup.v1.BackupService/Restore` | `RestoreRequest` | stream `Event` | `IDEMPOTENCY_UNKNOWN` | stream | no | Restores an archive, an upload or a snapshot into the current installation after taking a safety snapshot of overwritten files. |
| `/icebath.backup.v1.BackupService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Deletes a backup archive created by icebath. |
| `/icebath.backup.v1.BackupService/Prune` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | prompt | no | Deletes the oldest archives exceeding the retention count. |
| `/icebath.backup.v1.BackupService/Snapshots` | `SnapshotsRequest` | `SnapshotsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists quick snapshots, newest first. |
| `/icebath.backup.v1.BackupService/Snapshot` | `SnapshotRequest` | `SnapshotResponse` | `IDEMPOTENT` | long | no | Creates a quick snapshot of all profiles and shared state. |
| `/icebath.backup.v1.BackupService/RemoveSnapshot` | `RemoveSnapshotRequest` | `RemoveSnapshotResponse` | `IDEMPOTENT` | prompt | no | Deletes a snapshot. |
| `/icebath.backup.v1.BackupService/PruneSnapshots` | `PruneSnapshotsRequest` | `PruneSnapshotsResponse` | `IDEMPOTENT` | prompt | no | Deletes the oldest snapshots exceeding the retention count. |
| `/icebath.backup.v1.BackupService/Contents` | `ContentsRequest` | `ContentsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Previews the parts and sizes that a full backup would currently include. |
| `/icebath.backup.v1.BackupService/Check` | `CheckRequest` | stream `Event` | `IDEMPOTENCY_UNKNOWN` | stream | no | Checks feature databases for corruption and optionally repairs them from the newest valid snapshot. |
| `/icebath.backup.v1.BackupService/Download` | `DownloadRequest` | stream `DownloadResponse` | `NO_SIDE_EFFECTS` | stream | no | Sends an archive on the server's computer to the client, so a client elsewhere keeps an archive it made. |
| `/icebath.backup.v1.BackupService/Upload` | stream `UploadRequest` | `UploadResponse` | `IDEMPOTENT` | stream | no | Stores an archive a client sends from its own computer, so a client elsewhere restores an archive it holds. |
| `/icebath.backup.v1.BackupService/UploadPart` | `UploadPartRequest` | `UploadResponse` | `IDEMPOTENT` | long | no | Stores an archive a client sends in unary calls, for a client that cannot send a client stream (a browser), with the limits and the life Upload gives an upload. |

### `icebath.botdesktop.v1.DesktopService`

`proto/icebath/botdesktop/v1/botdesktop.proto`

Each profile's agent desktop: a hidden desktop where the agent opens programs and clicks around. It runs on the server's computer or in the agent's command sandbox. DesktopService starts and stops it, moves its control lease between a viewer and the agent, captures screenshots, installs its packages, moves the sandbox to an image with a desktop, streams its state, and bridges a viewer to its RFB connection. A viewer is an ID a client chooses, and an empty viewer in Status, Watch, Take, Release, ViewOpen and Observe means the calling window (its Icebath-Window header).

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.botdesktop.v1.DesktopService/Status` | `StatusRequest` | `Screen` | `IDEMPOTENT` | long | no | Returns the desktop's state and the verbs that apply to it now for the viewer. |
| `/icebath.botdesktop.v1.DesktopService/Start` | `StartRequest` | `Screen` | `IDEMPOTENT` | long | no | Starts the desktop unless it runs already, and returns its state. |
| `/icebath.botdesktop.v1.DesktopService/Stop` | `StopRequest` | `StopReply` | `IDEMPOTENT` | long | no | Gives control back to the agent and stops the desktop. |
| `/icebath.botdesktop.v1.DesktopService/Thumbnail` | `ThumbnailRequest` | `ThumbnailReply` | `IDEMPOTENT` | long | no | Captures a screenshot of the running desktop into the profile's image cache. |
| `/icebath.botdesktop.v1.DesktopService/Take` | `TakeRequest` | `Lease` | `IDEMPOTENT` | prompt | no | Gives a viewer control of the desktop, and the agent pauses its desktop actions until control returns. |
| `/icebath.botdesktop.v1.DesktopService/Release` | `ReleaseRequest` | `Lease` | `IDEMPOTENT` | prompt | no | Gives control back to the agent for the viewer that holds it, or for whoever holds it when force is set. |
| `/icebath.botdesktop.v1.DesktopService/Install` | `InstallRequest` | stream `InstallEvent` | `IDEMPOTENT` | stream | no | Installs the desktop packages on the server's computer with its package manager, for a client on that computer only. |
| `/icebath.botdesktop.v1.DesktopService/Password` | `PasswordRequest` | `PasswordReply` | `IDEMPOTENT` | prompt | no | Answers a running install's sudo password ask, or cancels the install with an empty password. |
| `/icebath.botdesktop.v1.DesktopService/Switch` | `SwitchRequest` | `SwitchReply` | `IDEMPOTENT` | long | no | Moves the sandbox to the image with a desktop, or keeps its image without one, while a switch is pending (Screen.image_switch). |
| `/icebath.botdesktop.v1.DesktopService/Watch` | `WatchRequest` | stream `Screen` | `IDEMPOTENT` | stream | no | Streams the desktop's state: the state now, then the whole state again after every change to the desktop or to its control lease. |
| `/icebath.botdesktop.v1.DesktopService/View` | stream `ViewInput` | stream `ViewOutput` | `IDEMPOTENCY_UNKNOWN` | stream | no | Bridges a viewer to the desktop's RFB connection. |
| `/icebath.botdesktop.v1.DesktopService/Observe` | `ObserveRequest` | `ObserveReply` | `IDEMPOTENT` | long | no | Issues a single-use ticket, valid for 30 seconds, that lets one viewer open the WebSocket viewer route to a running desktop. |

### `icebath.config.v1.ConfigService`

`proto/icebath/config/v1/config.proto`

The settings of a profile: their schema, values, rules, search and files. They are the harness's own settings: a client program keeps its own settings itself.

Keys. A setting key is the dotted path of its section and its own name, such as agent.max_steps. A segment that holds a dot of its own writes it as "\\.", and a key names the entry of a table setting by its name after the table key, then a declared field of that entry after the name: providers.openai.base_url, api.prod\\.eu.client_id. Declared segments match without regard to letter case, and an entry name matches exactly unless the table's Entry.ignore_case is set.

Values. Set, SetAll and Validate take a value as single-line YAML. Text is sent quoted ('yes' or "on" stay text, an unquoted yes is a toggle), "null" resets the key to its default, '' stores empty text, a list is a flow list ([a, b]), and a table or an entry is a flow mapping ({name: {field: 1}}). A secret that comes back as the mask (ListResponse.mask) keeps the stored secret, and ${NAME} references are kept as written. Put and Validate.text take typed text instead, which the server parses by the setting's kind: a list may be words or lines, a number may carry its unit (2GiB, 50%, 90s).

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.config.v1.ConfigService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the groups, sections and settings of a profile, with each value as written, where it comes from, and the rules it takes, the titles of the scopes, and the facts about the section tree: where each setting is listed (Setting.place), whether it is changed, which setting's picker sets it (Setting.covered_by), and the area, the counts and the trail of each section. |
| `/icebath.config.v1.ConfigService/Get` | `GetRequest` | `GetResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns one setting, or one declared field of a table entry, as List describes it, with its place, changed and covered_by. |
| `/icebath.config.v1.ConfigService/Set` | `SetRequest` | `SetResponse` | `IDEMPOTENT` | long | no | Saves a single-line YAML value to a setting, a table entry, a field of an entry, every setting of a section at once (a mapping), or a variable of the profile .env file. |
| `/icebath.config.v1.ConfigService/SetAll` | `SetAllRequest` | `SetAllResponse` | `IDEMPOTENT` | long | no | Saves several keys in one write: every value passes the rules Set applies, and nothing is saved when one is refused. |
| `/icebath.config.v1.ConfigService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | long | no | Renames an entry of a table setting, keeping every field of the entry, its secrets included. |
| `/icebath.config.v1.ConfigService/Validate` | `ValidateRequest` | `ValidateResponse` | `IDEMPOTENT` | prompt | no | Checks a value, typed text or a new entry name the way Set, Put or Rename would, and writes nothing. |
| `/icebath.config.v1.ConfigService/Find` | `FindRequest` | `FindResponse` | `NO_SIDE_EFFECTS` | prompt | no | Searches the sections and settings of a profile for words: sections first, then an exact title, a title that holds the words, a description that holds them, then the rest. |
| `/icebath.config.v1.ConfigService/Options` | `OptionsRequest` | `OptionsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the choices for a setting or for a picker kind: the values the setting holds that nothing else lists, the options the setting declares, and the choices of the feature that owns the picker kind. |
| `/icebath.config.v1.ConfigService/Value` | `ValueRequest` | `ValueResponse` | `NO_SIDE_EFFECTS` | prompt | no | Resolved value of a setting key, an arbitrary config key, or a profile environment variable. |
| `/icebath.config.v1.ConfigService/Put` | `PutRequest` | `PutResponse` | `IDEMPOTENT` | long | no | Saves typed text to a setting, an entry, a field of one, a section or a variable of the profile .env file, parsing it by the setting's kind and checking it by every rule Set applies. |
| `/icebath.config.v1.ConfigService/Unset` | `UnsetRequest` | `UnsetResponse` | `IDEMPOTENT` | long | no | Removes a setting value or a variable from the profile .env file. |
| `/icebath.config.v1.ConfigService/Files` | `FilesRequest` | `FilesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Config file paths, administrator-managed settings, and active config sources. |
| `/icebath.config.v1.ConfigService/Check` | `CheckRequest` | `CheckResponse` | `NO_SIDE_EFFECTS` | prompt | no | Checks required and optional variables and reports inactive or stray settings. |
| `/icebath.config.v1.ConfigService/Show` | `ShowRequest` | `ShowResponse` | `NO_SIDE_EFFECTS` | prompt | no | Summary of a profile's keys, chat platforms and skill values. |
| `/icebath.config.v1.ConfigService/Read` | `ReadRequest` | `ReadResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads the raw text of a settings file or of the profile .env file, with the value of each secret variable masked. |
| `/icebath.config.v1.ConfigService/Write` | `WriteRequest` | `WriteResponse` | `IDEMPOTENT` | long | no | Writes the raw text of a settings file or of the profile .env file. |
| `/icebath.config.v1.ConfigService/Seed` | `SeedRequest` | `SeedResponse` | `IDEMPOTENT` | long | no | Creates a missing profile settings file populated with commented-out defaults and descriptions, or a missing profile .env file. |
| `/icebath.config.v1.ConfigService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the value of every key once, as the watch starts, then the keys whose values changed whenever any client or manual file edit modifies them. |

### `icebath.debug.v1.DebugService`

`proto/icebath/debug/v1/debug.proto`

Debug reports a person shares with support: the allowlisted summary or the masked full report, the paste services they go to, and the pastes still online.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.debug.v1.DebugService/Collect` | `CollectRequest` | `CollectResponse` | `IDEMPOTENT` | long | no | Collects a debug report for the profile, stores it under a share token, and returns the user disclosure notice. |
| `/icebath.debug.v1.DebugService/Share` | `ShareRequest` | `ShareResponse` | `IDEMPOTENT` | long | no | Uploads the collected report parts for a token to the first available paste service. |
| `/icebath.debug.v1.DebugService/Delete` | `DeleteRequest` | `DeleteResponse` | `IDEMPOTENT` | long | no | Deletes shared pastes by address. |
| `/icebath.debug.v1.DebugService/Pending` | `PendingRequest` | `PendingResponse` | `IDEMPOTENT` | long | no | Lists shared pastes scheduled for deletion. |

### `icebath.diagnostics.v1.DiagnosticsService`

`proto/icebath/diagnostics/v1/diagnostics.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.diagnostics.v1.DiagnosticsService/HeapDump` | `HeapDumpRequest` | `HeapDumpResponse` | `IDEMPOTENT` | prompt | no | Writes a post-collection heap profile and a memory facts file for this process to the dump folder. |
| `/icebath.diagnostics.v1.DiagnosticsService/Dumps` | `DumpsRequest` | `DumpsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the memory dumps saved in the dump folder, newest first. |
| `/icebath.diagnostics.v1.DiagnosticsService/CpuProfile` | `CpuProfileRequest` | `CpuProfileResponse` | `IDEMPOTENT` | long | no | Records the CPU use of this process and writes a pprof profile plus a text summary of the busiest functions. |

### `icebath.doctor.v1.DoctorClientService`

`proto/icebath/doctor/v1/doctor.proto`

Checks a server asks the calling client program to run in its own process, for facts only that program can see: its permissions, its rendering, its own version and its connection. A client that declared the doctor request kind keeps Asks open. Every Checks, Run and Dismiss call that the server serves for that client's window, /doctor included, then asks it for its checks and merges them into the report, and a repair goes back to the client the same way. A client check named like a server check, or with an invalid name, title or area, is refused, and a client that sends an error or does not answer in time shows as one failing finding under the check client.checks.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.doctor.v1.DoctorClientService/Asks` | `AsksRequest` | stream `Ask` | `IDEMPOTENT` | stream | no | Streams the asks the server sends the calling client for as long as the client keeps the stream open. |
| `/icebath.doctor.v1.DoctorClientService/Answer` | `AnswerRequest` | `AnswerResponse` | `IDEMPOTENT` | prompt | no | Returns the plan and results of the checks an Ask asked the calling client to run, with the repairs it made. |

### `icebath.doctor.v1.DoctorService`

`proto/icebath/doctor/v1/doctor.proto`

Diagnostics service that inspects the installation, reports findings with remediation steps, and runs repairs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.doctor.v1.DoctorService/Checks` | `ChecksRequest` | `ChecksResponse` | `NO_SIDE_EFFECTS` | long | no | Lists all scheduled checks in report order without executing them. |
| `/icebath.doctor.v1.DoctorService/Run` | `RunRequest` | stream `RunResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Runs diagnostic checks, streaming the execution plan, individual check results, and the final summary. |
| `/icebath.doctor.v1.DoctorService/Dismiss` | `DismissRequest` | `DismissResponse` | `IDEMPOTENT` | long | no | Dismisses a finding so future reports leave it out of their counts, or restores it. |

### `icebath.extensions.v1.ExtensionService`

`proto/icebath/extensions/v1/extensions.proto`

Manages profile and project extensions, catalog discovery, security reviews, packs, and validation. WidgetService serves the widgets extensions bring.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.extensions.v1.ExtensionService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists all extensions installed in the profile directory with their status and registered capabilities, ordered by title without regard to case, then by name. |
| `/icebath.extensions.v1.ExtensionService/Catalog` | `CatalogRequest` | `CatalogResponse` | `NO_SIDE_EFFECTS` | long | no | Lists catalog entries available to the profile, grouped by category in the order of the catalog's categories with installable entries first in each, and recently removed entries. |
| `/icebath.extensions.v1.ExtensionService/Inspect` | `InspectRequest` | `Review` | `IDEMPOTENT` | long | no | Fetches an extension source for inspection without installing it, returning its contents and requested permissions. |
| `/icebath.extensions.v1.ExtensionService/Update` | `UpdateRequest` | `Review` | `IDEMPOTENT` | long | no | Re-fetches an installed extension from its origin for an update review. |
| `/icebath.extensions.v1.ExtensionService/Install` | `InstallRequest` | `InstallResponse` | `IDEMPOTENT` | long | no | Installs a previously inspected extension by its review token. |
| `/icebath.extensions.v1.ExtensionService/Cancel` | `CancelRequest` | `CancelResponse` | `IDEMPOTENT` | prompt | no | Discards a pending extension review. |
| `/icebath.extensions.v1.ExtensionService/Turn` | `TurnRequest` | `TurnResponse` | `IDEMPOTENT` | long | no | Enables or disables an extension for the profile. |
| `/icebath.extensions.v1.ExtensionService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Uninstalls an extension, optionally deleting its data and settings when purge is true. |
| `/icebath.extensions.v1.ExtensionService/Verify` | `VerifyRequest` | `VerifyResponse` | `NO_SIDE_EFFECTS` | prompt | no | Verifies that an extension's files match its installed checksums. |
| `/icebath.extensions.v1.ExtensionService/CheckUpdates` | `CheckUpdatesRequest` | `CheckUpdatesResponse` | `IDEMPOTENT` | long | no | Checks for available updates across all installed extensions. |
| `/icebath.extensions.v1.ExtensionService/Restart` | `RestartRequest` | `RestartResponse` | `IDEMPOTENT` | long | no | Restarts a running extension process. |
| `/icebath.extensions.v1.ExtensionService/Watch` | `WatchRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the list List returns once on subscribe and again whenever extensions are toggled, installed, updated, removed, or change runtime state. |
| `/icebath.extensions.v1.ExtensionService/ShowPack` | `ShowPackRequest` | `PackReview` | `IDEMPOTENT` | long | no | Loads an extension pack from a local file or HTTPS URL, fetches pinned sources, and returns a per-item installation preview. |
| `/icebath.extensions.v1.ExtensionService/InstallPack` | `InstallPackRequest` | `InstallPackResponse` | `IDEMPOTENT` | long | no | Installs an approved extension pack. |
| `/icebath.extensions.v1.ExtensionService/CancelPack` | `CancelPackRequest` | `CancelPackResponse` | `IDEMPOTENT` | prompt | no | Discards a pending pack review and its staged artifacts. |
| `/icebath.extensions.v1.ExtensionService/ExportPack` | `ExportPackRequest` | `ExportPackResponse` | `IDEMPOTENT` | long | no | Exports the profile's pinned extensions, non-default settings, and hub skills as a pack. |
| `/icebath.extensions.v1.ExtensionService/Packs` | `PacksRequest` | `PacksResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists packs installed in the profile and the items each installed. |
| `/icebath.extensions.v1.ExtensionService/RemovePack` | `RemovePackRequest` | `RemovePackResponse` | `IDEMPOTENT` | long | no | Removes a pack record and optionally uninstalls extensions and skills exclusive to that pack. |
| `/icebath.extensions.v1.ExtensionService/Validate` | `ValidateRequest` | `ValidateResponse` | `IDEMPOTENT` | long | no | Validates a local extension directory or pack file against install rules, including a trial load for extensions, without changing the profile. |
| `/icebath.extensions.v1.ExtensionService/Projects` | `ProjectsRequest` | `ProjectsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists project-local extensions for a directory and saved approval decisions across projects. |
| `/icebath.extensions.v1.ExtensionService/AllowProject` | `ProjectExtensionRequest` | `ProjectExtensionResponse` | `IDEMPOTENT` | long | no | Approves or denies a project extension for its current file state. |
| `/icebath.extensions.v1.ExtensionService/TurnProject` | `TurnProjectRequest` | `ProjectExtensionResponse` | `IDEMPOTENT` | long | no | Enables or disables an already approved project extension. |
| `/icebath.extensions.v1.ExtensionService/ForgetProject` | `ProjectExtensionRequest` | `ProjectExtensionResponse` | `IDEMPOTENT` | long | no | Clears the stored approval decision for a project extension so the next session prompts again. |
| `/icebath.extensions.v1.ExtensionService/SetProjectSetting` | `SetProjectSettingRequest` | `ProjectExtensionResponse` | `IDEMPOTENT` | long | no | Updates a setting for a project extension alongside its stored approval state. |
| `/icebath.extensions.v1.ExtensionService/UpdateAll` | `UpdateAllRequest` | `UpdateAllResponse` | `IDEMPOTENT` | long | no | Plans updates for every installed extension with one available and, when asked, applies them one by one. |
| `/icebath.extensions.v1.ExtensionService/IdleTasks` | `IdleTasksRequest` | `IdleTasksResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the idle tasks of the profile's extensions with their last run and next due time. |
| `/icebath.extensions.v1.ExtensionService/PauseIdleTask` | `PauseIdleTaskRequest` | `IdleTaskState` | `IDEMPOTENT` | long | no | Pauses or resumes one idle task. |
| `/icebath.extensions.v1.ExtensionService/SignIns` | `SignInsRequest` | `SignInsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the OAuth clients installed extensions declare and the state of each sign-in. |
| `/icebath.extensions.v1.ExtensionService/SignIn` | `SignInRequest` | stream `SignInStep` | `IDEMPOTENCY_UNKNOWN` | stream | no | Signs in to one declared OAuth client through the browser, streaming the address to open and then the result. |
| `/icebath.extensions.v1.ExtensionService/CompleteSignIn` | `CompleteSignInRequest` | `CompleteSignInResponse` | `IDEMPOTENT` | long | no | Completes a remote OAuth sign-in by submitting the callback URL, or its query string, that the browser was sent to. |
| `/icebath.extensions.v1.ExtensionService/CancelSignIn` | `CancelSignInRequest` | `CancelSignInResponse` | `IDEMPOTENT` | long | no | Cancels an in-progress extension OAuth sign-in flow. |
| `/icebath.extensions.v1.ExtensionService/RefreshSignIn` | `SignInGrantRequest` | `ExtensionSignIn` | `IDEMPOTENT` | long | no | Refreshes the stored grant of one declared OAuth client now. |
| `/icebath.extensions.v1.ExtensionService/SignOut` | `SignInGrantRequest` | `ExtensionSignIn` | `IDEMPOTENT` | long | no | Removes the stored grant of one declared OAuth client. |
| `/icebath.extensions.v1.ExtensionService/Events` | `EventsRequest` | stream `ExtensionEvent` | `NO_SIDE_EFFECTS` | stream | no | Streams the events extensions broadcast to connected clients. |
| `/icebath.extensions.v1.ExtensionService/Presence` | `PresenceRequest` | `PresenceResponse` | `NO_SIDE_EFFECTS` | long | no | Reports whether the program each named catalog extension drives is on the server's computer, before it is installed. |
| `/icebath.extensions.v1.ExtensionService/Onboarding` | `OnboardingRequest` | `PresenceResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the catalog extensions picked for new users that the server's computer can run, each with its presence. |

### `icebath.extensions.v1.WidgetService`

`proto/icebath/extensions/v1/widgets.proto`

Serves the widgets extensions bring to a client that shows them. The client holds each widget's state, sends its keys and ticks, and draws the lines Render returns at the size it names. Every call names the widget by its extension and key, as Widget gives them. A client that shows widgets declares the client feature "widgets", and does this: - It follows the widget list with Watch (or asks with List). It closes a widget it shows when the widget leaves the list or its mode changes. - It opens a widget with Open, giving it whole the argument its slash command was given. When the answer is closed it shows the usage line instead. - It renders with Render at the size it shows the widget at, and again whenever the state or that size changes. - When the spec sets tick and refresh, it calls Tick once per refresh and renders the state Tick returns. A view equal to the one it shows needs no redraw. - When the spec sets input, it sends the keys a person presses, or the text they paste, with Press. Keys go one at a time, each with the state the call before it returned, and no tick is sent while a key is on its way. - It closes the widget when any call returns open false, and when the person closes it (a widget that takes no keys never sees the key that closes it). It shows a failure once, until a later call succeeds.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.extensions.v1.WidgetService/List` | `WidgetsRequest` | `WidgetsResponse` | `IDEMPOTENT` | long | no | Lists the widgets of the profile: the built-in ones first, then those of each enabled extension that has started, starting the enabled extensions that run code and waiting for them up to the profile's extension load limit. |
| `/icebath.extensions.v1.WidgetService/Watch` | `WidgetsRequest` | stream `WidgetsResponse` | `IDEMPOTENT` | stream | no | Streams the widget list List returns once on subscribe and again each time it changes: an extension starts, stops, is turned on or off, installed, updated or removed, or the built-in widgets change. |
| `/icebath.extensions.v1.WidgetService/Open` | `OpenWidgetRequest` | `OpenWidgetResponse` | `IDEMPOTENT` | long | no | Opens a widget with the argument its slash command was given and returns its first state. |
| `/icebath.extensions.v1.WidgetService/Press` | `PressWidgetRequest` | `PressWidgetResponse` | `IDEMPOTENT` | long | no | Sends a key to an open widget whose spec sets input and returns its next state. |
| `/icebath.extensions.v1.WidgetService/Tick` | `TickWidgetRequest` | `TickWidgetResponse` | `IDEMPOTENT` | long | no | Runs one periodic tick of an open widget whose spec sets tick and returns its next state. |
| `/icebath.extensions.v1.WidgetService/Render` | `RenderWidgetRequest` | `RenderWidgetResponse` | `IDEMPOTENT` | long | no | Renders an open widget at the size, in character cells, the client shows it at. |

### `icebath.gateway.access.v1.AccessService`

`proto/icebath/gateway/access/v1/access.proto`

Manages messaging platform access control for a profile: pending pairing codes, approved users, and blocked users.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.gateway.access.v1.AccessService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists configured messaging apps with access policies, pending pairing codes, approved users, and blocked users. |
| `/icebath.gateway.access.v1.AccessService/Approve` | `ApproveRequest` | `PersonResponse` | `IDEMPOTENT` | long | no | Approves a pending pairing request by ID on a platform or by verification code across platforms. |
| `/icebath.gateway.access.v1.AccessService/Deny` | `DenyRequest` | `DenyResponse` | `IDEMPOTENT` | prompt | no | Dismisses a pending pairing request and optionally blocks the sender permanently. |
| `/icebath.gateway.access.v1.AccessService/Add` | `PersonRequest` | `PersonResponse` | `IDEMPOTENT` | long | no | Grants direct platform access to a user by platform user ID without a pairing code. |
| `/icebath.gateway.access.v1.AccessService/Revoke` | `PersonRequest` | `RevokeResponse` | `IDEMPOTENT` | prompt | no | Revokes a user's platform access from approved lists and platform-specific configuration lists. |
| `/icebath.gateway.access.v1.AccessService/Block` | `PersonRequest` | `PersonResponse` | `IDEMPOTENT` | prompt | no | Permanently blocks a user on a platform, overriding any allowlist entries. |
| `/icebath.gateway.access.v1.AccessService/Unblock` | `PersonRequest` | `PersonResponse` | `IDEMPOTENT` | long | no | Removes a user from the platform blocklist. |
| `/icebath.gateway.access.v1.AccessService/Clear` | `ClearRequest` | `ClearResponse` | `IDEMPOTENT` | long | no | Clears pending pairing codes for a specific platform or all platforms. |

### `icebath.gateway.v1.GatewayService`

`proto/icebath/gateway/v1/gateway.proto`

Manages chat app connections and configuration status for a profile.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.gateway.v1.GatewayService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists every chat app of the profile with its connection status, in the order a person reads them: the apps that need the person first, then the apps turned on, then the apps turned off, each group in the order the server registered them. |
| `/icebath.gateway.v1.GatewayService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Sends the List answer when the stream begins, then the whole answer again each time anything in it changes: a connection comes up, fails, is retried or dropped, a chat app asks the person for something, a setting of the profile is written, or a failing app passes the reconnect alert time. |
| `/icebath.gateway.v1.GatewayService/Reconnect` | `ReconnectRequest` | `ReconnectResponse` | `IDEMPOTENT` | long | no | Drops and opens again the connection of a chat app at once. |
| `/icebath.gateway.v1.GatewayService/Turn` | `TurnRequest` | `TurnResponse` | `IDEMPOTENT` | long | no | Enables or disables a chat app for the profile while preserving its configuration. |
| `/icebath.gateway.v1.GatewayService/Fix` | `FixRequest` | stream `FixResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Applies what the state of a chat app asks for, then reconnects it: installs the program it needs (App.needs), streaming the install's progress lines, or turns on the setting its remedy names (App.remedy). |
| `/icebath.gateway.v1.GatewayService/Chats` | `ChatsRequest` | `ChatsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists known chats for an app (home chat, active conversations, and connection-listed chats) that can be referenced in settings. |
| `/icebath.gateway.v1.GatewayService/Handoff` | `HandoffRequest` | `HandoffResponse` | `IDEMPOTENT` | prompt | no | Queues a move of a local session to a chat app's home chat. |
| `/icebath.gateway.v1.GatewayService/HandoffState` | `HandoffStateRequest` | `HandoffStateResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports where a session's latest handoff stands. |
| `/icebath.gateway.v1.GatewayService/HandoffFail` | `HandoffFailRequest` | `HandoffFailResponse` | `IDEMPOTENT` | prompt | no | Fails a handoff no process has claimed yet, such as when a client stops waiting for it. |
| `/icebath.gateway.v1.GatewayService/Mute` | `MuteRequest` | `MuteResponse` | `IDEMPOTENT` | prompt | no | Mutes or unmutes a chat for the profile's bot. |
| `/icebath.gateway.v1.GatewayService/Pause` | `PauseRequest` | `PauseResponse` | `IDEMPOTENT` | long | no | Pauses or resumes reconnection attempts for a chat app whose connection failed, without changing its settings. |

### `icebath.install.v1.DaemonService`

`proto/icebath/install/v1/install.proto`

Manages the background service that keeps the icebath server running for this settings folder on the server's computer, reports how a client on that computer reaches the server, and mints single-use tickets for helpers of a client that is already connected.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.install.v1.DaemonService/Report` | `ReportRequest` | `ReportResponse` | `NO_SIDE_EFFECTS` | long | no | Reports the installed background service, the service manager this computer offers, and the server of the settings folder. |
| `/icebath.install.v1.DaemonService/Install` | `InstallRequest` | `InstallResponse` | `IDEMPOTENT` | long | no | Writes the service definition for this settings folder, turns it on at sign-in, and starts it when asked. |
| `/icebath.install.v1.DaemonService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Stops the background service and removes the definition icebath wrote. |
| `/icebath.install.v1.DaemonService/Start` | `StartRequest` | `StartResponse` | `IDEMPOTENT` | long | no | Asks the service manager to start the installed background service. |
| `/icebath.install.v1.DaemonService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | long | no | Asks the service manager to stop the background service. |
| `/icebath.install.v1.DaemonService/Restart` | `RestartRequest` | `RestartResponse` | `IDEMPOTENT` | long | no | Asks the service manager to stop the background service and start it again. |
| `/icebath.install.v1.DaemonService/Purposes` | `PurposesRequest` | `PurposesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the ticket purposes this server mints and how long a ticket lives. |
| `/icebath.install.v1.DaemonService/Ticket` | `TicketRequest` | `TicketResponse` | `IDEMPOTENT` | prompt | no | Mints one single-use ticket for a purpose. |

### `icebath.languages.v1.LanguageService`

`proto/icebath/languages/v1/languages.proto`

Translation catalogs: the languages icebath speaks in a profile and how much of each it translates, the merged catalog of a language, the language a client window speaks, the catalogs a client carries for its own words, and the texts a translator still has to write. The server translates its own words into the language a request names in its Icebath-Language header. A call from a window that declared a client name covers the catalogs that client carried, and never those another client carried. A call from a window that declared no client name covers the catalogs every client carries.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.languages.v1.LanguageService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the languages of a profile, English first, with how many texts each translates. |
| `/icebath.languages.v1.LanguageService/Catalog` | `CatalogRequest` | `CatalogResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the merged catalog of a language: the extension language packs first, then the profile's catalogs, then the catalogs icebath bundles, those of the program running the server and those the calling client carries. |
| `/icebath.languages.v1.LanguageService/Resolve` | `ResolveRequest` | `ResolveResponse` | `NO_SIDE_EFFECTS` | prompt | no | Resolves a language ID, name, BCP 47 tag or locale string to a language of the profile. |
| `/icebath.languages.v1.LanguageService/Pick` | `PickRequest` | `PickResponse` | `NO_SIDE_EFFECTS` | prompt | no | Picks the language a client window speaks: the window's own choice when the profile has it, else the language the profile's language.use setting names, else the first of the client computer's languages the profile has, else English. |
| `/icebath.languages.v1.LanguageService/Carry` | `CarryRequest` | `CarryResponse` | `IDEMPOTENT` | prompt | no | Carries the translation catalogs the calling client brings for its own words. |
| `/icebath.languages.v1.LanguageService/Export` | `ExportRequest` | `ExportResponse` | `IDEMPOTENT` | prompt | no | Writes the texts a language does not translate yet to untranslated.yaml in the profile's locales folder, for a translator to fill in, and returns where it wrote them. |

### `icebath.logs.v1.LogsService`

`proto/icebath/logs/v1/logs.proto`

Reads the logs of the server: the records icebath keeps for each profile and for the whole server, crash reports, and the logs of features and of the programs they run. Secrets in the records are masked before they are written. A connection held to one profile reads the logs inside that profile's folder alone.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.logs.v1.LogsService/Files` | `FilesRequest` | `FilesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the logs a profile can read, with the files of each, their size and when they were last written. |
| `/icebath.logs.v1.LogsService/Read` | `ReadRequest` | `ReadResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the last records of a log that pass a filter, the choices of component, session and level among every record that passed, and where a follow of the log goes on. |
| `/icebath.logs.v1.LogsService/Follow` | `FollowRequest` | stream `FollowResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the records that pass a filter as they reach a log, after the offsets a client gives or after the end of the log. |

### `icebath.machine.v1.MachineService`

`proto/icebath/machine/v1/machine.proto`

Facts about the machine running this server. The answer is the same for every profile the server hosts.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.machine.v1.MachineService/Facts` | `FactsRequest` | `FactsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports measured hardware, the OS release and the OS account's first UI language. |

### `icebath.memory.v1.MemoryService`

`proto/icebath/memory/v1/memory.proto`

Persistent agent memory service managing note files, external memory backends, pending write approvals, and the learning journey.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.memory.v1.MemoryService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | long | no | Returns note file contents, pending writes, and external memory service status. |
| `/icebath.memory.v1.MemoryService/Add` | `AddRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Appends an entry to a note file. |
| `/icebath.memory.v1.MemoryService/Edit` | `EditRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Replaces an existing note entry with new text, or deletes it if empty. |
| `/icebath.memory.v1.MemoryService/Remove` | `RemoveRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes an entry from a note file. |
| `/icebath.memory.v1.MemoryService/Approve` | `PendingRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Applies a pending memory write. |
| `/icebath.memory.v1.MemoryService/Reject` | `PendingRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Discards a pending memory write. |
| `/icebath.memory.v1.MemoryService/Journey` | `JourneyRequest` | `JourneyResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns learned skills and note entries with their relationships, ordered newest first, kept to one kind of node and to the nodes that hold some words when the request says so, with the server's vocabulary of node kinds and timeline event kinds. |
| `/icebath.memory.v1.MemoryService/Node` | `NodeRequest` | `NodeResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the full text of a note entry or learned skill in the learning journey, and whether it is a skill. |
| `/icebath.memory.v1.MemoryService/EditNode` | `EditNodeRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Replaces the full text of a note entry or learned skill in the learning journey. |
| `/icebath.memory.v1.MemoryService/DeleteNode` | `DeleteNodeRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes a note entry from the learning journey, or archives a learned skill. |
| `/icebath.memory.v1.MemoryService/Reset` | `ResetRequest` | `ResetResponse` | `IDEMPOTENT` | prompt | no | Erases the agent's notes, the notes about the user, or both, or previews what that would erase. |
| `/icebath.memory.v1.MemoryService/Setup` | `SetupRequest` | `SetupResponse` | `IDEMPOTENT` | long | no | Chooses the external memory service used alongside the built-in notes, installing its program and saving its settings. |

### `icebath.migrate.v1.MigrateService`

`proto/icebath/migrate/v1/migrate.proto`

Migrates configuration from external agent tools (e.g. Claude Code, Codex, OpenClaw), supporting dry-run planning, streaming import, re-sync, undo, and archiving source directories.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.migrate.v1.MigrateService/Sources` | `SourcesRequest` | `SourcesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists supported external tools, their discovered local config paths, and the latest import per path. |
| `/icebath.migrate.v1.MigrateService/Plan` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Computes a read-only migration plan showing source items, destinations, and conflicts. |
| `/icebath.migrate.v1.MigrateService/Edit` | `EditRequest` | `EditResponse` | `IDEMPOTENT` | long | no | Applies one edit a person makes to a plan to the Ask that requests it, by the rules a plan follows, and returns the edited Ask with the plan it makes now. |
| `/icebath.migrate.v1.MigrateService/Apply` | `ApplyRequest` | stream `ApplyResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Executes a migration plan, streaming log lines, per-item outcomes, and the final summary. |
| `/icebath.migrate.v1.MigrateService/Again` | `AgainRequest` | stream `ApplyResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Re-imports source items that changed since the latest import using the previous import options. |
| `/icebath.migrate.v1.MigrateService/Undo` | `UndoRequest` | stream `ApplyResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Reverts an import while preserving items modified after import. |
| `/icebath.migrate.v1.MigrateService/Clean` | `CleanRequest` | `CleanResponse` | `IDEMPOTENT` | long | no | Archives an external tool's config directory, or previews the archive path and contents. |
| `/icebath.migrate.v1.MigrateService/Imports` | `ImportsRequest` | `ImportsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists completed imports for the profile and optionally checks them for drift against their sources. |
| `/icebath.migrate.v1.MigrateService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the import record of a profile: every import and every renamed source folder the record holds when the stream begins, then listed, then each import that starts, makes progress, ends, is undone or leaves the record, and each folder cleanup renames, as it happens, until the client disconnects. |

### `icebath.monitoring.v1.MonitoringService`

`proto/icebath/monitoring/v1/monitoring.proto`

What icebath sends to an OpenTelemetry collector and serves at /metrics, and the token a Prometheus scraper sends.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.monitoring.v1.MonitoringService/Overview` | `OverviewRequest` | `OverviewResponse` | `IDEMPOTENT` | prompt | no | Returns telemetry export and /metrics scrape status, signal delivery stats, queue state, configuration issues, resource attributes, and anonymous IDs. |
| `/icebath.monitoring.v1.MonitoringService/Measures` | `MeasuresRequest` | `MeasuresResponse` | `IDEMPOTENT` | long | no | Returns current in-process metrics. |
| `/icebath.monitoring.v1.MonitoringService/Events` | `EventsRequest` | `EventsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns recent telemetry events in chronological order (newest last). |
| `/icebath.monitoring.v1.MonitoringService/Test` | `TestRequest` | `TestResponse` | `IDEMPOTENT` | long | no | Sends a test export of each signal now, whether the export is on or off, and reports how each went. |
| `/icebath.monitoring.v1.MonitoringService/Token` | `TokenRequest` | `TokenResponse` | `IDEMPOTENT` | long | no | Returns the /metrics bearer token, making and saving one when none is set. |

### `icebath.packages.v1.PackageService`

`proto/icebath/packages/v1/packages.proto`

The programs and Python package sets icebath downloads, installs and runs on the server's computer. Installations and pinned versions are shared by every profile, while which programs a profile uses, its removals, its run history and its failure logs are the profile's. Every call that installs, removes, repairs, updates, pins or cleans is kept to the user of an icebath client: a connection whose ticket does not allow lowering a protection, such as an agent's own, is refused. A connection held to one profile is also refused Pin, Update, Clean and Verify with repair, which change the programs of every profile on this computer.

The streaming calls send Event messages: each line of the run, typed progress, the outcome of each program as the run records it with the end of its failure log, warnings, a refusal, and one final Done. /programs runs the same operations as text.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.packages.v1.PackageService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists every program, Python package set and file a feature keeps, ordered by feature and title, with its state on this computer, the profile's choices, the settings section that configures it and what a person can do to it now. |
| `/icebath.packages.v1.PackageService/Install` | `InstallRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Installs the named programs and Python package sets for the profile, or the required programs and the defaults the profile did not remove when none are named. |
| `/icebath.packages.v1.PackageService/Remove` | `RemoveRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Removes programs and Python package sets from the profile, deleting their files only when no other profile uses them. |
| `/icebath.packages.v1.PackageService/Check` | `CheckRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Checks the named programs and Python sets, or every installed one and the features' Python environments when none are named, and reinstalls what is broken. |
| `/icebath.packages.v1.PackageService/Updates` | `UpdatesRequest` | `UpdatesResponse` | `NO_SIDE_EFFECTS` | long | no | Asks upstream which programs have newer versions, changing nothing. |
| `/icebath.packages.v1.PackageService/Update` | `UpdateRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Updates the named programs and Python sets to the newest compatible versions, or every outdated item and the features' packages when none are named. |
| `/icebath.packages.v1.PackageService/Pin` | `PinRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Pins a program to a version and installs it when it is installed, or resets a program or Python set to the build's pin. |
| `/icebath.packages.v1.PackageService/Clean` | `CleanRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Deletes unused downloads and stale Python environments. |
| `/icebath.packages.v1.PackageService/Env` | `EnvRequest` | `EnvResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the environment variables the installed programs need to run outside icebath. |
| `/icebath.packages.v1.PackageService/History` | `HistoryRequest` | `HistoryResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the profile's past runs, newest first. |
| `/icebath.packages.v1.PackageService/Log` | `LogRequest` | `LogResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the whole log of a failed step of one of the profile's runs. |
| `/icebath.packages.v1.PackageService/Verify` | `VerifyRequest` | `VerifyResponse` | `IDEMPOTENT` | long | no | Verifies installed programs against the lockfile and their recorded digests without changing them, and checks the shared uv cache, deleting its corrupt entries when repair is set. |
| `/icebath.packages.v1.PackageService/Environment` | `EnvironmentRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Prepares or reuses a named isolated Python environment for the profile and returns its interpreter in the final event. |
| `/icebath.packages.v1.PackageService/Resolve` | `ResolveRequest` | `ResolveResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports where a command resolves, listing every place checked in order. |

### `icebath.pause.v1.PauseService`

`proto/icebath/pause/v1/pause.proto`

Emergency stop control for suspending automatic activity globally or per profile.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.pause.v1.PauseService/Get` | `GetRequest` | `GetResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns active stops, whether the target profile is paused, and suspended work per feature. |
| `/icebath.pause.v1.PauseService/Pause` | `PauseRequest` | `PauseResponse` | `IDEMPOTENT` | prompt | no | Activates an emergency stop globally or for a single profile. |
| `/icebath.pause.v1.PauseService/Unpause` | `UnpauseRequest` | `UnpauseResponse` | `IDEMPOTENT` | long | no | Lifts stops for the requested scopes, or all stops affecting the profile if neither flag is set. |
| `/icebath.pause.v1.PauseService/Watch` | `GetRequest` | stream `GetResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the current pause state immediately and pushes updates whenever stops change. |

### `icebath.peers.v1.PeersService`

`proto/icebath/peers/v1/peers.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.peers.v1.PeersService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists configured peers for the profile, sorted by name. |
| `/icebath.peers.v1.PeersService/Save` | `SaveRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Creates or updates a peer entry and stores its API key. |
| `/icebath.peers.v1.PeersService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Removes a peer and its stored key from the profile. |
| `/icebath.peers.v1.PeersService/Check` | `CheckRequest` | `CheckResponse` | `NO_SIDE_EFFECTS` | long | no | Checks peer connectivity, version, and API key validity. |
| `/icebath.peers.v1.PeersService/Run` | `RunRequest` | `RunResponse` | `IDEMPOTENT` | long | no | Starts an asynchronous prompt run on a peer. |
| `/icebath.peers.v1.PeersService/Status` | `StatusRequest` | `StatusResponse` | `IDEMPOTENT` | long | no | Returns the current status of a peer run, which also becomes the status the server keeps for it. |
| `/icebath.peers.v1.PeersService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | long | no | Cancels an active run on a peer. |
| `/icebath.peers.v1.PeersService/Runs` | `RunsRequest` | `RunsResponse` | `IDEMPOTENT` | prompt | no | Lists the runs this server started on peers for the profile, newest first, with the status it last read for each. |
| `/icebath.peers.v1.PeersService/Watch` | `WatchRunsRequest` | stream `WatchRunsResponse` | `IDEMPOTENT` | stream | no | Streams the runs Runs lists: each run the profile keeps when the stream begins, then listed, then each run that starts, whose status changes or whose reading fails, and each run that is forgotten, as it happens, until the client disconnects. |
| `/icebath.peers.v1.PeersService/Forget` | `ForgetRequest` | `ForgetResponse` | `IDEMPOTENT` | prompt | no | Forgets a run the profile keeps, and stops following it. |
| `/icebath.peers.v1.PeersService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Runs the words of a /peers slash command and returns its answer. |

### `icebath.plugins.agent.v1.AgentService`

`proto/icebath/plugins/agent/v1/agent.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.agent.v1.AgentService/Send` | `SendRequest` | `SendResponse` | `IDEMPOTENT` | long | no | Sends a message, a slash command, or both kinds of input a person types, to a session. |
| `/icebath.plugins.agent.v1.AgentService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | prompt | no | Stops the reply running in a session. |
| `/icebath.plugins.agent.v1.AgentService/Watch` | `WatchRequest` | stream `WatchResponse` | `IDEMPOTENT` | stream | no | Streams a session to a client. |
| `/icebath.plugins.agent.v1.AgentService/Run` | `RunRequest` | stream `RunEvent` | `IDEMPOTENT` | stream | no | Runs one message to completion in a new, resumed or continued session and streams the events of its turn, ending with the run's result. |
| `/icebath.plugins.agent.v1.AgentService/Depart` | `DepartRequest` | `DepartResponse` | `IDEMPOTENT` | long | no | Tells the server the calling window is closing for good: every session the window holds or wrote to is left as Leave leaves it, and the answer carries what the sessions' end hooks said. |
| `/icebath.plugins.agent.v1.AgentService/Parting` | `PartingRequest` | `PartingResponse` | `NO_SIDE_EFFECTS` | prompt | no | Says, for each session the calling window holds or wrote to, what keeps running if the window departs now and what happened in it since the window first wrote to it. |
| `/icebath.plugins.agent.v1.AgentService/Visit` | `VisitRequest` | `VisitResponse` | `NO_SIDE_EFFECTS` | prompt | no | Sums up what happened in a session since a time, from its stored transcript: messages, the person's messages, tool calls, tokens and cost, and the files edited with their changed lines. |
| `/icebath.plugins.agent.v1.AgentService/CompareTrees` | `CompareTreesRequest` | `CompareTreesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Compares two saved spawn trees of a session, measure by measure, as /replay-diff does. |
| `/icebath.plugins.agent.v1.AgentService/Live` | `LiveRequest` | `LiveResponse` | `IDEMPOTENT` | prompt | no | Lists active sessions managed by the server for a profile and their current status. |
| `/icebath.plugins.agent.v1.AgentService/Shut` | `ShutRequest` | `ShutResponse` | `IDEMPOTENT` | prompt | no | Stops running a session in memory and cancels any active turn while keeping stored history. |
| `/icebath.plugins.agent.v1.AgentService/End` | `EndRequest` | `EndResponse` | `IDEMPOTENT` | long | no | Terminates a session when replacing it with a new one: stops replies, removes it from memory, marks it ended in storage, and fires end hooks. |
| `/icebath.plugins.agent.v1.AgentService/Renew` | `RenewRequest` | `RenewResponse` | `IDEMPOTENT` | long | no | Ends a session and starts the one that replaces it, in the same folder and with the profile's settings, as /new does. |
| `/icebath.plugins.agent.v1.AgentService/Leave` | `LeaveRequest` | `LeaveResponse` | `IDEMPOTENT` | long | no | Tells the server a client is done with a session: the session is ended when no other client watches it and nothing in it is running or waiting, and the answer carries what its end hooks said. |
| `/icebath.plugins.agent.v1.AgentService/Edit` | `EditRequest` | `EditResponse` | `IDEMPOTENT` | long | no | Rewinds a user message and all subsequent messages, then submits replacement text. |
| `/icebath.plugins.agent.v1.AgentService/Approve` | `ApproveRequest` | `ApproveResponse` | `IDEMPOTENT` | long | no | Grants an approval prompt once, for the session, or permanently. |
| `/icebath.plugins.agent.v1.AgentService/Deny` | `DenyRequest` | `DenyResponse` | `IDEMPOTENT` | prompt | no | Denies an approval prompt with an explanation passed to the agent. |
| `/icebath.plugins.agent.v1.AgentService/Confirm` | `ConfirmRequest` | `ConfirmResponse` | `IDEMPOTENT` | long | no | Prompts for user confirmation before executing destructive slash commands unless confirmations are disabled. |
| `/icebath.plugins.agent.v1.AgentService/Answer` | `AnswerRequest` | `AnswerResponse` | `IDEMPOTENT` | prompt | no | Records the answer to a single agent question, resolving the question set when all questions are answered. |
| `/icebath.plugins.agent.v1.AgentService/Dismiss` | `DismissRequest` | `DismissResponse` | `IDEMPOTENT` | prompt | no | Dismisses an active question set while preserving answers recorded so far. |
| `/icebath.plugins.agent.v1.AgentService/Subagents` | `SubagentsRequest` | `SubagentsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists live subagents in a session's spawn tree, the reply's whole fan-out with the subagents that finished, pause state, delegation limits, and failed background tasks. |
| `/icebath.plugins.agent.v1.AgentService/Interrupt` | `InterruptRequest` | `InterruptResponse` | `IDEMPOTENT` | prompt | no | Stops a subagent in the session's spawn tree at its next step and cancels its running tools. |
| `/icebath.plugins.agent.v1.AgentService/Steer` | `SteerRequest` | `SteerResponse` | `IDEMPOTENT` | prompt | no | Sends steering instructions read at the next step of the active reply (all agents or a specific subagent). |
| `/icebath.plugins.agent.v1.AgentService/Pause` | `PauseRequest` | `PauseResponse` | `IDEMPOTENT` | prompt | no | Pauses or resumes spawning new subagents in the session's spawn tree without stopping running ones. |
| `/icebath.plugins.agent.v1.AgentService/Tail` | `TailRequest` | `TailResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the trailing portion of a subagent's live transcript. |
| `/icebath.plugins.agent.v1.AgentService/Trees` | `TreesRequest` | `TreesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists saved spawn trees for a session or all sessions, ordered newest first. |
| `/icebath.plugins.agent.v1.AgentService/LoadTree` | `LoadTreeRequest` | `LoadTreeResponse` | `NO_SIDE_EFFECTS` | prompt | no | Loads a saved spawn tree by file path. |
| `/icebath.plugins.agent.v1.AgentService/SetAccount` | `SetAccountRequest` | `SetAccountResponse` | `IDEMPOTENT` | prompt | no | Pins a session to a provider account or rotation mode and configures exhaustion behavior. |
| `/icebath.plugins.agent.v1.AgentService/WaitAccount` | `WaitAccountRequest` | `WaitAccountResponse` | `IDEMPOTENT` | prompt | no | Triggers immediate retry, scheduled reset retry, or cancellation of a pending account limit retry. |
| `/icebath.plugins.agent.v1.AgentService/Finalize` | `FinalizeRequest` | `FinalizeResponse` | `IDEMPOTENT` | long | no | Ends sessions and runs lifecycle hooks (for example when a client exits), returning any hook messages for the user. |
| `/icebath.plugins.agent.v1.AgentService/Observe` | `ObserveRequest` | `ObserveResponse` | `IDEMPOTENT` | prompt | no | Notifies pre_command hooks about a slash command a client performed itself. |
| `/icebath.plugins.agent.v1.AgentService/Chat` | `ChatRequest` | `ChatResponse` | `IDEMPOTENT` | long | no | Returns session-level setting overrides and effective settings for a session, with whether its next message can be answered and the reasoning efforts its model offers. |
| `/icebath.plugins.agent.v1.AgentService/SetModel` | `SetModelRequest` | `SetModelResponse` | `IDEMPOTENT` | long | no | Overrides the session's model or resets it to the default for new sessions. |
| `/icebath.plugins.agent.v1.AgentService/SetEffort` | `SetEffortRequest` | `SetEffortResponse` | `IDEMPOTENT` | prompt | no | Overrides the session's reasoning effort or resets it to the default for new sessions. |
| `/icebath.plugins.agent.v1.AgentService/SetBusy` | `SetBusyRequest` | `SetBusyResponse` | `IDEMPOTENT` | prompt | no | Sets how user messages are handled while the agent is busy, or resets to the default for new sessions. |
| `/icebath.plugins.agent.v1.AgentService/SetSpeed` | `SetSpeedRequest` | `SetSpeedResponse` | `IDEMPOTENT` | long | no | Sets the session's model response speed tier, or resets to the default for new sessions. |
| `/icebath.plugins.agent.v1.AgentService/SetMixture` | `SetMixtureRequest` | `SetMixtureResponse` | `IDEMPOTENT` | prompt | no | Configures a mixture-of-agents preset for the session, or resets to the default for new sessions. |
| `/icebath.plugins.agent.v1.AgentService/Goals` | `GoalsRequest` | `GoalsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists active, paused, and completed standing goals across profile sessions. |
| `/icebath.plugins.agent.v1.AgentService/SetGoal` | `SetGoalRequest` | `SetGoalResponse` | `IDEMPOTENT` | long | no | Assigns or replaces a session's standing goal and starts agent execution toward it. |
| `/icebath.plugins.agent.v1.AgentService/PauseGoal` | `PauseGoalRequest` | `PauseGoalResponse` | `IDEMPOTENT` | prompt | no | Pauses a session's standing goal until resumed. |
| `/icebath.plugins.agent.v1.AgentService/ResumeGoal` | `ResumeGoalRequest` | `ResumeGoalResponse` | `IDEMPOTENT` | prompt | no | Resumes a paused standing goal with a refreshed turn budget. |
| `/icebath.plugins.agent.v1.AgentService/ClearGoal` | `ClearGoalRequest` | `ClearGoalResponse` | `IDEMPOTENT` | prompt | no | Clears a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/UnwaitGoal` | `UnwaitGoalRequest` | `UnwaitGoalResponse` | `IDEMPOTENT` | prompt | no | Wakes a parked standing goal immediately without waiting for its scheduled condition. |
| `/icebath.plugins.agent.v1.AgentService/AddSubgoal` | `AddSubgoalRequest` | `AddSubgoalResponse` | `IDEMPOTENT` | prompt | no | Adds a subgoal criterion to a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/RemoveSubgoal` | `RemoveSubgoalRequest` | `RemoveSubgoalResponse` | `IDEMPOTENT` | prompt | no | Removes one subgoal criterion from a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/ClearSubgoals` | `ClearSubgoalsRequest` | `ClearSubgoalsResponse` | `IDEMPOTENT` | prompt | no | Clears every subgoal criterion from a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/CheckFallbacks` | `CheckFallbacksRequest` | `CheckFallbacksResponse` | `IDEMPOTENT` | long | no | Checks every fallback model of a profile: whether it resolves and has a credential, and with live, whether it answers as the model it names. |
| `/icebath.plugins.agent.v1.AgentService/AddGate` | `AddGateRequest` | `AddGateResponse` | `IDEMPOTENT` | long | no | Adds a shell command verification gate to a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/RemoveGate` | `RemoveGateRequest` | `RemoveGateResponse` | `IDEMPOTENT` | prompt | no | Removes one shell command verification gate from a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/ClearGates` | `ClearGatesRequest` | `ClearGatesResponse` | `IDEMPOTENT` | prompt | no | Clears every shell command verification gate from a session's standing goal. |
| `/icebath.plugins.agent.v1.AgentService/ListQueue` | `ListQueueRequest` | `ListQueueResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists unread queued, steering, and held messages in processing order. |
| `/icebath.plugins.agent.v1.AgentService/EditQueued` | `EditQueuedRequest` | `EditQueuedResponse` | `IDEMPOTENT` | prompt | no | Updates the text of a queued message while preserving its attachments. |
| `/icebath.plugins.agent.v1.AgentService/RemoveQueued` | `RemoveQueuedRequest` | `RemoveQueuedResponse` | `IDEMPOTENT` | prompt | no | Removes a pending message from the queue. |
| `/icebath.plugins.agent.v1.AgentService/MoveQueued` | `MoveQueuedRequest` | `MoveQueuedResponse` | `IDEMPOTENT` | prompt | no | Reorders a queued or held message within the queue. |
| `/icebath.plugins.agent.v1.AgentService/SteerQueued` | `SteerQueuedRequest` | `SteerQueuedResponse` | `IDEMPOTENT` | prompt | no | Promotes a queued message to steer the active reply at its next step. |
| `/icebath.plugins.agent.v1.AgentService/ReleaseQueue` | `ReleaseQueueRequest` | `ReleaseQueueResponse` | `IDEMPOTENT` | prompt | no | Immediately dispatches all held messages in order. |
| `/icebath.plugins.agent.v1.AgentService/ClearQueue` | `ClearQueueRequest` | `ClearQueueResponse` | `IDEMPOTENT` | prompt | no | Removes all pending messages from the queue. |
| `/icebath.plugins.agent.v1.AgentService/Ongoing` | `OngoingRequest` | stream `OngoingResponse` | `IDEMPOTENT` | stream | no | Streams live server sessions initially and on every list or state change. |
| `/icebath.plugins.agent.v1.AgentService/OneShot` | `OneShotRequest` | `OneShotResponse` | `IDEMPOTENT` | long | no | Executes a standalone model completion outside any conversation from direct inputs or a named prompt template. |
| `/icebath.plugins.agent.v1.AgentService/ContextView` | `ContextViewRequest` | `ContextViewResponse` | `NO_SIDE_EFFECTS` | long | no | Returns a breakdown of session context token usage, window limits, and context files. |
| `/icebath.plugins.agent.v1.AgentService/Worktrees` | `WorktreesRequest` | `WorktreesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists Git worktrees used by the session and its subagents. |
| `/icebath.plugins.agent.v1.AgentService/Attach` | `AttachRequest` | `AttachResponse` | `IDEMPOTENT` | long | no | Stages an image, PDF pages, or a file on the server so the session's next message carries it. |
| `/icebath.plugins.agent.v1.AgentService/Detach` | `DetachRequest` | `DetachResponse` | `IDEMPOTENT` | prompt | no | Removes one staged attachment, or all of them, before the message is sent. |
| `/icebath.plugins.agent.v1.AgentService/Attached` | `AttachedRequest` | `AttachedResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the attachments staged for the session's next message. |
| `/icebath.plugins.agent.v1.AgentService/DetectDrop` | `DetectDropRequest` | `DetectDropResponse` | `IDEMPOTENT` | prompt | no | Recognizes file paths dropped at the start of typed text and stages the images among them. |
| `/icebath.plugins.agent.v1.AgentService/React` | `ReactRequest` | `ReactResponse` | `IDEMPOTENT` | prompt | no | Sets or clears one author's emoji reaction on a session message. |
| `/icebath.plugins.agent.v1.AgentService/Redirect` | `RedirectRequest` | `RedirectResponse` | `IDEMPOTENT` | long | no | Corrects the running reply in one step: restarts the active model call with the correction, or queues it when the reply cannot take it yet. |
| `/icebath.plugins.agent.v1.AgentService/Resize` | `ResizeRequest` | `ResizeResponse` | `IDEMPOTENT` | prompt | no | Records the width and height in characters of the view where the client holding the session shows command output, passed to the session's commands as COLUMNS and LINES. |
| `/icebath.plugins.agent.v1.AgentService/Events` | `EventsRequest` | `EventsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns session events after a sequence cursor together with the prompts still waiting for an answer. |
| `/icebath.plugins.agent.v1.AgentService/EventStats` | `EventStatsRequest` | `EventStatsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports occupancy and limits of the event replay buffers. |
| `/icebath.plugins.agent.v1.AgentService/Controls` | `ControlsRequest` | `ControlsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the session's goal and automations as one revisioned snapshot. |
| `/icebath.plugins.agent.v1.AgentService/Control` | `ControlRequest` | `ControlResponse` | `IDEMPOTENT` | prompt | no | Applies one control action to the session and returns the resulting snapshot. |
| `/icebath.plugins.agent.v1.AgentService/Acknowledge` | `AcknowledgeRequest` | `AcknowledgeResponse` | `NO_SIDE_EFFECTS` | prompt | no | Confirms that a client received a prompt and reports whether it is still waiting for an answer. |
| `/icebath.plugins.agent.v1.AgentService/Roster` | `RosterRequest` | `RosterResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the profile's sessions that still have subagents or background commands running, whether or not a client has them open. |
| `/icebath.plugins.agent.v1.AgentService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Runs one registered slash command for a session and returns what it said instead of posting it to the session. |
| `/icebath.plugins.agent.v1.AgentService/Inject` | `InjectRequest` | `InjectResponse` | `IDEMPOTENT` | prompt | no | Queues a message on a running session the caller may write, for a named sender, without the user typing a prompt. |
| `/icebath.plugins.agent.v1.AgentService/Methods` | `MethodsRequest` | `MethodsResponse` | `IDEMPOTENT` | long | no | Lists the methods running extensions registered for clients to call. |
| `/icebath.plugins.agent.v1.AgentService/Call` | `CallRequest` | `CallResponse` | `IDEMPOTENT` | long | no | Calls a method an extension registered and returns the JSON value it answered. |
| `/icebath.plugins.agent.v1.AgentService/Changes` | `ChangesRequest` | stream `Change` | `NO_SIDE_EFFECTS` | stream | no | Streams a signal each time something a client lists changed, so the client fetches it again instead of polling. |
| `/icebath.plugins.agent.v1.AgentService/Todos` | `TodosRequest` | `TodosResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the session's task list as the agent last wrote it. |
| `/icebath.plugins.agent.v1.AgentService/Battery` | `BatteryRequest` | `BatteryResponse` | `NO_SIDE_EFFECTS` | long | no | Reports the battery of the machine the server runs on. |
| `/icebath.plugins.agent.v1.AgentService/ReloadEnv` | `ReloadEnvRequest` | `ReloadEnvResponse` | `IDEMPOTENT` | prompt | no | Reads the profile's .env file again and reports the names of the variables it sets. |
| `/icebath.plugins.agent.v1.AgentService/SetEdits` | `SetEditsRequest` | `SetEditsResponse` | `IDEMPOTENT` | prompt | no | Sets or clears the session's file edit approval policy, refusing a change made against a stale session revision. |
| `/icebath.plugins.agent.v1.AgentService/Workdir` | `WorkdirRequest` | `WorkdirResponse` | `IDEMPOTENT` | long | no | Reports the session's working directory on its terminal backend, and repairs one that is gone or left behind. |
| `/icebath.plugins.agent.v1.AgentService/Btw` | `BtwRequest` | `BtwResponse` | `IDEMPOTENT` | prompt | no | Asks a side question about the session without adding it to the conversation or waiting behind its reply. |
| `/icebath.plugins.agent.v1.AgentService/Background` | `BackgroundRequest` | `BackgroundResponse` | `IDEMPOTENT` | prompt | no | Starts a background task on the session's model, folder and settings, in a session of its own. |
| `/icebath.plugins.agent.v1.AgentService/Aliases` | `AliasesRequest` | `AliasesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists configured model aliases for a profile. |
| `/icebath.plugins.agent.v1.AgentService/SaveAlias` | `SaveAliasRequest` | `SaveAliasResponse` | `IDEMPOTENT` | long | no | Creates or updates a model alias in a profile. |
| `/icebath.plugins.agent.v1.AgentService/RemoveAlias` | `RemoveAliasRequest` | `RemoveAliasResponse` | `IDEMPOTENT` | long | no | Removes a named model alias from a profile. |
| `/icebath.plugins.agent.v1.AgentService/QuickCommands` | `QuickCommandsRequest` | `QuickCommandsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists configured quick commands for a profile. |
| `/icebath.plugins.agent.v1.AgentService/SaveQuickCommand` | `SaveQuickCommandRequest` | `SaveQuickCommandResponse` | `IDEMPOTENT` | long | no | Creates or updates a quick command in a profile. |
| `/icebath.plugins.agent.v1.AgentService/RemoveQuickCommand` | `RemoveQuickCommandRequest` | `RemoveQuickCommandResponse` | `IDEMPOTENT` | long | no | Removes a named quick command from a profile. |
| `/icebath.plugins.agent.v1.AgentService/Personalities` | `PersonalitiesRequest` | `PersonalitiesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists configured agent personalities for a profile. |
| `/icebath.plugins.agent.v1.AgentService/SavePersonality` | `SavePersonalityRequest` | `SavePersonalityResponse` | `IDEMPOTENT` | long | no | Creates or updates an agent personality in a profile. |
| `/icebath.plugins.agent.v1.AgentService/RemovePersonality` | `RemovePersonalityRequest` | `RemovePersonalityResponse` | `IDEMPOTENT` | long | no | Removes a named agent personality from a profile. |

### `icebath.plugins.batch.v1.BatchService`

`proto/icebath/plugins/batch/v1/batch.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.batch.v1.BatchService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists profile batches (newest first), available toolset distributions, and default batch options. |
| `/icebath.plugins.batch.v1.BatchService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the List answer: the batches at once, then the whole answer again each time it differs from the last one sent, when a batch starts, saves its progress, begins or ends a row, ends or is removed in this or another icebath instance, or a setting changes. |
| `/icebath.plugins.batch.v1.BatchService/Get` | `NameRequest` | `GetResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns a batch's status, aggregated statistics, and trailing log lines. |
| `/icebath.plugins.batch.v1.BatchService/Rows` | `RowsRequest` | `RowsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns batch rows, optionally filtered by state. |
| `/icebath.plugins.batch.v1.BatchService/Start` | `StartRequest` | `BatchResponse` | `IDEMPOTENT` | long | no | Starts a new batch job running the agent on each dataset row. |
| `/icebath.plugins.batch.v1.BatchService/Stop` | `ChangeRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Stops an active batch while preserving completed rows, waiting up to 45 seconds for its active rows to stop. |
| `/icebath.plugins.batch.v1.BatchService/Continue` | `ChangeRequest` | `BatchResponse` | `IDEMPOTENT` | long | no | Resumes a stopped, failed or interrupted batch, skipping completed rows and retrying failed rows. |
| `/icebath.plugins.batch.v1.BatchService/Remove` | `ChangeRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Deletes a batch, its output files, and its row sessions, stopping it first when it runs in this instance. |

### `icebath.plugins.bitwarden.v1.BitwardenService`

`proto/icebath/plugins/bitwarden/v1/bitwarden.proto`

Sets up the Bitwarden Secrets Manager store, which loads every secret of one project through the bws program with a machine account access token. Turning the store on and off, loading it and previewing it are SecretService's.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.bitwarden.v1.BitwardenService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the Bitwarden settings as written, the regions a client offers, the bws program and how to make an access token. |
| `/icebath.plugins.bitwarden.v1.BitwardenService/Validate` | `ValidateRequest` | `ValidateResponse` | `NO_SIDE_EFFECTS` | long | no | Checks that the saved access token can list projects on the saved server. |
| `/icebath.plugins.bitwarden.v1.BitwardenService/Projects` | `ProjectsRequest` | `ProjectsResponse` | `IDEMPOTENT` | long | no | Lists the projects a token can see on a server, with the saved token when none is given. |
| `/icebath.plugins.bitwarden.v1.BitwardenService/Setup` | `SetupRequest` | `Preview` | `IDEMPOTENT` | long | no | Loads a project's secrets with a token, saves a new token, turns the store on for the project and server, and previews what the next load does with each secret. |
| `/icebath.plugins.bitwarden.v1.BitwardenService/Token` | `TokenRequest` | `TokenResponse` | `IDEMPOTENT` | long | no | Saves a new access token after Bitwarden accepts it, or without asking Bitwarden when verify is false, and loads the stores of the profile again. |

### `icebath.plugins.bots.v1.BotsService`

`proto/icebath/plugins/bots/v1/bots.proto`

Bots are profiles that other profiles and people message by handle, here, on peer icebaths, or on other connections that a relaying client keeps. Each request carries a profile in `profile`. An empty profile acts for the profile the calling window sends in Icebath-Profile, or for the server's active profile without one. Each `reason` field holds a reason code, and its `reason_words` sibling gives whole sentences in the caller's language (Icebath-Language) for a client to show unchanged.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.bots.v1.BotsService/Roster` | `RosterRequest` | `RosterResponse` | `IDEMPOTENT` | long | no | Lists local, peer and relayed bots with their bot sessions and message status, the peers that did not answer, and the local profiles Add can make bots. |
| `/icebath.plugins.bots.v1.BotsService/Bot` | `BotRequest` | `BotResponse` | `IDEMPOTENT` | long | no | Returns one bot with its bot session, queue status and newest messages. |
| `/icebath.plugins.bots.v1.BotsService/Add` | `AddRequest` | `AddResponse` | `IDEMPOTENT` | prompt | no | Makes a local profile a bot, or changes the title of a bot. |
| `/icebath.plugins.bots.v1.BotsService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Takes a local profile off the bot roster and keeps its profile and bot session. |
| `/icebath.plugins.bots.v1.BotsService/Chat` | `ChatRequest` | `ChatResponse` | `IDEMPOTENT` | prompt | no | Returns the session for a local bot, and creates that session on first use. |
| `/icebath.plugins.bots.v1.BotsService/Fresh` | `FreshRequest` | `FreshResponse` | `IDEMPOTENT` | prompt | no | Archives the session for a local bot, and the next message starts a new session. |
| `/icebath.plugins.bots.v1.BotsService/Send` | `SendRequest` | `SendResponse` | `IDEMPOTENT` | long | no | Sends a message to a bot, and waits for the reply when asked to. |
| `/icebath.plugins.bots.v1.BotsService/Messages` | `MessagesRequest` | `MessagesResponse` | `IDEMPOTENT` | long | no | Lists messages to and from bots, newest first. |
| `/icebath.plugins.bots.v1.BotsService/Message` | `MessageRequest` | `MessageResponse` | `IDEMPOTENT` | long | no | Returns one message, and waits for it to end when asked to. |
| `/icebath.plugins.bots.v1.BotsService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | prompt | no | Stops a queued or running message. |
| `/icebath.plugins.bots.v1.BotsService/Resend` | `ResendRequest` | `ResendResponse` | `IDEMPOTENT` | prompt | no | Sends an undelivered message again under a new ID. |
| `/icebath.plugins.bots.v1.BotsService/Unpause` | `UnpauseRequest` | `UnpauseResponse` | `IDEMPOTENT` | prompt | no | Lifts the loop guard pause for a local bot, so messages from other bots reach it again at once. |
| `/icebath.plugins.bots.v1.BotsService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Runs a /bots slash command and returns its output. |
| `/icebath.plugins.bots.v1.BotsService/Deliveries` | `DeliveriesRequest` | `DeliveriesResponse` | `IDEMPOTENT` | prompt | no | Lists the unsettled messages a bot sent to its local teammates, newest first, with the state of each teammate. |
| `/icebath.plugins.bots.v1.BotsService/Sync` | `SyncRequest` | `SyncResponse` | `IDEMPOTENT` | prompt | no | Replaces the bots a relaying client reaches on its other connections, so bots here can message them. |
| `/icebath.plugins.bots.v1.BotsService/Drain` | `DrainRequest` | `DrainResponse` | `IDEMPOTENT` | prompt | no | Claims every relayed message waiting for the client, and repeats the claimed messages still without a reply, oldest first. |
| `/icebath.plugins.bots.v1.BotsService/Outbox` | `OutboxRequest` | stream `OutboxResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the count of relayed messages waiting for the client and of claimed messages to stop, once at the start and again after each change. |
| `/icebath.plugins.bots.v1.BotsService/Reply` | `ReplyRequest` | `ReplyResponse` | `IDEMPOTENT` | prompt | no | Records the reply or error a relaying client got for a relayed message. |
| `/icebath.plugins.bots.v1.BotsService/Deliver` | `DeliverRequest` | `DeliverResponse` | `IDEMPOTENT` | long | no | Admits a message a relaying client carries from a bot on another connection, and returns its receipt. |
| `/icebath.plugins.bots.v1.BotsService/Watch` | `WatchRequest` | stream `WatchResponse` | `IDEMPOTENT` | stream | no | Streams the bot roster and, with bot set, one bot with its newest messages. |

### `icebath.plugins.browser.v1.BrowserService`

`proto/icebath/plugins/browser/v1/browser.proto`

Controls live Chromium DevTools browser connections and local browser profile copying. /browser runs the same verbs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.browser.v1.BrowserService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the attached browser endpoint, or disconnected status when launching managed browsers. |
| `/icebath.plugins.browser.v1.BrowserService/Connect` | `ConnectRequest` | stream `ConnectEvent` | `IDEMPOTENT` | stream | no | Connects to or launches a debuggable browser at the target address and saves the endpoint in profile settings. |
| `/icebath.plugins.browser.v1.BrowserService/Disconnect` | `DisconnectRequest` | `DisconnectResponse` | `IDEMPOTENT` | long | no | Detaches browser tools from the current endpoint and clears the saved address. |
| `/icebath.plugins.browser.v1.BrowserService/CloseProfile` | `CloseProfileRequest` | `CloseProfileResponse` | `IDEMPOTENT` | long | no | Closes the user's local browser so its profile data and sessions can be copied for agent use. |
| `/icebath.plugins.browser.v1.BrowserService/Services` | `ServicesRequest` | `ServicesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists local, cloud, and managed browser providers with their configuration status. |
| `/icebath.plugins.browser.v1.BrowserService/Installed` | `InstalledRequest` | `InstalledResponse` | `NO_SIDE_EFFECTS` | long | no | Lists browsers installed on the server host and profiles available in the default browser. |
| `/icebath.plugins.browser.v1.BrowserService/Codes` | `CodesRequest` | stream `CodeAsk` | `IDEMPOTENCY_UNKNOWN` | stream | no | Offers this client as the private one-time code prompt for an agent session while the stream stays open, streaming each code request the session's browser vault makes and each request's end. |
| `/icebath.plugins.browser.v1.BrowserService/Code` | `CodeRequest` | `CodeReply` | `IDEMPOTENT` | prompt | no | Delivers the one-time code for a pending request; the code goes straight to the waiting browser vault and is never stored or shown. |

### `icebath.plugins.camofox.v1.CamofoxService`

`proto/icebath/plugins/camofox/v1/camofox.proto`

Manages the camofox-browser server used by the camofox browser tools. /camofox runs the same verbs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.camofox.v1.CamofoxService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the configured server URL, session user identity mapping, and reachability. |
| `/icebath.plugins.camofox.v1.CamofoxService/Setup` | `SetupRequest` | `SetupResponse` | `IDEMPOTENT` | long | no | Saves the server URL and optional API key to the profile. |

### `icebath.plugins.checkpoints.v1.CheckpointService`

`proto/icebath/plugins/checkpoints/v1/checkpoints.proto`

File checkpoints: snapshots of a session's project saved before the agent changes files, which a restore brings back, and the store that keeps them per profile.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.checkpoints.v1.CheckpointService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | long | no | Lists checkpoints for a session's project, newest first. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/Diff` | `DiffRequest` | `DiffResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the diff in the session's project since a given checkpoint. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/Restore` | `RestoreRequest` | `RestoreResponse` | `IDEMPOTENT` | long | no | Restores a session's project or a single file to the state recorded in a checkpoint. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns disk usage and project status for a profile's checkpoint store. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/Prune` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | long | no | Deletes the checkpoints of projects unchanged for the retention period and of projects whose folder is gone that the request confirms, then drops the oldest checkpoints until the store fits its size limit, always keeping each project's newest. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/Clear` | `ClearRequest` | `ClearResponse` | `IDEMPOTENT` | long | no | Deletes all checkpoints for a profile. |
| `/icebath.plugins.checkpoints.v1.CheckpointService/ClearLegacy` | `ClearLegacyRequest` | `ClearLegacyResponse` | `IDEMPOTENT` | long | no | Deletes legacy checkpoint archives created before the current store format. |

### `icebath.plugins.codexappserver.v1.CodexAppService`

`proto/icebath/plugins/codexappserver/v1/codexappserver.proto`

Runs a profile's providers through the Codex program instead of icebath's own agent, and manages that program: its install, its own account, and the plugins and MCP servers set up in it. The slash command /codex runs the same actions.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.codexappserver.v1.CodexAppService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns Codex app server status, binary info, provider routing, and live session servers. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/Use` | `UseRequest` | `UseResponse` | `IDEMPOTENT` | long | no | Switches a profile or session provider between the Codex app server backend and its native request format. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/Install` | `InstallRequest` | `InstallResponse` | `IDEMPOTENT` | long | no | Installs or updates Codex to the pinned release via the package manager. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/Account` | `AccountRequest` | `AccountResponse` | `NO_SIDE_EFFECTS` | long | no | Reads the active account from Codex's own authentication state. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/SignIn` | `SignInRequest` | `SignInResponse` | `IDEMPOTENT` | long | no | Starts a Codex native sign-in flow and returns the login URL and optional device code. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/SignOut` | `SignOutRequest` | `SignOutResponse` | `IDEMPOTENT` | long | no | Signs out of Codex's native authentication. |
| `/icebath.plugins.codexappserver.v1.CodexAppService/Extras` | `ExtrasRequest` | `ExtrasResponse` | `NO_SIDE_EFFECTS` | long | no | Lists Codex's configured plugins and MCP servers. |

### `icebath.plugins.computeruse.v1.ComputerUseService`

`proto/icebath/plugins/computeruse/v1/computeruse.proto`

A profile's computer use driver on the server's computer: which driver the profile selected, whether it can run, what its health checks find, and the macOS privacy permissions the built-in cua-driver has. /computer answers from the same calls. Grant needs the grant protections:lower. An agent's ticket never carries it, and a caller not known to be the user waits for /confirm.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.computeruse.v1.ComputerUseService/Status` | `StatusRequest` | `DriverStatus` | `IDEMPOTENT` | long | no | Returns the selected driver: whether its program is installed, the version and runtime contract the program reports, whether its servers answer, its macOS privacy permissions, and whether it is ready. |
| `/icebath.plugins.computeruse.v1.ComputerUseService/Doctor` | `DoctorRequest` | `DoctorResponse` | `IDEMPOTENT` | long | no | Runs the selected driver's health checks and returns what each one found. |
| `/icebath.plugins.computeruse.v1.ComputerUseService/Permissions` | `PermissionsRequest` | `DriverPermissions` | `IDEMPOTENT` | long | no | Returns whether the selected driver has the macOS Accessibility and Screen Recording permissions. |
| `/icebath.plugins.computeruse.v1.ComputerUseService/Grant` | `GrantRequest` | `DriverPermissions` | `IDEMPOTENT` | long | no | Asks macOS for each privacy permission the built-in driver lacks, which shows the system's prompt on the server's computer, and returns the permissions the driver has once the request ends. |
| `/icebath.plugins.computeruse.v1.ComputerUseService/Drivers` | `DriversRequest` | `DriversResponse` | `IDEMPOTENT` | long | no | Lists the computer use drivers a profile can select: the built-in cua-driver and drivers provided by extensions. |

### `icebath.plugins.connector.v1.ConnectorService`

`proto/icebath/plugins/connector/v1/connector.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.connector.v1.ConnectorService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Reports a profile's relay connector link: whether it is set up and connected, why it holds no credentials, and per fronted chat app the negotiated capabilities, the shared bot address, and the chat accounts linked to this agent. |
| `/icebath.plugins.connector.v1.ConnectorService/RequestLink` | `RequestLinkRequest` | `RequestLinkResponse` | `IDEMPOTENT` | long | no | Mints a one-time code that links the chat account which sends it to the shared bot to this agent. |
| `/icebath.plugins.connector.v1.ConnectorService/LinkState` | `LinkStateRequest` | `LinkStateResponse` | `IDEMPOTENT` | long | no | Reports whether a link code is still waiting to be redeemed. |
| `/icebath.plugins.connector.v1.ConnectorService/Unlink` | `UnlinkRequest` | `UnlinkResponse` | `IDEMPOTENT` | long | no | Removes a linked chat account from this agent. |
| `/icebath.plugins.connector.v1.ConnectorService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a /connector slash command line and returns the formatted output. |

### `icebath.plugins.cron.v1.CronService`

`proto/icebath/plugins/cron/v1/cron.proto`

Scheduled jobs of a profile: prompts and scripts that run on a schedule, their runs, notepads, incidents and delivery, and the scheduler that checks them.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.cron.v1.CronService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists profile jobs ordered by next scheduled run, with the state of the scheduler and the pending suggestions. |
| `/icebath.plugins.cron.v1.CronService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the List answer: the jobs at once, then the whole answer again each time it differs from the last one sent, when a job is created, changed, paused, resumed, removed, starts or ends a run, opens, alerts or closes an incident, is delayed by a provider limit, when a suggestion is made, accepted or dismissed, when the profile's job settings, its chat apps or the health of its job store change, in this or another icebath process, and when the passing of time alone moves a job's run times or ends a delay. |
| `/icebath.plugins.cron.v1.CronService/Save` | `SaveRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Creates a new job or updates an existing job by ID. |
| `/icebath.plugins.cron.v1.CronService/Pause` | `JobRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Pauses a scheduled job, indefinitely or until JobRequest.until, keeping its next run for the catch-up rules. |
| `/icebath.plugins.cron.v1.CronService/Resume` | `ResumeRequest` | `JobResponse` | `IDEMPOTENT` | long | no | Resumes a paused job now or at ResumeRequest.until, or arms a completed one-time job for another run at ResumeRequest.until or now. |
| `/icebath.plugins.cron.v1.CronService/Remove` | `RemoveRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Deletes a job with its outputs, notepad and incidents, and stops a run of it in progress. |
| `/icebath.plugins.cron.v1.CronService/Run` | `RunRequest` | `JobResponse` | `IDEMPOTENT` | long | no | Runs a job now with optional one-off context. |
| `/icebath.plugins.cron.v1.CronService/Cancel` | `JobRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Cancels an active job run on this or another icebath instance. |
| `/icebath.plugins.cron.v1.CronService/Outputs` | `JobRequest` | `OutputsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists saved run outputs for a job, newest first. |
| `/icebath.plugins.cron.v1.CronService/Output` | `OutputRequest` | `OutputResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads one saved run output of a job, a path Outputs listed. |
| `/icebath.plugins.cron.v1.CronService/Notes` | `JobRequest` | `NotesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the persistent key-value notes a job's runs read and write. |
| `/icebath.plugins.cron.v1.CronService/Note` | `NoteRequest` | `NotesResponse` | `IDEMPOTENT` | prompt | no | Sets, deletes or renames a note of a job's notepad and returns the notepad. |
| `/icebath.plugins.cron.v1.CronService/Blueprints` | `BlueprintsRequest` | `BlueprintsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the job blueprints built in and offered by extensions. |
| `/icebath.plugins.cron.v1.CronService/Fill` | `FillRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Creates a job from a blueprint filled with slot values. |
| `/icebath.plugins.cron.v1.CronService/Suggestions` | `SuggestionsRequest` | `SuggestionsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists pending job suggestions. |
| `/icebath.plugins.cron.v1.CronService/Accept` | `SuggestionRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Accepts a pending suggestion, creating its job. |
| `/icebath.plugins.cron.v1.CronService/Dismiss` | `SuggestionRequest` | `DismissResponse` | `IDEMPOTENT` | prompt | no | Dismisses a pending suggestion permanently, so it is not offered again. |
| `/icebath.plugins.cron.v1.CronService/Preview` | `PreviewRequest` | `PreviewResponse` | `NO_SIDE_EFFECTS` | prompt | no | Parses a schedule expression and returns upcoming run times or validation errors. |
| `/icebath.plugins.cron.v1.CronService/Incidents` | `IncidentsRequest` | `IncidentsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists job incidents for the profile, ordered by most recent activity, and for one job also its failed runs in the run ledger. |
| `/icebath.plugins.cron.v1.CronService/Ack` | `AckRequest` | `AckResponse` | `IDEMPOTENT` | prompt | no | Acknowledges an open incident to suppress repeat alerts for the same error until a different error occurs. |
| `/icebath.plugins.cron.v1.CronService/Lift` | `LiftRequest` | `LiftResponse` | `IDEMPOTENT` | prompt | no | Clears a provider rate-limit or quota hold so blocked jobs resume according to their misfire policy. |
| `/icebath.plugins.cron.v1.CronService/Inbox` | `InboxRequest` | `InboxResponse` | `IDEMPOTENT` | prompt | no | Lists job runs filed into the profile inbox, newest first, with the unread count. |
| `/icebath.plugins.cron.v1.CronService/MarkInbox` | `MarkInboxRequest` | `MarkInboxResponse` | `IDEMPOTENT` | prompt | no | Marks an inbox item read or unread. |
| `/icebath.plugins.cron.v1.CronService/Tick` | `TickRequest` | `TickResponse` | `IDEMPOTENT` | long | no | Checks the profile's jobs now and starts the runs that are due. |
| `/icebath.plugins.cron.v1.CronService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports whether the profile's jobs are being scheduled: the scheduler serving them, its heartbeat, the job store and the next run. |
| `/icebath.plugins.cron.v1.CronService/Doctor` | `DoctorRequest` | `DoctorResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists health problems of the profile's jobs, such as overdue runs, failing deliveries, or missing scripts. |
| `/icebath.plugins.cron.v1.CronService/Catalog` | `CatalogRequest` | `CatalogResponse` | `IDEMPOTENT` | prompt | no | Adds the catalog starter automations not yet offered or answered to the pending suggestions. |
| `/icebath.plugins.cron.v1.CronService/ClearSuggestions` | `ClearSuggestionsRequest` | `ClearSuggestionsResponse` | `IDEMPOTENT` | prompt | no | Removes accepted suggestion records. |

### `icebath.plugins.curator.v1.CuratorService`

`proto/icebath/plugins/curator/v1/curator.proto`

Manages agent-authored skills: marks unused skills stale, archives expired skills, consolidates overlapping skills, and tracks reversible run history.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.curator.v1.CuratorService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns curator configuration, run history, and managed skill states. |
| `/icebath.plugins.curator.v1.CuratorService/Run` | `RunRequest` | stream `RunEvent` | `IDEMPOTENT` | stream | no | Executes a curator pass or dry-run preview, streaming progress events. |
| `/icebath.plugins.curator.v1.CuratorService/Stop` | `StopRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Aborts an active curator run. |
| `/icebath.plugins.curator.v1.CuratorService/Pause` | `PauseRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Pauses or resumes scheduled curator runs. |
| `/icebath.plugins.curator.v1.CuratorService/Pin` | `PinRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Pins or unpins a skill to exempt it from curator changes. |
| `/icebath.plugins.curator.v1.CuratorService/Lock` | `LockRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Locks or unlocks a skill to prevent agent edits. |
| `/icebath.plugins.curator.v1.CuratorService/Adopt` | `SkillRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Adopts a skill under agent ownership so the curator manages its lifecycle. |
| `/icebath.plugins.curator.v1.CuratorService/Archive` | `SkillRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Moves a skill to the archive. |
| `/icebath.plugins.curator.v1.CuratorService/Restore` | `SkillRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Restores an archived skill. |
| `/icebath.plugins.curator.v1.CuratorService/Undo` | `UndoRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Reverts all file changes made by a specific curator run. |
| `/icebath.plugins.curator.v1.CuratorService/Prune` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | long | no | Archives skills unused for the specified number of days, or previews matches. |
| `/icebath.plugins.curator.v1.CuratorService/Purge` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | long | no | Permanently deletes archived skills older than the specified number of days, or previews matches. |
| `/icebath.plugins.curator.v1.CuratorService/Changes` | `ChangesRequest` | `ChangesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists recorded skill modifications, newest first. |
| `/icebath.plugins.curator.v1.CuratorService/Revert` | `RevertRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Reverts a single recorded skill change. |
| `/icebath.plugins.curator.v1.CuratorService/Snapshots` | `SnapshotsRequest` | `SnapshotsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists skill tree snapshots taken before runs, newest first. |
| `/icebath.plugins.curator.v1.CuratorService/SnapshotDiff` | `SnapshotRequest` | `SnapshotDiffResponse` | `NO_SIDE_EFFECTS` | prompt | no | Compares a snapshot against the subsequent snapshot or the current skill tree. |
| `/icebath.plugins.curator.v1.CuratorService/RestoreSnapshot` | `RestoreSnapshotRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Restores all skills or a single skill from a snapshot. |
| `/icebath.plugins.curator.v1.CuratorService/RemoveSnapshot` | `RemoveSnapshotRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Deletes a snapshot. |
| `/icebath.plugins.curator.v1.CuratorService/TakeSnapshot` | `TakeSnapshotRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Creates a manual snapshot of the skill tree. |

### `icebath.plugins.design.v1.DesignService`

`proto/icebath/plugins/design/v1/design.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.design.v1.DesignService/Status` | `StatusRequest` | `StatusResponse` | `IDEMPOTENT` | long | no | Returns design pack status, Impeccable engine availability, Hallmark lint settings, and runtime check tallies. |
| `/icebath.plugins.design.v1.DesignService/Pack` | `PackRequest` | `PackResponse` | `IDEMPOTENT` | long | no | Enables or disables a design pack for the profile. |
| `/icebath.plugins.design.v1.DesignService/Engine` | `EngineRequest` | `EngineResponse` | `IDEMPOTENT` | long | no | Locates the Impeccable engine binary, optionally downloading and verifying it. |
| `/icebath.plugins.design.v1.DesignService/Lint` | `LintRequest` | `LintResponse` | `IDEMPOTENT` | prompt | no | Configures where Hallmark lint runs (globally or per project). |
| `/icebath.plugins.design.v1.DesignService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a /design, /hallmark-install, or /hallmark-install-hook command and returns its output. |

### `icebath.plugins.device.v1.DeviceService`

`proto/icebath/plugins/device/v1/device.proto`

Lets a client offer the user's own computer to the agent's tool calls. A window declares the computer with ServerService.Declare and then keeps Serve open: the server sends it every request that acts on that computer, and the client answers each one. Requests reach only the window that declared the device, and only for sessions in profiles its connection reaches. The client is the authority: it mints every grant, checks the grant on every exec and refuses anything else.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.device.v1.DeviceService/Serve` | stream `ServeRequest` | stream `ServeResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Carries requests to the calling window's declared device and the answers back. |

### `icebath.plugins.diskcleanup.v1.DiskCleanupService`

`proto/icebath/plugins/diskcleanup/v1/diskcleanup.proto`

Tracks the temporary files the agent creates in a profile and deletes them when they are due: the status of a profile and its changes, cleanup runs, tracking a path by hand, and the /disk-cleanup verbs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns tracked paths, pending cleanup actions, and cumulative cleanup stats for a profile. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Watch` | `StatusRequest` | stream `StatusResponse` | `NO_SIDE_EFFECTS` | stream | no | Sends the status of a profile at once, and again each time it changes: the tracking record is written, a cleanup run starts or ends, a disk_cleanup setting changes, a tracked path changes on disk, or a tracked path grows a day older. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Run` | `RunRequest` | `RunResponse` | `IDEMPOTENT` | long | no | Immediately deletes all paths due for cleanup without prompting and returns the run summary. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Track` | `TrackRequest` | `TrackResponse` | `IDEMPOTENT` | long | no | Registers a path under the given category, or infers the category when empty. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Forget` | `ForgetRequest` | `ForgetResponse` | `IDEMPOTENT` | long | no | Stops tracking a path without deleting it from disk. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Delete` | `DeleteRequest` | `RunResponse` | `IDEMPOTENT` | long | no | Deletes one tracked path in any category when Item.deletable is true for it. |
| `/icebath.plugins.diskcleanup.v1.DiskCleanupService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes the words that follow /disk-cleanup in a typed slash command, and returns the formatted answer. |

### `icebath.plugins.egress.v1.EgressService`

`proto/icebath/plugins/egress/v1/egress.proto`

Manages the iron-proxy TLS-intercepting egress firewall that substitutes placeholder tokens for real provider API keys. The slash command /egress runs the same actions.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.egress.v1.EgressService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns proxy configuration, binary details, process state, token mappings, uncovered providers and the warnings a client shows before it asks for a token rotation. |
| `/icebath.plugins.egress.v1.EgressService/Turn` | `TurnRequest` | stream `TurnEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Enables or disables egress key hiding (bootstrapping and starting or stopping the proxy), streaming progress lines and the final state. |
| `/icebath.plugins.egress.v1.EgressService/Start` | `StartRequest` | `StartResponse` | `IDEMPOTENT` | long | no | Starts the egress proxy with its saved configuration once the start checks pass: Hide is on and the credential source can provide the keys. |
| `/icebath.plugins.egress.v1.EgressService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | long | no | Stops the running egress proxy. |
| `/icebath.plugins.egress.v1.EgressService/Restart` | `RestartRequest` | `RestartResponse` | `IDEMPOTENT` | long | no | Stops the running proxy and starts it again with its saved configuration, so it reads changed API keys. |
| `/icebath.plugins.egress.v1.EgressService/Reload` | `ReloadRequest` | `ReloadResponse` | `IDEMPOTENT` | long | no | Reloads proxy rules from proxy.yaml without dropping active connections. |
| `/icebath.plugins.egress.v1.EgressService/Text` | `TextRequest` | `TextResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the plain-text status report /egress shows. |

### `icebath.plugins.generate.v1.GenerateService`

`proto/icebath/plugins/generate/v1/generate.proto`

Manages the image and video generation services image_generate and video_generate use, and previews images on the server's computer.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.generate.v1.GenerateService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists generation services for a media kind along with readiness status and active selection. |
| `/icebath.plugins.generate.v1.GenerateService/Models` | `ModelsRequest` | `ModelsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the models a generation service offers, fetching them live where the service lists them live. |
| `/icebath.plugins.generate.v1.GenerateService/Choose` | `ChooseRequest` | `ChooseResponse` | `IDEMPOTENT` | long | no | Selects a service for a media kind while preserving its existing model setting; clears selection to auto-select the first ready service when empty. |
| `/icebath.plugins.generate.v1.GenerateService/Model` | `ModelRequest` | `ChooseResponse` | `IDEMPOTENT` | long | no | Sets the model a service makes images or videos with. |
| `/icebath.plugins.generate.v1.GenerateService/Videos` | `VideosRequest` | `ChooseResponse` | `IDEMPOTENT` | long | no | Enables or disables video generation. |
| `/icebath.plugins.generate.v1.GenerateService/Generate` | `GenerateRequest` | `GenerateResponse` | `IDEMPOTENT` | long | no | Generates one image on the active image service outside a tool call and returns it as a data URL a renderer can show directly. |
| `/icebath.plugins.generate.v1.GenerateService/Preview` | `PreviewRequest` | stream `PreviewResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams an upright preview, as PNG, of an image on the server's computer that a session reads: a file in the profile's media folders, where icebath keeps what tools save and generate and which stored tool results name (read on the server's computer whether the path is the one there or the one in the session's sandbox), or a file in the session's own folder when the session runs its commands on the server's computer and no file guard keeps it from the session's tools. |

### `icebath.plugins.googlemeet.v1.MeetService`

`proto/icebath/plugins/googlemeet/v1/googlemeet.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.googlemeet.v1.MeetService/Status` | `NodeRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns current or latest call status and bot state for the profile. |
| `/icebath.plugins.googlemeet.v1.MeetService/Join` | `JoinRequest` | `CallResponse` | `IDEMPOTENT` | long | no | Instructs the bot to join a call locally or on a peer node. |
| `/icebath.plugins.googlemeet.v1.MeetService/Leave` | `LeaveRequest` | `CallResponse` | `IDEMPOTENT` | long | no | Instructs the bot to leave the active call. |
| `/icebath.plugins.googlemeet.v1.MeetService/Say` | `SayRequest` | `SaidResponse` | `IDEMPOTENT` | long | no | Converts text to speech and plays it in the active call. |
| `/icebath.plugins.googlemeet.v1.MeetService/Transcript` | `TranscriptRequest` | `TranscriptResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the transcript for a call. |
| `/icebath.plugins.googlemeet.v1.MeetService/Calls` | `NodeRequest` | `CallsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists recorded calls for the profile, newest first. |
| `/icebath.plugins.googlemeet.v1.MeetService/SignIn` | `ProfileRequest` | `SignInResponse` | `IDEMPOTENT` | long | no | Opens the bot browser to the Google sign-in page for manual authentication. |
| `/icebath.plugins.googlemeet.v1.MeetService/SignedIn` | `ProfileRequest` | `SignInResponse` | `IDEMPOTENT` | long | no | Closes the sign-in browser and reports whether Google authentication succeeded. |
| `/icebath.plugins.googlemeet.v1.MeetService/SignOut` | `ProfileRequest` | `SignInResponse` | `IDEMPOTENT` | long | no | Clears the bot's Google credentials so subsequent joins run as a guest. |
| `/icebath.plugins.googlemeet.v1.MeetService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a local /meet slash command and returns its output. |

### `icebath.plugins.hooks.v1.HooksService`

`proto/icebath/plugins/hooks/v1/hooks.proto`

Manages profile shell hooks and outbound webhooks: listing, editing, approval, validation, and test execution.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.hooks.v1.HooksService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists all configured shell hooks, webhooks, hook folders, and supported event points. |
| `/icebath.plugins.hooks.v1.HooksService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the listing List returns once on subscribe and again each time it changes: a setting edit, an allowlist write, an approval held in memory, a changed hook script or HOOK.yaml, a hook folder appearing or going, or a hook run recorded. |
| `/icebath.plugins.hooks.v1.HooksService/Add` | `AddRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Adds a shell hook to an event and optionally approves it. |
| `/icebath.plugins.hooks.v1.HooksService/Edit` | `EditRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Updates fields on an existing shell hook, or moves it to another event with its approval. |
| `/icebath.plugins.hooks.v1.HooksService/Remove` | `RemoveRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes a shell hook from settings. |
| `/icebath.plugins.hooks.v1.HooksService/Allow` | `AllowRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Approves a shell hook command to run. |
| `/icebath.plugins.hooks.v1.HooksService/Revoke` | `RevokeRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Revokes approval for a hook command on one event, or on every event when the event is empty, while keeping its configuration. |
| `/icebath.plugins.hooks.v1.HooksService/Test` | `TestRequest` | `TestResponse` | `IDEMPOTENT` | long | no | Runs the hooks of an event once against a sample payload, or one hook when a command is given. |
| `/icebath.plugins.hooks.v1.HooksService/Check` | `CheckRequest` | `CheckResponse` | `IDEMPOTENT` | long | no | Validates hook scripts, approvals, modification state, and sample execution. |
| `/icebath.plugins.hooks.v1.HooksService/Accept` | `AcceptRequest` | `AcceptResponse` | `IDEMPOTENT` | long | no | Approves every shell hook and hook folder of the profile that is not approved yet. |
| `/icebath.plugins.hooks.v1.HooksService/Match` | `MatchRequest` | `MatchResponse` | `NO_SIDE_EFFECTS` | prompt | no | Validates a tool matcher pattern for an event and reports which tools of the profile it names and covers. |
| `/icebath.plugins.hooks.v1.HooksService/AddWebhook` | `AddWebhookRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Adds an outbound webhook endpoint. |
| `/icebath.plugins.hooks.v1.HooksService/EditWebhook` | `EditWebhookRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Updates fields on an outbound webhook. |
| `/icebath.plugins.hooks.v1.HooksService/RemoveWebhook` | `RemoveWebhookRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes an outbound webhook from settings. |
| `/icebath.plugins.hooks.v1.HooksService/TestWebhook` | `TestWebhookRequest` | `TestWebhookResponse` | `IDEMPOTENT` | long | no | Sends a sample event payload to a webhook and reports the HTTP response, or reports that the webhook is paused. |
| `/icebath.plugins.hooks.v1.HooksService/AllowFolder` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Approves a hook folder for its current HOOK.yaml and referenced files. |
| `/icebath.plugins.hooks.v1.HooksService/RevokeFolder` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Revokes approval for a hook folder while leaving files intact. |
| `/icebath.plugins.hooks.v1.HooksService/SwitchFolder` | `SwitchFolderRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Enables or disables a hook folder for the profile while keeping its approval. |
| `/icebath.plugins.hooks.v1.HooksService/TestFolder` | `TestFolderRequest` | `TestResponse` | `IDEMPOTENT` | long | no | Executes a hook folder against a sample event. |

### `icebath.plugins.kanban.v1.KanbanService`

`proto/icebath/plugins/kanban/v1/kanban.proto`

KanbanService runs the shared task board: boards, tasks and their moves, worker attempts, subscriptions, dispatch and upkeep. Every /kanban verb has a typed RPC here, and Command runs /kanban words for clients that pass slash text through.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.kanban.v1.KanbanService/Boards` | `BoardsRequest` | `BoardsResponse` | `IDEMPOTENT` | prompt | no | Lists the boards, marking the active board and including per-column task counts. |
| `/icebath.plugins.kanban.v1.KanbanService/WatchBoards` | `BoardsRequest` | stream `BoardsResponse` | `IDEMPOTENT` | stream | no | Streams the boards as Boards lists them: the list at once, then the whole list again each time it changes (a board made, changed, archived or deleted, its task counts, the active board, or the name of a linked project), whether this server or another icebath process made the change. |
| `/icebath.plugins.kanban.v1.KanbanService/SaveBoard` | `SaveBoardRequest` | `BoardsResponse` | `IDEMPOTENT` | long | no | Creates a board, restores an archived board with the same slug, or updates an existing board. |
| `/icebath.plugins.kanban.v1.KanbanService/UseBoard` | `UseBoardRequest` | `BoardsResponse` | `IDEMPOTENT` | prompt | no | Sets the default active board. |
| `/icebath.plugins.kanban.v1.KanbanService/RemoveBoard` | `RemoveBoardRequest` | `BoardsResponse` | `IDEMPOTENT` | prompt | no | Archives a board (reversible) or permanently deletes it. |
| `/icebath.plugins.kanban.v1.KanbanService/ShowBoard` | `ShowBoardRequest` | `ShowBoardResponse` | `IDEMPOTENT` | prompt | no | Returns one board with its database path and task counts including archived tasks. |
| `/icebath.plugins.kanban.v1.KanbanService/ExportBoard` | `ExportBoardRequest` | `ExportBoardResponse` | `IDEMPOTENT` | long | no | Exports a board into a portable archive on the server's computer, and returns the archive bytes when asked. |
| `/icebath.plugins.kanban.v1.KanbanService/ImportBoard` | `ImportBoardRequest` | `ImportBoardResponse` | `IDEMPOTENT` | long | no | Creates a board from an exported archive, read from the server's computer or sent as bytes. |
| `/icebath.plugins.kanban.v1.KanbanService/InitBoard` | `InitBoardRequest` | `InitBoardResponse` | `IDEMPOTENT` | prompt | no | Initializes a board's database when needed and reports the profiles that can take tasks and why ready tasks would wait. |
| `/icebath.plugins.kanban.v1.KanbanService/Tasks` | `TasksRequest` | `TasksResponse` | `IDEMPOTENT` | prompt | no | Lists columns and tasks for a board ordered by priority, along with eligible assignee profiles. |
| `/icebath.plugins.kanban.v1.KanbanService/Task` | `TaskRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Returns full task details including dependencies, comments, runs, attachments, warnings, and available moves. |
| `/icebath.plugins.kanban.v1.KanbanService/Save` | `SaveRequest` | `TaskResponse` | `IDEMPOTENT` | long | no | Creates a task, or updates the title, details, priority, writable folders or completion record of an existing task. |
| `/icebath.plugins.kanban.v1.KanbanService/Move` | `MoveRequest` | `TaskResponse` | `IDEMPOTENT` | long | no | Moves a task with one of its available moves. |
| `/icebath.plugins.kanban.v1.KanbanService/Comment` | `CommentRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Appends a comment to a task for its assigned worker. |
| `/icebath.plugins.kanban.v1.KanbanService/Assign` | `AssignRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Assigns a task to a profile or unassigns it, stopping a running worker first when reclaim is set. |
| `/icebath.plugins.kanban.v1.KanbanService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Archives a task or permanently deletes an already archived task. |
| `/icebath.plugins.kanban.v1.KanbanService/Reclaim` | `ReclaimRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Stops a running task's worker and returns the task to its queue. |
| `/icebath.plugins.kanban.v1.KanbanService/SetModel` | `SetModelRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Sets or clears a task's model, provider and reasoning effort for its next attempt. |
| `/icebath.plugins.kanban.v1.KanbanService/SetWorkspace` | `SetWorkspaceRequest` | `TaskResponse` | `IDEMPOTENT` | long | no | Sets a task's workspace for its next attempt. |
| `/icebath.plugins.kanban.v1.KanbanService/Claim` | `ClaimRequest` | `ClaimResponse` | `IDEMPOTENT` | long | no | Claims a ready or review task by hand for work done outside icebath and prepares its workspace. |
| `/icebath.plugins.kanban.v1.KanbanService/Heartbeat` | `HeartbeatRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Records a heartbeat on a running task, renewing the lease of a hand claim. |
| `/icebath.plugins.kanban.v1.KanbanService/Attach` | `AttachRequest` | `TaskResponse` | `IDEMPOTENT` | long | no | Attaches a file to a task, sent as bytes or read from the server's computer. |
| `/icebath.plugins.kanban.v1.KanbanService/Detach` | `DetachRequest` | `TaskResponse` | `IDEMPOTENT` | prompt | no | Deletes an attachment. |
| `/icebath.plugins.kanban.v1.KanbanService/Download` | `DownloadRequest` | `DownloadResponse` | `IDEMPOTENT` | prompt | no | Returns an attachment with the bytes of its stored file. |
| `/icebath.plugins.kanban.v1.KanbanService/Link` | `LinkRequest` | `LinkResponse` | `IDEMPOTENT` | prompt | no | Adds a dependency: the child starts once the parent is done. |
| `/icebath.plugins.kanban.v1.KanbanService/Unlink` | `LinkRequest` | `LinkResponse` | `IDEMPOTENT` | prompt | no | Removes a dependency between two tasks. |
| `/icebath.plugins.kanban.v1.KanbanService/Specify` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Has the helper model write up one triage task or every eligible one, then moves each to todo. |
| `/icebath.plugins.kanban.v1.KanbanService/Decompose` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Has the helper model split one triage task or every eligible one into routed subtasks. |
| `/icebath.plugins.kanban.v1.KanbanService/Bulk` | `BulkRequest` | `BulkResponse` | `IDEMPOTENT` | long | no | Applies the same change to many tasks, each on its own, and reports each outcome. |
| `/icebath.plugins.kanban.v1.KanbanService/Swarm` | `SwarmRequest` | `SwarmResponse` | `IDEMPOTENT` | long | no | Creates a swarm: a root task, parallel worker tasks, a verifier gate and a synthesizer. |
| `/icebath.plugins.kanban.v1.KanbanService/Blackboard` | `BlackboardRequest` | `BlackboardResponse` | `IDEMPOTENT` | prompt | no | Reads the blackboard of a swarm: the latest value of each key posted on its root task, with who posted it. |
| `/icebath.plugins.kanban.v1.KanbanService/Post` | `PostRequest` | `BlackboardResponse` | `IDEMPOTENT` | prompt | no | Posts a key and its JSON value on the blackboard of a swarm, as a structured comment on its root task. |
| `/icebath.plugins.kanban.v1.KanbanService/Estimate` | `EstimateRequest` | `EstimateResponse` | `IDEMPOTENT` | long | no | Asks the helper model for a rough token count and size of a task, by ID or from a title and details before it exists. |
| `/icebath.plugins.kanban.v1.KanbanService/Context` | `ContextRequest` | `TextResponse` | `IDEMPOTENT` | prompt | no | Returns the context given to a task's worker. |
| `/icebath.plugins.kanban.v1.KanbanService/Log` | `LogRequest` | `LogResponse` | `IDEMPOTENT` | prompt | no | Returns a task's worker log, or its last bytes. |
| `/icebath.plugins.kanban.v1.KanbanService/Runs` | `RunsRequest` | `RunsResponse` | `IDEMPOTENT` | prompt | no | Lists a task's attempts, oldest first, optionally only those with one outcome. |
| `/icebath.plugins.kanban.v1.KanbanService/Run` | `RunRequest` | `RunResponse` | `IDEMPOTENT` | prompt | no | Returns one attempt. |
| `/icebath.plugins.kanban.v1.KanbanService/Workers` | `WorkersRequest` | `WorkersResponse` | `IDEMPOTENT` | prompt | no | Lists the workers busy right now: the open attempts of running tasks. |
| `/icebath.plugins.kanban.v1.KanbanService/Inspect` | `RunRequest` | `InspectResponse` | `IDEMPOTENT` | prompt | no | Reports whether an attempt's worker is alive and what it is doing. |
| `/icebath.plugins.kanban.v1.KanbanService/Terminate` | `TerminateRequest` | `TerminateResponse` | `IDEMPOTENT` | prompt | no | Stops an open attempt by reclaiming its task. |
| `/icebath.plugins.kanban.v1.KanbanService/Stats` | `StatsRequest` | `StatsResponse` | `IDEMPOTENT` | prompt | no | Counts a board's tasks by status and by assignee, with the age of the oldest ready task. |
| `/icebath.plugins.kanban.v1.KanbanService/Assignees` | `AssigneesRequest` | `AssigneesResponse` | `IDEMPOTENT` | prompt | no | Lists the profiles on this computer and every assignee the board names, with their task counts by status. |
| `/icebath.plugins.kanban.v1.KanbanService/Diagnostics` | `DiagnosticsRequest` | `DiagnosticsResponse` | `IDEMPOTENT` | prompt | no | Lists the active diagnostics of a board's tasks, grouped by task. |
| `/icebath.plugins.kanban.v1.KanbanService/Workflow` | `WorkflowRequest` | `WorkflowResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the board columns in display order and every manual move between them, with the fields each move takes. |
| `/icebath.plugins.kanban.v1.KanbanService/Orchestration` | `OrchestrationRequest` | `OrchestrationResponse` | `IDEMPOTENT` | long | no | Returns how the board plans work, and changes each setting the request sets: the planner profile, the default assignee, and whether rough tasks are split and finished children promoted automatically. |
| `/icebath.plugins.kanban.v1.KanbanService/Subscribe` | `SubscribeRequest` | `SubscriptionsResponse` | `IDEMPOTENT` | prompt | no | Subscribes a chat or a session to a task's updates. |
| `/icebath.plugins.kanban.v1.KanbanService/Subscriptions` | `SubscriptionsRequest` | `SubscriptionsResponse` | `IDEMPOTENT` | prompt | no | Lists task subscriptions, for one task or the whole board. |
| `/icebath.plugins.kanban.v1.KanbanService/Unsubscribe` | `UnsubscribeRequest` | `SubscriptionsResponse` | `IDEMPOTENT` | prompt | no | Removes a chat's or a session's subscription to a task. |
| `/icebath.plugins.kanban.v1.KanbanService/HomeChannels` | `HomeChannelsRequest` | `HomeChannelsResponse` | `IDEMPOTENT` | long | no | Lists the home channel of every chat app and, for a task, whether the task notifies it. |
| `/icebath.plugins.kanban.v1.KanbanService/HomeSubscribe` | `HomeSubscribeRequest` | `HomeChannelsResponse` | `IDEMPOTENT` | long | no | Subscribes a task to a chat app's home channel. |
| `/icebath.plugins.kanban.v1.KanbanService/HomeUnsubscribe` | `HomeSubscribeRequest` | `HomeChannelsResponse` | `IDEMPOTENT` | long | no | Removes a task's subscription to a chat app's home channel. |
| `/icebath.plugins.kanban.v1.KanbanService/Dispatch` | `DispatchRequest` | `DispatchResponse` | `IDEMPOTENT` | long | no | Runs one dispatch pass on the board now, or a dry run that reports what would start. |
| `/icebath.plugins.kanban.v1.KanbanService/Gc` | `GcRequest` | `GcResponse` | `IDEMPOTENT` | long | no | Removes the workspaces of archived tasks, and events and logs older than the retention days. |
| `/icebath.plugins.kanban.v1.KanbanService/Repair` | `RepairRequest` | `RepairResponse` | `IDEMPOTENT` | long | no | Checks the board database and repairs index-only damage after backing the file up. |
| `/icebath.plugins.kanban.v1.KanbanService/Events` | `EventsRequest` | `EventsResponse` | `IDEMPOTENT` | prompt | no | Lists board or task events in chronological order after a cursor, or returns the most recent page when unset. |
| `/icebath.plugins.kanban.v1.KanbanService/WatchEvents` | `WatchEventsRequest` | stream `EventsResponse` | `IDEMPOTENT` | stream | no | Streams board events as they are written, and resumes from a cursor. |
| `/icebath.plugins.kanban.v1.KanbanService/EventKinds` | `EventKindsRequest` | `EventKindsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists every event kind the board records, in display order, with its title and meaning. |
| `/icebath.plugins.kanban.v1.KanbanService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Runs /kanban words (the text after the slash and the command name) and returns their output. |

### `icebath.plugins.langfuse.v1.LangfuseService`

`proto/icebath/plugins/langfuse/v1/langfuse.proto`

Exports a profile's session traces to a Langfuse project: whether export is on, where traces go, what they carry, and how delivery goes.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.langfuse.v1.LangfuseService/Status` | `ProfileRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns Langfuse tracing configuration, destination details, and delivery statistics for a profile. |
| `/icebath.plugins.langfuse.v1.LangfuseService/Watch` | `ProfileRequest` | stream `StatusResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the Status answer for a profile: the answer at once, then the whole answer again each time it differs from the last one sent, at most once a second, when a batch is sent, refused, dropped, retried or spooled to disk, an observation is queued, a traced turn, subagent or helper call opens or closes, the export service starts or stops, or a langfuse setting changes. |
| `/icebath.plugins.langfuse.v1.LangfuseService/Switch` | `SwitchRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Turns Langfuse trace export on or off for a profile. |
| `/icebath.plugins.langfuse.v1.LangfuseService/Test` | `TestRequest` | `TestResponse` | `IDEMPOTENT` | long | no | Sends a content-free test trace to the profile's Langfuse project to prove the address and both keys. |
| `/icebath.plugins.langfuse.v1.LangfuseService/Flush` | `ProfileRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Exports every queued and retrying observation of a profile at once. |

### `icebath.plugins.lines.v1.LineService`

`proto/icebath/plugins/lines/v1/lines.proto`

Runs the shell commands a person types after "!" in a session, in the session's folder on the server's computer or in the environment the session's commands run in, streaming output and recording each line beside the transcript, out of the model's sight.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.lines.v1.LineService/Run` | `RunRequest` | stream `RunEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Runs a shell command, streaming output chunks followed by the final record. |
| `/icebath.plugins.lines.v1.LineService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists shell commands run in the session in chronological order. |

### `icebath.plugins.llamacpp.v1.LocalModelsService`

`proto/icebath/plugins/llamacpp/v1/llamacpp.proto`

Manages local llama.cpp models on the server's computer: the engine ladder, the server lifecycle, the local models folder, the catalog, Hugging Face search, the discovery of other llama.cpp servers, and background jobs. The /llamacpp slash command runs the same verbs, so a verb does and says the same through either.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Overview` | `OverviewRequest` | `OverviewResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the computer's hardware, the engine ladder, the server state, the local models and the background jobs. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/WatchOverview` | `OverviewRequest` | stream `OverviewResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams what Overview answers at once, then again each time it changes: a job starts, moves, pauses or ends, the server starts or stops, a model loads, unloads, is used, downloaded or deleted, an engine is installed, fails or is cleared, supervision changes, or a setting changes. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Catalog` | `CatalogRequest` | `CatalogResponse` | `NO_SIDE_EFFECTS` | long | no | Returns catalog models annotated with hardware fit estimates and the top recommendation. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/WatchCatalog` | `CatalogRequest` | stream `CatalogResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams what Catalog answers at once, then again each time it changes: the catalog is refreshed, a model is downloaded or deleted, an engine is installed, fails or is cleared, the server starts or stops, a model's speed is measured, an architecture's needs are learned, or a setting changes. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Refresh` | `RefreshRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Refreshes the model catalog from Hugging Face. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Search` | `SearchRequest` | `SearchResponse` | `NO_SIDE_EFFECTS` | long | no | Searches Hugging Face for GGUF model repositories matching the words. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Files` | `FilesRequest` | `FilesResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the builds in a Hugging Face repository with hardware fit estimates and the repository's license. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/License` | `LicenseRequest` | `LicenseResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the license declared on a Hugging Face repository's model card. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Servers` | `ServersRequest` | `ServersResponse` | `NO_SIDE_EFFECTS` | long | no | Discovers other llama.cpp servers running on the server's computer, on the default llama-server port and the ports of the llamacpp.detect_ports setting, and the models they serve. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/AddServer` | `AddServerRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Adds a llama.cpp server Servers found to the profile as a model provider. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Install` | `InstallRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts a background job that installs the best compatible llama.cpp engine from the engine ladder, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Download` | `DownloadRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts a background job that downloads a catalog model or a chosen build of a Hugging Face repository, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Use` | `ModelRequest` | `JobResponse` | `IDEMPOTENT` | long | no | Starts a background job that makes a model the default for new sessions, installing the engine, downloading the model, starting the server and loading the model as needed, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Choose` | `ModelRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Makes an already downloaded model the default for new sessions without starting the server. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Check` | `ModelRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts a background job that verifies a downloaded model's files against their recorded SHA-256 checksums, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Load` | `ModelRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts a background job that loads a model into the local llama.cpp server, starting the server when it is stopped, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Unload` | `ModelRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Unloads a model from the local llama.cpp server. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Delete` | `ModelRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Unloads a model and deletes its files from the local models folder. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Start` | `StartRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts a background job that starts the local llama.cpp server, and answers with the job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Stop` | `StopRequest` | `ActionResponse` | `IDEMPOTENT` | long | no | Stops the local llama.cpp server. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Retry` | `RetryRequest` | `ActionResponse` | `IDEMPOTENT` | prompt | no | Clears the startup failure of an engine so the next server start tries it again. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Jobs` | `JobsRequest` | `JobsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists active and recently ended background jobs, oldest first. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Follow` | `JobRequest` | stream `Job` | `NO_SIDE_EFFECTS` | stream | no | Streams a job each time it changes, starting with how it is now, until it is done, failed or paused, and then ends. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/WatchJobs` | `JobsRequest` | stream `JobsResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams what Jobs answers at once, then again each time a job starts, moves, pauses or ends. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Pause` | `PauseRequest` | `ActionResponse` | `IDEMPOTENT` | prompt | no | Pauses a running job. |
| `/icebath.plugins.llamacpp.v1.LocalModelsService/Resume` | `ResumeRequest` | `JobResponse` | `IDEMPOTENT` | long | no | Starts a paused or failed job again under the same ID and answers with it: a download fetches the build it was given, a use job prepares its model, and an install, check, load or serve job does its work again. |

### `icebath.plugins.loops.v1.LoopsService`

`proto/icebath/plugins/loops/v1/loops.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.loops.v1.LoopsService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists active and past loops and heartbeats across profile sessions. |
| `/icebath.plugins.loops.v1.LoopsService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the List answer: the loops and heartbeats at once, then the whole answer again each time it differs from the last one sent, when one is set, wakes, finishes a wakeup, pauses, resumes or stops in this or another icebath instance, when a setting changes, and when a scheduled wakeup comes due. |
| `/icebath.plugins.loops.v1.LoopsService/Status` | `LoopRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Describes a session's loop, heartbeat, or both in plain text, with their entries. |
| `/icebath.plugins.loops.v1.LoopsService/SetLoop` | `SetLoopRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Configures a recurring loop on a session, replacing any existing loop. |
| `/icebath.plugins.loops.v1.LoopsService/SetHeartbeat` | `SetHeartbeatRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Configures an idle heartbeat on a session, replacing any existing heartbeat. |
| `/icebath.plugins.loops.v1.LoopsService/SetWritable` | `SetWritableRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Replaces the folders that wakeups of a session's loop or heartbeat may modify without prompting, keeping its schedule, run count and creation time. |
| `/icebath.plugins.loops.v1.LoopsService/Pause` | `LoopRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Pauses a session's loop or heartbeat. |
| `/icebath.plugins.loops.v1.LoopsService/Resume` | `LoopRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Resumes a paused or ended loop or heartbeat. |
| `/icebath.plugins.loops.v1.LoopsService/Stop` | `LoopRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Stops a session's loop or heartbeat and cancels any active wakeup. |

### `icebath.plugins.lsp.v1.LspService`

`proto/icebath/plugins/lsp/v1/lsp.proto`

Manages the language servers that check the files the agent edits, on the server's computer. /lsp runs the same verbs. Every RPC but Status and Which runs only for a client on the server's computer and a profile that is not hosted, and is refused with PermissionDenied otherwise.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.lsp.v1.LspService/Status` | `StatusRequest` | `StatusResponse` | `IDEMPOTENT` | prompt | no | Returns language server status and configuration for a profile. |
| `/icebath.plugins.lsp.v1.LspService/Install` | `InstallRequest` | stream `InstallEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Installs one language server or all installable servers, streaming progress and final results. |
| `/icebath.plugins.lsp.v1.LspService/Which` | `WhichRequest` | `WhichResponse` | `IDEMPOTENT` | prompt | no | Resolves the binary path for a language server. |
| `/icebath.plugins.lsp.v1.LspService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | long | no | Stops all running language servers for a profile; they restart on the next edit. |
| `/icebath.plugins.lsp.v1.LspService/Add` | `AddRequest` | `AddResponse` | `IDEMPOTENT` | long | no | Registers a custom language server with its start command and file extensions. |
| `/icebath.plugins.lsp.v1.LspService/Turn` | `TurnRequest` | `TurnResponse` | `IDEMPOTENT` | long | no | Enables or disables a language server. |
| `/icebath.plugins.lsp.v1.LspService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Deletes a user-added language server, or clears the overrides of a built-in one. |
| `/icebath.plugins.lsp.v1.LspService/Trust` | `TrustRequest` | `TrustResponse` | `IDEMPOTENT` | long | no | Marks skipped untrusted directories as trusted for a profile's language servers. |

### `icebath.plugins.mcp.v1.McpService`

`proto/icebath/plugins/mcp/v1/mcp.proto`

The MCP servers a profile's agent uses (adding, changing, testing, signing in, choosing their tools), the catalog, the connection prompts a session asks the user to answer, event subscriptions, and icebath serving MCP to other programs: the tools it offers (ServeTools, CallTool, Bridge), a session carried over a stream (Serve), and the address and key of its endpoint on the server's listener (Endpoint).

The endpoint, for an MCP client in any language: POST, GET and DELETE at \<server address>/p/\<profile>/v1/mcp (or /v1/mcp for the server's active profile), the Streamable HTTP transport of the MCP specification. Every request sends "Authorization: Bearer \<key>", the profile's API key (Endpoint gives it), or comes on a local client's connection that redeemed an Icebath-Ticket minted for purpose "native-http". The server password does not open a session, and OPTIONS answers a browser's preflight without a key. The POST of initialize starts a session and its answer carries Mcp-Session-Id, which every later request sends. A refused initialize does not start a session. A later request may send MCP-Protocol-Version with a revision the server speaks (400 for any other). POST answers application/json, or 202 when none of its messages is a request or the client cancelled every request in it. A body that is not JSON answers 400 with -32700, and JSON that is not a message or a batch of messages, such as an empty batch, answers 400 with -32600. GET opens the session's text/event-stream, which carries notifications/tools/list_changed for a session with the agent's tools once its client listed them, and replays from Last-Event-ID. DELETE ends the session. A request for an unknown, ended or expired session is answered 404 with -32001, and so is a POST when the session ended before it answered any request in it. The client then starts a new session. A request with an Origin passes when api.cors_origins lists that origin or "*", and is answered 403 otherwise. A profile with tools.mcp.serve.enabled off answers 404. Query parameters of the POST of initialize: tools=1 or 0 (the agent's tools besides the chat app tools, default tools.mcp.serve.tools), accept_hooks=1 or 0 (run hooks unasked, default tools.mcp.serve.accept_hooks), directory=\<folder on the server's computer> (where the agent's tools work, default the profile's folder for new sessions).

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.mcp.v1.McpService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the profile's MCP servers and their state, without connecting to any. |
| `/icebath.plugins.mcp.v1.McpService/Catalog` | `CatalogRequest` | `CatalogResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the catalog, marking the entries installed and the required values each one lacks. |
| `/icebath.plugins.mcp.v1.McpService/Save` | `SaveRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Checks and saves a server's settings, refusing unsafe ones. |
| `/icebath.plugins.mcp.v1.McpService/Check` | `CheckRequest` | `CheckResponse` | `IDEMPOTENT` | prompt | no | Checks a server's settings and says what Save would refuse, without saving. |
| `/icebath.plugins.mcp.v1.McpService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Removes a server, its sign-in and its event subscriptions, and with purge the folder a catalog install cloned. |
| `/icebath.plugins.mcp.v1.McpService/Enable` | `EnableRequest` | `EnableResponse` | `IDEMPOTENT` | long | no | Turns a server on or off. |
| `/icebath.plugins.mcp.v1.McpService/Get` | `GetRequest` | `GetResponse` | `IDEMPOTENT` | long | no | Returns one server, and with probe connects to it once to list its tools. |
| `/icebath.plugins.mcp.v1.McpService/Logout` | `LogoutRequest` | `LogoutResponse` | `IDEMPOTENT` | long | no | Clears the saved OAuth sign-in of one server or of every server, keeping their settings. |
| `/icebath.plugins.mcp.v1.McpService/Probe` | `ProbeRequest` | `ProbeResponse` | `IDEMPOTENT` | long | no | Connects to a server once to list its tools, prompts and resources, and says which tools its filter lets the agent use. |
| `/icebath.plugins.mcp.v1.McpService/SetFilter` | `SetFilterRequest` | `SetFilterResponse` | `IDEMPOTENT` | long | no | Replaces a server's include or exclude tool filter with the list given. |
| `/icebath.plugins.mcp.v1.McpService/SetTools` | `SetToolsRequest` | `SetToolsResponse` | `IDEMPOTENT` | long | no | Turns tools of a server on or off for the agent. |
| `/icebath.plugins.mcp.v1.McpService/Reconnect` | `ReconnectRequest` | `ReconnectResponse` | `IDEMPOTENT` | long | no | Changes how a server is reached: a command on the server's computer, an address, or an address it signs in to with OAuth. |
| `/icebath.plugins.mcp.v1.McpService/SetValue` | `SetValueRequest` | `SetValueResponse` | `IDEMPOTENT` | long | no | Saves a value a server's settings reference as ${NAME}, or clears it when the value is empty. |
| `/icebath.plugins.mcp.v1.McpService/HasValue` | `HasValueRequest` | `HasValueResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports whether a value is set, in the profile's MCP values or in the environment. |
| `/icebath.plugins.mcp.v1.McpService/SaveBearer` | `SaveBearerRequest` | `SaveBearerResponse` | `IDEMPOTENT` | long | no | Saves a bearer token for a server and returns the headers that send it. |
| `/icebath.plugins.mcp.v1.McpService/SaveKey` | `SaveKeyRequest` | `SaveKeyResponse` | `IDEMPOTENT` | long | no | Saves an API key for a server and points its settings at it: a bearer header for a remote server, an environment variable for a local one. |
| `/icebath.plugins.mcp.v1.McpService/InstallConfig` | `InstallConfigRequest` | `InstallConfigResponse` | `IDEMPOTENT` | long | no | Builds the settings a catalog entry installs with, without saving them. |
| `/icebath.plugins.mcp.v1.McpService/GitInstall` | `GitInstallRequest` | `GitInstallResponse` | `IDEMPOTENT` | long | no | Clones a catalog entry that installs from source and runs its setup steps. |
| `/icebath.plugins.mcp.v1.McpService/Add` | `AddRequest` | stream `AddEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Adds a server in one step: checks the name and the command or address, probes an address and asks for a token when it refuses one, installs a catalog entry with its values, signs in to a server that signs in with OAuth before anything is saved, turns on the tools asked for, and saves. |
| `/icebath.plugins.mcp.v1.McpService/Login` | `LoginRequest` | stream `LoginEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Starts a sign-in to a server and streams its link or device code, then how it ended. |
| `/icebath.plugins.mcp.v1.McpService/Callback` | `CallbackRequest` | `CallbackResponse` | `IDEMPOTENT` | prompt | no | Finishes a sign-in with the address the browser was sent back to. |
| `/icebath.plugins.mcp.v1.McpService/CancelLogin` | `CancelLoginRequest` | `CancelLoginResponse` | `IDEMPOTENT` | prompt | no | Cancels a sign-in under way. |
| `/icebath.plugins.mcp.v1.McpService/Reload` | `ReloadRequest` | `ReloadResponse` | `IDEMPOTENT` | long | no | Reconnects the profile's MCP servers. |
| `/icebath.plugins.mcp.v1.McpService/Watch` | `WatchRequest` | stream `Operation` | `IDEMPOTENT` | stream | no | Streams the connection prompts of a session, or of every session, and starts the profile's servers connecting: every prompt open when the stream begins, then a frame with listed set, then each frame as a prompt changes or opens. |
| `/icebath.plugins.mcp.v1.McpService/Respond` | `RespondRequest` | `RespondResponse` | `IDEMPOTENT` | prompt | no | Answers a connection prompt: approves or skips its rows, or continues with what is connected. |
| `/icebath.plugins.mcp.v1.McpService/Wake` | `WakeRequest` | `WakeResponse` | `IDEMPOTENT` | prompt | no | Checks a connection prompt again at once. |
| `/icebath.plugins.mcp.v1.McpService/Retry` | `RetryRequest` | `RetryResponse` | `IDEMPOTENT` | prompt | no | Runs the failed rows of a connection prompt again. |
| `/icebath.plugins.mcp.v1.McpService/Snapshot` | `SnapshotRequest` | `Operation` | `NO_SIDE_EFFECTS` | prompt | no | Returns one open connection prompt as it stands. |
| `/icebath.plugins.mcp.v1.McpService/CallTool` | `CallToolRequest` | `CallToolResponse` | `IDEMPOTENT` | long | no | Runs one of the agent's tools icebath serves over MCP, with no one to approve anything. |
| `/icebath.plugins.mcp.v1.McpService/ServeTools` | `ServeToolsRequest` | `ServeToolsResponse` | `IDEMPOTENT` | prompt | no | Lists the tools icebath serves over MCP: the chat app tools, and with tools the agent's web, browser, image, skills and speech tools. |
| `/icebath.plugins.mcp.v1.McpService/Bridge` | `BridgeRequest` | `BridgeResponse` | `IDEMPOTENT` | long | no | Runs one of the chat app tools icebath serves over MCP. |
| `/icebath.plugins.mcp.v1.McpService/Serve` | stream `ServeRequest` | stream `ServeResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Speaks MCP with the caller over this stream, as the endpoint does over HTTP, for a program that relays an MCP client's standard input and output: each line the MCP client writes goes in ServeRequest.message, and each ServeResponse.message is written to the MCP client as one line. |
| `/icebath.plugins.mcp.v1.McpService/Endpoint` | `EndpointRequest` | `EndpointResponse` | `IDEMPOTENT` | prompt | no | The address and key another program reaches the profile's MCP endpoint with, and what a session of it gets by default. |
| `/icebath.plugins.mcp.v1.McpService/Events` | `EventsRequest` | `EventsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the profile's MCP event subscriptions and lasting event approvals. |
| `/icebath.plugins.mcp.v1.McpService/EventAction` | `EventActionRequest` | `EventActionResponse` | `IDEMPOTENT` | long | no | Pauses, resumes or removes an event subscription, or forgets a lasting event approval. |

### `icebath.plugins.messaging.v1.MessagingService`

`proto/icebath/plugins/messaging/v1/messaging.proto`

Sends messages to connected chat apps from outside a chat, such as a script, a scheduled job or another client.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.messaging.v1.MessagingService/Send` | `SendRequest` | `SendResponse` | `IDEMPOTENT` | long | no | Sends a message to a target. |
| `/icebath.plugins.messaging.v1.MessagingService/Targets` | `TargetsRequest` | `TargetsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the destinations a message can be sent to, across connected chat apps. |
| `/icebath.plugins.messaging.v1.MessagingService/React` | `ReactRequest` | `ReactResponse` | `IDEMPOTENT` | long | no | Adds or removes an emoji reaction on a message in a chat. |

### `icebath.plugins.nemorelay.v1.NemoRelayService`

`proto/icebath/plugins/nemorelay/v1/nemorelay.proto`

Runs a profile's NeMo Relay plugins: their runtime, the plugins file that configures them, the plugins the profile keeps out, and the runtime's log.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Status` | `ProfileRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns NeMo Relay status, runtime state, loaded plugins, counters, and recent failures for a profile. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Watch` | `ProfileRequest` | stream `StatusResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the Status answer for a profile: the answer at once, then the whole answer again each time it differs from the last one sent, at most once a second, when the runtime changes phase, records a failure, counts a call, opens or closes a session scope, activates plugins or hears a plugin event, when the runtime's Python environment is installed, updated or removed, when the plugins file changes on disk, or when a nemo_relay setting changes. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Switch` | `SwitchRequest` | stream `SwitchEvent` | `IDEMPOTENT` | stream | no | Turns NeMo Relay on or off for a profile, streaming the installation and startup steps. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Plugins` | `ProfileRequest` | `PluginsResponse` | `IDEMPOTENT` | long | no | Returns the profile's plugins file and, while NeMo Relay is on, the runtime's validation of it. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Save` | `SaveRequest` | `PluginsResponse` | `IDEMPOTENT` | long | no | Validates text as the profile's plugins file and, unless check is set, writes it and restarts a running runtime with it. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Keep` | `KeepRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Keeps a plugin out of the profile or lets it run again, and restarts a running runtime without it or with it. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Restart` | `RestartRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Restarts the profile's NeMo Relay runtime and waits until it runs again. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Reinstall` | `ProfileRequest` | stream `SwitchEvent` | `IDEMPOTENT` | stream | no | Reinstalls the runtime's Python environment from pinned dependencies, streaming progress steps. |
| `/icebath.plugins.nemorelay.v1.NemoRelayService/Log` | `LogRequest` | `LogResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns trailing lines from the profile runtime's log file. |

### `icebath.plugins.onepassword.v1.OnePasswordService`

`proto/icebath/plugins/onepassword/v1/onepassword.proto`

Sets up the 1Password store, which reads op:// references through op, the 1Password CLI, signed in on the computer icebath runs on or with a service account token. Turning the store on and off, mapping variables, loading and previewing are SecretService's.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.onepassword.v1.OnePasswordService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the 1Password settings as written, the op program, the signed-in account, the mapped references and how to make a token. |
| `/icebath.plugins.onepassword.v1.OnePasswordService/Accounts` | `AccountsRequest` | `AccountsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the 1Password accounts op knows on the computer icebath runs on. |
| `/icebath.plugins.onepassword.v1.OnePasswordService/Setup` | `SetupRequest` | `SetupResponse` | `IDEMPOTENT` | long | no | Finds op, signs in with the given or saved token or with an account, and turns the store on only once op signed in. |
| `/icebath.plugins.onepassword.v1.OnePasswordService/Token` | `TokenRequest` | `TokenResponse` | `IDEMPOTENT` | long | no | Saves a new service account token after op accepts it, or without asking op when verify is false, and loads the stores of the profile again. |

### `icebath.plugins.pet.v1.PetService`

`proto/icebath/plugins/pet/v1/pet.proto`

The companion pets this server stores and hatches: the installed pets, shared by every profile, with their sprite sheets and the layout facts a client needs to cut frames from them, the catalog they come from, and hatching new pets from a description. Which pet a client shows, and how, is the client's own. A pet change (topic "pet" of the agent's Changes stream) is raised when a pet is installed, renamed, removed or downloaded again, and when a sprite sheet changes on disk, naming the pets that moved. A hatch change (topic "hatches") is raised when a hatch is created, moves to another state, or is removed.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.pet.v1.PetService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the installed pets and the pet folders that could not be loaded. |
| `/icebath.plugins.pet.v1.PetService/Index` | `IndexRequest` | `IndexResponse` | `NO_SIDE_EFFECTS` | long | no | Lists pets from the configured index, marking already-installed entries. |
| `/icebath.plugins.pet.v1.PetService/Install` | `InstallRequest` | `PetResponse` | `IDEMPOTENT` | long | no | Installs a pet from an index entry name, a URL, or uploaded file bytes. |
| `/icebath.plugins.pet.v1.PetService/Remove` | `NameRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Uninstalls a pet. |
| `/icebath.plugins.pet.v1.PetService/Rename` | `RenameRequest` | `PetResponse` | `IDEMPOTENT` | prompt | no | Updates an installed pet's display title and renames its folder if the slug is unused. |
| `/icebath.plugins.pet.v1.PetService/Export` | `NameRequest` | `ExportResponse` | `NO_SIDE_EFFECTS` | prompt | no | Exports an installed pet folder as a zip archive. |
| `/icebath.plugins.pet.v1.PetService/Sheet` | `SheetRequest` | `SheetResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns a pet's sprite sheet bytes unless the client already caches the current revision. |
| `/icebath.plugins.pet.v1.PetService/Refetch` | `RefetchRequest` | `RefetchResponse` | `IDEMPOTENT` | long | no | Re-downloads previously installed remote pets with missing local files (such as after a restore). |
| `/icebath.plugins.pet.v1.PetService/Quote` | `QuoteRequest` | `QuoteResponse` | `NO_SIDE_EFFECTS` | long | no | Estimates image generation cost and counts for hatching a pet with current profile settings. |
| `/icebath.plugins.pet.v1.PetService/Hatch` | `HatchRequest` | `HatchResponse` | `IDEMPOTENT` | long | no | Starts hatching a new pet from a text concept, generating initial candidate looks on the server. |
| `/icebath.plugins.pet.v1.PetService/Hatches` | `HatchesRequest` | `HatchesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists profile hatches ordered newest first. |
| `/icebath.plugins.pet.v1.PetService/Follow` | `HatchIdRequest` | stream `HatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the current hatch state and subsequent updates until the hatch ends. |
| `/icebath.plugins.pet.v1.PetService/Look` | `LookRequest` | `LookResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns a candidate look as PNG, whole with its opaque part or cropped to it, or the final sprite sheet as WebP. |
| `/icebath.plugins.pet.v1.PetService/Pick` | `PickRequest` | `HatchResponse` | `IDEMPOTENT` | long | no | Selects a candidate look and generates the full animation sprite sheet. |
| `/icebath.plugins.pet.v1.PetService/Another` | `HatchRunRequest` | `HatchResponse` | `IDEMPOTENT` | long | no | Generates an additional candidate look for an active hatch. |
| `/icebath.plugins.pet.v1.PetService/Keep` | `KeepRequest` | `KeepResponse` | `IDEMPOTENT` | long | no | Saves a completed hatch as an installed user pet. |
| `/icebath.plugins.pet.v1.PetService/Discard` | `HatchIdRequest` | `HatchResponse` | `IDEMPOTENT` | long | no | Discards a hatched pet or cancels an in-progress hatch. |
| `/icebath.plugins.pet.v1.PetService/Resume` | `HatchRunRequest` | `HatchResponse` | `IDEMPOTENT` | long | no | Resumes a stopped or failed hatch from saved intermediate state. |
| `/icebath.plugins.pet.v1.PetService/Thumb` | `ThumbRequest` | `ThumbResponse` | `NO_SIDE_EFFECTS` | long | no | Returns a small PNG of a pet's first idle frame, from the installed pet or from its sprite sheet on the catalog host. |

### `icebath.plugins.projects.v1.ProjectService`

`proto/icebath/plugins/projects/v1/projects.proto`

Manages projects: named groups of folders shared across profiles, with the sessions, repositories, and task boards that belong to them.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.projects.v1.ProjectService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists local projects, active profile/session projects, and bindable task boards. |
| `/icebath.plugins.projects.v1.ProjectService/Create` | `CreateRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Creates a project and optionally activates it for the profile and session. |
| `/icebath.plugins.projects.v1.ProjectService/Change` | `ChangeRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Updates a project's name or description. |
| `/icebath.plugins.projects.v1.ProjectService/AddFolder` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Adds a folder to a project, optionally setting it as the main folder. |
| `/icebath.plugins.projects.v1.ProjectService/RemoveFolder` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes a folder association from a project without deleting the directory on disk. |
| `/icebath.plugins.projects.v1.ProjectService/MainFolder` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Promotes an existing project folder to be the main folder. |
| `/icebath.plugins.projects.v1.ProjectService/Label` | `FolderRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Sets or clears a label on a project folder. |
| `/icebath.plugins.projects.v1.ProjectService/Archive` | `ArchiveRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Archives or restores a project. |
| `/icebath.plugins.projects.v1.ProjectService/Delete` | `DeleteRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Permanently deletes an archived project. |
| `/icebath.plugins.projects.v1.ProjectService/Use` | `UseRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Sets the default project for new profile sessions and moves the given session into it. |
| `/icebath.plugins.projects.v1.ProjectService/Enter` | `EnterRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Moves a session into a project's main folder. |
| `/icebath.plugins.projects.v1.ProjectService/Bind` | `BindRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Associates or disassociates a task board with a project. |
| `/icebath.plugins.projects.v1.ProjectService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a /projects slash command and returns its output. |
| `/icebath.plugins.projects.v1.ProjectService/Tree` | `TreeRequest` | `TreeResponse` | `NO_SIDE_EFFECTS` | prompt | no | Builds the tree of projects, repositories, lanes, and sessions, optionally paging each project's sessions. |
| `/icebath.plugins.projects.v1.ProjectService/Sessions` | `SessionsRequest` | `SessionsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns one project's tree node with every lane filled, paged with a cursor when a page size or cursor is given. |
| `/icebath.plugins.projects.v1.ProjectService/Locate` | `LocateRequest` | `LocateResponse` | `NO_SIDE_EFFECTS` | long | no | Reports the project owning a folder together with the folder and its git branch. |
| `/icebath.plugins.projects.v1.ProjectService/Facts` | `FactsRequest` | `FactsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports the manifests, package managers, verify commands, and context files detected for a folder. |
| `/icebath.plugins.projects.v1.ProjectService/Repos` | `ReposRequest` | `ReposResponse` | `IDEMPOTENT` | long | no | Lists repositories found on disk and in session history, optionally scanning the configured roots on the server. |
| `/icebath.plugins.projects.v1.ProjectService/Record` | `RecordRequest` | `RecordResponse` | `IDEMPOTENT` | prompt | no | Records repositories found by a client-side scan and returns the merged repository list. |

### `icebath.plugins.relay.v1.RelayService`

`proto/icebath/plugins/relay/v1/relay.proto`

The relay serves a profile's providers to other applications over OpenAI and Anthropic compatible routes, each application with its own key. The slash command /relay runs the same actions.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.relay.v1.RelayService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns relay status, listen address, clients with usage totals, and available providers. |
| `/icebath.plugins.relay.v1.RelayService/AddClient` | `AddClientRequest` | `KeyResponse` | `IDEMPOTENT` | long | no | Creates a relay client and returns its API key (shown only once). |
| `/icebath.plugins.relay.v1.RelayService/RenewClient` | `ClientRequest` | `KeyResponse` | `IDEMPOTENT` | long | no | Rotates a client's API key, invalidating the previous key immediately. |
| `/icebath.plugins.relay.v1.RelayService/UpdateClient` | `UpdateClientRequest` | `UpdateClientResponse` | `IDEMPOTENT` | long | no | Changes a client's requests-per-minute limit, its allowed providers, or both, and starts its rate window over. |
| `/icebath.plugins.relay.v1.RelayService/RemoveClient` | `ClientRequest` | `RemoveClientResponse` | `IDEMPOTENT` | prompt | no | Deletes a client and invalidates its API key. |
| `/icebath.plugins.relay.v1.RelayService/Models` | `ModelsRequest` | `ModelsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists model identifiers exposed by the relay. |

### `icebath.plugins.rooms.v1.RoomsService`

`proto/icebath/plugins/rooms/v1/rooms.proto`

Rooms where several profiles answer a user together. Each request carries a profile in `profile`. An empty profile acts for the profile the calling window sends in Icebath-Profile, or for the server's active profile without one. Each `reason` field holds a reason code or a reason in words. Its `reason_words` sibling gives whole sentences in the caller's language (Icebath-Language) for a client to show unchanged.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.rooms.v1.RoomsService/Capabilities` | `CapabilitiesRequest` | `CapabilitiesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the room limits, the handle grammar, the discussion settings, and the local profiles for new room seats. |
| `/icebath.plugins.rooms.v1.RoomsService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists rooms with summary status. |
| `/icebath.plugins.rooms.v1.RoomsService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the full room state: members, replies, approval prompts, pending items, pause, shares, replica sync, and settings. |
| `/icebath.plugins.rooms.v1.RoomsService/Log` | `LogRequest` | `LogResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists room log events in sequence order after a cursor, or the newest page. |
| `/icebath.plugins.rooms.v1.RoomsService/Create` | `CreateRequest` | `CreateResponse` | `IDEMPOTENT` | long | no | Creates a room with local or remote members, or returns the room created earlier under the same ID. |
| `/icebath.plugins.rooms.v1.RoomsService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | prompt | no | Renames a room. |
| `/icebath.plugins.rooms.v1.RoomsService/Disband` | `DisbandRequest` | `DisbandResponse` | `IDEMPOTENT` | long | no | Disbands a room for good. |
| `/icebath.plugins.rooms.v1.RoomsService/Send` | `SendRequest` | `SendResponse` | `IDEMPOTENT` | prompt | no | Posts a user message with files uploaded earlier, for room members to answer. |
| `/icebath.plugins.rooms.v1.RoomsService/Upload` | `UploadRequest` | `UploadResponse` | `IDEMPOTENT` | prompt | no | Stores a file in a room for a later message. |
| `/icebath.plugins.rooms.v1.RoomsService/Withdraw` | `WithdrawRequest` | `WithdrawResponse` | `IDEMPOTENT` | prompt | no | Deletes a pending upload that no message carries yet, which frees room space for pending uploads. |
| `/icebath.plugins.rooms.v1.RoomsService/Download` | `DownloadRequest` | `DownloadResponse` | `IDEMPOTENT` | prompt | no | Returns the bytes of a file carried by a room message. |
| `/icebath.plugins.rooms.v1.RoomsService/Files` | `FilesRequest` | `FilesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists files carried by room messages and replies, newest first, each with its sender, its event and the event time. |
| `/icebath.plugins.rooms.v1.RoomsService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | prompt | no | Stops every running and queued reply and ends active room discussions. |
| `/icebath.plugins.rooms.v1.RoomsService/Continue` | `ContinueRequest` | `ContinueResponse` | `IDEMPOTENT` | prompt | no | Continues a discussion that paused at its round or reply limit for another batch. |
| `/icebath.plugins.rooms.v1.RoomsService/Retry` | `RetryRequest` | `RetryResponse` | `IDEMPOTENT` | prompt | no | Retries a deferred reply or a stalled room preparation step. |
| `/icebath.plugins.rooms.v1.RoomsService/Discard` | `DiscardRequest` | `DiscardResponse` | `IDEMPOTENT` | long | no | Discards a deferred reply or a reply with an unknown outcome, and the discussion continues without it. |
| `/icebath.plugins.rooms.v1.RoomsService/Approve` | `ApproveRequest` | `ApproveResponse` | `IDEMPOTENT` | prompt | no | Answers a pending member approval prompt. |
| `/icebath.plugins.rooms.v1.RoomsService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Runs a /rooms slash command and returns its output. |
| `/icebath.plugins.rooms.v1.RoomsService/Peers` | `PeersRequest` | `PeersResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists peers available for room sharing and remote members, and the current shares of a room. |
| `/icebath.plugins.rooms.v1.RoomsService/Share` | `ShareRequest` | `ShareResponse` | `IDEMPOTENT` | prompt | no | Shares a room hosted here with a peer, which keeps a synced copy for its users. |
| `/icebath.plugins.rooms.v1.RoomsService/Unshare` | `UnshareRequest` | `UnshareResponse` | `IDEMPOTENT` | prompt | no | Stops sharing a room with a peer, and the peer removes its copy on the next sync. |
| `/icebath.plugins.rooms.v1.RoomsService/ReplicaState` | `ReplicaStateRequest` | `ReplicaStateResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns sync state, queued changes, and refused changes for a copied room. |
| `/icebath.plugins.rooms.v1.RoomsService/Promote` | `PromoteRequest` | `PromoteResponse` | `IDEMPOTENT` | long | no | Makes this icebath the host of a copied room, at the next epoch. |
| `/icebath.plugins.rooms.v1.RoomsService/Work` | `WorkRequest` | `WorkResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the hosting history of a room and the work each host reported last. |
| `/icebath.plugins.rooms.v1.RoomsService/Settings` | `SettingsRequest` | `SettingsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the purpose, shared notes, routing, and lead member of a room. |
| `/icebath.plugins.rooms.v1.RoomsService/Configure` | `ConfigureRequest` | `ConfigureResponse` | `IDEMPOTENT` | prompt | no | Changes room settings, starting with the next message. |
| `/icebath.plugins.rooms.v1.RoomsService/EditMembers` | `EditMembersRequest` | `EditMembersResponse` | `IDEMPOTENT` | prompt | no | Replaces the members of an idle room hosted here. |
| `/icebath.plugins.rooms.v1.RoomsService/Demote` | `DemoteRequest` | `DemoteResponse` | `IDEMPOTENT` | long | no | Yields a room hosted here to another icebath seen hosting it at a newer epoch, and nothing more commits here. |
| `/icebath.plugins.rooms.v1.RoomsService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the summary of every room the caller can list. |
| `/icebath.plugins.rooms.v1.RoomsService/Follow` | `FollowRequest` | stream `FollowResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams one room from a snapshot onward. |

### `icebath.plugins.securityguidance.v1.SecurityGuidanceService`

`proto/icebath/plugins/securityguidance/v1/securityguidance.proto`

Flags dangerous code patterns in what the agent writes: the status of a profile and its changes, one switch per pattern, file and text scans, and the /security-guidance verbs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.securityguidance.v1.SecurityGuidanceService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns security guidance status, active mode, and pattern match counts for a profile. |
| `/icebath.plugins.securityguidance.v1.SecurityGuidanceService/Watch` | `StatusRequest` | stream `StatusResponse` | `NO_SIDE_EFFECTS` | stream | no | Sends the status of a profile at once, and again each time it changes: a security_guidance setting, an environment variable that overrides one, or a match count. |
| `/icebath.plugins.securityguidance.v1.SecurityGuidanceService/Rule` | `RuleRequest` | `RuleResponse` | `IDEMPOTENT` | long | no | Enables or disables a single security pattern for a profile and returns the pattern after the change. |
| `/icebath.plugins.securityguidance.v1.SecurityGuidanceService/Scan` | `ScanRequest` | `ScanResponse` | `NO_SIDE_EFFECTS` | prompt | no | Scans a file on the server's computer, or inline text, for matching security patterns and returns corresponding reminders. |
| `/icebath.plugins.securityguidance.v1.SecurityGuidanceService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes the words that follow /security-guidance in a typed slash command, and returns the formatted answer. |

### `icebath.plugins.skills.v1.SkillsService`

`proto/icebath/plugins/skills/v1/skills.proto`

Manages a profile's skills: the skills the agent loads, the hub registries they install from, bundles, approvals of skill writes, and the secrets skills ask for.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.skills.v1.SkillsService/List` | `ListRequest` | `ListResponse` | `IDEMPOTENT` | prompt | no | Lists profile skills with provenance, enabled status, and usage metrics. |
| `/icebath.plugins.skills.v1.SkillsService/Show` | `ShowRequest` | `ShowResponse` | `IDEMPOTENT` | prompt | no | Returns a single skill as loaded by the agent, including files, dependencies, usage metrics, and advisory findings. |
| `/icebath.plugins.skills.v1.SkillsService/Toggle` | `ToggleRequest` | `ToggleResponse` | `IDEMPOTENT` | long | no | Enables or disables skills globally or on a single surface. |
| `/icebath.plugins.skills.v1.SkillsService/Reset` | `ResetRequest` | `ResetResponse` | `IDEMPOTENT` | long | no | Resets a built-in skill to track its shipped source or restores the shipped copy. |
| `/icebath.plugins.skills.v1.SkillsService/Modified` | `ModifiedRequest` | `ModifiedResponse` | `IDEMPOTENT` | prompt | no | Lists built-in skills modified by the user. |
| `/icebath.plugins.skills.v1.SkillsService/Diff` | `DiffRequest` | `DiffResponse` | `IDEMPOTENT` | prompt | no | Returns per-file diffs between the profile's copy of a built-in skill and the shipped version. |
| `/icebath.plugins.skills.v1.SkillsService/OptOut` | `OptOutRequest` | `OptOutResponse` | `IDEMPOTENT` | prompt | no | Opts a profile in or out of automatic built-in skill seeding. |
| `/icebath.plugins.skills.v1.SkillsService/Repair` | `RepairRequest` | `RepairResponse` | `IDEMPOTENT` | long | no | Records official optional skills present in the profile as hub-installed, or restores their official copies. |
| `/icebath.plugins.skills.v1.SkillsService/Reload` | `ReloadRequest` | `ReloadResponse` | `IDEMPOTENT` | prompt | no | Rescans skills and reports added or removed slash commands. |
| `/icebath.plugins.skills.v1.SkillsService/Bundles` | `BundlesRequest` | `BundlesResponse` | `IDEMPOTENT` | prompt | no | Lists skill bundles, which group multiple skills under a single slash command. |
| `/icebath.plugins.skills.v1.SkillsService/SaveBundle` | `SaveBundleRequest` | `SaveBundleResponse` | `IDEMPOTENT` | prompt | no | Saves a skill bundle, creating it, replacing the bundle that holds its slash command when asked to, or renaming another bundle to it in the same step. |
| `/icebath.plugins.skills.v1.SkillsService/DeleteBundle` | `DeleteBundleRequest` | `DeleteBundleResponse` | `IDEMPOTENT` | prompt | no | Deletes a skill bundle. |
| `/icebath.plugins.skills.v1.SkillsService/Search` | `SearchRequest` | `SearchResponse` | `IDEMPOTENT` | long | no | Searches hub registries for skills matching a query, ordered by trust level. |
| `/icebath.plugins.skills.v1.SkillsService/Browse` | `BrowseRequest` | stream `BrowseResponse` | `IDEMPOTENT` | stream | no | Streams a paginated listing of registry skills (official first), emitting per-registry counts before the final page. |
| `/icebath.plugins.skills.v1.SkillsService/Inspect` | `InspectRequest` | stream `InspectResponse` | `IDEMPOTENT` | stream | no | Streams discovery logs and returns metadata plus a SKILL.md preview without installing the skill. |
| `/icebath.plugins.skills.v1.SkillsService/Stage` | `StageRequest` | stream `StageResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Downloads and scans a skill in quarantine, installing immediately if auto-approved or staging for user confirmation. |
| `/icebath.plugins.skills.v1.SkillsService/Commit` | `CommitRequest` | stream `CommitResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Installs a previously staged skill awaiting confirmation. |
| `/icebath.plugins.skills.v1.SkillsService/Discard` | `DiscardRequest` | `DiscardResponse` | `IDEMPOTENT` | prompt | no | Discards a previously staged skill awaiting confirmation. |
| `/icebath.plugins.skills.v1.SkillsService/Check` | `CheckRequest` | `CheckResponse` | `IDEMPOTENT` | long | no | Checks installed hub skills for updates against their upstream sources. |
| `/icebath.plugins.skills.v1.SkillsService/Update` | `UpdateRequest` | stream `UpdateResponse` | `IDEMPOTENT` | stream | no | Updates installed hub skills that have newer versions available. |
| `/icebath.plugins.skills.v1.SkillsService/Audit` | `AuditRequest` | stream `AuditResponse` | `IDEMPOTENT` | stream | no | Re-scans installed hub skills for security and policy issues. |
| `/icebath.plugins.skills.v1.SkillsService/Uninstall` | `UninstallRequest` | `UninstallResponse` | `IDEMPOTENT` | long | no | Uninstalls a hub-installed skill. |
| `/icebath.plugins.skills.v1.SkillsService/Publish` | `PublishRequest` | stream `PublishResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Publishes a local skill to ClawHub or as a GitHub pull request. |
| `/icebath.plugins.skills.v1.SkillsService/Export` | `ExportRequest` | `ExportResponse` | `IDEMPOTENT` | prompt | no | Exports installed hub skills and taps for portable reinstallation. |
| `/icebath.plugins.skills.v1.SkillsService/Taps` | `TapsRequest` | `TapsResponse` | `IDEMPOTENT` | prompt | no | Lists custom GitHub skill tap repositories configured for the profile. |
| `/icebath.plugins.skills.v1.SkillsService/Tap` | `TapRequest` | `TapResponse` | `IDEMPOTENT` | long | no | Adds or removes a GitHub skill tap repository. |
| `/icebath.plugins.skills.v1.SkillsService/Trust` | `TrustRequest` | `TrustResponse` | `IDEMPOTENT` | long | no | Marks or unmarks a project directory as trusted for loading project-local skills. |
| `/icebath.plugins.skills.v1.SkillsService/Waiting` | `WaitingRequest` | `WaitingResponse` | `IDEMPOTENT` | prompt | no | Lists queued skill write operations awaiting user approval. |
| `/icebath.plugins.skills.v1.SkillsService/Answer` | `AnswerRequest` | `AnswerResponse` | `IDEMPOTENT` | long | no | Approves (applying the write and any preceding writes to the same skills) or rejects a queued skill write. |
| `/icebath.plugins.skills.v1.SkillsService/Revise` | `ReviseRequest` | `ReviseResponse` | `IDEMPOTENT` | prompt | no | Replaces the operations JSON of a queued skill write before approval. |
| `/icebath.plugins.skills.v1.SkillsService/Import` | `ImportRequest` | stream `ImportResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Adds the taps and installs the skills a snapshot lists, streaming progress lines. |
| `/icebath.plugins.skills.v1.SkillsService/Secrets` | `SecretsRequest` | stream `SecretsResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams pending and incoming skill secret prompts for the profile until the client disconnects, marking settled prompts. |
| `/icebath.plugins.skills.v1.SkillsService/AnswerSecret` | `AnswerSecretRequest` | `AnswerSecretResponse` | `IDEMPOTENT` | prompt | no | Answers a pending skill secret prompt with a value, or an empty value to skip it. |

### `icebath.plugins.slack.v1.SlackService`

`proto/icebath/plugins/slack/v1/slack.proto`

Serves Slack app setup material for the Slack chat app.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.slack.v1.SlackService/Manifest` | `ManifestRequest` | `ManifestResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the slash command portion of the Slack app manifest for the profile's commands. |
| `/icebath.plugins.slack.v1.SlackService/App` | `AppRequest` | `AppResponse` | `IDEMPOTENT` | prompt | no | Returns a complete Slack app manifest (display information, bot user, messaging view, scopes, events, Socket Mode and every slash command) ready to paste into "Create New App, From an app manifest", optionally saved in the profile folder. |

### `icebath.plugins.spotify.v1.SpotifyService`

`proto/icebath/plugins/spotify/v1/spotify.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.spotify.v1.SpotifyService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns Spotify authentication status, user identity, permissions, and setup requirements. |
| `/icebath.plugins.spotify.v1.SpotifyService/Player` | `PlayerRequest` | `PlayerResponse` | `NO_SIDE_EFFECTS` | long | no | Returns current playback state and active device. |
| `/icebath.plugins.spotify.v1.SpotifyService/Devices` | `DevicesRequest` | `DevicesResponse` | `NO_SIDE_EFFECTS` | long | no | Lists available Spotify Connect devices. |
| `/icebath.plugins.spotify.v1.SpotifyService/Control` | `ControlRequest` | `ControlResponse` | `IDEMPOTENT` | long | no | Executes a playback control action (play, pause, toggle, next, previous, volume, shuffle, repeat, seek, or transfer). |
| `/icebath.plugins.spotify.v1.SpotifyService/SignIn` | `SignInRequest` | stream `SignInEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Starts a browser OAuth flow, streaming the login URL followed by the completion result. |
| `/icebath.plugins.spotify.v1.SpotifyService/Paste` | `PasteRequest` | `PasteResponse` | `IDEMPOTENT` | long | no | Completes an OAuth flow manually using a pasted redirect URL when the browser cannot reach the server. |
| `/icebath.plugins.spotify.v1.SpotifyService/CancelSignIn` | `CancelSignInRequest` | `CancelSignInResponse` | `IDEMPOTENT` | prompt | no | Cancels an in-progress sign-in flow. |
| `/icebath.plugins.spotify.v1.SpotifyService/SignOut` | `SignOutRequest` | `SignOutResponse` | `IDEMPOTENT` | long | no | Clears stored Spotify credentials for the profile. |
| `/icebath.plugins.spotify.v1.SpotifyService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a /spotify slash command and returns its output. |

### `icebath.plugins.teamspipeline.v1.TeamsPipelineService`

`proto/icebath/plugins/teamspipeline/v1/teamspipeline.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Status` | `ProfileRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns Microsoft Teams meeting pipeline status and configuration errors. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Jobs` | `JobsRequest` | `JobsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists meeting pipeline jobs, ordered by most recently updated. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Job` | `JobRequest` | `JobResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns a single meeting job with its summary and delivery results. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Run` | `RunRequest` | `JobResponse` | `IDEMPOTENT` | long | no | Re-runs a meeting pipeline job immediately. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Watch` | `JobsRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the pipeline status and its jobs: both at once, then again each time either differs from the last answer sent, when a meeting job changes in this or another icebath instance, a Microsoft Graph subscription changes, the Teams meetings service starts or stops, or a setting changes. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Switch` | `SwitchRequest` | `StatusResponse` | `IDEMPOTENT` | long | no | Enables or disables the Teams meeting pipeline. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Maintain` | `MaintainRequest` | `SaidResponse` | `IDEMPOTENT` | long | no | Renews expiring Microsoft Graph subscriptions and creates missing ones. |
| `/icebath.plugins.teamspipeline.v1.TeamsPipelineService/Command` | `CommandRequest` | `SaidResponse` | `IDEMPOTENT` | long | no | Executes /teams-pipeline words on the server, as the slash command does. |

### `icebath.plugins.verify.v1.VerifyService`

`proto/icebath/plugins/verify/v1/verify.proto`

Verifies that a project builds, passes tests, and starts on the server host. /verify runs the same verbs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.verify.v1.VerifyService/Run` | `RunRequest` | stream `RunEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Detects or loads a project verification recipe, executes its phases, and streams progress and the final report. |
| `/icebath.plugins.verify.v1.VerifyService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports the best known verification evidence for a working directory or session. |

### `icebath.plugins.web.v1.WebService`

`proto/icebath/plugins/web/v1/web.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.web.v1.WebService/List` | `ListRequest` | `ListResponse` | `IDEMPOTENT` | long | no | Lists available web backends and their current configuration status for a profile. |
| `/icebath.plugins.web.v1.WebService/Choose` | `ChooseRequest` | `ChooseResponse` | `IDEMPOTENT` | long | no | Selects a backend and plan for web search/extract, clearing superseded selections, or resets to Automatic if backend is empty. |

### `icebath.plugins.webhooks.v1.WebhooksService`

`proto/icebath/plugins/webhooks/v1/webhooks.proto`

Webhooks of a profile: routes an external service posts events to, each running the agent, delivering a message, or firing a scheduled job, and the listener that receives them.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.webhooks.v1.WebhooksService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists profile webhooks, listener status, available kinds, signature schemes, and schedulable jobs. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the List answer: the webhooks at once, then the whole answer again each time it differs from the last one sent, when a webhook is saved, renamed, turned on or off, rotated, renewed or removed, when the listener starts or stops or an icebath process starts or stops serving the profile's events, when the profile's webhook settings, its chat apps, its scheduled jobs, or a kind's subscriptions change, in this or another icebath process, and when a rotated secret's overlap ends. |
| `/icebath.plugins.webhooks.v1.WebhooksService/WatchDeliveries` | `DeliveriesRequest` | stream `DeliveriesResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the Deliveries answer: the recent deliveries at once, then the whole answer again each time it differs from the last one sent, when an event arrives, is refused, coalesced, held, run or delivered, and when deliveries are cleared with a removed webhook or moved with a renamed one, in this or another icebath process. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Save` | `SaveRequest` | `SaveResponse` | `IDEMPOTENT` | long | no | Creates or updates a webhook, and returns the generated secret once on creation. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Remove` | `NameRequest` | `RemoveResponse` | `IDEMPOTENT` | prompt | no | Deletes a webhook, drops its waiting coalesced events, stops its runs and clears its delivery history. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Rotate` | `NameRequest` | `SaveResponse` | `IDEMPOTENT` | prompt | no | Rotates a webhook's secret, returning the new secret once while accepting the previous secret during webhooks.rotation_overlap. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Test` | `TestRequest` | `TestResponse` | `IDEMPOTENT` | long | no | Dispatches a signed synthetic test event to the webhook and returns its answer, which can take as long as the webhook's script and a direct delivery take. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Deliveries` | `DeliveriesRequest` | `DeliveriesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists recent webhook deliveries (newest first), optionally filtered by webhook name. |
| `/icebath.plugins.webhooks.v1.WebhooksService/Renew` | `NameRequest` | `RenewResponse` | `IDEMPOTENT` | long | no | Renews external subscriptions managed by the webhook's kind, such as Microsoft Graph's. |

### `icebath.plugins.workspace.v1.WorkspaceService`

`proto/icebath/plugins/workspace/v1/workspace.proto`

Browses and edits the files of a session's workspace wherever its terminal runs: on this computer, over SSH or in a container. Paths are absolute in the workspace's own file system; a relative path resolves against the workspace folder and "~" against the workspace user's home.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.workspace.v1.WorkspaceService/Where` | `WhereRequest` | `WhereResponse` | `IDEMPOTENT` | long | no | Describes the workspace: its folder, home, terminal and whether renaming works there. |
| `/icebath.plugins.workspace.v1.WorkspaceService/List` | `ListRequest` | `ListResponse` | `IDEMPOTENT` | long | no | Lists a folder's entries, folders first, then by name. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Read` | `ReadRequest` | `ReadResponse` | `IDEMPOTENT` | long | no | Reads a whole regular file, or its first bytes, refusing files larger than a limit. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Stream` | `StreamRequest` | stream `StreamResponse` | `IDEMPOTENT` | stream | no | Streams a regular file, or one byte range of it, in chunks without holding it in memory. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Stat` | `StatRequest` | `StatResponse` | `IDEMPOTENT` | long | no | Resolves a regular file and reports its size and change stamp without reading it. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Write` | `WriteRequest` | `WriteResponse` | `IDEMPOTENT` | long | no | Replaces a file's text atomically, creating the file when it is missing. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | long | no | Renames a file or folder within its parent folder, refusing to replace an existing name. |
| `/icebath.plugins.workspace.v1.WorkspaceService/Git` | `GitRequest` | `GitResponse` | `IDEMPOTENT` | long | no | Finds the git repository holding a path and its current branch. |

### `icebath.plugins.worktrees.v1.WorktreeService`

`proto/icebath/plugins/worktrees/v1/worktrees.proto`

Git worktrees on the server's computer: the isolated checkouts under a repository's .worktrees folder that sessions work in, their audit and cleanup, the archives of removed ones, and the worktrees a session owns. A session owns the worktree it started in (sessions.v1.CreateRequest.worktree) and every worktree made for it later (Open, or Create or Enter naming it). The server settles a session's worktrees when the session ends, by the server's own rule unless a choice was made (see SettleRequest.choice), records what became of each, and makes a removed one again at the same path when the session is resumed or replies. Every call refuses a caller that is not on the server's computer and a hosted profile with PermissionDenied.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.plugins.worktrees.v1.WorktreeService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the git repository root containing a directory. |
| `/icebath.plugins.worktrees.v1.WorktreeService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the git worktrees of a directory's repository, one a line as git lists them. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Audit` | `AuditRequest` | `AuditResponse` | `NO_SIDE_EFFECTS` | long | no | Audits managed .worktrees directories, external worktrees, local branches, and worktree archives. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Prune` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | long | no | Reclaims stale worktrees and branches containing no unmerged work, or previews the plan in dry-run mode. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Restore` | `RestoreRequest` | `RestoreResponse` | `IDEMPOTENT` | long | no | Recreates a git worktree from an archived snapshot. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Create` | `CreateRequest` | `CreateResponse` | `IDEMPOTENT` | long | no | Creates an isolated git worktree on a dedicated branch, owned by a session when the request names one. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Open` | `OpenRequest` | `OpenResponse` | `IDEMPOTENT` | long | no | Creates a worktree from the folder a session works in, moves the session into it, and gives the worktree to the session. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Enter` | `EnterRequest` | `EnterResponse` | `IDEMPOTENT` | long | no | Moves a session into a worktree, so its later commands and file operations run there, and gives the worktree to the session when no other session owns it. |
| `/icebath.plugins.worktrees.v1.WorktreeService/State` | `StateRequest` | `StateResponse` | `NO_SIDE_EFFECTS` | long | no | Checks worktree cleanliness (dirty, unpushed, or clean) and whether another process or session works in it. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Owned` | `OwnedRequest` | `OwnedResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the worktrees a session owns, oldest first: where each is, whether it still exists, what it holds, and what became of it the last time it was settled. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Settle` | `SettleRequest` | `SettleResponse` | `IDEMPOTENT` | long | no | Settles one worktree now with a choice, or by the server's own rule without one, and records what became of it when a session owns it. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Finish` | `FinishRequest` | `FinishResponse` | `IDEMPOTENT` | long | no | Settles every worktree a session owns, newest first, as the end of the session does, with the choices the request makes. |
| `/icebath.plugins.worktrees.v1.WorktreeService/Recreate` | `RecreateRequest` | `RecreateResponse` | `IDEMPOTENT` | long | no | Recreates the removed worktree a session works in, at the same path, on its branch when that survived. |

### `icebath.profile.v1.ProfileService`

`proto/icebath/profile/v1/profile.proto`

Manages the profiles of a settings folder: separate sets of settings, providers, keys and sessions that one icebath server serves.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.profile.v1.ProfileService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the profiles this connection reaches, the caller's active profile, the start profile and deleted names with unfinished cleanup. |
| `/icebath.profile.v1.ProfileService/Show` | `ShowRequest` | `ShowResponse` | `NO_SIDE_EFFECTS` | prompt | no | Shows one profile, the caller's when no name is given. |
| `/icebath.profile.v1.ProfileService/Create` | `CreateRequest` | `CreateResponse` | `IDEMPOTENT` | long | no | Creates a profile, fresh or cloned from another, and reports what the new profile received. |
| `/icebath.profile.v1.ProfileService/Delete` | `DeleteRequest` | `DeleteResponse` | `IDEMPOTENT` | long | no | Deletes a profile with its folder, its launchers and the work other features keep for it. |
| `/icebath.profile.v1.ProfileService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | long | no | Renames a profile or sets the display name for the default profile. |
| `/icebath.profile.v1.ProfileService/Export` | `ExportRequest` | stream `ExportResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams a .tar.gz archive of a profile folder without its credentials, installs, tools and cache. |
| `/icebath.profile.v1.ProfileService/Upload` | stream `UploadRequest` | `UploadResponse` | `IDEMPOTENT` | stream | no | Stores an archive a client sends from its own computer, in parts, for a later Import, Plan or Install that names it by the ID the answer gives. |
| `/icebath.profile.v1.ProfileService/Import` | `ImportRequest` | `ImportResponse` | `IDEMPOTENT` | long | no | Creates a profile from a profile archive: one sent in the request, or one Upload stored. |
| `/icebath.profile.v1.ProfileService/Plan` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Stages a distribution from a git URL, a folder on the server's computer or an archive a client sent, and reports what installing it would do without changing any profile. |
| `/icebath.profile.v1.ProfileService/Install` | `InstallRequest` | `InstallResponse` | `IDEMPOTENT` | long | no | Installs a distribution from a git URL, a folder on the server's computer or an archive a client sent, as a new profile or over an existing one when forced. |
| `/icebath.profile.v1.ProfileService/Update` | `UpdateRequest` | `UpdateResponse` | `IDEMPOTENT` | long | no | Fetches an installed distribution again from the source it was installed from and applies it, keeping the profile's own data. |
| `/icebath.profile.v1.ProfileService/Info` | `InfoRequest` | `InfoResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the manifest of a distribution-installed profile. |
| `/icebath.profile.v1.ProfileService/Bundled` | `BundledRequest` | `BundledResponse` | `IDEMPOTENT` | long | no | Switches a profile between all bundled skills and only the essential ones. |
| `/icebath.profile.v1.ProfileService/SyncImports` | `SyncImportsRequest` | `SyncImportsResponse` | `IDEMPOTENT` | long | no | Turns on or off syncing the agent configurations a profile imported from other agents. |
| `/icebath.profile.v1.ProfileService/Attend` | `AttendRequest` | stream `AttendResponse` | `IDEMPOTENT` | stream | no | Holds a window on a profile for the life of the stream, so the profile is never deleted under it unannounced, and streams a rename or a deletion of that profile. |
| `/icebath.profile.v1.ProfileService/Switch` | `SwitchRequest` | `SwitchResponse` | `NO_SIDE_EFFECTS` | prompt | no | Checks that a window may move to a profile and returns that profile. |
| `/icebath.profile.v1.ProfileService/SetOpening` | `SetOpeningRequest` | `SetOpeningResponse` | `IDEMPOTENT` | prompt | no | Sets the start profile: the profile the server starts on and that calls naming no profile use. |
| `/icebath.profile.v1.ProfileService/Describe` | `DescribeRequest` | `DescribeResponse` | `IDEMPOTENT` | long | no | Shows, writes, generates, or clears profile descriptions. |
| `/icebath.profile.v1.ProfileService/CollapsePaste` | `CollapsePasteRequest` | `CollapsePasteResponse` | `IDEMPOTENT` | long | no | Saves a long paste to the profile's pastes folder and returns the inline placeholder that names it. |
| `/icebath.profile.v1.ProfileService/Alias` | `AliasRequest` | `AliasResponse` | `IDEMPOTENT` | long | no | Writes or removes a launcher: a script on the server's computer that starts the icebath server of this settings folder on a profile. |
| `/icebath.profile.v1.ProfileService/Aliases` | `AliasesRequest` | `AliasesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the launchers of this settings folder, including ones left by deleted profiles. |
| `/icebath.profile.v1.ProfileService/Settle` | `SettleRequest` | `SettleResponse` | `IDEMPOTENT` | long | no | Runs unfinished delete or rename cleanup for a profile name again. |
| `/icebath.profile.v1.ProfileService/Elsewhere` | `ElsewhereRequest` | `ElsewhereResponse` | `IDEMPOTENT` | prompt | no | Marks or clears a profile as run elsewhere by a plugin, so this host stops running it. |
| `/icebath.profile.v1.ProfileService/Persona` | `PersonaRequest` | `PersonaResponse` | `IDEMPOTENT` | long | no | Reads or replaces the profile's persona file, SOUL.md. |

### `icebath.prompt.v1.PromptService`

`proto/icebath/prompt/v1/prompt.proto`

The system prompt of a session: how large each part of it is for a new session, and the surfaces it can be built for.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.prompt.v1.PromptService/Size` | `SizeRequest` | `SizeResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the byte and character breakdown of the system prompt and tool schemas for a new session. |
| `/icebath.prompt.v1.PromptService/Surfaces` | `SurfacesRequest` | `SurfacesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the surfaces a session prompt can be built for, each with the title a client lists it under, so a client offers a preview of the prompt on each, and says which surface a session the caller starts without naming one runs on. |

### `icebath.provider.v1.ProviderService`

`proto/icebath/provider/v1/provider.proto`

Manages the model providers of a profile: their accounts, credentials, sign-ins, limits and model choices.

Connecting a provider. Every way to connect a provider runs on the server, the sign-ins of a provider kind and the "API key" and "Environment variable" ways of a kind that takes keys alike, so a client in any language connects every provider with three calls and knows no account field. Only the steps that need the computer the user sits at are the client's, and they reach it as data on the sign-in stream.

The sign-in protocol, step by step: 1. Ways. SignInMethods lists the ways to connect a provider kind, a configured provider, or one of its accounts again, in the order a client offers them. A client shows each way's title and about. For a way with outside set it shows the elsewhere instructions instead of starting it. For a way with reads_computer set, a client on another computer than the server tells the user the way uses what the server's computer has, not theirs. For a way with needs_name set it asks the user for a title of the new account. 2. Where the user is. The server needs to know whether the user's browser can reach a loopback address of the server's computer. A client that knows the user is at another computer (a web client, a program reached over SSH) sets StartSignInRequest.remote. A client that knows it runs on the server's computer although it connected to a non-loopback address sets here. Otherwise the server decides: an in-process client and a client holding a ticket minted over this computer's control channel are on the server's computer (unless the server itself runs in a remote session such as SSH), and a client that signed in with a password or a web login is elsewhere. A client that can catch the browser's return on the user's computer and open links there sets relay. 3. Start. StartSignIn starts the way and streams its steps. It fails before any step with InvalidArgument for a bad request, NotFound when the provider, the kind or the way does not exist, and FailedPrecondition, whose message is the instructions, for a way the server cannot run. The first step carries the flow ID alone (SignInStep.id), which AnswerSignIn and CancelSignIn take. 4. Steps. A client handles each step by what it sets, and a step may set several of these: - say: lines to show, in order. - link and code: a link to show, with the code the user enters there. - open: the client opens link in the user's browser now, once per step that sets it. A client that cannot open a browser shows the link instead. - redirect: the loopback address the browser comes back to at the end of a browser sign-in. Without relay, a browser on another computer ends on an address that does not load. The flow then has said so, and the client offers the user to paste the address the browser ended on, which it sends as AnswerSignIn.pasted. - relay: the client catches the browser's return at redirect on the user's computer (step 6). - ask, with question, secret and file: a question (step 5). - done: the last step (step 8). The stream ends after it. 5. Questions. A step with ask opens a question numbered by question. The client answers with AnswerSignIn{id, question, text}. A secret question is answered with masked input. A question with file set takes a file: the answer is the file's whole contents, as they are when they are UTF-8 text and in standard base64 otherwise, which a client on the user's computer reads from a file the user picks there and never shows, or a path on the server's computer. A question stays open while say, link and open steps arrive. It closes when it is answered, when a step opens the next question, and with the last step. An answer to a question that closed is dropped, and AnswerSignIn answers NotFound once the flow ended, which means the client reads the stream on to its last step. 6. The relay. For a step with relay set, the client listens at the host and port of redirect on the user's computer, over TLS when redirect uses https. The server holds no port of its own computer for such a redirect, so a client on the server's computer can listen there too. When the browser asks for the path of redirect there, the client sends AnswerSignIn{id, relayed} with the path and query the browser asked for, and answers the browser with AnswerSignInResponse.page as an HTML page. It answers any other path with Not Found. A return that carries another state than the link the flow sent, or none, belongs to another sign-in: it is refused before anything else, its page says so, and the flow goes on waiting for its own. Once a return was accepted, the client answers later ones with the same page and passes no more of them on. It stops listening when the stream ends or a later step names another redirect. A client that cannot listen there, such as one whose computer already uses the port, falls back to the paste of step 4 and has the user paste the address the browser ended on. 7. Cancel. CancelSignIn, or closing the stream, ends a flow that is still waiting: its last step says it was cancelled. A flow that already obtained its credential saves the account even when its client left, since a sign-in used up at the provider cannot be repeated. A second StartSignIn for the same profile and provider ends the first, whose last step says a newer sign-in replaced it. 8. The end. The last step sets done. One that saved an account carries the provider and the account as they stand after the save, the signed-in identity, added when the sign-in added the provider and again when it signed an existing account in again. One that saved nothing carries failure, error and the advice lines to show. No step ever carries a credential.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.provider.v1.ProviderService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the providers of a profile, disabled ones too, grouped and ordered as a client shows them (Provider.group, then the display name). |
| `/icebath.provider.v1.ProviderService/Specs` | `SpecsRequest` | `SpecsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the provider kinds a profile can add, grouped and ordered as a client offers them (Spec.group, then the display name). |
| `/icebath.provider.v1.ProviderService/Models` | `ModelsRequest` | `ModelsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the models of a provider with what is known about each: limits, prices, abilities, efforts and rate limits. |
| `/icebath.provider.v1.ProviderService/Guard` | `GuardRequest` | `GuardResponse` | `IDEMPOTENT` | long | no | Evaluates the model guards for a candidate model, returns the confirmation token they need and the answers the caller may offer. |
| `/icebath.provider.v1.ProviderService/Allow` | `AllowRequest` | `AllowResponse` | `IDEMPOTENT` | long | no | Stops the model guards from asking about a model again. |
| `/icebath.provider.v1.ProviderService/SetPrimary` | `SetPrimaryRequest` | `SetPrimaryResponse` | `IDEMPOTENT` | long | no | Sets the provider and model new sessions start on, after the model guards allow it. |
| `/icebath.provider.v1.ProviderService/Add` | `AddRequest` | `AddResponse` | `IDEMPOTENT` | long | no | Adds a provider of a kind. |
| `/icebath.provider.v1.ProviderService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Deletes a provider and its accounts, clearing references in every setting, session, scheduled job and kanban task that names it. |
| `/icebath.provider.v1.ProviderService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | long | no | Renames a provider display title and updates its configuration key, and every setting, session, scheduled job and kanban task that names it. |
| `/icebath.provider.v1.ProviderService/SetAddress` | `SetAddressRequest` | `SetAddressResponse` | `IDEMPOTENT` | long | no | Updates a provider's base URL, requiring a new API key if the origin changes. |
| `/icebath.provider.v1.ProviderService/Connect` | `ConnectRequest` | `ConnectResponse` | `IDEMPOTENT` | long | no | Stores credentials in a new or existing account in one step, checking a key against the provider and undoing everything when the provider refuses it. |
| `/icebath.provider.v1.ProviderService/RemoveAccount` | `RemoveAccountRequest` | `RemoveAccountResponse` | `IDEMPOTENT` | long | no | Deletes an account, the key files sign-ins kept for it, and settings or session references to it. |
| `/icebath.provider.v1.ProviderService/UseAccount` | `UseAccountRequest` | `UseAccountResponse` | `IDEMPOTENT` | long | no | Pins a provider to one account, or to a way of choosing among its accounts. |
| `/icebath.provider.v1.ProviderService/SetTurns` | `SetTurnsRequest` | `SetTurnsResponse` | `IDEMPOTENT` | long | no | Enables or disables an account's participation in provider account rotation. |
| `/icebath.provider.v1.ProviderService/SetOutside` | `SetOutsideRequest` | `SetOutsideResponse` | `IDEMPOTENT` | long | no | Enables or disables use of an externally discovered credential, such as an environment variable or another program's sign-in. |
| `/icebath.provider.v1.ProviderService/SetOffered` | `SetOfferedRequest` | `SetOfferedResponse` | `IDEMPOTENT` | long | no | Shows or hides a provider's models in the model picker. |
| `/icebath.provider.v1.ProviderService/SetEnabled` | `SetEnabledRequest` | `SetEnabledResponse` | `IDEMPOTENT` | long | no | Enables or disables a provider for requests and model discovery. |
| `/icebath.provider.v1.ProviderService/Limits` | `LimitsRequest` | `LimitsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists per-provider and per-model capability and limit overrides, with the title and kind of every field a limit has. |
| `/icebath.provider.v1.ProviderService/SetLimit` | `SetLimitRequest` | `SetLimitResponse` | `IDEMPOTENT` | long | no | Saves the overrides of a provider or of one of its models. |
| `/icebath.provider.v1.ProviderService/RemoveLimit` | `RemoveLimitRequest` | `RemoveLimitResponse` | `IDEMPOTENT` | long | no | Removes the overrides of a provider or of one of its models. |
| `/icebath.provider.v1.ProviderService/Usage` | `UsageRequest` | `UsageResponse` | `NO_SIDE_EFFECTS` | long | no | Queries remaining quota or usage for the active account. |
| `/icebath.provider.v1.ProviderService/Renew` | `RenewRequest` | `RenewResponse` | `IDEMPOTENT` | long | no | Refreshes an account's OAuth session and clears rate-limit state from the prior token. |
| `/icebath.provider.v1.ProviderService/Reset` | `ResetRequest` | `ResetResponse` | `IDEMPOTENT` | prompt | no | Clears rate-limit state for a specific account or all accounts on a provider. |
| `/icebath.provider.v1.ProviderService/MoveAccount` | `MoveAccountRequest` | `MoveAccountResponse` | `IDEMPOTENT` | long | no | Updates an account's priority index in the failover order. |
| `/icebath.provider.v1.ProviderService/RenameAccount` | `RenameAccountRequest` | `RenameAccountResponse` | `IDEMPOTENT` | long | no | Renames an account, moving its storage key with its title. |
| `/icebath.provider.v1.ProviderService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns authentication status and identity details for a provider. |
| `/icebath.provider.v1.ProviderService/KeepKey` | `KeepKeyRequest` | `KeepKeyResponse` | `IDEMPOTENT` | long | no | Imports an environment variable API key into stored account credentials. |
| `/icebath.provider.v1.ProviderService/SignOut` | `SignOutRequest` | `SignOutResponse` | `IDEMPOTENT` | long | no | Signs out of a provider by removing accounts, ignoring external credentials, and clearing default model settings. |
| `/icebath.provider.v1.ProviderService/Retired` | `RetiredRequest` | `RetiredResponse` | `NO_SIDE_EFFECTS` | long | no | Lists configured models that their provider no longer offers or marks as deprecated, with the setting that holds each and the models the provider suggests instead. |
| `/icebath.provider.v1.ProviderService/MoveRetired` | `MoveRetiredRequest` | `MoveRetiredResponse` | `IDEMPOTENT` | long | no | Changes a setting that holds a retired model to another model of the same provider, keeping a list's other entries. |
| `/icebath.provider.v1.ProviderService/SetDefaultModel` | `SetDefaultModelRequest` | `SetDefaultModelResponse` | `IDEMPOTENT` | long | no | Sets a provider's default model. |
| `/icebath.provider.v1.ProviderService/SetModels` | `SetModelsRequest` | `SetModelsResponse` | `IDEMPOTENT` | long | no | Sets the selected model list of a provider, or clears the filter when empty, or adds and removes single models on the list as it stands on the server. |
| `/icebath.provider.v1.ProviderService/SetOnExhausted` | `SetOnExhaustedRequest` | `SetOnExhaustedResponse` | `IDEMPOTENT` | long | no | Sets how a pinned provider handles an exhausted account ("fail" or "rotate"). |
| `/icebath.provider.v1.ProviderService/SetModelTimeouts` | `SetModelTimeoutsRequest` | `SetModelTimeoutsResponse` | `IDEMPOTENT` | long | no | Sets per-model request and stream idle timeout overrides in seconds. |
| `/icebath.provider.v1.ProviderService/RemoveModelTimeouts` | `RemoveModelTimeoutsRequest` | `RemoveModelTimeoutsResponse` | `IDEMPOTENT` | long | no | Removes per-model timeout overrides for a model. |
| `/icebath.provider.v1.ProviderService/SignInMethods` | `SignInMethodsRequest` | `SignInMethodsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the ways to connect a provider kind, or one configured provider, or to connect one of its accounts again, in the order a client offers them. |
| `/icebath.provider.v1.ProviderService/StartSignIn` | `StartSignInRequest` | stream `SignInStep` | `IDEMPOTENT` | stream | no | Starts a provider sign-in flow on the server, streaming its steps: what it says, links, codes, questions, and the last step with the account saved or the reason nothing was saved. |
| `/icebath.provider.v1.ProviderService/AnswerSignIn` | `AnswerSignInRequest` | `AnswerSignInResponse` | `IDEMPOTENT` | long | no | Answers the open question of a sign-in flow, hands it the address the browser ended on as the user pasted it, or hands it the browser's return a client relayed from the user's computer. |
| `/icebath.provider.v1.ProviderService/CancelSignIn` | `CancelSignInRequest` | `CancelSignInResponse` | `IDEMPOTENT` | long | no | Cancels an active sign-in flow. |

### `icebath.proxy.v1.SignInProxyService`

`proto/icebath/proxy/v1/proxy.proto`

The sign-in proxy: a local OpenAI-compatible address, one for each profile that turns it on, which forwards each request another app sends to an upstream provider with the profile's own provider sign-in attached, so the app uses that sign-in with any key. The slash command /signin-proxy runs the same actions. Changing it needs a connection that reaches every profile, never a ticket scoped to one.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.proxy.v1.SignInProxyService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Reports the profile's sign-in proxy: whether it is on and listening, where, the upstream it forwards with, and every upstream it can forward to with the state of the profile's sign-in for it. |
| `/icebath.proxy.v1.SignInProxyService/Start` | `StartRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Turns the proxy on, after choosing StartRequest.upstream when it is not empty. |
| `/icebath.proxy.v1.SignInProxyService/Stop` | `StopRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Turns the proxy off. |
| `/icebath.proxy.v1.SignInProxyService/Choose` | `ChooseRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Chooses the upstream forwarded requests carry, or "auto" for the first upstream with a ready sign-in. |

### `icebath.references.v1.ReferencesService`

`proto/icebath/references/v1/references.proto`

Completes @-references in session prompts and previews the pull requests and issues that links point to.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.references.v1.ReferencesService/Complete` | `CompleteRequest` | `CompleteResponse` | `NO_SIDE_EFFECTS` | long | no | Autocompletes an @-reference token in a session prompt with matching prefixes or prefix values (e.g., workspace paths after @file:). |
| `/icebath.references.v1.ReferencesService/Prefixes` | `PrefixesRequest` | `PrefixesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists supported @-reference prefixes for a profile in registration order along with descriptions. |
| `/icebath.references.v1.ReferencesService/Reference` | `ReferenceRequest` | `ReferenceResponse` | `NO_SIDE_EFFECTS` | prompt | no | Writes a path as the reference that attaches it, quoted the way references are read back, for a client that inserts a dropped or picked file or folder into a message. |
| `/icebath.references.v1.ReferencesService/PullRequest` | `PullRequestRequest` | `PullRequestResponse` | `NO_SIDE_EFFECTS` | long | no | Previews a GitHub pull request a link points to: title, state, branches, author, change counts and a short excerpt. |
| `/icebath.references.v1.ReferencesService/Issue` | `IssueRequest` | `IssueResponse` | `NO_SIDE_EFFECTS` | long | no | Previews a Linear issue a link points to: title, state, priority, team, assignee, labels and a short excerpt. |

### `icebath.remote.v1.RemoteService`

`proto/icebath/remote/v1/remote.proto`

The server the clients of each profile use on the computer of this server: another icebath server whose address and password the profile saved, or none, when they use this server. Every client program on that computer follows it. The file it lives in is \<settings folder>/profiles/\<profile>/server.json, a JSON object {"address": "\<url>"} readable by its owner alone, which a client reads itself when no server runs.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.remote.v1.RemoteService/Get` | `GetRequest` | `GetResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads the server the clients of a profile use on this server's computer. |
| `/icebath.remote.v1.RemoteService/Watch` | `GetRequest` | stream `GetResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams what Get answers at once, then again each time the saved server of the profile changes, whichever program on this server's computer changed it. |
| `/icebath.remote.v1.RemoteService/Set` | `SetRequest` | `SetResponse` | `IDEMPOTENT` | long | no | Saves the server the clients of a profile use on this server's computer, or clears it so they use this server. |
| `/icebath.remote.v1.RemoteService/Check` | `CheckRequest` | `CheckResponse` | `IDEMPOTENT` | long | no | Checks whether the saved server of a profile, or the address given, answers and accepts its password. |

### `icebath.runner.v1.RunnerService`

`proto/icebath/runner/v1/runner.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.runner.v1.RunnerService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists active unattended runs across all icebath instances (oldest first) and recently finished runs (newest first). |
| `/icebath.runner.v1.RunnerService/Watch` | `ListRequest` | stream `ListResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the List answer for a profile: the runs at once, then the whole answer again each time it differs from the last one sent, when a run is queued, starts, changes session, delivers, retries, is dropped or ends in this or another icebath instance. |
| `/icebath.runner.v1.RunnerService/Cancel` | `CancelRequest` | `CancelResponse` | `IDEMPOTENT` | prompt | no | Cancels an active run in this or another icebath instance. |
| `/icebath.runner.v1.RunnerService/Targets` | `TargetsRequest` | `TargetsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists available delivery target kinds. |
| `/icebath.runner.v1.RunnerService/Check` | `CheckRequest` | `CheckResponse` | `NO_SIDE_EFFECTS` | long | no | Validates a comma-separated list of delivery addresses, and parses and labels each address, so a client picking or completing an address needs no rules of its own. |
| `/icebath.runner.v1.RunnerService/Services` | `ServicesRequest` | `ServicesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists background services across this instance and peer icebath instances sharing the same config directory. |
| `/icebath.runner.v1.RunnerService/WatchServices` | `ServicesRequest` | stream `ServicesResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the Services answer: the services at once, then the whole answer again each time it differs from the last one sent, when a service of this or a peer instance starts, stops, becomes ready or unready, fails, or a peer instance starts or exits. |
| `/icebath.runner.v1.RunnerService/Control` | `ControlRequest` | `ControlResponse` | `IDEMPOTENT` | long | no | Controls a background service (start, stop, run once, or restart). |
| `/icebath.runner.v1.RunnerService/Wait` | `WaitRequest` | `WaitResponse` | `NO_SIDE_EFFECTS` | long | no | Blocks until target services reach the requested state or the timeout expires. |
| `/icebath.runner.v1.RunnerService/Attempts` | `AttemptsRequest` | `AttemptsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Queries the execution ledger for run attempts and delivery tries (newest first), with optional filters. |
| `/icebath.runner.v1.RunnerService/RunOf` | `RunOfRequest` | `RunOfResponse` | `NO_SIDE_EFFECTS` | prompt | no | Looks up the run attempt associated with a session or its compression chain. |
| `/icebath.runner.v1.RunnerService/Runs` | `RunsRequest` | `RunsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists runs for a source and origin (e.g. a scheduled job) paired with their live sessions, newest first. |
| `/icebath.runner.v1.RunnerService/Deliveries` | `DeliveriesRequest` | `DeliveriesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists queued, abandoned, or uncertain-status deliveries for a profile, newest first. |
| `/icebath.runner.v1.RunnerService/Resend` | `ResendRequest` | `ResendResponse` | `IDEMPOTENT` | prompt | no | Retries a failed or uncertain delivery; non-idempotent targets may receive a duplicate. |
| `/icebath.runner.v1.RunnerService/Drop` | `DropRequest` | `DropResponse` | `IDEMPOTENT` | prompt | no | Discards a pending delivery so it will not be sent. |
| `/icebath.runner.v1.RunnerService/DeadTargets` | `DeadTargetsRequest` | `DeadTargetsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists delivery destinations proven gone for good, which deliveries skip until they are revived or reached again. |
| `/icebath.runner.v1.RunnerService/Revive` | `ReviveRequest` | `ReviveResponse` | `IDEMPOTENT` | prompt | no | Clears the gone mark of a delivery destination so the next delivery tries it again. |

### `icebath.secrets.v1.SecretService`

`proto/icebath/secrets/v1/secrets.proto`

Manages the secret stores that load API keys and other variables into a profile's environment: which stores are on, the order they are asked in, the variables a mapped store fills, the store tokens in the keys file and previews of what a store loads. Every call that changes a store loads the stores of the profile again before it answers.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.secrets.v1.SecretService/Sources` | `SourcesRequest` | `SourcesResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the secret stores in lookup order with their state, what each store says about itself and the results of the last load. |
| `/icebath.secrets.v1.SecretService/Reload` | `ReloadRequest` | `SourcesResponse` | `IDEMPOTENT` | long | no | Loads every secret store of the profile again and answers as Sources does. |
| `/icebath.secrets.v1.SecretService/Switch` | `SwitchRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Turns a secret store on or off for the profile. |
| `/icebath.secrets.v1.SecretService/Bind` | `BindRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Maps a variable to a reference in a mapped store after checking the reference. |
| `/icebath.secrets.v1.SecretService/Unbind` | `UnbindRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Removes the mapping of a variable from a mapped store. |
| `/icebath.secrets.v1.SecretService/Rename` | `RenameRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Renames a variable a mapped store fills, keeping its reference as written. |
| `/icebath.secrets.v1.SecretService/Reorder` | `ReorderRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Sets the order the stores are asked in. |
| `/icebath.secrets.v1.SecretService/Forget` | `ForgetRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Removes a store's token from the profile's keys file. |
| `/icebath.secrets.v1.SecretService/Preview` | `PreviewRequest` | `PreviewResponse` | `IDEMPOTENT` | long | no | Loads one store without its cache and says what the load does with each variable, and sets the variables now when apply is set. |

### `icebath.security.v1.SecurityService`

`proto/icebath/security/v1/security.proto`

Security audit of a profile: every check a feature registers runs against the profile's settings, the server's computer and the packages icebath runs, and each finding says what is wrong, how to fix it, and what its automatic repair does when it has one. Repairing and dismissing change the profile's settings or files on the server's computer, so both are kept to the user of an icebath client: a connection whose ticket does not allow lowering a protection, such as an agent's own, is refused.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.security.v1.SecurityService/Audit` | `AuditRequest` | `AuditResponse` | `IDEMPOTENT` | long | no | Runs every check the profile does not skip, saves the report, and returns it. |
| `/icebath.security.v1.SecurityService/Report` | `ReportRequest` | `ReportResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the profile's last saved report, with the dismissals as they are now. |
| `/icebath.security.v1.SecurityService/Repair` | `RepairRequest` | `RepairResponse` | `IDEMPOTENT` | long | no | Runs the automatic repairs of the named findings, or of every open finding that has one, then audits again. |
| `/icebath.security.v1.SecurityService/Dismiss` | `DismissRequest` | `DismissResponse` | `IDEMPOTENT` | long | no | Dismisses findings so they no longer count, or restores dismissed ones. |

### `icebath.server.v1.ServerService`

`proto/icebath/server/v1/server.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.server.v1.ServerService/Health` | `HealthRequest` | `HealthResponse` | `NO_SIDE_EFFECTS` | prompt | no | Checks whether the server serves, at an address or for the clients of the program it runs in, and all required services are healthy. |
| `/icebath.server.v1.ServerService/Ping` | `PingRequest` | `PingResponse` | `NO_SIDE_EFFECTS` | prompt | no | Cheapest liveness probe. |
| `/icebath.server.v1.ServerService/Capabilities` | `CapabilitiesRequest` | `CapabilitiesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports what this server enforces and serves, so a client uses a feature only when the server offers it. |
| `/icebath.server.v1.ServerService/Declare` | `DeclareRequest` | `DeclareResponse` | `IDEMPOTENT` | prompt | no | Records what the calling client handles for the life of its window and returns what this server may send it. |
| `/icebath.server.v1.ServerService/Hello` | `HelloRequest` | `HelloResponse` | `IDEMPOTENT` | prompt | no | Applies the client's declaration and answers the canonical state a connecting client needs in one response. |
| `/icebath.server.v1.ServerService/Activity` | `ActivityRequest` | `ActivityResponse` | `IDEMPOTENT` | prompt | no | Reports whether the user is at the calling client for the sessions it shows. |
| `/icebath.server.v1.ServerService/Viewers` | `ViewersRequest` | `ViewersResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the clients showing a session right now and how recently the user used each of them. |
| `/icebath.server.v1.ServerService/Busy` | `BusyRequest` | `BusyResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reports the running work the caller may see on this server: sessions working, sessions waiting for the user, subagents running, and whether a profile folder is locked. |
| `/icebath.server.v1.ServerService/Hosting` | `HostingRequest` | stream `HostingEvent` | `IDEMPOTENT` | stream | no | Streams which process hosts the settings folder this connection reaches, and ends with a last event once that process stops hosting it, so another client on the same computer attaches to the next host, or a program that runs an icebath server in its own process hosts the folder itself, instead of talking to a process that is gone. |
| `/icebath.server.v1.ServerService/Link` | `LinkRequest` | `LinkResponse` | `NO_SIDE_EFFECTS` | prompt | no | Builds the link a client on another computer connects to this server with: the address other computers reach it at, from server.public_url or else the address it listens on, with the password its listener accepts, as one URL. |

### `icebath.sessions.v1.SessionService`

`proto/icebath/sessions/v1/sessions.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.sessions.v1.SessionService/Create` | `CreateRequest` | `CreateResponse` | `IDEMPOTENT` | long | yes | Starts a session in a profile. |
| `/icebath.sessions.v1.SessionService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the sessions of a profile that match a filter, newest activity first. |
| `/icebath.sessions.v1.SessionService/Get` | `GetRequest` | `GetResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Returns a session and its display messages. |
| `/icebath.sessions.v1.SessionService/Resolve` | `ResolveRequest` | `ResolveResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Resolves a session in a profile by exact ID, unique ID prefix, or title, and lists its compression lineage on request. |
| `/icebath.sessions.v1.SessionService/Continue` | `ContinueRequest` | `ContinueResponse` | `NO_SIDE_EFFECTS` | long | yes | Answers which session a client continues: the session the person named, else the one the client last showed in its place, else the newest session of the folder's workspace, else the newest session of the profile. |
| `/icebath.sessions.v1.SessionService/Rename` | `RenameRequest` | `RenameResponse` | `IDEMPOTENT` | prompt | no | Renames a session across its compression chain under a receipt. |
| `/icebath.sessions.v1.SessionService/Delete` | `DeleteRequest` | `DeleteResponse` | `IDEMPOTENT` | long | no | Deletes a session with its continuations and subagents under a receipt. |
| `/icebath.sessions.v1.SessionService/Mark` | `MarkRequest` | `MarkResponse` | `IDEMPOTENT` | long | no | Updates pinned, archived, hidden, or read state on a session. |
| `/icebath.sessions.v1.SessionService/Branch` | `BranchRequest` | `BranchResponse` | `IDEMPOTENT` | prompt | yes | Creates a new independent session branched from an existing session. |
| `/icebath.sessions.v1.SessionService/Search` | `SearchRequest` | `SearchResponse` | `NO_SIDE_EFFECTS` | prompt | no | Full-text searches messages across past sessions. |
| `/icebath.sessions.v1.SessionService/Prompts` | `PromptsRequest` | `PromptsResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Lists user prompts sent in a session in reverse chronological order for rewinding. |
| `/icebath.sessions.v1.SessionService/Page` | `PageRequest` | `PageResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Returns a paginated slice of session messages ("active", "display", or "all"), optionally across the full compression lineage. |
| `/icebath.sessions.v1.SessionService/Expand` | `ExpandRequest` | `ExpandResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Returns the complete content of a single display message (e.g., an untruncated tool result). |
| `/icebath.sessions.v1.SessionService/Timeline` | `TimelineRequest` | `TimelineResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Lists user prompts across a session and its continuations in chronological order. |
| `/icebath.sessions.v1.SessionService/Jump` | `JumpRequest` | `JumpResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Returns a display message page anchored at a specific timeline prompt. |
| `/icebath.sessions.v1.SessionService/Stored` | `StoredRequest` | `StoredResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Reads stored display messages and compaction handoffs directly from disk via cursor polling or reverse pagination. |
| `/icebath.sessions.v1.SessionService/Export` | `ExportRequest` | `ExportResponse` | `NO_SIDE_EFFECTS` | long | no | Exports matching sessions and their messages. |
| `/icebath.sessions.v1.SessionService/Import` | `ImportRequest` | `ImportResponse` | `IDEMPOTENT` | prompt | no | Imports transcripts into their profiles, skipping sessions already in the store. |
| `/icebath.sessions.v1.SessionService/Save` | `SaveRequest` | stream `SaveResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Exports sessions to files, returns every file to the client with output "-", or uploads a trace to Hugging Face, streaming step-by-step progress. |
| `/icebath.sessions.v1.SessionService/Restore` | `RestoreRequest` | stream `RestoreResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Imports missing sessions from a JSONL export into a profile, streaming progress: a file on the server's computer (path), or an export a client sent from its own computer with Upload or UploadPart (upload). |
| `/icebath.sessions.v1.SessionService/Upload` | stream `UploadRequest` | `UploadResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Stores a JSONL session export a client sends from its own computer, in parts, for a later Restore that names it by the upload the answer gives (RestoreRequest.upload). |
| `/icebath.sessions.v1.SessionService/UploadPart` | `UploadPartRequest` | `UploadResponse` | `IDEMPOTENT` | long | no | Stores a JSONL session export a client sends in unary calls, for a client that cannot send a client stream (a browser), with the limits and the life Upload gives an upload. |
| `/icebath.sessions.v1.SessionService/Importers` | `ImportersRequest` | `ImportersResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists external coding agents on the server host with importable conversations. |
| `/icebath.sessions.v1.SessionService/Importable` | `ImportableRequest` | `ImportableResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists importable conversations from an external coding agent, newest first. |
| `/icebath.sessions.v1.SessionService/Adopt` | `AdoptRequest` | `AdoptResponse` | `IDEMPOTENT` | prompt | no | Imports an external agent session file into a profile if not already imported. |
| `/icebath.sessions.v1.SessionService/Preview` | `PreviewRequest` | `PreviewResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads a page of an external agent session file without importing it. |
| `/icebath.sessions.v1.SessionService/Conditions` | `ConditionsRequest` | `ConditionsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the conditions a filter of sessions takes as text, with the text each starts with for a use, so a client builds a filter form without rules of its own. |
| `/icebath.sessions.v1.SessionService/ParseFilter` | `ParseFilterRequest` | `ParseFilterResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads condition text into a Filter: dates and spans of time, ranges such as 10-200, 10+ or -200, folders, and the cross-field and safety rules of a use. |
| `/icebath.sessions.v1.SessionService/Prune` | `PruneRequest` | `PruneResponse` | `IDEMPOTENT` | long | no | Deletes sessions matching a filter, or lists candidates on a dry run. |
| `/icebath.sessions.v1.SessionService/Archive` | `ArchiveRequest` | `ArchiveResponse` | `IDEMPOTENT` | long | no | Archives sessions matching a filter, or lists candidates on a dry run. |
| `/icebath.sessions.v1.SessionService/Stats` | `StatsRequest` | `StatsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns session and message counts of a profile, and the size, place, health and abilities of the session store. |
| `/icebath.sessions.v1.SessionService/Maintain` | `MaintainRequest` | stream `MaintainResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Performs store maintenance tasks (optimization, index rebuild, repair, recovery, or journal mode switch). |
| `/icebath.sessions.v1.SessionService/RefreshPrompts` | `RefreshPromptsRequest` | `RefreshPromptsResponse` | `IDEMPOTENT` | prompt | no | Marks sessions to rebuild their system prompt on the next turn. |
| `/icebath.sessions.v1.SessionService/RepairPrompts` | `RepairPromptsRequest` | `RepairPromptsResponse` | `IDEMPOTENT` | long | no | Detects and optionally clears stored system prompts built with an incomplete tool set. |
| `/icebath.sessions.v1.SessionService/Lost` | `LostRequest` | `LostResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Lists incomplete turns interrupted by a server crash or stop. |
| `/icebath.sessions.v1.SessionService/Discard` | `DiscardRequest` | `DiscardResponse` | `IDEMPOTENT` | prompt | no | Discards lost turns so the session can accept new inputs. |
| `/icebath.sessions.v1.SessionService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams notifications when sessions of the caller's profile are created, updated, or deleted. |
| `/icebath.sessions.v1.SessionService/Notices` | `NoticesRequest` | `NoticesResponse` | `IDEMPOTENT` | prompt | no | Returns one-time pending store notices (e.g., quarantined database files), each once to each window. |
| `/icebath.sessions.v1.SessionService/Insights` | `InsightsRequest` | `InsightsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Aggregates session usage, models, tools, directories, and activity trends over recent days. |
| `/icebath.sessions.v1.SessionService/Analytics` | `AnalyticsRequest` | `AnalyticsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns aggregated usage breakdown rows (by day, model, route, and helper task). |
| `/icebath.sessions.v1.SessionService/Recap` | `RecapRequest` | `RecapResponse` | `NO_SIDE_EFFECTS` | prompt | yes | Summarizes a session's recent turns, tool use, and touched files from its stored transcript, without any model call. |
| `/icebath.sessions.v1.SessionService/Inventory` | `InventoryRequest` | `InventoryResponse` | `NO_SIDE_EFFECTS` | long | no | Returns the inventory of a session (tools, skills, servers, version, update, branch, project, route), cached briefly. |

### `icebath.setup.v1.ChatAppsService`

`proto/icebath/setup/v1/chatapps.proto`

Setup of the chat apps a profile can connect: each app's setup status, the catalog apps an install would add, and installing one.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.setup.v1.ChatAppsService/List` | `ChatAppsRequest` | `ChatAppsResponse` | `IDEMPOTENT` | long | no | Lists every chat app this profile can connect with its setup status, then the catalog chat apps that are not installed or are turned off. |
| `/icebath.setup.v1.ChatAppsService/Install` | `InstallAppRequest` | `InstallAppResponse` | `IDEMPOTENT` | long | no | Installs and turns on a catalog chat app, then names the chat apps it added. |
| `/icebath.setup.v1.ChatAppsService/Watch` | `ChatAppsRequest` | stream `ChatAppsResponse` | `IDEMPOTENT` | stream | no | Streams the list at once and again each time what it shows changes. |

### `icebath.setup.v1.SetupService`

`proto/icebath/setup/v1/setup.proto`

First-run setup of a profile: the steps every feature contributes, what each step's inspection found on the server's computer, the progress of the run, the checks that prove a step works, and the blank slate and settings reset. A client asks State on every launch to learn whether setup is due and what it needs from the person, then drives the run with Start, Mark, Prove and Skip and follows it with Watch. The server enforces every rule of the run: a client only shows what the answers carry.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.setup.v1.SetupService/Plan` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Returns every setup step the caller may see, what its inspection found, the saved progress, and what the run shows next. |
| `/icebath.setup.v1.SetupService/Mark` | `MarkRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Records one action of the run and returns the plan after it. |
| `/icebath.setup.v1.SetupService/Prove` | `ProveRequest` | `ProveResponse` | `IDEMPOTENT` | long | no | Runs the live check of a step that has one, such as asking the configured model for a short reply, and records whether it worked for the configuration the step has now. |
| `/icebath.setup.v1.SetupService/Reset` | `ResetRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Copies the profile's settings file next to itself, restores default settings, and starts the run over. |
| `/icebath.setup.v1.SetupService/PreviewBlank` | `PreviewBlankRequest` | `BlankResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists what the blank slate would turn off, and which of it is already off, without changing anything. |
| `/icebath.setup.v1.SetupService/ApplyBlank` | `ApplyBlankRequest` | `BlankResponse` | `IDEMPOTENT` | long | no | Turns off every optional feature the blank slate lists, after copying the settings file, and marks the blank-slate step reviewed. |
| `/icebath.setup.v1.SetupService/State` | `StateRequest` | `StateResponse` | `IDEMPOTENT` | long | no | Answers whether first-run setup is due for the caller and what it needs from the person, from a cached answer that every progress or settings change refreshes, so a client asks it on every launch. |
| `/icebath.setup.v1.SetupService/Start` | `StartRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Begins or resumes the run a client drives step by step, and returns the plan to show. |
| `/icebath.setup.v1.SetupService/Skip` | `SkipRequest` | `SkipResponse` | `IDEMPOTENT` | long | no | Ends the open run, skipping every step still waiting, and tells every watching window. |
| `/icebath.setup.v1.SetupService/Watch` | `WatchRequest` | stream `StateResponse` | `IDEMPOTENT` | stream | no | Streams the first-run state at once and again each time it changes, including a message naming how a run ended in any window. |

### `icebath.shellpath.v1.ShellPathService`

`proto/icebath/shellpath/v1/shellpath.proto`

Audits and repairs how shells on the server's computer find icebath and profile launchers.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.shellpath.v1.ShellPathService/Report` | `ReportRequest` | `ReportResponse` | `NO_SIDE_EFFECTS` | long | no | Reports how shells on the server's computer find the icebath program and this settings folder's profile launchers, which programs the agent's commands find there, and what this computer changes about PATH. |
| `/icebath.shellpath.v1.ShellPathService/SetUp` | `SetUpRequest` | `SetUpResponse` | `IDEMPOTENT` | long | no | Repairs what the report marks repairable and writes only the files in the request: it links icebath into its bin folder, adds folders to your shells' PATH (the Windows user PATH on Windows), removes icebath's PATH entries for folders that are gone and removes deleted profiles' launchers. |

### `icebath.slash.v1.SlashService`

`proto/icebath/slash/v1/slash.proto`

Slash commands as one caller gets them. Every answer here is for the caller: its surface, the client kind and client features its window declared in ServerService.Declare, the connection it came over, and its folder decide which commands, and which verbs of them, it is offered. A command that is not offered is not listed, not completed, not suggested, and refused when it is run.

Every listed command runs on the server. A client's own commands are the client's: the server neither lists nor runs a command that only asks a client to act. What a command asks of a client beside its text is a UiAction in its answer (AgentService.Command).

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.slash.v1.SlashService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the commands offered to the caller. |
| `/icebath.slash.v1.SlashService/Complete` | `CompleteRequest` | `CompleteResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns ranked command, skill, and argument completions for a partially typed slash command line. |
| `/icebath.slash.v1.SlashService/Suggest` | `SuggestRequest` | `SuggestResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns the single best continuation of a partially typed line. |

### `icebath.speech.v1.SpeechService`

`proto/icebath/speech/v1/speech.proto`

Manages profile speech synthesis, audio transcription, live recognition, wake-word detection, and the audio devices of the server's computer. Voice mode itself, which joins these into a spoken conversation with a session, is VoiceService (voice.proto).

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.speech.v1.SpeechService/Voice` | `VoiceRequest` | `VoiceReply` | `NO_SIDE_EFFECTS` | prompt | no | Returns voice settings and status for TTS, STT, and wake-word detection. |
| `/icebath.speech.v1.SpeechService/Speak` | `SpeakRequest` | stream `Audio` | `IDEMPOTENCY_UNKNOWN` | stream | no | Synthesizes text to speech, streaming PCM when live and supported, or returning complete audio files. |
| `/icebath.speech.v1.SpeechService/Transcribe` | `TranscribeRequest` | `Transcript` | `IDEMPOTENT` | long | no | Transcribes an audio recording, filtering known silence hallucinations. |
| `/icebath.speech.v1.SpeechService/Listen` | `ListenRequest` | stream `Heard` | `IDEMPOTENCY_UNKNOWN` | stream | no | Opens live dictation, returning the input session ID, partial transcripts while the recognizer streams them, and the final transcript. |
| `/icebath.speech.v1.SpeechService/Feed` | `FeedRequest` | `FeedReply` | `IDEMPOTENCY_UNKNOWN` | prompt | no | Feeds PCM audio chunks, end-of-stream signals, or cancellations to an active Listen session. |
| `/icebath.speech.v1.SpeechService/Lease` | `LeaseRequest` | `LeaseReply` | `IDEMPOTENT` | long | no | Acquires or releases a warm-up lease on the voice (pre-loads it for spoken replies) or the recognizer (pre-loads a local model while the user speaks), reporting the warm-up outcome. |
| `/icebath.speech.v1.SpeechService/Arm` | `ArmRequest` | stream `Armed` | `IDEMPOTENCY_UNKNOWN` | stream | no | Arms the server host's wake-word listener for the caller, streaming the start outcome, each detection, and the end. |
| `/icebath.speech.v1.SpeechService/Disarm` | `DisarmRequest` | `WakeReply` | `IDEMPOTENT` | prompt | no | Stops the caller's wake-word listener. |
| `/icebath.speech.v1.SpeechService/PauseWake` | `WakeHolder` | `WakeReply` | `IDEMPOTENT` | prompt | no | Releases the microphone held by the caller's wake-word listener, keeping the engine loaded. |
| `/icebath.speech.v1.SpeechService/ResumeWake` | `WakeHolder` | `WakeReply` | `IDEMPOTENT` | long | no | Reopens the microphone for the caller's paused wake-word listener, retrying while the device is busy. |
| `/icebath.speech.v1.SpeechService/FeedWake` | `FeedWakeRequest` | `WakeReply` | `IDEMPOTENCY_UNKNOWN` | prompt | no | Pushes client-captured 16 kHz PCM into the caller's wake-word listener armed for client capture. |
| `/icebath.speech.v1.SpeechService/WakeStatus` | `WakeStatusRequest` | `WakeStatusReply` | `NO_SIDE_EFFECTS` | prompt | no | Reports wake-word readiness and the server host listener's state. |
| `/icebath.speech.v1.SpeechService/Direct` | `DirectRequest` | `DirectReply` | `NO_SIDE_EFFECTS` | long | no | Resolves the speech-to-text and text-to-speech routes a client may call directly with the profile's own credentials. |
| `/icebath.speech.v1.SpeechService/Talk` | `TalkRequest` | `TalkReply` | `NO_SIDE_EFFECTS` | prompt | no | Reports the voice chat mode and whether a live voice session can open. |
| `/icebath.speech.v1.SpeechService/Converse` | `ConverseRequest` | `ConverseReply` | `IDEMPOTENT` | long | no | Exchanges a client's WebRTC offer for a live voice session answer, keeping the service credential on the server. |
| `/icebath.speech.v1.SpeechService/Services` | `ServicesRequest` | `ServicesReply` | `NO_SIDE_EFFECTS` | prompt | no | Lists the TTS voices, STT recognizers, live voice services and wake-word engines with their standing, including custom user programs. |
| `/icebath.speech.v1.SpeechService/AddProgram` | `AddProgramRequest` | `ProgramReply` | `IDEMPOTENT` | long | no | Adds a custom TTS or STT program, validating name uniqueness and command executability. |
| `/icebath.speech.v1.SpeechService/ChangeProgram` | `ChangeProgramRequest` | `ProgramReply` | `IDEMPOTENT` | long | no | Updates a field or renames a custom TTS or STT program, validating executability. |
| `/icebath.speech.v1.SpeechService/RemoveProgram` | `RemoveProgramRequest` | `ProgramReply` | `IDEMPOTENT` | long | no | Removes a custom TTS or STT program and clears any active selection of it. |
| `/icebath.speech.v1.SpeechService/Microphones` | `MicrophonesRequest` | `MicrophonesReply` | `NO_SIDE_EFFECTS` | prompt | no | Lists the microphones of the server's computer, marking the one a microphone setting of the profile selects and warning about a selector that matches no device or several devices, or that names a device by index. |
| `/icebath.speech.v1.SpeechService/Speakers` | `SpeakersRequest` | `SpeakersReply` | `NO_SIDE_EFFECTS` | prompt | no | Lists the speakers of the server's computer, marking the one voice.here.output_device selects and warning about its selector the way Microphones does. |
| `/icebath.speech.v1.SpeechService/Environment` | `EnvironmentRequest` | `EnvironmentReply` | `NO_SIDE_EFFECTS` | long | no | Reports whether the server's computer can record and play sound: PortAudio, devices, a reachable sound server over SSH, in a container or in WSL, Termux:API, and the players found, with the fix for each problem. |
| `/icebath.speech.v1.SpeechService/InstallEngine` | `InstallEngineRequest` | stream `InstallEngineEvent` | `IDEMPOTENT` | stream | no | Installs what a wake-word engine needs on the server's computer: its model download, or its Python package set, streaming each step. |
| `/icebath.speech.v1.SpeechService/Values` | `ValuesRequest` | `ValuesReply` | `NO_SIDE_EFFECTS` | long | no | Lists selectable option values for a voice or recognizer setting. |
| `/icebath.speech.v1.SpeechService/Choose` | `ChooseRequest` | `ChooseResponse` | `IDEMPOTENT` | long | no | Selects the active voice, recognizer, or live voice service, or Automatic when empty. |
| `/icebath.speech.v1.SpeechService/SetWake` | `SetWakeRequest` | `SetWakeResponse` | `IDEMPOTENT` | long | no | Updates the wake-word engine provider, wake phrase, or both. |

### `icebath.speech.v1.VoiceService`

`proto/icebath/speech/v1/voice.proto`

Voice mode: a spoken conversation with a session. The client captures and plays audio, and shows or sounds whatever it likes around it. The server does the rest: it finds where speech starts and ends, transcribes it, sends it to the session, reads the reply aloud sentence by sentence, listens for the wake word, lets the user talk over a reply, drops the speaker's own echo, and ends voice mode on a stop phrase or on silence. The same conversation runs on the microphone and speakers of the server's own computer, with no client, as voice mode here, which also plays its own cue tones there.

One conversation has two transports. Duplex carries both directions on one two-way stream. A client that cannot stream requests, such as a browser over HTTP/1.1, opens the conversation with Open and sends its half with Push. Live dictation without a session is SpeechService.Listen and Feed, and reading a text aloud is SpeechService.Speak.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.speech.v1.VoiceService/Duplex` | stream `DuplexRequest` | stream `DuplexEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Runs one conversation over a two-way stream. |
| `/icebath.speech.v1.VoiceService/Open` | `VoiceStart` | stream `DuplexEvent` | `IDEMPOTENCY_UNKNOWN` | stream | no | Opens the same conversation as Duplex for a client that cannot stream requests. |
| `/icebath.speech.v1.VoiceService/Push` | `PushRequest` | `PushReply` | `IDEMPOTENCY_UNKNOWN` | prompt | no | Sends audio, a control, a playback report, an interruption or a client wake detection into an open conversation: one Open started, one a Duplex stream runs, or voice mode here, which takes controls but no audio. |
| `/icebath.speech.v1.VoiceService/Conversations` | `ConversationsRequest` | `ConversationsReply` | `NO_SIDE_EFFECTS` | prompt | no | Lists the open conversations of the profiles the caller reaches. |
| `/icebath.speech.v1.VoiceService/Watch` | `WatchRequest` | stream `DuplexEvent` | `NO_SIDE_EFFECTS` | stream | no | Streams the events of an open conversation to a client that watches it, such as a window that shows voice mode here: its ready event first, then its current stage, then each event as the conversation's own stream receives it. |
| `/icebath.speech.v1.VoiceService/StopPhrase` | `StopPhraseRequest` | `StopPhraseReply` | `IDEMPOTENT` | prompt | no | Tells whether text the user typed is one of the profile's stop phrases. |
| `/icebath.speech.v1.VoiceService/StartHere` | `HereStartRequest` | `HereState` | `IDEMPOTENT` | long | no | Starts voice mode on the microphone and speakers of the server's computer: the always-listening assistant. |
| `/icebath.speech.v1.VoiceService/StopHere` | `HereStopRequest` | `HereState` | `IDEMPOTENT` | long | no | Stops voice mode on the server's computer. |
| `/icebath.speech.v1.VoiceService/HereStatus` | `HereStatusRequest` | `HereState` | `NO_SIDE_EFFECTS` | prompt | no | Reports voice mode on the server's computer: whether it runs, its stage, devices and wake phrase, and what keeps it from running. |

### `icebath.status.v1.StatusClientService`

`proto/icebath/status/v1/status.proto`

Report sections a server asks the calling client program to build in its own process, for facts only that program knows: its version, its permissions, its rendering and its connection. A client that declared the status request kind keeps Asks open. Every Report and Dump call that the server serves for that client's window, /system included, then asks it for its sections and merges them into the report. A section named like a standard section is refused and counted broken, a client error counts as one broken section, and a client that does not answer in time counts as one late section.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.status.v1.StatusClientService/Asks` | `AsksRequest` | stream `Ask` | `IDEMPOTENT` | stream | no | Streams the asks the server sends the calling client for as long as the client keeps the stream open. |
| `/icebath.status.v1.StatusClientService/Answer` | `AnswerRequest` | `AnswerResponse` | `IDEMPOTENT` | prompt | no | Returns the sections an Ask asked the calling client to build. |

### `icebath.status.v1.StatusService`

`proto/icebath/status/v1/status.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.status.v1.StatusService/Report` | `ReportRequest` | `ReportResponse` | `IDEMPOTENT` | long | no | Builds a structured installation status report at the requested detail level, with secrets masked or truncated. |
| `/icebath.status.v1.StatusService/Dump` | `DumpRequest` | `DumpResponse` | `IDEMPOTENT` | long | no | Builds a plain-text diagnostic summary for support requests, with secrets masked unless keys are requested. |
| `/icebath.status.v1.StatusService/Health` | `HealthRequest` | `HealthResponse` | `NO_SIDE_EFFECTS` | prompt | no | Reads this process's live health: lifecycle state, chat app connections, memory and disk pressure, and status report delivery. |

### `icebath.terminal.v1.BackendService`

`proto/icebath/terminal/v1/terminal.proto`

Inspects, prepares, and selects the backends the agent's commands run on.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.terminal.v1.BackendService/Backends` | `BackendsRequest` | `BackendsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the command backends of a profile with the checks that say whether each one can run commands. |
| `/icebath.terminal.v1.BackendService/Prepare` | `PrepareRequest` | stream `PrepareResponse` | `IDEMPOTENT` | stream | no | Prepares a backend before first use (e.g., building an image), streaming output lines. |
| `/icebath.terminal.v1.BackendService/Use` | `UseRequest` | `UseResponse` | `IDEMPOTENT` | long | no | Switches the profile's active backend for subsequent commands and reports any overriding environment variable. |

### `icebath.terminal.v1.ProcessService`

`proto/icebath/terminal/v1/terminal.proto`

Background processes the agent's commands started, scoped to a single profile so sessions cannot inspect or stop processes of other profiles.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.terminal.v1.ProcessService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists the background processes of a profile, of a session, or the one process an ID names. |
| `/icebath.terminal.v1.ProcessService/Kill` | `KillRequest` | `KillResponse` | `IDEMPOTENT` | long | no | Kills one background process. |
| `/icebath.terminal.v1.ProcessService/Stop` | `StopRequest` | `StopResponse` | `IDEMPOTENT` | long | no | Kills every running background process of a session, with those of the sessions it continues and of its subagents. |
| `/icebath.terminal.v1.ProcessService/Follow` | `FollowRequest` | stream `FollowResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the output a background process writes from an offset on, ending when the process ends or when the agent asks clients to stop showing it. |
| `/icebath.terminal.v1.ProcessService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the changes of the background process list of a profile or a session: every process the list holds when the stream begins as a started event, then listed, then each start, end, move, closed live view and removal as it happens, until the client disconnects. |

### `icebath.terminal.v1.SudoService`

`proto/icebath/terminal/v1/terminal.proto`

Delivers profile-scoped sudo password prompts to connected clients and accepts the first answer.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.terminal.v1.SudoService/Asks` | `SudoAsksRequest` | stream `SudoAsksResponse` | `IDEMPOTENCY_UNKNOWN` | stream | no | Streams the pending sudo password prompts of a profile and each one that is issued or settled. |
| `/icebath.terminal.v1.SudoService/Answer` | `AnswerSudoRequest` | `AnswerSudoResponse` | `IDEMPOTENT` | prompt | no | Submits a sudo password for a pending prompt, or declines if empty. |

### `icebath.tools.v1.ToolService`

`proto/icebath/tools/v1/tools.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.tools.v1.ToolService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists all tools, tool groups, toolsets, and tool placement assignments for a profile. |
| `/icebath.tools.v1.ToolService/Turn` | `TurnRequest` | `TurnResponse` | `IDEMPOTENT` | long | no | Enables or disables tools matching the specified tool names, tool titles, group titles, or toolset names. |
| `/icebath.tools.v1.ToolService/Search` | `SearchRequest` | `SearchResponse` | `NO_SIDE_EFFECTS` | prompt | no | Runs tool_search queries against a profile's searchable tools and returns ranked matches. |
| `/icebath.tools.v1.ToolService/Arrange` | `ArrangeRequest` | `ArrangeResponse` | `IDEMPOTENT` | long | no | Configures toolset base, additions, exclusions, or defaults for a surface placement. |
| `/icebath.tools.v1.ToolService/Saved` | `SavedRequest` | stream `SavedResponse` | `IDEMPOTENT` | stream | no | Streams a file a stored tool result names: the whole output of a result too large to keep inline, or a file the tool saved, such as a stored page or a generated image. |
| `/icebath.tools.v1.ToolService/ClientEnvRules` | `ClientEnvRulesRequest` | `ClientEnvRulesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Tells a client which variables of its own environment to send as client_env (SendRequest, CreateRequest) and which ones mean icebath started the client's process (SendRequest.launched). |

### `icebath.trajectories.v1.TrajectoriesService`

`proto/icebath/trajectories/v1/trajectories.proto`

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.trajectories.v1.TrajectoriesService/Files` | `FilesRequest` | `FilesResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists profile trajectory files (session, batch, and compressed) and reports whether session trajectory saving is enabled. |
| `/icebath.trajectories.v1.TrajectoriesService/Save` | `SaveRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Enables or disables automatic session trajectory saving for the profile. |
| `/icebath.trajectories.v1.TrajectoriesService/Upload` | `UploadRequest` | `UploadResponse` | `IDEMPOTENT` | long | no | Uploads a trajectory file to the user's Hugging Face dataset with sensitive data redacted. |
| `/icebath.trajectories.v1.TrajectoriesService/Compress` | `CompressRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Starts an asynchronous job to compress a trajectory file or directory to a target token budget. |
| `/icebath.trajectories.v1.TrajectoriesService/Jobs` | `JobsRequest` | `JobsResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists trajectory compression jobs for the profile, newest first. |
| `/icebath.trajectories.v1.TrajectoriesService/Watch` | `JobsRequest` | stream `WatchJobsResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams the compression jobs of the profile: every job when the stream begins, newest first, then listed, then each job that starts, makes progress, ends or no longer runs in this process, and the ID of each job that is removed, as it happens, until the client disconnects. |
| `/icebath.trajectories.v1.TrajectoriesService/Job` | `JobRequest` | `JobResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns status and metrics for a single compression job. |
| `/icebath.trajectories.v1.TrajectoriesService/Stop` | `StopRequest` | `ChangeResponse` | `IDEMPOTENT` | long | no | Stops an active compression job while keeping completed trajectories. |
| `/icebath.trajectories.v1.TrajectoriesService/Continue` | `ContinueRequest` | `JobResponse` | `IDEMPOTENT` | prompt | no | Resumes a stopped, failed or interrupted compression job, skipping already compressed trajectories. |
| `/icebath.trajectories.v1.TrajectoriesService/Remove` | `RemoveRequest` | `ChangeResponse` | `IDEMPOTENT` | prompt | no | Removes a finished compression job record while preserving its output files. |

### `icebath.uninstall.v1.UninstallService`

`proto/icebath/uninstall/v1/uninstall.proto`

Plans and runs the removal of icebath from the server's computer: its program, and the data of some or every profile. Run needs the confirmation string the plan names, so nothing is removed without a plan the caller read.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.uninstall.v1.UninstallService/Plan` | `PlanRequest` | `PlanResponse` | `IDEMPOTENT` | long | no | Reports, without changing anything, what an uninstall of the scope stops, removes and keeps, and remembers the plan for the calling window's Run. |
| `/icebath.uninstall.v1.UninstallService/Run` | `RunRequest` | stream `Event` | `IDEMPOTENT` | stream | no | Stops running processes and removes the items in scope, streaming a step or an outcome per item and then a final summary. |

### `icebath.update.v1.UpdateService`

`proto/icebath/update/v1/update.proto`

Checks for, plans, applies and records updates of the icebath installation on the server's computer, and restarts the servers that run an older build than the one installed.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.update.v1.UpdateService/Status` | `StatusRequest` | `StatusResponse` | `NO_SIDE_EFFECTS` | long | no | Returns current build, installation method, update channel, latest check, active update, and pending follow-ups. |
| `/icebath.update.v1.UpdateService/Check` | `CheckRequest` | `CheckResponse` | `IDEMPOTENT` | long | no | Checks for a newer version on the current channel and records the check. |
| `/icebath.update.v1.UpdateService/Plan` | `PlanRequest` | `PlanResponse` | `NO_SIDE_EFFECTS` | long | no | Previews the actions an update would take without making changes. |
| `/icebath.update.v1.UpdateService/Apply` | `ApplyRequest` | stream `ApplyResponse` | `IDEMPOTENT` | stream | no | Applies an update, streaming progress lines, confirmation prompts, and the final receipt. |
| `/icebath.update.v1.UpdateService/Channel` | `ChannelRequest` | `ChannelResponse` | `IDEMPOTENT` | long | no | Updates the configured release channel. |
| `/icebath.update.v1.UpdateService/Channels` | `ChannelsRequest` | `ChannelsResponse` | `NO_SIDE_EFFECTS` | long | no | Lists available update channels (stable, main, and channels from the archive). |
| `/icebath.update.v1.UpdateService/History` | `HistoryRequest` | `HistoryResponse` | `NO_SIDE_EFFECTS` | prompt | no | Lists past update receipts, newest first. |
| `/icebath.update.v1.UpdateService/Receipt` | `ReceiptRequest` | `ReceiptResponse` | `NO_SIDE_EFFECTS` | prompt | no | Returns a single update receipt by full ID or ID prefix. |
| `/icebath.update.v1.UpdateService/Watch` | `WatchRequest` | stream `WatchResponse` | `NO_SIDE_EFFECTS` | stream | no | Streams update events as they happen. |
| `/icebath.update.v1.UpdateService/Settle` | `SettleRequest` | `SettleResponse` | `IDEMPOTENT` | long | no | Executes pending post-update or interrupted follow-up steps. |
| `/icebath.update.v1.UpdateService/Command` | `CommandRequest` | `CommandResponse` | `IDEMPOTENT` | long | no | Executes a /update slash command and returns its output. |
| `/icebath.update.v1.UpdateService/Fleet` | `FleetRequest` | `FleetResponse` | `NO_SIDE_EFFECTS` | long | no | Lists every live icebath process and whether it runs the build installed on disk. |
| `/icebath.update.v1.UpdateService/Restart` | `RestartRequest` | `RestartResponse` | `IDEMPOTENT` | long | no | Restarts service-managed servers that still run an older build than the one installed on disk, and names the servers to restart by hand. |
| `/icebath.update.v1.UpdateService/RestartServer` | `RestartServerRequest` | `RestartServerResponse` | `IDEMPOTENT` | long | no | Restarts this server through the service manager that runs it once the work in progress finishes, restarts it now and stops that work, or cancels a restart that is still waiting. |

### `icebath.vault.v1.VaultService`

`proto/icebath/vault/v1/vault.proto`

Manages the autofill vault: accounts, cards and addresses the agent fills into web pages without seeing a password or a card number. Items live encrypted in the profile's own vault, or in a password manager the vault reads.

| Route | Request | Response | Repeat | Wait | Restart | Comment |
| --- | --- | --- | --- | --- | --- | --- |
| `/icebath.vault.v1.VaultService/List` | `ListRequest` | `ListResponse` | `NO_SIDE_EFFECTS` | long | no | Lists the items of the profile's own vault and of every unlocked password manager, the password managers, where the vault key is, and the kinds of item with their fields and the steps a client asks them in. |
| `/icebath.vault.v1.VaultService/Add` | `AddRequest` | `AddResponse` | `IDEMPOTENT` | long | no | Saves a new item in the profile's own vault. |
| `/icebath.vault.v1.VaultService/Item` | `ItemRequest` | `ItemResponse` | `NO_SIDE_EFFECTS` | long | no | Returns an item and, for an item of the profile's own vault, each of its fields: the value of a field that is not secret, and whether a secret field is set. |
| `/icebath.vault.v1.VaultService/Change` | `ChangeRequest` | `AddResponse` | `IDEMPOTENT` | long | no | Changes one field of an item in the profile's own vault. |
| `/icebath.vault.v1.VaultService/Remove` | `RemoveRequest` | `RemoveResponse` | `IDEMPOTENT` | long | no | Removes an item from the profile's own vault. |
| `/icebath.vault.v1.VaultService/SetSource` | `SetSourceRequest` | `SetSourceResponse` | `IDEMPOTENT` | long | no | Turns a password manager on or off as a source of website accounts. |
| `/icebath.vault.v1.VaultService/MoveKey` | `MoveKeyRequest` | `MoveKeyResponse` | `IDEMPOTENT` | long | no | Moves the vault key between the system keychain and a file beside the vault, deleting the old copy only once the new one opens the vault. |
| `/icebath.vault.v1.VaultService/Unlock` | `UnlockRequest` | `UnlockResponse` | `IDEMPOTENT` | long | no | Unlocks a password manager with its master password until icebath stops or the unlock times out. |
| `/icebath.vault.v1.VaultService/Lock` | `LockRequest` | `LockResponse` | `IDEMPOTENT` | prompt | no | Locks one password manager, or every password manager when name is empty. |

<!-- catalog:end -->
