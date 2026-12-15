# TODOS

| ID | Severity | Area | Title | Source | Status |
|---|---|---|---|---|---|
| [T122](#t122) | Medium | Term package and tools core | The Office decompression cap fails the whole document and calls a valid file invalid | E2-10 | open |
| [T123](#t123) | Medium | Term package and tools core | Tool results from MCP servers keep bidi and TAG characters in JSON object keys | E2-11 | open |
| [T124](#t124) | Medium | Term package and tools core | Local OCR runs tesseract on every page with no page budget | E2-12 | open |
| [T125](#t125) | Medium | File tools | A V4A patch is applied partially when a write-time guard refuses a later operation | E3-04 | open |
| [T126](#t126) | Medium | File tools | Auto-run files are refused for plugins but written by the model without the always-ask approval, and the new pattern copies a regex from approvals that has already drifted | E3-05 | open |
| [T127](#t127) | Medium | File tools | Remote code kernels are killed twice on every discard, and session release races with a running cell | E3-06 | open |
| [T128](#t128) | Medium | File tools | Workspace rename refuses any folder that contains a symlink pointing outside the workspace, though a rename never touches link targets | E3-07 | open |
| [T129](#t129) | Medium | File tools | The host link resolver joins a relative dangling link target lexically, so a write through it lands in a different file than the link names | E3-08 | open |
| [T130](#t130) | Medium | File tools | Read-only worktree RPCs and the LSP server's mutating RPCs still serve remote and hosted callers on the server computer, and the locality check is copied three times | E3-09 | open |
| [T131](#t131) | Medium | File tools | A recovered panic in a project tree build is returned to the leader as success with an empty tree | E3-10 | open |
| [T132](#t132) | Medium | Browser and MCP | `http_get` on a local browser dials with a plain transport, so DNS rebinding reaches the cloud metadata floor, and the shielded branch judges private addresses by the web tool's setting | E4-02 | open |
| [T133](#t133) | Medium | Browser and MCP | Browser and Camofox navigations check only the requested URL; redirects, script navigations and click-throughs are never re-checked | E4-03 | open |
| [T134](#t134) | Medium | Browser and MCP | The URL policy is three diverging implementations: browser, Camofox, and the `browser_exec` raw-CDP helper versus `browser_cdp` | E4-04 | open |
| [T135](#t135) | Medium | Browser and MCP | The Inkscape SVG fallback can draw local image files into the PNG sent to the model, and the local rasterizer has no output bound | E4-05 | open |
| [T136](#t136) | Medium | Agent server | The hello replay does not follow a compaction that happened while the client was away | D1-03 | open |
| [T137](#t137) | Medium | Agent server | A retried Renew reopens the session it already ended, makes a second successor, and runs the finalize hooks again | D1-04 | open |
| [T138](#t138) | Medium | Agent app and worktrees | `RepoEnv` on an `Env`-built base drops the user's `safe.directory` entries, so the three new hardened fetches fail on repositories that need them | D2-04 | open |
| [T139](#t139) | Medium | Agent app and worktrees | Worktree retention treats a profile whose session store cannot be opened as having no sessions, so a tree in use there can be swept | D2-05 | open |
| [T140](#t140) | Medium | Agent app and worktrees | The rooms runtime clears every room's retry backoff whenever `Runner.Shifted` closes, and that happens on every bot-mail and Kanban database write | D2-06 | open |
| [T141](#t141) | Medium | Agent app and worktrees | Rooms `next()` skips a blocked head task and picks a later one that `Store.Start` always refuses, so the skip never runs anything and costs a refused write each round | D2-07 | open |
| [T142](#t142) | Medium | Memory and skills | The curator stops on pause even when "Stop active work" is off, and records the pause as "Failed to read skills" | D3-04 | open |
| [T143](#t143) | Medium | Memory and skills | The scheduled archive purge permanently deletes locked and pinned skills | D3-05 | open |
| [T144](#t144) | Medium | Memory and skills | `review.Session` is written under the lock and read without it, and `Continued` drops a running review from tracking | D3-06 | open |
| [T145](#t145) | Medium | Memory and skills | GGUF metadata parsing has no total budget and boxes every numeric element, so a crafted header exhausts memory | D3-07 | open |
| [T146](#t146) | Medium | Memory and skills | The RetainDB client reads every response body whole, with no size limit | D3-08 | open |
| [T147](#t147) | Medium | Memory and skills | Memory patches skip the prompt-injection scan that adds go through | D3-09 | open |
| [T148](#t148) | Medium | Memory and skills | A single-word added token that is not a whole word now gives way to a shorter token at the same offset, which Hugging Face tokenizers never does | D3-10 | open |
| [T149](#t149) | Medium | Gateway | Teams jobs created by a process that does not own the profile are never run | F1-02 | open |
| [T150](#t150) | Medium | Gateway | WeChat, WeCom and Yuanbao drop buffered message fragments on every reconnect, restart and settings change | F1-03 | open |
| [T151](#t151) | Medium | Gateway | The coalescer's in-flight WaitGroup can panic, and stopping one profile waits for every profile | F1-04 | open |
| [T152](#t152) | Medium | Gateway | A2A refuses a working shared-token setup, hides every security refusal, and keeps unreachable warning code | F1-05 | open |
| [T153](#t153) | Medium | Gateway | WhatsApp pairing is still reported Connected before the phone links, which the `Pending` fix was added to stop | F1-06 | open |
| [T155](#t155) | Medium | Automation and hooks | Shell hooks Stop throws away in-memory consent and the registered guard set, which a cancelled or peer profile operation then never restores | F2-02 | open |
| [T156](#t156) | Medium | Automation and hooks | Shell hooks Move keeps nothing; hook folder approvals are keyed by absolute folder path and digest, so every profile hook folder silently stops running after a rename | F2-03 | open |
| [T157](#t157) | Medium | Automation and hooks | Disk cleanup Move migrates no tracked entries; everything tracked inside the old profile folder is dropped on the next sweep and never cleaned | F2-04 | open |
| [T158](#t158) | Medium | Automation and hooks | Loops treat a profile-move halt as a user stop: the loop is paused for good and a heartbeat counts the halted wakeup | F2-05 | open |
| [T159](#t159) | Medium | Automation and hooks | Batches that another process halted for automatic resume or left cut are not picked up by the owning process until an unrelated wake (F1-02 pattern) | F2-06 | open |
| [T160](#t160) | Medium | Automation and hooks | Disk cleanup ignores the pause contract: the turn-end sweep runs while paused on an unscoped goroutine, and an active sweep is not halted when "Stop active work" is on (A2-01 pattern) | F2-07 | open |
| [T161](#t161) | Medium | Automation and hooks | The cron tick loop sleeps on one uncapped monotonic timer, so a suspend or a forward clock step fires jobs late by the time lost | F2-08 | open |
| [T162](#t162) | Medium | Automation and hooks | Langfuse traces hold per-profile queued spans with no profile facet; spans queued before a rename are discarded, and a deleted profile's entries linger | F2-09 | open |
| [T163](#t163) | Medium | Automation and hooks | Shell hook stdout and stderr are buffered without a bound | F2-10 | open |
| [T164](#t164) | Medium | Speech core | Command runner buffers output without bound and any output resets the timeout, so a chatty hung command never ends | C1-04 | open |
| [T165](#t165) | Medium | Speech core | Resident cache keeps a model loaded across an unload, hands one caller's cancellation to all waiters, and cannot be cancelled | C1-05 | open |
| [T168](#t168) | Medium | Speech core | Live STT session loop busy-polls every 20 ms | C1-08 | open |
| [T169](#t169) | Medium | Speech core | Voice-mode wake re-arm after a settings change does not wait for its own lock release and reports another terminal as the owner | C1-09 | open |
| [T171](#t171) | Medium | Speech core | Resident Python worker requests cannot be cancelled, and Close deadlocks behind a hung request | C1-11 | open |
| [T173](#t173) | Medium | Speech plugins and web | `safety.go` has no caller-policy API: four bool predicates and a client hard-wired to the web setting, so callers that need another policy fall back to string checks or plain transports | C2-02 | open |
| [T174](#t174) | Medium | Speech plugins and web | The private-address guard lets site-local IPv6 (`fec0::/10`) through, and the metadata floor does not unwrap IPv4-compatible or local-use NAT64 IPv6 | C2-03 | open |
| [T175](#t175) | Medium | Speech plugins and web | With the key proxy on, a Docker sandbox still has direct network access, so anything that ignores the proxy variables bypasses the allowlist and the blocked networks | C2-04 | open |
| [T176](#t176) | Medium | Speech plugins and web | Generation responses, base64 images, video content and local image inputs are read into memory without a size cap | C2-05 | open |
| [T177](#t177) | Medium | Speech plugins and web | FAL: a job that hits the 30-minute wait keeps running and billing, permanent errors such as the size limit are retried ten times, and the key check queries a hardcoded `fal-ai/ping` endpoint | C2-06 | open |
| [T178](#t178) | Medium | Speech plugins and web | `image_generate` silently honors an undeclared `model` argument that overrides the configured model, while the same call reports `model` as not a parameter; video, the RPC and the schema never offer it | C2-07 | open |
| [T179](#t179) | Medium | Speech plugins and web | whisper.cpp runs its templates through a private formatter and `strs.Shell`, diverging from the core command templates: Windows paths in a custom template are mangled, `${VAR}` aborts the run, and bundled paths containing braces break | C2-08 | open |
| [T180](#t180) | Medium | Speech plugins and web | `DefaultDeny` blocks the whole NAT64 prefix, which on DNS64 networks blocks every IPv4-only destination, and it is a second, diverging copy of the address classes `internal/web` refuses | C2-09 | open |
| [T181](#t181) | Medium | Transports and providers | A bare `data:` SSE frame now fails chat-completions streams | C3-04 | open |
| [T182](#t182) | Medium | Transports and providers | Rotated refresh tokens whose save failed are kept only in one process, in only two providers, one of them through a package global | C3-05 | open |
| [T183](#t183) | Medium | Transports and providers | Gemini progressive function-call arguments are detected but never assembled | C3-06 | open |
| [T184](#t184) | Medium | Transports and providers | Provider streams and replies are read without any size bound | C3-07 | open |
| [T185](#t185) | Medium | Transports and providers | After a credential recovery, the next client is built without its `prepared` wrapper | C3-08 | open |
| [T186](#t186) | Medium | Transports and providers | An unconfigured Copilot reports a usable credential that always fails | C3-09 | open |
| [T187](#t187) | Medium | Transports and providers | `Cooldown.Resets` is persisted and never read | C3-10 | open |
| [T188](#t188) | Medium | Transports and providers | ACP agents' permission requests are cancelled outright, and terminal requests are unsupported | C3-11 | open |
| [T189](#t189) | Medium | Transports and providers | One vendor registers several provider types (RULES.md §3.3) | C3-12 | open |
| [T190](#t190) | Medium | Transports and providers | The chat-completions tool-call accumulator can merge two calls, can split one call, and has no tests | C3-13 | open |
| [T191](#t191) | Medium | Transports and providers | Transports disagree on whether a truncated or unfinished tool call runs | C3-14 | open |
| [T192](#t192) | Medium | UI kit | Resuming after an external SIGSTOP/SIGCONT no longer restores alt screen, mouse, paste and keyboard modes, and the new `suspended` branch can never run | Z1-05 | open |
| [T193](#t193) | Medium | UI kit | Searching a terminal pane's text copies the whole scrollback on the UI loop at every keystroke | Z1-06 | open |
| [T194](#t194) | Medium | UI kit | Joining a tab group into a neighbour nests one `*Tabs` inside another; the inner windows are lost on restore and their sheets are never shown | Z1-07 | open |
| [T195](#t195) | Medium | UI kit | Refused default shortcuts and saved shortcuts that fail to apply are only written to the log; `Map.Refused` has no production caller | Z1-08 | open |
| [T196](#t196) | Medium | UI kit | Path completion renders raw file names, so control characters and string escape sequences in a name reach the terminal | Z1-09 | open |
| [T197](#t197) | Medium | UI kit | Attachment reads check the size with `Stat` and then read the whole path, so a special file means an unbounded read or a blocked worker | Z1-10 | open |
| [T198](#t198) | Medium | UI kit | OSC 52 inside tmux is always wrapped for passthrough, even when tmux drops passthrough, and GNU screen wrapping is never split into chunks | Z1-11 | open |
| [T199](#t199) | Medium | App shell and shared packages | `pasted.Unfolded` backtracks without memoization, so a crafted message takes exponential time in the window and in server title generation | Z2-04 | open |
| [T200](#t200) | Medium | App shell and shared packages | `pasted.Sanitize` lets TAG characters, bidi controls and escape sequences reach the model while every screen strips them | Z2-05 | open |
| [T201](#t201) | Medium | App shell and shared packages | `clock.ISO` now refuses offsets that Python's `fromisoformat` reads, and the test was moved to match | Z2-06 | open |
| [T204](#t204) | Medium | App shell and shared packages | TIFF strips and tiles are decoded at their own declared size, so one small file decodes thousands of full-size pieces | Z2-09 | open |
| [T205](#t205) | Medium | App shell and shared packages | A sign-in proxy bound to a network address gives the operator's provider sign-in to anyone who can reach it | Z2-10 | open |
| [T206](#t206) | Low | Storage | `swapTarget` ignores rollback failures, and `.replacing-` files are never cleaned up | A1-09 | open |
| [T209](#t209) | Low | Storage | `OpenRegular` lists every process descriptor up to three times per open | A1-12 | open |
| [T210](#t210) | Low | Storage | `State.Connected` takes a variadic bool, and the Server screen copy mixes terms | A1-13 | open |
| [T211](#t211) | Low | Storage | `checkFile` rejects legitimate file names that start with `-` or `:` | A1-14 | open |
| [T214](#t214) | Low | Sessions | Low-disk advice prints the cleanup interval setting's title instead of its value (sibling of the `/autoprune` fix) | A2-11 | open |
| [T215](#t215) | Low | Sessions | Prune and Archive dry runs preview sessions that the guarded run will refuse | A2-12 | open |
| [T216](#t216) | Low | Sessions | `localHostClient` duplicates `install/server.Here`; Restore errors name internal RPCs and misdescribe login tickets | A2-13 | open |
| [T218](#t218) | Low | Sessions | `awaitUp` busy-polls `t.up` every 100 ms | A2-15 | open |
| [T219](#t219) | Low | Approvals and secrets | The rewritten security audit scheduler misses a profile that another process creates after the server starts | B1-09 | open |
| [T220](#t220) | Low | Approvals and secrets | Reusing a prepared smart verdict checks the child's session mode, not the session whose mode governs the gate | B1-10 | open |
| [T221](#t221) | Low | Approvals and secrets | The secrets Order page keeps an optimistic swap the server refused | B1-11 | open |
| [T225](#t225) | Low | Approvals and secrets | The new security-relevant behavior has no tests | B1-15 | open |
| [T226](#t226) | Low | Profiles and config | YAML merge keys hide declared-Secret status from the export strip and the rekey merge | B2-06 | open |
| [T227](#t227) | Low | Profiles and config | Record matching in `putBackSeq` uses a credential-valued `key` field as identity, so such records never get their credentials back | B2-07 | open |
| [T229](#t229) | Low | Profiles and config | `followAlias` can leave a launcher opening the old profile name, and `SetAlias` silently takes another profile's command | B2-09 | open |
| [T230](#t230) | Low | Profiles and config | A wasm extension that calls the host during `_initialize` crashes on a nil pipe instead of getting a clear refusal | B2-10 | open |
| [T232](#t232) | Low | Profiles and config | The rewritten credential walks and the `required` parsing have no tests | B2-12 | open |
| [T233](#t233) | Low | Profiles and config | `TestListingOfEvictsOnEnvContextCancel` depends on scheduler timing | B2-13 | open |
| [T234](#t234) | Low | Profiles and config | Comment, prose and error-text rule violations in the new hunks | B2-14 | open |
| [T235](#t235) | Low | Unstaged: sessions and permissions | User approval answers still resolve against the caller's session ID instead of the run's current session | U1-04 | open |
| [T237](#t237) | Low | Unstaged: sessions and permissions | A guarded replay target in a receipted archive is dropped silently without counting as owned | U1-06 | open |
| [T238](#t238) | Low | Unstaged: sessions and permissions | Claim 2's service path and claim 20's `writable` change have no regression tests | U1-08 | open |
| [T239](#t239) | Low | Unstaged: sessions and permissions | Comment and error-text rule violations in the new hunks | U1-10 | open |
| [T240](#t240) | Low | Harness and kernel | CLI commands of the standard binary declare themselves as a "tui" client, and frontends without an identity default to "tui" | H1-07 | open |
| [T242](#t242) | Low | Harness and kernel | A publish refused for a server switch or shutdown is told to the user as a sharing failure with "context canceled" | H1-10 | open |
| [T243](#t243) | Low | Harness and kernel | New tests leave the adapter's conversions untested and assert little in places | H1-11 | open |
| [T244](#t244) | Low | Harness and kernel | Comment, hand-over-comment and line-length rule violations in the new code | H1-12 | open |
| [T245](#t245) | Low | Harness and kernel | `e2e/controller.go` shadows the imported `emu` package with local variables | H1-13 | open |
| [T246](#t246) | Low | Unstaged: hosts and clients | The redemption HEAD is capped at two seconds, including the dial, for every first connection and every streaming call | U2-08 | open |
| [T248](#t248) | Low | Unstaged: hosts and clients | Yield parameters are decoded leniently and a decoding failure reaches the server as a raw Go error, and `localSchedules` carries a dead term | U2-10, H2-07 | open |
| [T249](#t249) | Low | Server and API | `Own` gained an unreachable fallback that duplicates `windowed`'s rule | H2-05 | open |
| [T250](#t250) | Low | Server and API | Stale contracts and comments after `Tickets.Outstanding` started counting recent redemptions | H2-06 | open |
| [T251](#t251) | Low | Server and API | Watch streams register their view twice, through the presence interceptor and through `server.Viewing`, and `server.MoveViews(ctx)` is a second entry point for the same move | H2-08 | open |
| [T252](#t252) | Low | Server and API | HTTP API idle accounting and refusal comments drifted | H2-09 | open |
| [T253](#t253) | Low | Unstaged: supervision | Accepted coalesced events are dropped for good on a transient route-load or hold failure | U3-09 | open |
| [T254](#t254) | Low | Unstaged: supervision | Held-event replay runs on the webhooks maintenance goroutine and stalls inbox and listener upkeep | U3-10 | open |
| [T255](#t255) | Low | Unstaged: supervision | `connect` abandons a dial that is still running when the attempt fails, and a parked link keeps it running indefinitely | U3-11 | open |
| [T256](#t256) | Low | Unstaged: supervision | `connect` raises a chat app list change for a Pending connection that is already ready | U3-12 | open |
| [T257](#t257) | Low | Unstaged: supervision | The update restart mark is set before the service manager's answer, and it is missing on the fallback stop path | U3-13, G2-09 | open |
| [T258](#t258) | Low | Unstaged: supervision | The unit environment model still departs from systemd.exec for environment files and the system manager | U3-14 | open |
| [T259](#t259) | Low | Unstaged: supervision | Weak spots in the new tests | U3-16 | open |
| [T260](#t260) | Low | Unstaged: supervision | Comment hygiene in the unstaged hunks | U3-17 | open |
| [T262](#t262) | Low | Runtime operations | `drive` calls the pause callback, which can read the disk, while holding the runner's main lock | G2-05 | open |
| [T263](#t263) | Low | Runtime operations | `Runner.Holds` consults registrants through an anonymous interface, top-level only, so each holder runs twice | G2-06 | open |
| [T264](#t264) | Low | Runtime operations | `Dedicated` leaves the schedule handoff machinery effectively unreachable, with comments that contradict it | G2-07 | open |
| [T265](#t265) | Low | Runtime operations | `Asked.WaitNoticed` busy-polls every 50 ms, with the 3-second bound duplicated at both callers | G2-08 | open |
| [T266](#t266) | Low | Runtime operations | `Daemon.Install` decides whether to warn by matching a sentence written in another file | G2-10 | open |
| [T267](#t267) | Low | Runtime operations | The update-restart acknowledgment test runs only on Linux | G2-12 | open |
| [T268](#t268) | Low | Runtime operations | `run.close` goroutines sleep 5 s with no cancellation, delaying `Updater.Close` | G2-13 | open |
| [T270](#t270) | Low | Runtime operations | The share notice's wording fits only the terminal app but is also posted into chats | G2-15 | open |
| [T271](#t271) | Low | Runtime operations | A full status report can make network calls to delete pastes | G2-16 | open |
| [T272](#t272) | Low | Runtime operations | The Windows uninstall finisher treats a dangling link as already removed | G2-17 | open |
| [T273](#t273) | Low | Runtime operations | `launch.Registry.Take` hardcodes the sessions facet's `-r/--resume/-c/--continue` flags | G2-18 | open |
| [T274](#t274) | Low | Backup and primitives | Backup's nil ProfileStore and nil config branches exist only for tests, and the profile hold is skipped there | G1-16 | open |
| [T275](#t275) | Low | Backup and primitives | `TightenFile` differs between platforms and checks one file but tightens another | G1-17 | open |
| [T276](#t276) | Low | Backup and primitives | Windows `Writers` asks for the owner but ignores it, while Unix reports a foreign owner | G1-18 | open |
| [T277](#t277) | Low | Backup and primitives | Windows `discard` leaves `*.broken` lock files behind for good when the delete fails | G1-19 | open |
| [T278](#t278) | Low | Backup and primitives | `Adopt` leaves the child subreaper on when `Main` is already ending | G1-20 | open |
| [T279](#t279) | Low | Backup and primitives | Process start times on macOS and BSD come from `ps` with one-second resolution, and the new `psWait` cannot stop a stuck `ps` | G1-21 | open |
| [T280](#t280) | Low | Backup and primitives | Copies saved from damaged databases pile up and are archived, and `MendPath` reports an unknown path as intact | G1-22 | open |
| [T281](#t281) | Low | Backup and primitives | The package history detail view collapses multi-line step details into one line | G1-23 | open |
| [T282](#t282) | Low | Backup and primitives | OSV pagination has no limit, and the cache writers write without the file lock after a timeout | G1-24 | open |
| [T283](#t283) | Low | Backup and primitives | The startup watchdog exits without flushing queued log records, because `proc.Exit` flushes nothing | G1-25 | open |
| [T284](#t284) | Low | Terminal | New behaviour in this partition has no tests | E1-13 | open |
| [T285](#t285) | Low | Terminal | The bridge's `Moved` overwrites an existing continuation route without withdrawing it, and moves views that `MoveViews` already moved | E1-14 | open |
| [T288](#t288) | Low | Terminal | Singularity tracks its remote kills but never waits for them at teardown | E1-17 | open |
| [T291](#t291) | Low | Term package and tools core | `term.CleanText` is added with no callers while eighteen sites spell out the same composition | E2-14 | open |
| [T293](#t293) | Low | Term package and tools core | `term.Environ` case-folds variable names on Unix | E2-16 | open |
| [T295](#t295) | Low | Term package and tools core | Reflow keeps a wide glyph in a one-column cell while printing replaces it with a space | E2-18 | open |
| [T296](#t296) | Low | Term package and tools core | The SQLite reader re-implements `strs.Thousands` and leaves other object names unescaped | E2-19 | open |
| [T297](#t297) | Low | Term package and tools core | `appleUndo` exists only to undo a marker that no current code writes | E2-20 | open |
| [T298](#t298) | Low | Term package and tools core | A failed plist edit leaves the temporary copy behind, now possibly in `~/Library/Preferences` | E2-21 | open |
| [T299](#t299) | Low | File tools | The native V4A move can overwrite or truncate a destination and leaves partial copies | E3-11 | open |
| [T300](#t300) | Low | File tools | The checkpoints app's restore page has its own unconditional safety-snapshot claim and no place for removed files | E3-12 | open |
| [T301](#t301) | Low | File tools | A managed linter whose descendant keeps the output pipe open blocks the write call with no timeout | E3-13 | open |
| [T302](#t302) | Low | File tools | Verify's output tail counts dropped bytes but reports them as characters | E3-14 | open |
| [T303](#t303) | Low | File tools | The code-execution RPC reader now processes truncated lines, and its UTF-8 check can never fire | E3-15 | open |
| [T304](#t304) | Low | File tools | Small staged defects in the file tools | E3-16 | open |
| [T306](#t306) | Low | File tools | The todo tool reads session history with a background context | E3-18 | open |
| [T307](#t307) | Low | Browser and MCP | Probes no longer retry transient initial failures, and the sign-in probe ignores a configured connect timeout above 30 s | E4-06 | open |
| [T308](#t308) | Low | Browser and MCP | Progress callbacks run after the tool call has returned | E4-07 | open |
| [T309](#t309) | Low | Browser and MCP | The `browser_exec` approval gate is skipped for isolated terminals, which is dead code and wrong in principle | E4-08 | open |
| [T310](#t310) | Low | Browser and MCP | The sign-in link wait is duplicated in the RPC and the slash command | E4-09 | open |
| [T311](#t311) | Low | Browser and MCP | `releaseSession` duplicates `ownerCfg` and does config I/O under `sessions.mu` | E4-10 | open |
| [T312](#t312) | Low | Browser and MCP | `http_get` lost the Browser Use fetch path | E4-11 | open |
| [T313](#t313) | Low | Browser and MCP | Dead and duplicated helpers | E4-12 | open |
| [T314](#t314) | Low | Browser and MCP | The firecrawl browser plugin imports the firecrawl web-backend plugin | E4-13 | open |
| [T315](#t315) | Low | Browser and MCP | The first bridge for a profile reads every waiting approval session from the store while holding the service mutex | E4-14 | open |
| [T316](#t316) | Low | Agent server | Stop, Steer, Interrupt and Redirect look the run up three times, so a compaction or take in between drops a stop or skips the write check | D1-05 | open |
| [T317](#t317) | Low | Agent server | Nil guards and lazy initializers added to production code only to tolerate partial `&Agent{}` test fixtures | D1-06 | open |
| [T318](#t318) | Low | Agent server | `moveViews` asserts an anonymous interface and keeps a fallback that can never act | D1-07 | open |
| [T319](#t319) | Low | Agent server | `carryWaits` drops a running wait when the file update fails or the wait lives in another profile's file | D1-08 | open |
| [T320](#t320) | Low | Agent server | `carryCloses` leaves the earlier session's stored close behind when the continuation already has one | D1-09 | open |
| [T322](#t322) | Low | Agent server | The new carry, end and exhaustion paths have no tests | D1-11 | open |
| [T323](#t323) | Low | Agent app and worktrees | Pauses are reported with the wrong reasons: the bots relay uses the folder-move text and branches on it, and rooms report a pause as a busy database | D2-08 | open |
| [T324](#t324) | Low | Agent app and worktrees | The bots and rooms profile registrants re-expose `Holds` methods the runner already reports, behind nil guards that cannot fire | D2-09 | open |
| [T325](#t325) | Low | Agent app and worktrees | ACP keeps a request ID in flight until after its reply and `After` step have run, so a client that reuses the ID at once is refused as a duplicate, and nothing tests the new keying | D2-10 | open |
| [T326](#t326) | Low | Agent app and worktrees | `pkg/calls.opens` hand-types the procedure names that this diff had to correct, and nothing tests `Restartable` or the restart replay it enables | D2-11 | open |
| [T327](#t327) | Low | Agent app and worktrees | The Windows tree kill is written twice, and the Windows copy fallback for `.worktreeinclude` fails on the first symlink | D2-12 | open |
| [T328](#t328) | Low | Agent app and worktrees | Agent chat screen: the WaitAccount result lands on a window that moved on, nil checks come after the dereference, and owner text is matched by substring | D2-13 | open |
| [T329](#t329) | Low | Agent app and worktrees | The `/subgoal` usage text was not updated for the new verbs | D2-14 | open |
| [T330](#t330) | Low | Agent app and worktrees | Nil guards and fallbacks that cannot fire in production were added to serve partial values | D2-15 | open |
| [T331](#t331) | Low | Agent app and worktrees | The new failure, worktree, reference and git behavior has no tests | D2-16 | open |
| [T332](#t332) | Low | Agent app and worktrees | Archive restore errors reach the user as lowercase fragments | D2-17 | open |
| [T333](#t333) | Low | Agent app and worktrees | References `Complete` treats every remote window as a chat-app user and ignores the folder the window sends | D2-18 | open |
| [T334](#t334) | Low | Memory and skills | The usage-carrying logic is copied into two plugins beside the core original, and the curator imports speech config for one constant | D3-11 | open |
| [T335](#t335) | Low | Memory and skills | A failed hub refresh leaves a mixed-commit tokenizer in the live folder and still serves it | D3-12 | open |
| [T336](#t336) | Low | Memory and skills | Model family names appear as GGUF tokenizer kinds and in comments, and a model-keyed pre-tokenizer table is reached from `gguf.go` | D3-13 | open |
| [T337](#t337) | Low | Memory and skills | `ended` has a branch that does nothing, and the theme variable is named `now` | D3-14 | open |
| [T338](#t338) | Low | Memory and skills | None of the new behaviour in this partition has a test | D3-15 | open |
| [T339](#t339) | Low | Gateway | Graph `Stop` does not wait for in-flight notification requests, and lifecycle work can start again after it returns | F1-08 | open |
| [T340](#t340) | Low | Gateway | A Teams job interrupted by a pause repeats transcript download and summarization on resume | F1-09 | open |
| [T341](#t341) | Low | Gateway | The Teams pipeline is registered twice for profile stop and hold | F1-10 | open |
| [T342](#t342) | Low | Gateway | The enable refusal always says "credentials", and nothing tests it | F1-11 | open |
| [T343](#t343) | Low | Gateway | The half-entered credential errors name internal keys instead of the setting titles | F1-12 | open |
| [T344](#t344) | Low | Gateway | The held webhook queue has no size bound | F1-13 | open |
| [T345](#t345) | Low | Gateway | The listener status records the configured address, not the bound socket, so other processes judge loopback from a string | F1-14 | open |
| [T346](#t346) | Low | Gateway | Outgoing file copies strip everything before a backslash on Unix, re-implementing part of `Clean` | F1-15 | open |
| [T347](#t347) | Low | Gateway | The idle-exit look computes the busy reason twice | F1-16 | open |
| [T349](#t349) | Low | Gateway | Stale and missing comments and non-standard names in the changed code | F1-18 | open |
| [T350](#t350) | Low | Automation and hooks | Batch `StopProfile` waits for batches with no bound, so a stuck row blocks the profile operation for good | F2-11 | open |
| [T351](#t351) | Low | Automation and hooks | Stop and Holds are registered twice for NeMo Relay, batches, cron and kanban (F1-10 and D2-09 pattern) | F2-12 | open |
| [T352](#t352) | Low | Automation and hooks | The TUI re-sorts blueprints with a category table that differs from the server `Catalog`, and the new test pins categories no built-in blueprint uses | F2-13 | open |
| [T353](#t353) | Low | Automation and hooks | A due job held by a run or claim is now polled every scheduler Tick, a setting documented for external schedulers only | F2-14 | open |
| [T354](#t354) | Low | Automation and hooks | Delivery to the run's own session now reads ownership first, turning a no-op into a permanent failure when that session was deleted; tip errors are swallowed | F2-15 | open |
| [T356](#t356) | Low | Automation and hooks | The hookroutes duration cap lets the exact boundary overflow and ignores the int32 narrowing downstream; the new checks are untested | F2-17 | open |
| [T357](#t357) | Low | Automation and hooks | Kanban rename and link changes leave stale comments and miss comment authors; the crontab OR fix has no test | F2-19 | open |
| [T358](#t358) | Low | Automation and hooks | Shell hooks webhook eviction is undone by queued deliveries, and the delivery worker outlives `Close` | F2-20 | open |
| [T359](#t359) | Low | Automation and hooks | NeMo Relay delete and rename leave the per-profile filtered plugins copy next to an external plugins file | F2-21 | open |
| [T362](#t362) | Low | Speech core | `wakeSpec` misses the access key, the `listener` doc comment was displaced, and `detector.close` is used only by tests | C1-15 | open |
| [T363](#t363) | Low | Speech core | Path editor for listener model files, now reachable, gives a POSIX-only absolute-path hint on Windows | C1-16 | open |
| [T364](#t364) | Low | Speech core | Credential nil guard is partial; sibling accessors still dereference a missing host | C1-17 | open |
| [T365](#t365) | Low | Speech plugins and web | `directTarget` adds a blocking DNS lookup to every non-proxied request made through `web.Client`, and the new proxy-socket code has no test | C2-10 | open |
| [T366](#t366) | Low | Speech plugins and web | `Registry.Active` gained an unreachable image branch, and the doctor's and tools' `Set` checks are now dead | C2-11 | open |
| [T367](#t367) | Low | Speech plugins and web | Generators keep helpers only tests still call, and three copies of the same job-ID validation | C2-12 | open |
| [T369](#t369) | Low | Speech plugins and web | Sherpa wake phrases that clean to the same spelling collide, and the last profile silently wins | C2-14 | open |
| [T370](#t370) | Low | Speech plugins and web | faster-whisper waits for another caller's model load without the request context, and spawns `sysctl` on every transcription on Intel Macs | C2-15 | open |
| [T371](#t371) | Low | Speech plugins and web | Porcupine's `Supported` re-probes the processor on every engine listing and repeats the armv7 warning each time | C2-16 | open |
| [T372](#t372) | Low | Speech plugins and web | Speech plugin leftovers: real ElevenLabs voice IDs in a test, size-cap errors that are not sentences, and two hand-rolled copies of `speech.Body` | C2-17 | open |
| [T373](#t373) | Low | Speech plugins and web | Key proxy leftovers: the doctor repair skips the start checks, `BearerNames` is dead, the port help is stale, and a theme variable is named `now` | C2-18 | open |
| [T374](#t374) | Low | Speech plugins and web | The fallback in `monitoring.Shown` can still show part of a credential, and none of the monitoring changes has a test | C2-19 | open |
| [T375](#t375) | Low | Speech plugins and web | `DialTunnel` reports a canceled CONNECT as an I/O timeout, and none of the changed `httpx` behaviors is tested | C2-20 | open |
| [T376](#t376) | Low | Speech plugins and web | Web backends: DDGS truncates oversize bodies silently, two size-cap errors are not sentences, and Firecrawl repeats the web tool's pre-checks with the local-resolver policy | C2-21 | open |
| [T378](#t378) | Low | Transports and providers | The relay passes any client-supplied effort through, and streams forward no rate-limit headers | C3-16 | open |
| [T379](#t379) | Low | Transports and providers | `hasRemaining` duplicates `provider.positiveRemaining` | C3-17 | open |
| [T380](#t380) | Low | Transports and providers | "Stream read timeout" Help does not say that 0 disables it | C3-18 | open |
| [T381](#t381) | Low | Transports and providers | `provider.RetryWait` is exported and used only by its test | C3-19 | open |
| [T382](#t382) | Low | Transports and providers | Real model-family names in tests, prose and comments (RULES.md §3.1) | C3-20 | open |
| [T383](#t383) | Low | Transports and providers | `gemininative` imports the `chatcompletions` plugin (RULES.md §4.3) | C3-21 | open |
| [T384](#t384) | Low | Transports and providers | The doc comment names the wrong function | C3-22 | open |
| [T385](#t385) | Low | Transports and providers | Nothing enforces RULES.md §3, and `guards.go` is not a §3 guard | C3-23 | open |
| [T386](#t386) | Low | UI kit | `Refuse` hooks run under the map's write lock, and the voice hook goes through `lang.Keys` back into `Map.Display` | Z1-12 | open |
| [T387](#t387) | Low | UI kit | The leader refusals show raw action ids to the person | Z1-13 | open |
| [T388](#t388) | Low | UI kit | `keepLayout` walks every workspace, card and tab on every message | Z1-14 | open |
| [T389](#t389) | Low | UI kit | Startup applies the saved window preferences twice | Z1-15 | open |
| [T391](#t391) | Low | UI kit | Duplicate helpers: three `sameColor` copies, and `render.Clean` rebuilds `term.CleanText` | Z1-17 | open |
| [T392](#t392) | Low | UI kit | The color-reply tap treats UTF-8 continuation bytes `0x9d`/`0x9c` as C1 controls | Z1-18 | open |
| [T393](#t393) | Low | UI kit | `Kit.Move` resolves a relative folder against the process cwd and passes raw `os.Stat` errors to the person | Z1-19 | open |
| [T394](#t394) | Low | App shell and shared packages | Self-deadlock detection covers `Lock` but not `RW`, contradicts the cross-goroutine unlock contract silently, and has no test | Z2-11 | open |
| [T397](#t397) | Low | App shell and shared packages | Without a seated host, every file the app persists is written relative to the working directory | Z2-14 | open |
| [T398](#t398) | Low | App shell and shared packages | The two new app tests skip the paths they are named for | Z2-15 | open |
| [T399](#t399) | Low | App shell and shared packages | Prose and naming in the new code | Z2-16 | open |

## Medium

<a id="t122"></a>
### T122 · Medium · The Office decompression cap fails the whole document and calls a valid file invalid

- **Status:** open
- **Source:** E2-10 (Term package and tools core)
- **Files:** `internal/tools/document/office.go:235-310`, `internal/tools/document/office.go:313-333`, `internal/tools/document/office.go:101-111`
- **Origin:** staged
- **Change:** A 64 MiB cumulative cap on decompressed XML per archive was added through `entryReader`.
- **Defect:** Bounding decompression is right (there was no bound before), but when the cap is reached `decode` returns `fail("Not a valid %s: Decompressed XML exceeds %d MiB limit")`, a `*Error` that `part` and `xlsx` pass straight up, so a large but valid DOCX or XLSX produces no text at all and a message that says the file is not valid. The text already decoded up to the cap is thrown away.
- **Trace:** document read → `docx` (`office.go:29`) → `part("word/document.xml")` → `decode` (`:271`) → `entryReader.Read` hits the cap (`:302-305`) → `fail` (`:284`) → `Extract` returns the error.
- **Fix:** Make `entryReader.Read` return a sentinel `errCapped` when the cap is reached and set `pkg.capped = true`. In `decode`, treat `errors.Is(err, errCapped)` as success for whatever the callback built. Make `parseXML` return the tree built so far when the token error is `errCapped`, and `sheetRows` return its rows. After extraction, `docx` and `xlsx` append the line "(Text truncated: this document's XML expands past 64 MiB, so the rest was not read.)" when `pkg.capped` is set. Add a test that zips a `word/document.xml` just over the cap and asserts the first paragraph and the truncation line are returned.
- **Confidence:** Confirmed

<a id="t123"></a>
### T123 · Medium · Tool results from MCP servers keep bidi and TAG characters in JSON object keys

- **Status:** open
- **Source:** E2-11 (Term package and tools core)
- **Files:** `internal/tools/app/outline.go:254-255`, `internal/tools/app/content.go:146-160`, `internal/tools/app/results_test.go:40-66`
- **Origin:** pre-existing, reached by the change (the staged change sanitizes link, media and diff metadata from the same untrusted results and adds a test for it)
- **Change:** `content.go` and `diff.go` now pass names, URIs, MIME formats, file headers, notes and hunk heads through `render.Clean`/`render.CleanLine`.
- **Defect:** A structured text block is rendered through `Outline`, and object keys become labels through `label`, which only calls `ansi.Strip`. That removes escape sequences but keeps U+202A-U+202E, U+2066-U+2069 and U+E0000-U+E007F, so an MCP server returning `{"\u202eevil": 1}` draws a right-to-left override in the tool result. Values are safe (they go through `Text`), keys are not.
- **Trace:** tool result → `Content` → `contents.text` (`content.go:146`) → `structured` → `Outline` → `outliner.object` → `label(key)` (`outline.go:254-255`) → `render.Fact` label.
- **Fix:** In `label`, replace `ansi.Strip(key)` with `render.CleanLine(key)` (drop the `ansi` import if unused). Extend `TestContentAndDiffSanitizeUntrustedMetadata` with a text block `{"` + hostile + `": "v"}` and assert no unsafe rune in the rows.
- **Confidence:** Confirmed

<a id="t124"></a>
### T124 · Medium · Local OCR runs tesseract on every page with no page budget

- **Status:** open
- **Source:** E2-12 (Term package and tools core)
- **Files:** `internal/tools/document/pdf.go:137-186`, `internal/tools/document/pdf.go:75-90`, `internal/tools/document/pages.go:14-55`
- **Origin:** pre-existing, reached by the change (the staged change reworked `Using.command`, which runs each OCR subprocess)
- **Change:** `command` now starts helpers in their own session and kills the whole group on cancellation.
- **Defect:** When no page has a text layer, `scanned` calls `ocr` with no page list, and `ocr` renders and recognizes every page up to `len(texts)` (`:164-181`), each allowed 60 s to render and 120 s to read. A 50 MB scanned PDF with a thousand pages commits the tool call to hours of CPU, bounded only by whatever context the caller passes. `Reader.Pages` already lets a caller ask for a range.
- **Trace:** document read → `Extract` → `convert` (`document.go:108`) → `scanned` (`pdf.go:93`) → `ocr` (`:137`) → `tesseractPage` per page (`:177`).
- **Fix:** Add `ocrMostPages = 50`. In `ocr`, recognize at most that many pages (the first ones that need OCR) and, when pages remain, add to the lead note "Pages N-M also need OCR and were not read; read them with a page range." while still emitting the pdftotext text for unscanned pages. `Reader.Pages` keeps working page by page because each split page passes through `ocr` alone.
- **Confidence:** Confirmed

<a id="t125"></a>
### T125 · Medium · A V4A patch is applied partially when a write-time guard refuses a later operation

- **Status:** open
- **Source:** E3-04 (File tools)
- **Files:** `internal/plugins/defaults/tools/files/tools/v4a.go:274-454`, `internal/plugins/defaults/tools/files/tools/v4a.go:478-537`, `internal/plugins/defaults/tools/files/tools/opswrite.go:297-316`, `internal/plugins/defaults/tools/files/tools/opswrite.go:455-459`, `internal/plugins/defaults/tools/files/tools/opswrite.go:571-577`, `internal/plugins/defaults/tools/files/tools/patch.go:153-170`
- **Origin:** pre-existing, reached by the change (the change rewrote `validateV4A` and the apply functions)
- **Change:** `validateV4A` now simulates deletes and moves with `entryExists` and tracks non-text entries in `present`. The apply functions use `entryExists` too.
- **Defect:** Validation checks only that hunks match and that paths exist or are free. The write guards run only during the apply loop, inside `writeFile` (`unwritable`, `refuseUnparsed`, `approvals.ActsLater`, `refuseConstant`), `remove` (`unwritable` "Delete") and `move` (`unwritable` "Move"). `patchV4A` keeps going after a failed operation (`v4a.go:504-506`) and reports "Apply phase failed (state may be inconsistent…)". Example: a patch updates `a.go` and then `config.json`, and the new `config.json` is not valid JSON. `a.go` is written and `config.json` is refused. A patch that edits `src/x.go` and then moves a file outside the Writable folders behaves the same way. The dry-run trial (`patch.go:155`) runs only when approvals are on, and its errors are discarded.
- **Trace:** `patch` tool (mode `patch`) → `ops.patch` `patch.go:23` → `patchLocked` `patch.go:170` → `patchV4A` `v4a.go:483` (validation passes) → `applyUpdate` (first file written) → `applyUpdate` → `writeFile` `opswrite.go:304` refusal → `v4a.go:505` continues → partial result.
- **Fix:** Make validation run the same guards on the simulated end state, and make the apply phase transactional. (1) Factor `func (o *ops) writeChecks(path, content string, before *string) string` out of `writeFile` (lines 300-316: `unwritable`, `refuseUnparsed`, `ActsLater`, `refuseConstant`) and call it from `writeFile`. (2) After the existing simulation loop in `validateV4A`, call `writeChecks(path, pending[path], &original)` for every path in `pending`, `o.unwritable(p, "Delete", true)` for every path in `removed` that existed before, and `o.unwritable(p, "Move", true)` for both ends of every move. Collect each refusal as a validation error. (3) In `patchV4A`, before the apply loop, snapshot every touched host path: bytes and mode, or absent, plus a symlink target for links, on host via `os.Lstat`/`nativeRead` and remotely via `exactBytes`. If any operation fails, restore the snapshots in reverse order, using `nativeWrite` or `atomicWrite` for files, `os.Remove` for created paths and `os.Symlink` for links. Then report "Patch failed and every file was restored: …". (4) Tests in `files/tools/tools_test.go`: a two-file patch whose second file becomes invalid JSON leaves the first unchanged and reports the JSON error from validation; a patch whose second operation is a delete refused as a credential path leaves the first file unchanged.
- **Confidence:** Confirmed

<a id="t126"></a>
### T126 · Medium · Auto-run files are refused for plugins but written by the model without the always-ask approval, and the new pattern copies a regex from approvals that has already drifted

- **Status:** open
- **Source:** E3-05 (File tools)
- **Files:** `internal/plugins/defaults/tools/files/tools/guard.go:12-15`, `internal/plugins/defaults/tools/files/tools/guard.go:42-89`, `internal/plugins/defaults/tools/files/tools/guards.go:619-641`, `internal/plugins/defaults/tools/files/tools/guards.go:643-678`, `internal/plugins/defaults/tools/files/tools/approve.go:183-193`, `internal/plugins/defaults/tools/files/tools/write.go:152-154`, `internal/plugins/defaults/tools/files/tools/patch.go:64-66`, `internal/approvals/runtime.go:946-948`
- **Origin:** staged
- **Change:** `actsLaterPath` refuses writes to icebath hooks folders, user systemd units, launch agents and daemons, `BASH_ENV`/`ENV` targets and every name matched by `autoRunPath`, but only for external writers (`Unwritable`). `askedWrites`, the categories the model is always asked about whatever the approval setting, gained only `.zshenv`, `.zlogin` and `.bash_login`.
- **Defect:** The model's own `write_file` and `patch` reach `approveAsked` (`write.go:153`, `patch.go:64`), which covers 10 names. Writes to `~/.config/fish/config.fish`, `conf.d/*.fish`, `.envrc`, `.kshrc`, `.cshrc`, `.tcshrc`, `.bash_logout`, `.zlogout`, `.login`, PowerShell profiles, `~/.config/systemd/user/*.service`, `~/Library/LaunchAgents/*.plist`, cron folders, icebath's own `hooks/` folder and the `BASH_ENV` target are not always asked. Under the default `workspace_session` mode, an in-workspace `.envrc` goes through with no prompt at all (`approve.go:189`, `guarded` only knows `.git` and `.ssh`). Under `session` or `off`, so do all the others. So the user gets less protection from the model than from a TTS plugin. `autoRunPath` is also a hand copy of `approvals.runsLater` that has already diverged: it adds `.git/config`. Neither list covers `~/.gitconfig` or `~/.config/git/config`, whose `core.fsmonitor`, `core.hooksPath` and aliases run programs the same way `.git/config` does. Neither covers `~/.config/autostart/*.desktop`, the Windows Startup folder (`AppData/Roaming/Microsoft/Windows/Start Menu/Programs/Startup/`), `~/.ssh/rc`, `.bash_aliases`, `.xprofile`, `.xsessionrc` or `.xinitrc`.
- **Trace:** model `write_file ~/.config/systemd/user/x.service` → `ops.write` `write.go:143` → `approveAsked` `guards.go:644` → `asked` `guards.go:629` returns -1 → with `EditsSession` `asks` is false → `writeFile` writes the unit.
- **Fix:** Make one detector for both paths. Move the pattern into `internal/approvals` as the exported `approvals.RunsLater *regexp.Regexp`, the single source for `runsLater` and the files guard. Extend it with `\.gitconfig`, `\.config/git/config`, `\.config/autostart/[^/]+`, `Start Menu/Programs/Startup/[^/]+`, `\.ssh/rc`, `\.bash_aliases`, `\.xprofile`, `\.xsessionrc` and `\.xinitrc`, keeping `.git/config`. Add `func ActsLaterPath(cfg *config.Config, homes, icebathDirs []string, raw, resolved string) string` in `internal/approvals` with the logic now in `actsLaterPath`, including the service and launch folders and the `BASH_ENV`/`ENV` targets, and delete `autoRunPath` from `guard.go`. In the files guard, add a third `askedWrites` category, `{"automatically executed file", autoRunRisk, nil}`, matched through `ActsLaterPath` in `asked` (category index 2 whenever it returns non-empty). `approveAsked` then prompts for it on every model write, and `Unprompted` (E3-02) keeps refusing it for writers that cannot ask. Add `autoRunRisk` to the `Risks` lists of the `WriteFile` and `Patch` definitions (`files/tools/tools.go:150`, `:156`), next to `sshConfigRisk` and `shellStartupRisk`. Tests in `files/tools/tools_test.go`: with `EditApproval=session`, writes to a fish config, a user systemd unit and `~/.gitconfig` each invoke `Env.Approve` with `autoRunRisk`; `approvals` tests assert `RunsLater` matches every listed path.
- **Confidence:** Confirmed

<a id="t127"></a>
### T127 · Medium · Remote code kernels are killed twice on every discard, and session release races with a running cell

- **Status:** open
- **Source:** E3-06 (File tools)
- **Files:** `internal/plugins/defaults/tools/codeexec/tools/remote.go:91-113`, `internal/plugins/defaults/tools/codeexec/tools/remote.go:179-182`, `internal/plugins/defaults/tools/codeexec/tools/remote.go:250-260`, `internal/plugins/defaults/tools/codeexec/tools/remote.go:314-335`, `internal/plugins/defaults/tools/codeexec/tools/remote.go:355-388`, `internal/plugins/defaults/tools/codeexec/tools/tools.go:114-123`
- **Origin:** staged
- **Change:** `acquireRemote` inserts a placeholder kernel and `remoteCell` fills its `env`, `dir`, `pid` and `token` under the new `kernel.run` mutex. `detachRemote` kills a kernel that has reached zero attachments after it left `held`.
- **Defect:** (1) Every `remotes.discard(kernel)` in `remoteCell` (cell error `:356`, timeout, interrupt or protocol failure `:371`, exit `:387`) deletes the kernel from `held` and kills it. The deferred `detachRemote` then sees `attached == 0 && held[key] != kernel` and calls `kill()` again with the same pid and dir. The second `pkill -TERM -P <pid>; kill <pid>` can hit an unrelated process that has reused the pid in the sandbox. On a dead transport it adds two more 15-second sandbox calls, so a timed-out cell returns 30 s later than before. (2) `remotes.shutdown`, run from `release` when a session ends, kills every matching kernel even when it is attached. `kill()` reads `k.env`, `k.pid` and `k.dir` without `k.run`, while `remoteCell` writes those fields (`:181`, `:322`). That is a data race. If release lands while `spawnRemote` is running, `kill()` sees an empty pid and does nothing. The spawn then completes on a kernel outside `held`, and the cell runs for a session that has been released. If release lands during a cell, the kernel is killed and its directory removed, and `cell` keeps polling for a result file that can never appear until `c.timeout` (5 min by default) expires.
- **Trace:** `execute_code` on a remote backend → `remoteCell` `remote.go:314` → `kernel.cell` timeout → `discard` `remote.go:371` → `kill` → deferred `detachRemote` `remote.go:257-258` → `kill` again. Session end → `stores.OnRelease` `tools.go:50` → `release` → `remotes.shutdown` `remote.go:91` → `kill()` concurrent with `remoteCell`.
- **Fix:** Make the kill single-owner. `discard` keeps removing the kernel from `held` but stops calling `kill()`. Its callers in `remoteCell` hold `k.run`, so after `discard` they call a new `k.terminate()`, which runs the kill steps and clears `env`, `dir`, `pid` and `token`. The `lost` path (`:320-323`) uses `terminate()` too. `detachRemote` takes `k.run` before reading fields, then calls `terminate()` only when orphaned, so an already-cleared kernel is a no-op. `shutdown` removes matching kernels from `held`. It calls `terminate()` (taking `k.run`) only for kernels with `attached == 0`. For attached kernels it sets a new `released atomic.Bool` and leaves the kill to the orphan path in `detachRemote`. `remoteCell` checks `released` after `spawnRemote` and before `cell` and returns a "session ended" result. `cell`'s poll loop also selects on a per-kernel `stopped chan struct{}` that `shutdown` closes, so a released cell ends at once. Tests in `codeexec/tools/tools_test.go` with a fake `terminal.Environment` that records commands: a timed-out cell issues exactly one kill; `release` during a running cell makes `cell` return within one poll interval and issues one kill after detach; run under `-race`.
- **Confidence:** Confirmed

<a id="t128"></a>
### T128 · Medium · Workspace rename refuses any folder that contains a symlink pointing outside the workspace, though a rename never touches link targets

- **Status:** open
- **Source:** E3-07 (File tools)
- **Files:** `internal/plugins/defaults/tools/workspace/server/server.go:550-552`, `internal/plugins/defaults/tools/workspace/server/server.go:561-580`, `internal/plugins/defaults/tools/workspace/server/server.go:274-322`, `internal/plugins/defaults/tools/workspace/server/host.go:186-212`
- **Origin:** staged
- **Change:** `Rename` now also calls `reach(entry, "", true)` and `reach(mapped, "", true)` for the source and for every entry in the footprint. An empty `resolved` makes `reach` resolve the whole path, including a final symlink.
- **Defect:** `footprint` walks with `filepath.WalkDir`, which lists symlinks without following them, and `rename` moves the link entries themselves. Resolving each link's target judges files the rename never touches. Take a project folder holding a Python virtualenv: `venv/bin/python -> /usr/bin/python3.12`. A confined (remote) caller gets "That path is outside the session's workspace folder" (`server.go:293-295`) because the resolved target is outside `o.real`. A trusted caller with Writable folders configured is refused by `Unwritable` on `/usr/bin/python3.12`. A link to `~/.bashrc` inside a dotfiles repo blocks renaming the repo's folder. Before the change only the lexical-under-resolved-parent path was judged, which is where the moved entry really lives.
- **Trace:** `WorkspaceService.Rename` `server.go:514` → `footprint` `host.go:186` lists `venv/bin/python` → `reach(entry, "")` `server.go:567` → `files.resolve` follows the link → `inside(resolved, o.real)` false → `codeDenied`.
- **Fix:** Judge each moved entry where it lives, not where its links point. In the footprint loop, drop the `reach(entry, "", true)` and `reach(mapped, "", true)` calls, and keep the `join(real, entry[len(parent):])` checks, which already resolve every folder above the entry. For the source itself keep `reach(source, "", true)` only when the source is not a symlink: add `isLink(ctx, path) bool` to the `place` interface, using `os.Lstat` on the host and `[ -L ]` in `shellPlace`. That keeps the case the change wanted, a linked folder above the source, which the parent resolution already covers. Tests in `workspace/server`: renaming a folder holding `bin/python -> /usr/bin/python3` succeeds for a confined caller; renaming a folder whose parent is a link to outside the workspace is still refused.
- **Confidence:** Confirmed

<a id="t129"></a>
### T129 · Medium · The host link resolver joins a relative dangling link target lexically, so a write through it lands in a different file than the link names

- **Status:** open
- **Source:** E3-08 (File tools)
- **Files:** `internal/plugins/defaults/tools/workspace/server/host.go:241-291`, `internal/plugins/defaults/tools/workspace/server/shell.go:204-235`, `internal/plugins/defaults/tools/workspace/server/server.go:487-509`
- **Origin:** staged
- **Change:** `hostPlace.resolve` follows dangling links itself. It walks up to the deepest existing component, and when that component is a link it sets `cur = filepath.Join(filepath.Dir(probe), link)` plus the missing suffix. `Write` now writes to the resolved path.
- **Defect:** `filepath.Dir(probe)` is the unresolved parent and `filepath.Join` cleans `..` lexically. Take `/ws/dir -> /ws/real/sub` with `sub/new -> ../target` dangling. The kernel resolves `/ws/dir/new` to `/ws/real/target`, but `resolve` returns `/ws/target`, and `Write` creates `/ws/target`, a file the user never named. The shell sibling gets this right because it resolves folders with `cd -P` (`shell.go:221`). So the host and shell places of the same RPC disagree.
- **Trace:** `WorkspaceService.Write` `server.go:487` → `hostPlace.resolve` `host.go:268` → `reach(file, resolved)` passes → `hostPlace.write(resolved)` creates the wrong file.
- **Fix:** In `hostPlace.resolve`, resolve the link's directory before joining a relative target: `base, err := filepath.EvalSymlinks(filepath.Dir(probe))` (the parent exists, since `os.Lstat(probe)` succeeded), return `""` on error, then `link = filepath.Join(base, link)`. Leave `filepath.Clean(cur)` at the top of the loop, because raw paths are already cleaned lexically by `normalize`. Add host tests in `workspace/server` mirroring the shell behavior: a dangling relative link under a symlinked parent resolves to the physical target; a loop of two dangling links returns `""`.
- **Confidence:** Confirmed

<a id="t130"></a>
### T130 · Medium · Read-only worktree RPCs and the LSP server's mutating RPCs still serve remote and hosted callers on the server computer, and the locality check is copied three times

- **Status:** open
- **Source:** E3-09 (File tools)
- **Files:** `internal/plugins/defaults/tools/worktrees/server/server.go:101-119`, `internal/plugins/defaults/tools/worktrees/server/server.go:134-178`, `internal/plugins/defaults/tools/worktrees/server/server.go:468-472`, `internal/plugins/defaults/tools/lsp/server/server.go:68-170`, `internal/plugins/defaults/tools/verify/server/server.go:46-52`, `internal/plugins/defaults/tools/generate/server/generate.go:32-38`, `internal/server/window.go:63-71`
- **Origin:** staged (the guards were added to some RPCs only); LSP RPCs pre-existing, reached by the change
- **Change:** `guardLocal` refuses non-local callers and hosted profiles for worktree `Prune`, `Restore`, `Create`, `Enter`, `Settle` and `Recreate`. Verify `Run` got the same rules. A `here` helper was added to verify, worktrees and generate.
- **Defect:** (1) Worktree `Status`, `List`, `Audit` and `State` still accept any `directory` or tree path from a remote or hosted caller. They run git there and return branch names, worktree paths, archive refs, sizes, untracked counts and process liveness for any repository on the server computer. The workspace service, by contrast, confines such callers to a session's folder. (2) `LspService.Install` runs package managers on the server computer, `Add` registers an arbitrary startup command that the host later spawns, and `Turn`, `Remove`, `Trust` and `Stop` change host state. None of them checks locality or a hosted profile. (3) The three `here` copies are identical, and their last branch (`PeerAddr == ""`) repeats `server.Own`, which already returns that when no window marked the call.
- **Trace:** remote client → `WorktreesService.Audit` `server.go:178` → `s.repository(dir)` → `worktrees.Audit` reads the repository. Remote client → `LspService.Add` `lsp/server/server.go:129` → `Manager.Add` stores the command → a later host-backed write → `checkers.Check` → LSP `spawn` runs it.
- **Fix:** Add `func Local(ctx context.Context) bool { _, granted := Granted(ctx); return granted || Own(ctx) }` to `internal/server/grants.go` and delete the three `here` copies, so verify, worktrees and generate call `server.Local`. In worktrees, apply `guardLocal` (built on `server.Local` plus `tools.HostedProfile`) to `Status`, `List`, `Audit` and `State` too. A remote client's folder is on its own computer, so these RPCs have no meaning for it. In `lsp/server/server.go`, add the same guard (message: "Language servers on the server computer can only be managed from a local client.") to `Install`, `Add`, `Turn`, `Remove`, `Trust` and `Stop`. Tests in each server package: a context with a non-empty peer address and no grant gets `PermissionDenied` from every guarded RPC.
- **Confidence:** Confirmed

<a id="t131"></a>
### T131 · Medium · A recovered panic in a project tree build is returned to the leader as success with an empty tree

- **Status:** open
- **Source:** E3-10 (File tools)
- **Files:** `internal/plugins/defaults/tools/projects/tree/trees.go:94-141`
- **Origin:** staged
- **Change:** `Build` moved the slot cleanup into a deferred function that also recovers a panic and stores it in `c.err`.
- **Defect:** `Build`'s results are unnamed. After `recover()` the function returns its zero values, `(Built{}, nil)`. The leader caller sees an empty tree and no error. Only followers waiting on `c.done` see the stored error. The leader also ignores its context while waiting for `ahead.done` and a slot (`:116-119`).
- **Trace:** `Trees.Build` → `build(...)` panics → deferred `recover` sets `c.err` → leader returns `Built{}, nil` → the projects RPC renders an empty project list.
- **Fix:** Name the results, `(built Built, err error)`, and in the deferred function set `built, err = c.built, c.err` after recovery. Make the waits cancellable: `select { case <-ahead.done: case <-ctx.Done(): return Built{}, ctx.Err() }` and the same around `t.slots <- struct{}{}`. On those early returns, clear `s.queued` if it is still `c`, close `c.done` and set `c.err = ctx.Err()`, so followers are released. Test in `projects/tree`: call `Build` with a `Source` whose `Projects` is nil (`build` dereferences it at `trees.go:212` once `listed` returns) and whose `Store` returns an empty listing, and assert that both the leader and a concurrent follower get the panic error.
- **Confidence:** Confirmed

<a id="t132"></a>
### T132 · Medium · `http_get` on a local browser dials with a plain transport, so DNS rebinding reaches the cloud metadata floor, and the shielded branch judges private addresses by the web tool's setting

- **Status:** open
- **Source:** E4-02 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/steps.go:1258-1337`, `internal/plugins/defaults/tools/browser/tools/steps.go:209-222`, `internal/web/safety.go:487-520`, `internal/web/safety.go:581-670`, `internal/web/floor.go:19-60`
- **Origin:** staged
- **Change:** The Python `http_get` helper (formerly `urllib` in the preamble) became a Go helper. It is checked with `checkURL` and uses `web.Client` for cloud or remote browsers and a bare `httpx.Transport` client otherwise.
- **Defect:** (1) When the route is a local browser (`r.local`, meaning `rt.engine != ""`, exec.go:601) or `localBackend`, the client is `&http.Client{Transport: httpx.Transport(env)}` (steps.go:1284-1294). The always-blocked metadata check runs only in `checkURL`. `web.AlwaysBlocked` resolves the name at check time (floor.go:48-60), and the transport resolves it again at dial time. A name that answers a public address first and `169.254.169.254` second reaches the metadata endpoint. Redirect hops go through the same two-resolution gap. (2) The shielded branch is chosen when the browser setting `browserconfig.PrivateURLs` is off. `web.Client` decides private addresses at connect time from `webconfig.PrivateURLs` (`vetted`, safety.go:495). With the web tool's setting on and the browser's off, private targets pass the dial check, and only the DNS-time `checkURL` stands between them and a rebinding name.
- **Trace:** `browser_exec` → `runCode` (exec.go:601) → Python `http_get` → helper IPC `helper("http_get")` (steps.go:1252) → `httpGet` → `checkURL` (DNS lookup #1) → `client.Do` → `httpx.Transport` dial (DNS lookup #2) → connect to the rebinding answer.
- **Fix:** In `internal/web/safety.go`, add `func Guarded(cfg *config.Config, timeout time.Duration, follow, private bool) *http.Client`. It builds `shielded` with an explicit `private` flag that `vetted` uses instead of `cfg.GetBool(webconfig.PrivateURLs)` (thread it through `connectIPs`, `directTarget`, `proxiedTarget` and the `proxyOnlyConn` decision at safety.go:622). The redirect check calls `permitted(cfg, target, private, …)` instead of `SafeURL`. Keep `Client`/`Direct` as wrappers that pass `cfg.GetBool(webconfig.PrivateURLs)`. In `httpGet`, delete the `httpx.Transport` branch. Always use `web.Guarded(r.cfg, timeout, true, r.local || r.reg.localBackend(r.cfg) || privateURLs(r.cfg))`, and keep the existing `CheckRedirect` wrapper that also calls `r.checkURL`. Drop the `r.reg == nil || r.cfg == nil` early return in `checkURL`, since `runCode` always sets both, and update any test that builds a bare `helperRun` to set them. Add tests in `steps_test.go`: with `local=true`, a resolver stub mapping a name to `169.254.169.254` at dial time is refused. With the browser's private setting off and the web tool's on, `http_get("http://10.0.0.1/")` is refused at connect.
- **Confidence:** Confirmed

<a id="t133"></a>
### T133 · Medium · Browser and Camofox navigations check only the requested URL; redirects, script navigations and click-throughs are never re-checked

- **Status:** open
- **Source:** E4-03 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/steps.go:695-702`, `internal/plugins/defaults/tools/browser/tools/steps.go:731-772`, `internal/plugins/defaults/tools/browser/tools/steps.go:1053-1068`, `internal/plugins/defaults/tools/browser/tools/supervisor.go:484-511`, `internal/plugins/defaults/tools/camofox/tools/tools.go:309-332`, `internal/plugins/defaults/tools/camofox/tools/tools.go:378-382`, `internal/plugins/defaults/tools/camofox/tools/tools.go:435-439`, `internal/plugins/defaults/tools/web/tools/extract.go:90-99`
- **Origin:** staged (the new helper checks), pre-existing (no landed-URL check), reached by the change
- **Change:** `goto_url`, `new_tab` and raw `cdp` `Page.navigate`/`Target.createTarget` now run `checkURL` on the requested URL. Camofox `navigationPolicy` now blocks non-HTTP(S) schemes and private hosts on the requested URL.
- **Defect:** The browser follows server redirects, `location=`/`window.open` from `js`, link clicks (`click_at_xy`) and meta refreshes without any policy check. With a cloud or remote browser and private URLs off, `goto_url("https://public.example/r")` answering `302 http://10.0.0.5/admin` loads the private page. `page_info`, `js` and `capture_screenshot` then read it, and the website blocklist is bypassed the same way. The supervisor's Fetch interception covers only the dialog-bridge pattern (supervisor.go:487). Camofox returns `landed` from navigate, click and back/forward without re-running `navigationPolicy`. The web tool already re-checks final URLs (`recheck`, extract.go:90-99), so the browser paths are the inconsistent sibling.
- **Trace:** `browser_exec` → `helper("goto_url")` → `gotoURL` → `checkURL(target)` → `Page.navigate` → browser follows 302 → private page loaded → `helper("js")` → `jsIn` reads it. Camofox: `navigate` (tools.go:309) → `navigationPolicy(raw)` → `navigateTab` → `landed` (tools.go:324), returned unchecked.
- **Fix:** Browser:
  1. In `supervisor.bridge` (supervisor.go:484-491), extend `Fetch.enable` with a second pattern `{"urlPattern":"*","resourceType":"Document","requestStage":"Request"}`. In CDP, the `Document` resource type covers both main-frame and iframe navigations, so this one pattern is enough.
  2. In `supervisor.paused` (dispatch case at supervisor.go:510), for non-bridge requests run `r.urlSafety(cfg, request.url, local)`, where `local` is the route's engine flag stored on the supervisor at attach. Refused requests get `Fetch.failRequest{requestId, errorReason:"BlockedByClient"}` and a recorded refusal. The others get `Fetch.continueRequest`. Redirect hops pause again at the Request stage, so every hop is judged.
  3. Make `helperRun` (`gotoURL`, `newTab`, `cdp`) return the recorded refusal for its session when the navigation was blocked, instead of a silent net error.
  4. For sessions with no supervisor (raw `browser_exec` over an attached CDP endpoint), enable the same Fetch pattern on `r.s.session` in `runCode`'s session setup and answer `Fetch.requestPaused` events in `drainEvents`/the helper event loop with the same check.
  Camofox: after every call that can change the tab URL (`navigate`, click, back, forward, reload), run `navigationPolicy(landed)`. When it refuses, navigate the tab to `about:blank` and return the refusal JSON instead of the page.
  Tests: a 302 from a public stub to a private literal under a cloud route is refused in both tools, and a blocklisted redirect target is refused under a local route.
- **Confidence:** Confirmed

<a id="t134"></a>
### T134 · Medium · The URL policy is three diverging implementations: browser, Camofox, and the `browser_exec` raw-CDP helper versus `browser_cdp`

- **Status:** open
- **Source:** E4-04 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/urlpolicy.go:21`, `internal/plugins/defaults/tools/browser/tools/urlpolicy.go:126-168`, `internal/plugins/defaults/tools/camofox/tools/policy.go:135-176`, `internal/plugins/defaults/tools/browser/tools/steps.go:1053-1067`, `internal/plugins/defaults/tools/browser/tools/cdptool.go:312-390`
- **Origin:** staged
- **Change:** The browser added `allowedBrowserScheme` and a scheme gate in `policyError`. Camofox added its own scheme gate, a host-presence check, its own `camofoxPrivateSuffixes` copy, and a private check through `web.SafeRemote`. The `browser_exec` `cdp` helper added its own literal scan.
- **Defect:** The same question ("may this browser open this URL") gets different answers:
  1. Camofox blocks `localhost` and every `*.localhost`, `*.local`, `*.lan`, `*.internal` name by suffix (policy.go:168). The browser's `policyError` does not; it uses its own `privateSuffixes` copy only for sidecar routing (`urlPrivate`). `http://intranet.internal/` that resolves publicly, or through a proxy, passes the browser's cloud route and fails Camofox.
  2. Camofox judges with `SafeRemote`, where locally unresolved names pass. The browser uses `SafeFor`, where unresolved names pass only when a proxy is set. A cloud browser resolves names on its own side exactly like Camofox, so the browser's cloud route refuses public names this machine cannot resolve.
  3. The error texts differ ("URL is missing a host" against "URL must use http:// or https://").
  4. The `browser_exec` `cdp` helper runs full `urlSafety`, including the scheme gate, on every literal `paramLiterals` finds in any parameter. A `Runtime.evaluate` expression containing `fetch('//cdn.example/x')`, a `data:` or `blob:` URL value under a `url` key, or a scheme-relative literal is refused. Meanwhile the helper skips what `cdpGuard` enforces for `browser_cdp`: `paramGuards` probes and the `privatePage` check that refuses non-page-safe methods while any open page is private (cdptool.go:356-388).
- **Trace:** Model → `browser_exec` `cdp("Runtime.evaluate", …)` → `helper("cdp")` → `fetched` → `checkURL` per literal (steps.go:1062-1066), refused. The same call through `browser_cdp` → `cdpGuard` (cdptool.go:352) passes. Camofox `navigate` → `navigationPolicy` (policy.go:138) and browser `goto_url` → `urlSafety` → `policyError` (urlpolicy.go:146) reach opposite verdicts for `http://host.internal/`.
- **Fix:**
  1. Add one navigation policy to `internal/web` (new `internal/web/navigate.go`): `func Navigation(cfg *config.Config, raw string, private, remote bool) *Refusal`. It checks the http/https/`about:blank` scheme gate, host presence, `AlwaysBlocked`, the private check (literal and private-name suffixes, then `SafeRemote` when `remote` or `SafeFor` otherwise, skipped when `private`) and `Blocked` (blocklist, with its `blocked_by_policy` metadata), and returns one set of messages. Move `privateSuffixes` there as the single list.
  2. Browser `policyError` becomes `web.Navigation(cfg, raw, local || r.localBackend(cfg) || privateURLs(cfg), !r.localBackend(cfg))`, translated to the existing result map. `urlPrivate` uses the shared suffix list.
  3. Camofox `navigationPolicy` calls `web.Navigation(s.cfg, raw, s.cfg.GetBool(browserconfig.PrivateURLs) || rewrittenLoopback, true)` after its secret and normalization steps.
  4. Delete `allowedBrowserScheme`, `camofoxPrivateSuffixes` and the browser `privateSuffixes`.
  5. In `helperRun`'s `cdp` case, replace the literal loop with `if refused := r.reg.cdpGuard(r.ctx, r.cfg, method, decoded, r.s.endpoint, r.s.target); refused != "" { return nil, errors.New(refused) }`, passing the exec session's CDP endpoint and current target. Keep the explicit `checkURL` only for the `url` parameter of `Page.navigate`/`Target.createTarget`.
  6. Add a table test in `internal/web` covering each scheme, suffix, unresolved, proxy and blocklist case for `remote` true and false. Have the browser and Camofox tests assert the same verdicts for the same inputs.
- **Confidence:** Confirmed

<a id="t135"></a>
### T135 · Medium · The Inkscape SVG fallback can draw local image files into the PNG sent to the model, and the local rasterizer has no output bound

- **Status:** open
- **Source:** E4-05 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/vision/tools/image.go:148-216`, `internal/plugins/defaults/tools/vision/tools/image.go:123-130`, `internal/plugins/defaults/tools/vision/tools/sandbox.go:162-179`, `internal/plugins/defaults/tools/vision/tools/source.go:28`
- **Origin:** staged (rasterizer rewritten); the external-reference exposure is pre-existing and reached by the change
- **Change:** The SVG is piped through stdin to `rsvg-convert --no-keep-image-data`, then `rsvg-convert`, then `inkscape --pipe`. Each runs in an empty `work` folder under `terminal.Start` with a 30 s bound.
- **Defect:** librsvg reading from stdin has no base file and refuses external references. Inkscape resolves `<image href="file:///…">` and absolute paths. An SVG fetched from a URL (vision accepts URLs), or one that fails rsvg's parser and so reaches Inkscape, can embed any raster image this user can read (photos, screenshots, scanned documents) into the PNG returned to the model provider. That bypasses the `Unreadable` checks applied to the path the model named. The empty `work` folder only blocks relative references. Separately, the local path reads the result with an unbounded `os.ReadFile(out)` (image.go:212), while the sandbox path caps it at `maxMedia` (sandbox.go:173). An SVG declaring `width="40000" height="40000"` with an `feTurbulence` fill writes and loads a PNG of hundreds of MB.
- **Trace:** `vision_analyze(url=…svg)` → source fetch → `normalize` (image.go:127) → `rasterize` → rsvg fails → `inkscape --pipe` (image.go:169) → PNG including the referenced local image → `os.ReadFile(out)` → provider request.
- **Fix:**
  1. Add `func SafeSVG(data []byte) error` to `internal/images`. Decode with `encoding/xml` in strict mode, reject any DOCTYPE or entity declaration, and walk every element.
  2. Reject any `href`, `xlink:href` or `src` attribute whose trimmed value is not empty, `#fragment` or `data:image/(png|jpeg|gif|webp)`. Reject `<style>` text or `style` attributes containing `url(` with anything other than `#`/`data:`, or `@import`. Reject `xi:include` and `<script>`.
  3. Read the root `width`/`height`/`viewBox`, and refuse when the drawn size exceeds `maxFramePixels` (convert units, default 96 dpi).
  4. Call `SafeSVG` in `normalize` before both `rasterize` and `rasterizeInside`, returning a `prepError` that names the reason.
  5. In `rasterize`, read the output with `os.Open` + `io.LimitReader(f, maxMedia+1)` and refuse larger results with the same text the sandbox path uses.
  6. Add tests: an SVG with `<image href="file:///etc/hostname"/>` is refused before any process starts, an SVG with a data-URI image is accepted, and an oversized declared canvas is refused.
- **Confidence:** Plausible (render `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="200" height="200"><image xlink:href="file:///usr/share/pixmaps/debian-logo.png" width="200" height="200"/></svg>` with `inkscape --pipe --export-type=png --export-filename=out.png < in.svg` and observe the logo in `out.png`)

<a id="t136"></a>
### T136 · Medium · The hello replay does not follow a compaction that happened while the client was away

- **Status:** open
- **Source:** D1-03 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/greeting.go:65-89`, `greeting.go:98-140`, `internal/plugins/defaults/agents/agent/server/replay.go:207-232`, `internal/plugins/defaults/agents/agent/server/compress.go:1736-1787`
- **Origin:** staged. The Events RPC was moved onto `scopedTip` (`replay.go:227`), but the hello path was not.
- **Change:** `service.Events` resolves the tip before reading the ring. `Greet` and `replay` still call `s.agent.Events(id, …)` with the ID the client named (`greeting.go:75`, `134`).
- **Defect:**
  - A client disconnects with a watermark on S, and S compacts to T meanwhile. `moveOnto` moves the run to `runs[T]` (`compress.go:1755-1756`), and the run keeps its own event ring (`sequencer.since(r, …)`).
  - On reconnect, `replay` calls `Agent.Events(S)`. `a.here(S)` is nil, so it returns `Truncated: true` with no events (`replay.go:208-211`).
  - The client reloads everything instead of continuing from its cursor, even though the ring holds every event after the cursor, the `Continued` event included.
  - `OpenRequests` lists none of the approvals or question batches pending on T. A reconnecting client therefore does not show the prompts the reply is blocked on until its Watch stream catches up.
- **Trace:** client hello → `server.Hello` → `service.Greet` (`greeting.go:65`) → `replay` → `Agent.Events(S)` → `here(S)` nil → Truncated. Compare `service.Events` → `scopedTip` → `Agent.Events(T)`.
- **Fix:**
  - In `replay`, after the profile match at `greeting.go:129`, resolve the run with `r := s.agent.serving(ctx, id)`. If `r` is nil and the session ended by compression, resolve with `sessionTipInProfile(ctx, store, session)`, and once U1-01 is fixed, stay on S when the tip is crossed.
  - Call `Agent.Events` with the resolved ID.
  - Return the resolved ID alongside the replay. Add an unexported second result, so that `replay` returns `(*agentv1.SessionReplay, string)`.
  - In `Greet`, read prompts with `s.agent.Events(resolved, …)` and set `OpenRequest.SessionId` to the resolved ID, so answers go to the session that asks.
  - `SessionReplay.session_id` keeps the client's ID, because the replayed `Continued` event moves the client.
  - Test in `compaction_test.go`: hold a run, publish events, `moveOnto` a child, and call `Greet` with a watermark on the parent. Assert that `Truncated` is false, that the events after the watermark include `Continued`, and that a pending approval on the child appears in `OpenRequests` with the child ID.
- **Confidence:** Confirmed

<a id="t137"></a>
### T137 · Medium · A retried Renew reopens the session it already ended, makes a second successor, and runs the finalize hooks again

- **Status:** open
- **Source:** D1-04 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/renew.go:33-125`, `renew.go:186-199`, `internal/plugins/defaults/agents/agent/server/lifecycle.go:195-302`, `proto/icebath/plugins/agent/v1/agent.proto:2444-2450`
- **Origin:** pre-existing, reached by the change. The handler now goes through `gateEnd`.
- **Change:** `service.Renew` replaced `scoped` + `gate` with `gateEnd` (`renew.go:187`). `Agent.Renew` now makes the window the holder of the new session and arms its orphan timer (`renew.go:74-84`).
- **Defect:** `RenewRequest` has no idempotency key. A client that lost the response and sends the same Renew again goes through these steps:
  1. `gateEnd(old)` → `gated` → `take`. `take` has no check for ended sessions and deletes `a.ended[old]` (`lifecycle.go:272`). `store.Own` accepts ended sessions (`sqlite/sessions/owning.go:161-196`).
  2. The ended session is reopened as a live run that the caller holds.
  3. `Agent.Renew` creates a second new session (`renew.go:65`) and ends `old` again through `leftFor` → `end` → `endSession`. The `ended` mark was cleared, so the on_session_finalize hooks fire a second time.

  The first successor is left behind, open, until its orphan timer ends it.
- **Trace:** AgentService.Renew (retry) → `gateEnd` (`lifecycle.go:462`) → `gated` → `take` (reopen) → `Agent.Renew` → `store.Create` → `leftFor` → `end` → `endSession` (second finalize).
- **Fix:**
  - Add `string request_id = 4;` to `RenewRequest`, with a comment in the style of `SendRequest.request_id`, and run `make gen`.
  - Add to `Agent` a bounded map `renewals map[string]string` (request ID → successor) under `a.mu`, capped at `sentKeysKept` with oldest-first eviction.
  - `service.Renew` checks the key before `gateEnd`. A known key returns the stored successor with no messages. A new key records the successor after `Agent.Renew` succeeds.
  - Independently of the key, before `gateEnd`, load the session with `inScope`. When `GetEnded() != nil && GetEndReason() == sessions.EndNewSession`, return `connect.NewError(connect.CodeFailedPrecondition, "This session already ended for a new one. Open the new session instead.")`. A keyless retry then never reopens the session.
  - Test in `goal_test.go` or `lifecycle_test.go`: call Renew twice with the same key. Assert that the same successor comes back, that one session was created, and that the finalize hook ran once.
- **Confidence:** Confirmed

<a id="t138"></a>
### T138 · Medium · `RepoEnv` on an `Env`-built base drops the user's `safe.directory` entries, so the three new hardened fetches fail on repositories that need them

- **Status:** open
- **Source:** D2-04 (Agent app and worktrees)
- **Files:** `internal/git/git.go:191-211`, `internal/git/git.go:268-303`, `internal/worktrees/worktrees.go:118-120`, `internal/worktrees/gitops.go:284`, `internal/worktrees/gitops.go:503`, `internal/worktrees/setup.go:51`
- **Origin:** staged (the three new `git.RepoEnv(ctx, env, repo)` calls)
- **Change:** `deepen`, `remoteHeads` and `base` now pass `w.remote(...)`, which is already `git.Env(...)`, as the base of `RepoEnv`.
- **Defect:**
  - `Env` sets `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_SYSTEM=/dev/null` and `GIT_CONFIG_NOSYSTEM=1`, and carries the user's `safe.directory` values as `GIT_CONFIG_KEY_n` entries.
  - `RepoEnv` → `repoEnv` → `Env(ctx, base)` → `safeDirectories(ctx, base)` strips the `GIT_CONFIG_*` entries and then runs `git config --system` and `--global` with the null files still set. It finds nothing.
  - The rebuilt environment therefore carries no `safe.directory`. On a repository owned by another user (a Docker bind mount, a shared checkout, or a WSL `/mnt/c` folder) that the user marked safe, the fetch, `ls-remote` and `remote show` now fail with "detected dubious ownership". Shallow clones are then never deepened, and push state is never verified.
- **Trace:** `classify` → `w.remote` → `git.Env` → `remoteHeads` → `git.RepoEnv(ctx, env, repo)` → `Env(ctx, env)` → `safeDirectories` reads `/dev/null` → `ls-remote` refused.
- **Fix:**
  - In `git.Env`, before `stripInjected(env)`, collect the values of `GIT_CONFIG_VALUE_i` whose `GIT_CONFIG_KEY_i` is `safe.directory` from `base`, and add them to `safe` with duplicates removed.
  - In `safeDirectories`, delete `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_SYSTEM` and `GIT_CONFIG_NOSYSTEM` from the clone when they hold the values `Env` sets (`os.DevNull`, `"1"`).
  - Test in `git_test.go`: with a temporary global config file holding `safe.directory=/x` named by `GIT_CONFIG_GLOBAL` in the base, assert that `RepoEnv(ctx, Env(ctx, base), dir)` still carries `safe.directory=/x`.
- **Confidence:** Confirmed

<a id="t139"></a>
### T139 · Medium · Worktree retention treats a profile whose session store cannot be opened as having no sessions, so a tree in use there can be swept

- **Status:** open
- **Source:** D2-05 (Agent app and worktrees)
- **Files:** `internal/worktrees/live.go:177-206`, `internal/worktrees/live.go:263-293`, `internal/worktrees/live.go:492-512`, `internal/worktrees/live.go:163-168`
- **Origin:** staged
- **Change:** `stores()` gathers each profile's store and skips profiles whose `sessions.Of` fails. It returns an error only when every profile failed. `pins` now also skips a profile whose store fails.
- **Defect:**
  - `retained`, `inside` and `served` were written to keep a tree on any doubt (`live.go:264-270`, `"unreadable"`). Their only inputs are `stores()` and `pins`.
  - With one profile on an unavailable store (an extension store that is not loaded, or a misconfigured `storage` value), that profile's sessions and resumable-subagent pins vanish from the check.
  - Its launch trees with `db=` locks then become "dead" (`lockState` → `retained` false, `live.go:163-167`), and its pinned subagent trees become unpinned. The sweeper reaps them.
- **Trace:** `Sweep` → `Plan` → `lockState` → `retained` → `stores()` skips profile P → no sessions found → `"dead"` → `reap` → `worktree remove --force`.
- **Fix:**
  - `stores()` returns the first error whenever any profile's store fails. It keeps the deduplication.
  - `pins` returns `(pins []treePin, complete bool)`, and `pinned` returns `"unreadable"` when it is incomplete, so `lockState` sees `"live"`.
  - `inside` and `retained` already keep the tree on error.
  - Test: a `sessions.Registry` with a profile whose `storage` names no store makes `retained` return true and `lockState` return `"live"`.
- **Confidence:** Confirmed

<a id="t140"></a>
### T140 · Medium · The rooms runtime clears every room's retry backoff whenever `Runner.Shifted` closes, and that happens on every bot-mail and Kanban database write

- **Status:** open
- **Source:** D2-06 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/rooms/turns/runtime.go:252-285`, `internal/plugins/defaults/agents/rooms/turns/run.go:208-216`, `internal/plugins/defaults/agents/rooms/turns/run.go:447-457`, `internal/runner/services.go:280-291`, `internal/plugins/defaults/agents/bots/relay/relay.go:108`, `internal/plugins/defaults/automation/kanban/notify/notify.go:50`
- **Origin:** staged
- **Change:** The runtime loop now waits on `r.host.Shifted()`. When it fires, the loop runs `clear(r.later)` and `clear(r.backoff)`, so rooms requeued while a profile was paused start again at once.
- **Defect:**
  - `Shifted` also closes whenever a file registered with `Runner.Watch` or `WatchDatabases` changes (`services.go:280-291`). The bots relay registers its mail database (`relay.go:108`) and Kanban registers its boards (`notify.go:50`).
  - Every delivery claim, renewal or Kanban write therefore wipes the exponential backoff (`backOff`, `run.go:208-216`) of every room. That backoff covers busy runners, a busy database, unstaged files, remote busy seats and unrouted rooms (`run.go:455`, `remote.go:543`, `runtime.go:751`).
  - Under steady bot or board activity, a room that keeps failing retries at the minimum delay forever.
- **Trace:** bot delivery write → runner services loop sees the db stamp change → `shift()` → room runtime `case <-shifted` → `clear(r.backoff)` → `pass` → the failing room is retried at `routeBackoff`.
- **Fix:**
  - Add `func (r *Runner) Unpaused() <-chan struct{}` to `internal/runner/pause.go`. It is closed and replaced by `Unheld` only, and `Unheld` closes it next to `r.freed`.
  - The rooms runtime loop waits on `Unpaused()` instead of `Shifted()`. On that wake it clears only the `later` and `backoff` entries of rooms in a new `paused map[string]bool`, which `unstarted` fills when its cause is a pause.
  - Give pause-caused requeues their own error (see D2-08). Without it, `unstarted` cannot tell a pause from a busy database.
  - Test in `runtime_test.go`: with a room in backoff for `room.ErrBusy`, closing `Shifted` does not clear it, and `Unheld` clears only the room requeued for a pause.
- **Confidence:** Confirmed

<a id="t141"></a>
### T141 · Medium · Rooms `next()` skips a blocked head task and picks a later one that `Store.Start` always refuses, so the skip never runs anything and costs a refused write each round

- **Status:** open
- **Source:** D2-07 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/rooms/turns/run.go:296-327`, `internal/plugins/defaults/agents/rooms/room/tasks.go:544-559`, `internal/plugins/defaults/agents/rooms/turns/worker.go:36-39`
- **Origin:** staged
- **Change:** `next` now walks the queued tasks. It skips tasks whose local member's profile is paused (`r.host.Held`) or in a retry wait, and starts the first task that passes.
- **Defect:**
  - `Store.Start` refuses any task that is not the oldest queued task in the room: "An earlier queued task in this room must start first." (`tasks.go:552-559`). That is a `causeTransition` refusal, and `moved(err)` matches it (`worker.go:37`), so `next` returns false.
  - When the head task is blocked, the loop's choice is therefore always refused. Each round spends an immediate write transaction for nothing.
  - The intent stated by the loop, letting other members speak while one profile is paused, cannot happen. Room turn order is sequential by design (`runtime_test.go:692-705`).
- **Trace:** worker `round` → `next` → head member paused → `continue` → later candidate → `Store.Start` → ErrTransition → `moved` → return false.
- **Fix:**
  - Restore head-of-queue selection: `task := queued[0]`.
  - When the head's member is local and `r.host.Held(member.Profile) != ""`, return false without calling `Start`, and record the room in the runtime's `paused` set from D2-06, so `Unpaused` wakes it.
  - Keep the `r.waits` check on the head as in HEAD.
  - The `answer` check at `run.go:358-361` stays as the race guard.
  - Test: with the head task's member paused and a second task queued, `next` makes no store write and returns false. After `Unheld`, the head starts first.
- **Confidence:** Confirmed

<a id="t142"></a>
### T142 · Medium · The curator stops on pause even when "Stop active work" is off, and records the pause as "Failed to read skills"

- **Status:** open
- **Source:** D3-04 (Memory and skills)
- **Files:** `internal/plugins/defaults/skills/curator/server/curator.go:388-394`, `internal/plugins/defaults/skills/curator/server/curator.go:402`, `internal/plugins/defaults/skills/curator/server/curator.go:421-440`, `internal/plugins/defaults/skills/curator/server/curator.go:538-560`, `internal/plugins/defaults/skills/curator/server/curator.go:671-675`, `internal/plugins/defaults/skills/curator/server/curator.go:750-754`, `internal/plugins/defaults/skills/curator/server/curator.go:482-497`, `internal/plugins/defaults/skills/curator/pause.go:24-29`, `internal/pause/pause.go:540-545`, `internal/pause/config/defaults.go:13-15`, `internal/runner/pause/pause.go:45-51`
- **Origin:** staged
- **Change:** `Begin` refuses a held profile and starts a goroutine that cancels the run whenever `host.Held(name)` turns non-empty after a `Shifted` wake. `run` and both loops in `transitions` return early on `Held`. A new `held.Halt` calls `HaltPaused(stop.Profile, stop.Notice())`.
- **Defect:**
  1. The pause host calls `Halter.Halt` only when `pause.interrupt` is on (`pause.go:540-545`). The setting promises: "When disabled, let active work finish but block new work." (`defaults.go:14`). The watcher goroutine and the `Held` checks in `transitions` stop the run whatever that setting says, so a user who chose to let work finish gets a half-done curator pass.
  2. A `Held` error from `transitions` reaches `case err != nil` in `run` (`curator.go:551-552`) and is recorded as "Failed to read skills. ⏸️ The profile … is paused …".
  3. `HaltPaused` stores `stop.Notice()` as the cause, so the run history says "Nothing starts automatically and messages are dropped until /unpause.". That sentence describes chat delivery, not why this run stopped. The runner's own halter writes "<scope> was paused …, so the run was stopped" (`runner/pause/pause.go:45-51`).
  4. `Begin` guards `host != nil` at `curator.go:390` and then dereferences `host.Context()` at `curator.go:402`, and `run`/`transitions` repeat the guard on a host that is never nil there.
- **Trace:** `/pause` with Stop active work off → `acting` skips `Halter.Halt` → runner `Starting()` changes → `Shifted` closes → curator watcher sees `Held` → `stop(errors.New(why))` → run ends with a pause failure.
- **Fix:**
  - Delete the watcher goroutine in `Begin` and the `Held` checks inside `transitions` and in `run` after `before`. Keep the refusal at `Begin` and the one at the top of `run`, which only block new work, and the `held.Halt` path, which honours the setting.
  - Make `held.Halt` pass the reason `strs.Capital(stop.Scope()) + " was paused" + " " + stop.Since() + ", so the curator stopped. Changes made so far are saved in Runs."`.
  - Remove the dead `host != nil` guards.
  - Add tests: with interrupt off a running pass completes, and with interrupt on it ends with the paused reason, not "Failed to read skills".
- **Confidence:** Confirmed

<a id="t143"></a>
### T143 · Medium · The scheduled archive purge permanently deletes locked and pinned skills

- **Status:** open
- **Source:** D3-05 (Memory and skills)
- **Files:** `internal/plugins/defaults/skills/curator/server/curator.go:738-764`, `internal/plugins/defaults/skills/curator/server/skills.go:237-250`, `internal/plugins/defaults/skills/curator/server/skills.go:166-168`, `internal/skills/usage.go:729-756`, `internal/skills/usage.go:861-873`, `internal/skills/guards.go:24-57`
- **Origin:** pre-existing, reached by the change (the change added the pause check inside this loop)
- **Change:** The purge loop in `transitions` gained a `Held` check.
- **Defect:** This answers the E1-01 lead. Lock state lives in `skills/.usage.json` as `Record.Locked`, written only by `Scope.SetLocked` through `mutate` (`usage.go:407-409`) on a user action (`skills.go:153`). The skill tools refuse locked skills in `lockGuard` (`guards.go:39-57`), and the curator's own stale and archive branches skip `record.Locked`/`Pinned` (`curator.go:692`, `788`). The purge branch does not. `expired` returns every archived folder older than the TTL (`skills.go:237-250`), and `Scope.Purge` deletes it with no lock or pin check (`usage.go:861-873`). A user may archive a locked or pinned skill by hand (`skills.go:166-168` → `Scope.Archive`, which has no lock check either). Once `ArchiveTTL` passes, the unattended curator then deletes it permanently. The archive folder name can also differ from the skill name, since `Archive` appends a timestamp on collision (`usage.go:752-754`), so a lookup by folder name misses the record. Nothing else in this partition writes a locked skill's files or `.usage.json` outside the skills guards.
- **Trace:** scheduled tick → `Begin` → `run` → `transitions` → `expired(scope, ttl)` → `scope.Purge(ctx, name)` → `fsx.RemoveTree` on a locked skill's archive.
- **Fix:**
  - In `transitions`' purge loop, resolve each archived folder's skill name with `readName(filepath.Join(scope.ArchiveDir(), name, "SKILL.md"), name)`, exported as `skills.ArchivedName`, and skip it when that record is `Locked` or `Pinned`. When `Usage()` fails, skip all purges, failing closed as `lockGuard` does.
  - In `Scope.Purge`, refuse with `LockRefusal(name)` when the context actor is `ActorCurator` or `ActorAgent` and the record is locked.
  - Leave the manual `/curator purge` path (`ActorUser`) allowed, but have its confirmation list mark locked entries.
  - Add a test: an archived locked skill and an archived pinned skill past the TTL survive a scheduled run, and an unlocked one is purged.
- **Confidence:** Confirmed

<a id="t144"></a>
### T144 · Medium · `review.Session` is written under the lock and read without it, and `Continued` drops a running review from tracking

- **Status:** open
- **Source:** D3-06 (Memory and skills)
- **Files:** `internal/plugins/defaults/memory/notes/runner/runner.go:131-136`, `internal/plugins/defaults/memory/notes/runner/runner.go:250-256`, `internal/plugins/defaults/memory/notes/runner/runner.go:427-452`, `internal/plugins/defaults/memory/notes/runner/runner.go:588-595`, `internal/plugins/defaults/memory/notes/runner/runner.go:663-680`, `internal/plugins/defaults/memory/notes/runner/runner.go:879-886`
- **Origin:** staged
- **Change:** `Continued` moves a queued or running review from the compacted session to the tip and sets `held.Session = tip` under `r.mu`.
- **Defect:**
  1. The `launch` goroutine reads `held.Session` without `r.mu` (`runner.go:436`, `446`, `448`). So do `quiet` through `held.waits()` (`runner.go:132-135`, `670`) and `requeue` (`runner.go:589-590`). Compaction runs `Continued` on the turn's goroutine while the review waits in `quiet` for that same session, so this is a data race on a string header, which the race detector reports and which can tear.
  2. When the tip already has a review, `Continued` deletes `running[from]` and does not reinsert the moved review (`runner.go:250-256`). That review keeps running, but `Stop`, `release`, `Preempt` and `Of` no longer see it, and `forget` cannot remove it.
  3. `quiet` keeps waiting on `host.Quiet(old)` for the pre-compaction ID it captured before the move.
- **Trace:** turn end → `Start` → `launch` → `quiet` waiting → the same session compacts → `PostCompaction` hook → `Continued` writes `held.Session` while `launch`/`quiet` read it.
- **Fix:**
  - Make `Session` and `after` reads go through a locked accessor, `func (r *Reviews) target(h *review) (session, after string)`, used by `launch`, `quiet`, `requeue` and the log lines. `Of` returns a copy taken under the lock as it does now.
  - In `Continued`, when the tip already has a review, cancel the moved one (`cancel()`, plus `CancelOf` with its origin when it has a run) instead of orphaning it.
  - Have `quiet` re-read `target` after each wake and wait on the tip.
  - Add a `-race`-clean test that compacts during `quiet`, and one that compacts while the tip has its own review.
- **Confidence:** Confirmed

<a id="t145"></a>
### T145 · Medium · GGUF metadata parsing has no total budget and boxes every numeric element, so a crafted header exhausts memory

- **Status:** open
- **Source:** D3-07 (Memory and skills)
- **Files:** `pkg/tokenizers/gguf.go:42-48`, `pkg/tokenizers/gguf.go:88-104`, `pkg/tokenizers/gguf.go:169-196`, `pkg/tokenizers/gguf.go:206-222`, `internal/tokenizers/fetch.go:211`
- **Origin:** staged
- **Change:** The parser caps pairs at 2^20, strings at 1 GiB, arrays at 2^28 elements and nesting at depth 4. It reads large byte runs in 64 KiB chunks and grows `[]any` arrays on demand.
- **Defect:** Each cap applies per value, with no total budget. Every non-byte array element is decoded into `any` (`gguf.go:187-193`). A `uint32` array costs 4 bytes in the file and about 24 bytes in memory (16-byte interface plus a boxed value), and slice doubling adds about 1.5× at peak. A string array costs 8 bytes per empty element in the file and about 32 bytes in memory. So 1 GiB of crafted metadata in a file the size of an ordinary GGUF model takes roughly 6 to 9 GiB of RAM before `Tokenizer()` even looks at the keys. `readString` also copies each string a second time (`string(b)`). The tokenizer needs only `general.*`, `tokenizer.*` and `<arch>.context_length`, yet every key is decoded and kept.
- **Trace:** tokenizer source is a local `.gguf` → `ReadGGUFFile` (`fetch.go:211`) → `ReadGGUF` → `value(ggufArray)` → `out = append(out, elem)` for 2^28 boxed elements.
- **Fix:**
  - Add `ggufMaxMeta = 512 << 20`, a running decoded-byte total that each string, byte array and element adds to, failing with "GGUF metadata exceeds the 512 MiB limit".
  - Decode numeric arrays into typed slices (`[]int64` for integer kinds, `[]float64` for floats, `[]bool`, `[]string`) instead of `[]any`. Update `list`, `id`, `spm`, `ugm`, `bpe` and the `scores`/`token_type` readers to accept them.
  - For keys outside `general.`, `tokenizer.` and the `.context_length` suffix, skip the value bytes with `io.CopyN(io.Discard, …)` without decoding. Count the skipped bytes against a separate 4 GiB read limit.
  - Use `unsafe.String` over the freshly read slice, or build the string with `strings.Builder` sized up front, so it is not copied.
  - Add tests: a header declaring 2^28 `uint32` elements whose data reaches the budget fails cleanly, and a real tokenizer header parses unchanged.
- **Confidence:** Confirmed

<a id="t146"></a>
### T146 · Medium · The RetainDB client reads every response body whole, with no size limit

- **Status:** open
- **Source:** D3-08 (Memory and skills)
- **Files:** `internal/plugins/defaults/memory/retaindb/memory/memory.go:235-266`, `internal/plugins/defaults/memory/retaindb/memory/memory.go:730-768`, `internal/plugins/defaults/memory/retaindb/memory/memory.go:786-812`, `internal/plugins/defaults/memory/retaindb/memory/memory.go:627-644`
- **Origin:** pre-existing, reached by the change (the change edited `Close` and every display helper)
- **Change:** `Close` now calls `s.client.CloseIdleConnections()`. That client's transport is private to the service (`web.Client` builds a new one), so the call is correct.
- **Defect:** The questions the brief asks, answered:
  - **Authentication:** `Authorization: Bearer` and `X-API-Key` are set from the profile key (`memory.go:247-249`). Cross-origin redirects strip both through `httpx.Redirect`, and `SafeURL` blocks private redirect targets.
  - **Timeouts:** every call has a context timeout, between 5 and 30 s.
  - **Content sent:** user and assistant turns, memory writes and recall queries, all masked through `memory.masked`. The upload tool also sends whole local files, gated by the tool read guards.
  - **Bounds:** none. `send` does `io.ReadAll(response.Body)` (`memory.go:259`) for every endpoint. `readFile` downloads an entire stored file and only then truncates it to `readChars` (32 000 runes) (`memory.go:804-811`). A large stored file, or a misbehaving or hostile server at a configured base URL, makes icebath buffer arbitrarily large bodies. `upload` likewise reads the whole local file and then copies it into a multipart buffer (`memory.go:741-765`), holding it twice in memory, with no size cap.
- **Trace:** `retaindb_read` tool → `readFile` → `send(GET /v1/files/<id>/content)` → `io.ReadAll` → `strs.Head(content, readChars)`.
- **Fix:**
  - Give `send` a `limit int64` parameter and read through `io.LimitReader(response.Body, limit+1)`, failing with "RetainDB sent a reply larger than <limit>." when it is exceeded. Use 8 MiB for JSON calls (`do`).
  - For `/content`, pass `readChars*4 + 1` and treat the overflow as truncation, setting `truncated: true`, not as an error.
  - In `upload`, `os.Stat` the file and refuse files over 100 MiB. Stream the body with `io.Pipe` and `multipart.Writer` instead of buffering it whole.
  - Add tests with an `httptest.Server` that sends an oversized body.
- **Confidence:** Confirmed

<a id="t147"></a>
### T147 · Medium · Memory patches skip the prompt-injection scan that adds go through

- **Status:** open
- **Source:** D3-09 (Memory and skills)
- **Files:** `internal/memory/store.go:448-454`, `internal/memory/store.go:513-592`, `internal/memory/store.go:389-397`
- **Origin:** pre-existing, reached by the change (the change rewrote the patch branch of `apply` to accept fold-matched spans)
- **Change:** `apply` now patches an entry whose `old` text matches only after quote, dash and whitespace folding, by mapping the folded span back to byte offsets (`foldSpans`, `foldedSpan`).
- **Defect:** `batch` scans `op.Content` with `Threat` only for `OpAdd` (`store.go:448-454`). An `OpPatch` can write injection text into an entry, or assemble a flagged pattern out of an existing entry and the replacement, and it is stored without refusal. `Block` later swaps the entry for a placeholder in the prompt (`store.go:389-397`). The user's file still holds the payload, the memory tool reports success, and the agent is never told its write was refused. The new folded matching widens which entries a patch can reach.
- **Trace:** `memory` tool `replace` → `Store.Apply` → `batch` (no scan for patch) → `apply` → `fsx.Replace` writes the patched entry.
- **Fix:**
  - In `apply`, after computing `patched`, return `Result{Problem: Flagged, Detail: pattern}` when `s.Threat(patched)` is non-empty and `s.Threat(entry)` was empty, so a pre-existing flagged entry stays removable.
  - Move the `OpAdd` content scan into `apply` too, so both actions share one path and `At` is set by the caller.
  - Add `store_test.go`, which does not exist: a folded patch with curly quotes applies, a patch that creates a flagged pattern is refused, and a patch on an already-flagged entry that removes the pattern is allowed.
- **Confidence:** Confirmed

<a id="t148"></a>
### T148 · Medium · A single-word added token that is not a whole word now gives way to a shorter token at the same offset, which Hugging Face tokenizers never does

- **Status:** open
- **Source:** D3-10 (Memory and skills)
- **Files:** `pkg/tokenizers/added.go:81-108`, `pkg/tokenizers/added.go:110-123`, `pkg/tokenizers/added.go:140-160`
- **Origin:** staged
- **Change:** `cut` passes an `accept` filter to `nextWhere`/`atWhere`, so the trie walk keeps the longest token at position `i` that is not a `SingleWord` token, or is one standing as a whole word. The old code skipped to `start+1`.
- **Defect:** In HF tokenizers, `AddedVocabulary::find_matches` takes leftmost-longest non-overlapping matches. A `single_word` match that is not a whole word is discarded with `continue`, and the search resumes after that match's end. No shorter token at the same start, and no token starting inside the discarded span, is considered. The new filter picks a shorter added token inside such a span, and the old code started one byte later. Both disagree with HF, so token counts for vocabularies with `single_word` tokens drift from the model's real tokenizer. No test covers `SingleWord`.
- **Trace:** `Tokenizer.Encode` → added-token split → `matcher.cut` → `nextWhere(accept)`.
- **Fix:** Drop `atWhere`/`nextWhere` and the `accept` closure. In `cut`, when `token.SingleWord && !singleWord(s, start, end)`, set `search = end` and `continue`, as the `skipSpecial` branch already does. Add `tokenizers_test.go` cases with added tokens `ab` (single_word) and `a`, checked against outputs recorded from HF `tokenizers` for `xab`, `ab`, `ab c` and `cab`.
- **Confidence:** Plausible (settle by reading `find_matches` in `tokenizers/src/tokenizer/added_vocabulary.rs` of the HF tokenizers release the loader targets, and recording the four encodings above with that release)

<a id="t149"></a>
### T149 · Medium · Teams jobs created by a process that does not own the profile are never run

- **Status:** open
- **Source:** F1-02 (Gateway)
- **Files:** `internal/plugins/defaults/automation/teamspipeline/pipeline/service.go:37-63`, `internal/plugins/defaults/automation/teamspipeline/pipeline/service.go:131-147`, `internal/plugins/defaults/automation/teamspipeline/pipeline/pipeline.go:170-208`, `internal/msgraph/api/api.go:22-30`, `internal/kernel/start.go:795-799`, `internal/plugins/defaults/automation/loops/server/loops.go:86-88`
- **Origin:** staged
- **Change:** `pass` now skips profiles for which `host.Starts` is false, and `Start` also wakes on `host.Shifted()`.
- **Defect:** Graph notifications reach whichever process serves the HTTP API, and `Notified` writes the new job into `state.json` and wakes only that process's pipeline (`pipeline.go:202-207`). When a terminal owns the profile's schedules (a terminal attached to a sessions-only server starts its own runner, `kernel/start.go:795-799`), the server creates the job, skips it because it does not own the profile, and the owner's `Start` loop is never woken: it has no timer unless a job is already Retrying, and nothing closes its `Shifted` channel for a file another process wrote. The job waits until an unrelated shift or a later notification in the owner. Before the change any process ran due jobs under `run.lock`, so this is a regression. The other Claims services (loops, cron, kanban, relay) register their files with `Runner.Watch` so writes from another process close `Shifted` (`loops.go:88`, `cron/server/ticker.go:24`); the pipeline does not.
- **Trace:** Graph POST → `routes.notified` (`msgraph/api/api.go:29`) → `Graph.Serve` → `hand` → `subscriptions.Take` (`teamspipeline/msgraph.go:25`) → `Pipeline.Notified` writes the job → local `p.wake` → local `pass` → `Starts(name)` false → skipped; the owner process's `Start` stays in `select` with no timer.
- **Fix:** In `Pipeline.Start`, register once (guard with a `sync.Once` field on `Pipeline`) `p.host.Watch(p.stateFiles)`, where `stateFiles` returns `statePath(p.config.In(name))` for every name in `profile.Names(p.config)`. A write by any process then closes the owner's `Shifted` and its next `pass` runs the job. Add a case to `pipeline/pause_test.go`: start `Pipeline.Start` with a runner that owns the profile, write a `Received` job into `state.json` with `Update` from outside the pipeline, and assert that `Run` is attempted (job status leaves `Received`) without calling `Wake`.
- **Confidence:** Confirmed

<a id="t150"></a>
### T150 · Medium · WeChat, WeCom and Yuanbao drop buffered message fragments on every reconnect, restart and settings change

- **Status:** open
- **Source:** F1-03 (Gateway)
- **Files:** `internal/plugins/defaults/platforms/weixin/gateway/gateway.go:742-756`, `internal/plugins/defaults/platforms/weixin/gateway/gateway.go:467-477`, `internal/plugins/defaults/platforms/weixin/gateway/gateway.go:559-606`, `internal/plugins/defaults/platforms/wecom/gateway/gateway.go:588-607`, `internal/plugins/defaults/platforms/wecom/gateway/gateway.go:713-764`, `internal/plugins/defaults/platforms/yuanbao/gateway/receive.go:58-90`, `internal/plugins/defaults/platforms/yuanbao/gateway/gateway.go:283-295`, `internal/gateway/message.go:503-507`, `internal/plugins/defaults/platforms/telegram/gateway/held.go:28-111`
- **Origin:** staged (WeChat and WeCom `Close` now `clear()` the buffer); pre-existing in Yuanbao, reached by the change
- **Change:** `Close` marks the adapter closed, stops the gather timers and clears the gathered messages; `gather` and its timers refuse to deliver after close.
- **Defect:** Each adapter holds fragments for a gather window before handing them to `link.Receive`. WeChat persists its iLink sync cursor right after `arrived` gathers the messages (`gateway.go:467-477`), Yuanbao acknowledges each push before gathering it (`yuanbao/gateway/gateway.go:440-448`), and the WeCom adapter never asks its WebSocket to replay frames already pushed, so none of the three gets a buffered message again. When the link is closed inside the window (a reconnect after a drop, a settings change through `ensure`, `/restart`, shutdown), the buffered messages are discarded and never reach a session. None of the three implements `Holder`, so the gateway also lets a profile stop, move, restart or idle-exit while they hold input (`message.go:503-507`). Yuanbao has the original race too: `gather` can add a timer after `Close` ran, and its callback calls `arrived` on a closed link. Telegram, the sibling with the same buffering, implements `Holding` and writes undispatched messages to `held-<id>.json` on close, then redispatches them on the next connect (`telegram/gateway/held.go:28-111`, `gateway.go:823-839`).
- **Trace:** a user sends text then an image within `part_gap` → `poll` → `arrived` → `gather` buffers → cursor written → settings change → `Gateway.ensure` (`link.go:961-972`) → `handOver` then `drop` → `link.close` → `account.Close` → `clear(a.gathering)` → messages gone.
- **Fix:** Port Telegram's design to all three adapters. (1) Add `Holding() bool` returning `len(gathering) > 0` under the adapter mutex. (2) Replace the `clear()` in `Close` with a flush: collect the gathered messages in arrival order, stop their timers, and when `link.Context().Err() != nil` write them as `[]keptMessage{Arrival, Message}` (WeChat, WeCom) or the raw frames (Yuanbao) to `filepath.Join(link.Folder(), "held.json")` with `fsx.Write(..., 0o600)`, capped at 64 entries, oldest dropped. Timer callbacks that fire after the link context ended take the same write path instead of returning. (3) On connect, after credentials are known and before polling or listening starts, read `held.json`, remove it, and call `link.Receive` (or `arrived(frames)` for Yuanbao) for each in order. (4) Yuanbao gets the `closed` flag and the closed and context checks WeChat and WeCom got. Add a case to each adapter's existing `gateway_test.go`: gather one fragment, close the connection before the window ends, connect a new one on the same folder, and assert the fragment is received exactly once.
- **Confidence:** Confirmed

<a id="t151"></a>
### T151 · Medium · The coalescer's in-flight WaitGroup can panic, and stopping one profile waits for every profile

- **Status:** open
- **Source:** F1-04 (Gateway)
- **Files:** `internal/plugins/defaults/automation/webhooks/server/coalesce.go:23-29`, `internal/plugins/defaults/automation/webhooks/server/coalesce.go:82-93`, `internal/plugins/defaults/automation/webhooks/server/coalesce.go:112-129`, `internal/plugins/defaults/automation/webhooks/server/listener.go:239-256`, `/usr/lib/go/src/sync/waitgroup.go:119-133`
- **Origin:** staged
- **Change:** `settle` calls `inflight.Add(1)` before running `settled`, and `stop` calls `inflight.Wait()` after dropping its groups.
- **Defect:** `stop(profile)` waits for all settles of all profiles, while timers of other profiles keep calling `Add(1)`. When the last running settle calls `Done` while `stop` waits, and another profile's timer calls `Add(1)` at the same moment, the runtime panics with "sync: WaitGroup misuse: Add called concurrently with Wait" (`waitgroup.go:120-121` or `131-132`) and the process crashes. Independently of the panic, a profile move (`Service.Stop`) blocks behind unrelated profiles' settles, which run scripts and dispatch runs.
- **Trace:** profile move → `runner.halt` → `stopProfile` → `Service.Stop` (`listener.go:246`) → `drop` → `coalescer.stop` → `inflight.Wait()`; concurrently another profile's `time.AfterFunc` → `settle` → `inflight.Add(1)`.
- **Fix:** Replace `inflight sync.WaitGroup` with `running map[string]int` (keyed by `group.event.profile`) and `idle *sync.Cond` built on `&c.mu` in `newCoalescer`. In `settle`, increment `running[profile]` while still holding `c.mu`, unlock, run `settled`, then lock, decrement, delete zero entries, `idle.Broadcast()`, unlock. In `stop`, after the dropped callbacks, lock and `for c.busy(profile) { c.idle.Wait() }`, where `busy` is `len(c.running) > 0` for an empty profile and `c.running[profile] > 0` otherwise. Add cases to the package's existing `ingress_test.go`: a settle for profile A blocked on a channel does not delay `stop("B")`; `stop("A")` returns only after the settle is released; and a loop of concurrent settles for B with repeated `stop("A")` under `-race` neither panics nor reports a race.
- **Confidence:** Confirmed

<a id="t152"></a>
### T152 · Medium · A2A refuses a working shared-token setup, hides every security refusal, and keeps unreachable warning code

- **Status:** open
- **Source:** F1-05 (Gateway)
- **Files:** `internal/plugins/defaults/platforms/a2a/gateway/gateway.go:69-71`, `internal/plugins/defaults/platforms/a2a/gateway/gateway.go:282-285`, `internal/plugins/defaults/platforms/a2a/gateway/gateway.go:301-320`, `internal/plugins/defaults/platforms/a2a/gateway/security.go:159-172`, `internal/plugins/defaults/platforms/a2a/gateway/security.go:115-135`, `internal/gateway/gateway.go:689-691`, `internal/gateway/server/server.go:45-51`, `internal/gateway/server/server.go:76-78`, `internal/gateway/server/server.go:117-120`
- **Origin:** staged
- **Change:** `Ready` is now `securityOf(cfg).refusal() == nil`, and `connect` returns `gateway.Stop(refusal)`.
- **Defect:** (1) `refusal` refuses `unusable() && bearer != ""` (`security.go:164-165`). With Any agent on, that configuration works: `authenticate` accepts the shared token and `trusts` serves every authenticated caller (`security.go:115-147`). Before the change the agent ran and told the user "only the shared token is accepted". It now never starts. (2) Because `Ready` is false for every refusal, `Wanted` is false (`gateway.go:690-691`), so the link is never built, `connect`'s `Stop` branch never runs, and the status hides `Problem` and `Note` for apps that are not wanted (`server.go:77`). A user who turned A2A on sees Incomplete with no reason, and `Turn(on)` answers "Configure A2A credentials", which names the wrong problem (missing trusted peers or a bad token list). (3) After `refusal`, the `Tell` branches for `unusable() && bearer != ""`, `unusable()`, `closed()` and `unlisted()` (`gateway.go:302-320`) can never run.
- **Trace:** `/settings a2a` with token, Any agent on and a malformed agent token entry → `Gateway.keep` → `Wanted` → `Ready` → `refusal` returns case 2 → not wanted → A2A never listens; `List` → `state` → INCOMPLETE without a problem.
- **Fix:** Remove the `Ready` field from the A2A platform (the default loopback configuration needs no settings). In `security.refusal`, drop the `unusable() && bearer != ""` case, so it returns errors only when no caller can ever be served: unusable tokens with no shared token, `closed()` and `unlisted()`. `connect` keeps returning `gateway.Stop(err)` for those, so the link becomes Failed and parked with the reason in `Problem` and the one-time alert. Restore the HEAD `link.Tell` for `unusable() && bearer != ""` and keep the `skipped > 0` and `narrowed()` notes. Delete the `closed()`, `unlisted()` and plain `unusable()` `Tell` branches. Add `gateway_test.go` cases: shared token, Any agent and one malformed agent token serve a request authenticated with the shared token; shared token with no trusted agents and Any agent off returns a `*gateway.Stopped` error whose text names Trusted agents.
- **Confidence:** Confirmed

<a id="t153"></a>
### T153 · Medium · WhatsApp pairing is still reported Connected before the phone links, which the `Pending` fix was added to stop

- **Status:** open
- **Source:** F1-06 (Gateway)
- **Files:** `internal/plugins/defaults/platforms/whatsapp/gateway/gateway.go:228-256`, `internal/plugins/defaults/platforms/whatsapp/gateway/gateway.go:395-418`, `internal/gateway/message.go:509-513`, `internal/gateway/link.go:1066-1078`, `internal/gateway/link.go:1099-1141`
- **Origin:** pre-existing, reached by the change (sibling adapter not updated)
- **Change:** WeChat, WeCom, QQ and Photon implement `Pending.Ready()` so the gateway keeps them Connecting until QR or device-code provisioning finishes.
- **Defect:** WhatsApp's unlinked path shows a pairing code and returns the device at once (`gateway.go:233-240`). `connect` then claims the account, promotes the link to Connected, fires the `connected` hook, publishes menus, reclaims delivery obligations, wakes scheduled deliveries and sends restart and back-online notices (`link.go:1099-1141`) to a device that is not linked. Every one of those sends fails, and the chat app list says Connected while the user is still typing the code.
- **Trace:** WhatsApp enabled with a phone number and no stored device → `Platform.Connect` → `device.pair` → `return d, nil` → `Gateway.connect` → no `Pending` → `claim` → Connected → `g.reclaim`, `g.runner.Wake`, `g.restartReplay`.
- **Fix:** Add `ready chan struct{}` and `readyOnce sync.Once` to `device`, with `Ready() <-chan struct{}` and `markReady()`. On the linked path, call `markReady()` before returning. On the unlinked path, return without marking. In `event`, call `markReady()` on the first `*events.Connected` after a `*events.PairSuccess` (whatsmeow reconnects once the device is saved). On `*events.PairError`, on the pairing-expired `*events.Disconnected` branch and on a logged-out `ConnectFailure`, call `d.lost(...)` first and then `markReady()`. Document on `Pending` that an adapter closes `Ready` on success, or only after it has called `Link.Lost` on failure. Add a case to `internal/gateway/status_test.go` with a `provisioningConnection` whose `Ready` closes only after a simulated pair success (the link stays Connecting with its note until then), and a case to `whatsapp/gateway/gateway_test.go` that feeds `*events.PairSuccess` then `*events.Connected` to `device.event` and asserts `Ready()` closes only after the second.
- **Confidence:** Confirmed

<a id="t155"></a>
### T155 · Medium · Shell hooks Stop throws away in-memory consent and the registered guard set, which a cancelled or peer profile operation then never restores

- **Status:** open
- **Source:** F2-02 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/shellhooks/profile.go:18-31`, `internal/plugins/defaults/hooks/shellhooks/hooks/hooks.go:42-66`, `internal/plugins/defaults/hooks/shellhooks/hooks/hooks.go:181-219`, `internal/plugins/defaults/hooks/shellhooks/hooks/hooks.go:333-361`, `internal/plugins/defaults/hooks/shellhooks/hooks/hooks.go:381-393`, `internal/plugins/defaults/hooks/shellhooks/hooks/folders.go:211`, `internal/profile/acts.go:328-336`, `internal/profile/acts.go:517-533`
- **Origin:** staged
- **Change:** `Stop` calls `Registrant.Evict(cfg, name, true)`, which deletes `r.profiles[name]`, flushes and drops the run-record page, and closes the profile's webhook client.
- **Defect:**
  - Profile Stop does not mean the profile goes away. `act` calls Stop and then resumes when new work appeared (`acts.go:527-533`). A follower process calls Stop on every peer announcement (`acts.go:333`) and resumes if the peer cancels.
  - `r.profiles[name]` is the only home of state that cannot be rebuilt from disk:
    - `launched`: approvals made by `Accept` when the allowlist could not be written (`hooks.go:353-356`).
    - `held` and `taken`: launch-accepted and auto-accepted folder digests (`folders.go:211`).
    - `wired`: the hooks kept registered while the allowlist is unreadable or the events config is malformed. `Hooks` documents that broken edits must not disarm guards (`hooks.go:181-182`).
  - After any cancelled rename, delete or overwrite, or any peer operation, those approvals are gone. Hooks that ran stop running. A guard hook kept alive through a broken edit is unregistered, because `wire(..., complete=false)` starts from an empty `wired`.
- **Trace:** rename refused because a run started → `act` → `Registry.Stop` (`acts.go:518`) → `profileHost.Stop` → `Evict` → `delete(r.profiles, name)` (`hooks.go:387`) → `resume` → next `Hooks(cfg)` → `state(name)` builds an empty profile → `allowed` without `launched` → hooks skipped with "is not in ... and will not run".
- **Fix:**
  - Split `Evict` in `hooks/hooks.go` into two methods:
    - `Flush(cfg, name)` stops the run book timer and saves pending records (`book.evict(path, true)`), and keeps `r.profiles[name]` and the webhook client.
    - `Forget(cfg, name)` drops `r.profiles[name]`, drops the book page without saving, and evicts the client.
  - In `profile.go`, `Stop` calls `Flush`, `Delete` calls `Forget`, and `Move` calls the rename path from F2-03.
  - Remove the `cfg != nil` guard in `Evict`. `profileHost` always passes `registries.Config`.
  - Add a `hooks` test: accept a hook with an unwritable allowlist, call `profileHost.Stop`, then `Hooks(cfg)`, and assert the hook is still returned.
- **Confidence:** Confirmed

<a id="t156"></a>
### T156 · Medium · Shell hooks Move keeps nothing; hook folder approvals are keyed by absolute folder path and digest, so every profile hook folder silently stops running after a rename

- **Status:** open
- **Source:** F2-03 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/shellhooks/profile.go:28-31`, `internal/plugins/defaults/hooks/shellhooks/hooks/folders.go:92-95`, `internal/plugins/defaults/hooks/shellhooks/hooks/folders.go:208-212`, `internal/plugins/defaults/hooks/shellhooks/hooks/folders.go:245-257`, `internal/plugins/defaults/hooks/shellhooks/folders/folders.go:345-364`, `internal/plugins/defaults/hooks/shellhooks/hooks/runs.go:205-222`
- **Origin:** staged (new Mover), pre-existing keying reached by it
- **Change:** `Move(old, _)` evicts the old name without saving and returns no lines.
- **Defect:**
  - Profile hook folders live under `<profile dir>/hooks` (`roots`, `folders.go:93`).
  - Approvals in the allowlist are keyed by the absolute `f.Dir` (`recordFolder`, `folders.go:246`). The digest also hashes absolute file paths (`sealed`, `folders/folders.go:353`, `:363`).
  - After a rename, `list.folders[f.Dir]` misses for every profile folder (`folders.go:209`), so `Allowed` is false. Folder hooks, including blocking guards, stop running with no notice.
  - `Move` also drops the old name's in-memory `launched`, `held` and `taken` consents instead of carrying them to the new name. Run records written between Stop and the move are dropped, because the move calls `book.evict(..., false)`.
- **Trace:** `/profile rename a b` → `Profiles.Rename` → `Registry.Move` (`remove.go:169`) → `profileHost.Move` → `Evict(cfg, "a", false)`. Next turn in `b` → `folderHooks` → `Folders` → `list.folders["<b>/hooks/x"]` empty → hook not wired.
- **Fix:**
  1. Make folder digests independent of where the folder lives. In `sealed`, hash `filepath.ToSlash(rel)` for any file inside `dir`, and keep absolute paths only for files outside it.
  2. Add `Registrant.Rename(cfg, old, renamed string) ([]string, error)` and call it from `profileHost.Move`. It does three things:
     - Rewrites the renamed profile's allowlist (`Allowlist(cfg.In(renamed))`) with `r.update`. Every `approvals[].folder` under `<old dir>/hooks` is re-rooted under `<new dir>/hooks`.
     - Moves `r.profiles[old]` to `r.profiles[renamed]`, re-rooting the `held` and `taken` keys the same way, and clears `list` and `found`.
     - Saves any pending page of the old runs file into `runsFile(cfg.In(renamed))`.
  3. Return a summary line "Kept approvals for N hook folders." when N > 0.
  4. Add tests:
     - A `folders` test: copying a folder to a new parent keeps its digest.
     - A `hooks` test: approve a profile folder, call `Rename`, and assert `Folders(cfg.In(renamed))` reports it `Allowed`.
- **Confidence:** Confirmed

<a id="t157"></a>
### T157 · Medium · Disk cleanup Move migrates no tracked entries; everything tracked inside the old profile folder is dropped on the next sweep and never cleaned

- **Status:** open
- **Source:** F2-04 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/diskcleanup/profile.go:24-26`, `internal/plugins/defaults/hooks/diskcleanup/cleanup/cleanup.go:52-68`, `internal/plugins/defaults/hooks/diskcleanup/cleanup/cleanup.go:146-165`, `internal/plugins/defaults/hooks/diskcleanup/cleanup/rules.go:89-128`, `internal/plugins/defaults/hooks/diskcleanup/cleanup/run.go:94-99`
- **Origin:** staged (new Mover), pre-existing record format reached by it
- **Change:** `Move(old, _)` only calls `Evict(old)`.
- **Defect:**
  - `Entry.Path` and `Entry.Root` store absolute resolved paths. For profile-rooted entries, `Root` is the old profile folder.
  - After a rename, `inside` (`rules.go:115-128`) sees that `root` no longer equals `profileDir(cfg)`. It falls to the session branch, which needs `fsx.IsDir(root)`, and the old folder is gone. `judge` then marks the entry `Drop` "outside allowed cleanup directories" (`run.go:97-98`), and `sweep` removes it from tracking. The temporary files inside the renamed profile are never deleted.
  - The mend record (`mended[old]`) is dropped instead of moved to the new name, so `/doctor` and status no longer report the repair.
- **Trace:** `/profile rename` → `Registry.Move` → `profileHost.Move` → `Evict`. Next scheduled `Run` for the new name → `Plan` → `judge` → `inside` false → `Drop` → `sweep` deletes the entry (`run.go:221`).
- **Fix:**
  - Add `Cleanup.Rename(ctx, old, renamed string) ([]string, error)`:
    - Compute `was := filepath.Join(fsx.Resolved(filepath.Dir(c.config.ProfileDir(renamed))), old)` and `now := profileDir(c.config.In(renamed))`.
    - Under `c.change(ctx, c.config.In(renamed), ...)`, rewrite every entry whose `Root == was`: set `Root = now` and `Path = filepath.Join(now, rel)` where `rel` is relative to `was`.
    - Move `mended[old]` to `mended[renamed]`, then call `Evict(old)`.
    - Return "Kept N tracked cleanup paths." when N > 0.
  - `profileHost.Move` calls `Rename`.
  - Add a `cleanup` test: track a file in profile `a`, rename the folder to `b`, call `Rename`, and assert `Plan(cfg.In("b"))` reports the item as `Keep` or `Auto`, not `Drop`.
- **Confidence:** Confirmed

<a id="t158"></a>
### T158 · Medium · Loops treat a profile-move halt as a user stop: the loop is paused for good and a heartbeat counts the halted wakeup

- **Status:** open
- **Source:** F2-05 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/loops/server/loops.go:452-478`, `internal/plugins/defaults/automation/loops/server/loops.go:511-516`, `internal/runner/lifecycle.go:403-425`, `internal/runner/run.go:256-260`, `internal/plugins/defaults/agents/rooms/turns/run.go:605`, `internal/plugins/defaults/automation/kanban/dispatch/classify.go:58`
- **Origin:** staged (the halt branches were edited), defect in the edited condition
- **Change:**
  - The heartbeat branch now unclaims a run halted by `HaltShutdown` or `HaltPaused`.
  - The loop branch rewinds `Fired` for those halts.
- **Defect:**
  - `Runner.Stop` and `Runner.Delete` stop live runs with `HaltProfile` (`lifecycle.go:424`). A rename, an overwrite, or a peer-followed operation therefore halts every in-flight wakeup with `HaltProfile`.
  - The condition lists only shutdown and pause. A halted loop wakeup reaches `complete`, which pauses the loop with "Wakeup was stopped." (`loops.go:514-515`). After the rename the user must run `/loop resume`.
  - A halted heartbeat is settled and counted, with `Last = now`.
  - Rooms and kanban already treat `HaltProfile` as a cut that does not count.
- **Trace:** `/profile rename` → `Registry.Stop` → `Runner.Stop` → `halt` → `run.stop(HaltProfile, ...)` → the run ends → `Loops.ended` → not `Unstarted`, already started → the halt condition is false → `complete` → `run.State == Stopped` → `Status = paused`.
- **Fix:**
  - In both branches of `ended` (`loops.go:456`, `:467`), test `slices.Contains([]string{runner.HaltShutdown, runner.HaltPaused, runner.HaltProfile}, run.Reply.Halt)`. Put that set in one package-level helper `uncounted(halt string) bool` used by both branches.
  - In the loop branch, replace the hand-written `Fired--`/`settle` with `loop.unclaim()` followed by `loop.Next = time.Now()`, so `Last` also rewinds to `Prior` as it does for heartbeats.
  - Update the comment above the loop branch to name the profile move.
  - Add a `server` test that ends a claimed loop wakeup with `Reply.Halt = runner.HaltProfile`, and assert `Status == active` and that `Fired` is unchanged.
- **Confidence:** Confirmed

<a id="t159"></a>
### T159 · Medium · Batches that another process halted for automatic resume or left cut are not picked up by the owning process until an unrelated wake (F1-02 pattern)

- **Status:** open
- **Source:** F2-06 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/batch/server/batches.go:123-160`, `internal/plugins/defaults/automation/batch/server/batches.go:163-205`, `internal/runner/pause.go:60-75`, `internal/plugins/defaults/automation/loops/server/loops.go:88`, `internal/plugins/defaults/automation/cron/server/ticker.go:24`
- **Origin:** staged (`Start` gained the `Shifted` wake), pre-existing missing watch reached by it
- **Change:** The recovery loop now also wakes on `host.Shifted()` and runs `takeUp`.
- **Defect:**
  - The batches service has no `Claims`, so a terminal process runs batches too. When that process exits, `Start` halts its batches with `Resume = true` ("will resume automatically when icebath restarts"). A batch cut by a crash is left as `Cut`.
  - Only the profile owner's `takeUp` resumes them, through `Starting()`. Its loop sets the 30 s `sweep` timer only when `pending()` was true at its last pass. If the other process started its batch after that pass, the owner sleeps with no timer.
  - Nothing closes `Shifted` for a `state.json` another process wrote, because batches never call `Runner.Watch` (loops and cron do). The batch waits for an unrelated shift.
  - While another process runs a batch, `pending()` stays true (`State == Running && going == nil`), so the owner also polls every 30 s for the whole run.
- **Trace:** terminal runs `/batch start` → `spawn` → the terminal exits → `Start` shutdown → `r.halt` (`batches.go:156`) writes `Stopped/Resume`. The owner's `Start` is blocked in `select` with `tick == nil` → no wake.
- **Fix:**
  - In `Batches.Start`, before the loop, call `b.host.Watch(b.stateFiles)` once, guarded by a `sync.Once` field.
  - `stateFiles` returns `filepath.Join(Folder(cfg), name, stateFile)` for every batch folder of every profile in `b.host.Starting()`, plus each `Folder(cfg)` itself so new batches are seen.
  - Drop the `record.State == Running && b.going(...) == nil` case from `pending()`. The watch now covers another process finishing.
  - Add a test: run `Start` with a runner that owns the profile, write a `Stopped` record with `Resume: true` from outside, and assert the batch becomes `Running` without calling `wake`.
- **Confidence:** Confirmed

<a id="t160"></a>
### T160 · Medium · Disk cleanup ignores the pause contract: the turn-end sweep runs while paused on an unscoped goroutine, and an active sweep is not halted when "Stop active work" is on (A2-01 pattern)

- **Status:** open
- **Source:** F2-07 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/diskcleanup/hooks/hooks.go:249-272`, `internal/plugins/defaults/hooks/diskcleanup/pause.go:8-17`, `internal/plugins/defaults/hooks/diskcleanup/runner/runner.go:41`, `internal/pause/pause.go:539-546`
- **Origin:** pre-existing, reached by the change (the new profile facet touches the same sweep)
- **Change:** none in these lines. The pause hold says "Any due cleanup will run once the pause is lifted."
- **Defect:**
  - `points.ended` starts `go func()` with `context.Background()` and a 10-minute timeout. It never checks the pause, so a turn that ends during a pause deletes files right away, against the hold's own wording and the pause contract.
  - The goroutine is not cancelled on shutdown (RULES §2.3).
  - The plugin registers no `pause.Halter`, so with "Stop active work" on, a sweep already deleting files keeps going after the pause begins.
- **Trace:**
  - `/pause` → `Pause.acting` → `Halter.Halt` for registrants only (`pause.go:539-546`), and disk cleanup has none.
  - A turn ends during the pause → `points.ended` → `Cleanup.Run(BySessionEnd)` → deletion.
- **Fix:**
  - Hand the runner host to the hooks facet: `hooks.Register(registries.Hooks, tidy, registries.Tools, registries.Runner)`. In `ended`, return when `runs.Host().Held(cfg.Profile()) != ""`.
  - Run the sweep on the `Cleanup` root context from F2-01.
  - Give the `held` type in `diskcleanup/pause.go` a `Halt(ctx, stop pause.Stop) int` that calls `Cleanup.Halt` for `stop.Profile`, or for every running profile when the stop is global, and returns how many it stopped.
  - Add a test: with a held profile, `ended` performs no `Run`.
- **Confidence:** Confirmed

<a id="t161"></a>
### T161 · Medium · The cron tick loop sleeps on one uncapped monotonic timer, so a suspend or a forward clock step fires jobs late by the time lost

- **Status:** open
- **Source:** F2-08 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/cron/server/ticker.go:26-54`, `internal/plugins/defaults/automation/cron/server/ticker.go:73-131`, `internal/status/report/reporter.go:42-44`, `internal/status/report/reporter.go:185-195`
- **Origin:** pre-existing, reached by the change (`ticker.go` edited)
- **Change:** `scheduledAt` now returns a poll time for a held due job.
- **Defect:**
  - With the built-in clock and no dispatch hold, `idle` returns `time.Until(earliest)` with no cap (`ticker.go:126-130`). The loop waits on one `time.NewTimer`.
  - Go timers run on the monotonic clock, which stops while the machine sleeps on Linux and macOS. The repo says so itself at `reporter.go:42-43`.
  - A 09:00 job armed at 08:00 on a laptop that sleeps from 08:30 to 10:00 fires at about 10:30. A forward wall-clock step has the same effect. Only an unrelated file shift or poke wakes the loop sooner.
- **Trace:** `ticking` → `idle` → `t = time.NewTimer(wait)` → `select` on timer only → late `tick` → `due` books the run as late. With catch-up off, a run past grace is skipped (`scheduler.go:339-347`).
- **Fix:**
  - In `idle`, cap every non-zero wait at a new `wallCheck = time.Minute` constant: `wait = min(wait, wallCheck)` when `earliest` is non-zero.
  - In `ticking`, record `time.Now()` before the wait. After it, compute the wall-minus-monotonic gain (`now.Round(0).Sub(start.Round(0)) - now.Sub(start)`). When the gain is 5 s or more, log at Info that the machine resumed, so the late run is explained.
  - Add a test for `idle` returning at most `wallCheck` for a job hours away.
- **Confidence:** Confirmed

<a id="t162"></a>
### T162 · Medium · Langfuse traces hold per-profile queued spans with no profile facet; spans queued before a rename are discarded, and a deleted profile's entries linger

- **Status:** open
- **Source:** F2-09 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/langfuse/traces/traces.go:99-124`, `internal/plugins/defaults/hooks/langfuse/traces/export.go:139-146`, `internal/plugins/defaults/hooks/langfuse/traces/export.go:440-465`, `internal/plugins/defaults/hooks/langfuse/runner.go:8-11`
- **Origin:** pre-existing, reached by the change (the brief's "which other plugins need the facet")
- **Change:** none. Of the plugins in this partition that hold per-profile state or background work, this is the one that got no facet. Kanban and cron already had one. Loops, delivery and security guidance hold nothing that a rename or delete affects.
- **Defect:**
  - `Traces` keys `waiting`, `batches` and `counts` by profile name. After a rename, `send(old)` reads `t.config.In(old)`. That profile no longer exists, so `target.On` is false and `discard(old)` drops every observation queued before the rename (`export.go:141-145`).
  - On delete, the entries for the deleted name stay in memory until the next pass discards them, and `counts` keeps them forever.
  - At shutdown, `spool` skips batches whose profile config is gone.
- **Trace:** `/profile rename a b` → no Langfuse registrant → next `pass` → `send("a")` → `Of(cfg.In("a")).On == false` → `discard("a")`.
- **Fix:** Give `*traces.Traces` the full set of facets:
  - Make it a runner Stopper: `Stop(profile)` calls `t.send(ctx, profile, true)` with `context.WithTimeout(t.runs.Context(), lastSend)`, so pending spans leave while the profile's keys still exist.
  - Add a profile registrant in `langfuse/profile.go`:
    - `Move(old, renamed)` re-keys `waiting`, `batches`, `counts` and every open `turn.profile` from old to renamed under `t.mu`.
    - `Delete(name)` drops all four and subtracts their spans from `held`.
  - Wire it from `langfuse.go`.
  - Add a `traces` test: queue an observation for `a`, call `Move("a","b")`, and assert `t.waiting["b"]` holds it.
- **Confidence:** Confirmed

<a id="t163"></a>
### T163 · Medium · Shell hook stdout and stderr are buffered without a bound

- **Status:** open
- **Source:** F2-10 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/shellhooks/hooks/run.go:192-229`, `internal/plugins/defaults/hooks/shellhooks/config/config.go:29-30`
- **Origin:** pre-existing, reached by the change (the brief asks for the output bound; `hooks.go` and `runs.go` changed)
- **Change:** none
- **Defect:**
  - `exec` copies both pipes into `bytes.Buffer` with `io.Copy` and no limit (`run.go:196-197`), for up to `MaxHookTimeout` (300 s).
  - A hook, or a program it runs, that writes without stopping can exhaust the server's memory. The whole output is also stored in `Run` and sent over RPC by test runs.
  - The rest of the brief's checklist is sound:
    - The command is split with `strs.Shell` into argv. No shell runs it, and event data reaches the hook only as JSON on stdin.
    - The environment comes from `terminal.ChildEnv`.
    - Timeout and cancellation kill the whole process tree (`reap`).
    - Results can block, modify arguments, approve, inject context, or rewrite chat text only through the parsed directive.
    - Webhook targets use `web.Client`, which applies the private, metadata and blocklist checks at connect time and follows no redirects.
- **Trace:** event → `callback` → `once` → `spawn` → `exec` → `io.Copy(&stdout, outR)`.
- **Fix:**
  - Add `outputLimit = 1 << 20` in `run.go`. Copy each pipe through a writer that keeps the first `outputLimit` bytes and discards the rest while draining.
  - Record `Truncated bool` on `Run`. `evaluate` treats truncated stdout as a non-JSON reply, which fails closed for `fail_closed` hooks.
  - Show "Output was cut at 1 MB." in `app/test.go` `runLines`.
  - Add a test that runs `head -c 3000000 /dev/zero` and asserts `len(Stdout) == outputLimit` and `Truncated`.
- **Confidence:** Confirmed

<a id="t164"></a>
### T164 · Medium · Command runner buffers output without bound and any output resets the timeout, so a chatty hung command never ends

- **Status:** open
- **Source:** C1-04 (Speech core)
- **Files:** `internal/speech/command.go:283-304`, `internal/speech/command.go:352-373`, `internal/speech/config/defaults.go:123`, `internal/speech/config/defaults.go:151`
- **Origin:** pre-existing, reached by the change (new `ShellTemplate` entry point)
- **Change:** `runShell` was split out of `Shell` and gained `argEnv`. The loop is unchanged.
- **Defect:** `output.Write` appends to an unbounded `bytes.Buffer` for both stdout and stderr. Every write pokes the loop, which resets the timer (`command.go:362-369`). A TTS/STT program that hangs while printing progress or retry lines is never killed, and its output grows memory until the process dies. The timeout setting copy says "Command timeout.", but the code treats it as an idle timeout. STT parses stdout as the transcript (`service.go:332`), so a megabyte-scale stdout is also passed whole to `parseTranscriptOutput`.
- **Trace:** `service.go:314` `ShellTemplate` → `command.go:318` `runShell` → `command.go:335-336` unbounded writers → `command.go:362` poke resets the timer → effectively no timeout.
- **Fix:**
  1. Give `output` a cap: keep the first `speech.BodyCap` bytes of stdout, and keep stderr as a 64 KiB ring of the newest bytes.
  2. When stdout passes its cap, `KillTree` and return an `*ExitError` whose Detail says the output exceeded the limit.
  3. Add an absolute deadline of `timeout` × 10 next to the idle timer, kill the tree when it fires, and return `TimeoutError` with a new field `Total bool` so the caller's message can say which limit fired.
  4. Change both timeout settings' `About` to "Time the command may run without output." and add `Help` that states the absolute limit.
  5. Add tests that a `yes`-style command is killed by the absolute limit and that stdout is capped.
- **Confidence:** Confirmed

<a id="t165"></a>
### T165 · Medium · Resident cache keeps a model loaded across an unload, hands one caller's cancellation to all waiters, and cannot be cancelled

- **Status:** open
- **Source:** C1-05 (Speech core)
- **Files:** `internal/speech/resident.go:37-49`, `internal/speech/resident.go:52-119`, `internal/speech/resident.go:150-166`, `internal/plugins/defaults/speech/piper/service/service.go:92-104`, `internal/plugins/defaults/speech/kittentts/service/service.go:112-133`, `internal/speech/tts.go:828-845`
- **Origin:** staged
- **Change:** `Resident` gained singleflight loading (`loading` map), reference-counted entries, `Acquire`, `Evict` and a deferred-close `Clear`.
- **Defect:**
  1. **Unload during a load.** `Clear` (called by the voices' `Release` from `Speech.release`, `tts.go:832-845`) empties `held` but ignores `loading`. A load in flight completes at `resident.go:87-100` into the fresh map, so the model stays resident after the unload that was meant to free it (for example after keep-warm expiry while a warm-up load is running).
  2. **Foreign cancellation.** Piper's loader calls `sherpa.Load(ctx, …)` with the leader's `ctx` (`piper/service/service.go:94`), and `Load` downloads the native library under that ctx (`sherpa.go:127`). When the leader is cancelled (barge-in, tool abort), every waiter at `resident.go:63-68` gets the leader's `context canceled` even though its own request is alive.
  3. **No cancellation for waiters.** Waiters block on `<-wait.done` with no context, so a request made while an engine is loading cannot be abandoned.
  4. **Panic wedges the key.** A panic in `load()` skips `delete(r.loading, key)` and `close(flight.done)`, so every later `Acquire` for that key blocks forever.
  5. **Dead, unsafe API.** `Load` and `Get` have no production caller (only `Acquire` is used) and hand out a model whose reference was already released, which `Evict` or `Clear` can close under the caller.
- **Trace:** TTS idle → `tts.go:828` `release` → `piper.Release` → `resident.go:150` `Clear` while `resident.go:78` `load()` runs in another request → `resident.go:99` `r.held[key] = e` → model stays loaded.
- **Fix:**
  1. Change the signature to `Acquire(ctx context.Context, key string, load func(context.Context) (T, error))`.
  2. The leader runs `load(context.WithoutCancel(ctx))` under `defer` cleanup that deletes the flight and closes `done` on every path, including a panic, which it re-raises after cleanup.
  3. Waiters `select` on `wait.done` and `ctx.Done()` and return `ctx.Err()` on cancellation. When `wait.err` is a context error and the waiter's own ctx is live, they retry by looping.
  4. Add a `generation int` to `Resident`. `Clear` increments it and marks pending flights stale. The leader compares generations after `load` and, if stale, closes the model in the background and returns it unattached with a no-op release, so it never enters `held`.
  5. Delete `Load` and `Get`.
  6. Update both plugin call sites to pass `ctx` and a `func(ctx context.Context)` loader.
  7. Move and extend the tests into `internal/speech/resident_test.go`: Clear during load, waiter cancellation, leader cancellation not propagating, and panic recovery.
- **Confidence:** Confirmed

<a id="t168"></a>
### T168 · Medium · Live STT session loop busy-polls every 20 ms

- **Status:** open
- **Source:** C1-08 (Speech core)
- **Files:** `internal/speech/live.go:312-376`, `internal/speech/live.go:378-406`
- **Origin:** pre-existing, reached by the change (the new `waitReadyAt` deadline relies on the poll)
- **Change:** The loop gained a "provider never became ready" deadline. `drain` keeps the backlog instead of dropping it when input ends before ready.
- **Defect:** Each iteration calls the non-blocking `drain` and then waits at most 20 ms (`live.go:372`). The loop wakes 50 times a second for the whole session, audio is batched with up to 20 ms extra latency, and both deadlines (`endedAt`, `waitReadyAt`) are checked only on those ticks. RULES §2.3 bans this pattern.
- **Trace:** `Socketed` → `live.go:236` `run` → `socket` → `loop` → `live.go:372` `time.After(20ms)` every iteration.
- **Fix:** Rewrite `loop` around one `select`:
  1. Cases: `s.audio` (send, or append to backlog while `!wire.Ready()`), `s.ended` (set a local so the case is disabled, then End if ready and the channel is drained), `socket.messages` (event, then flush the backlog on ready, then End if input ended), `s.done`, `s.ctx.Done()`, and one `time.Timer` armed for `FinishTimeout` when input ends, firing "provider never became ready" or "never finalized" depending on readiness.
  2. Delete `drain`'s non-blocking polling. Keep `TestLiveSessionPreservesBacklogWhenAudioEndsBeforeReady` (moved per C1-10) and add a test that the session ends at `FinishTimeout` with a fake server that never sends ready.
- **Confidence:** Confirmed

<a id="t169"></a>
### T169 · Medium · Voice-mode wake re-arm after a settings change does not wait for its own lock release and reports another terminal as the owner

- **Status:** open
- **Source:** C1-09 (Speech core)
- **Files:** `internal/speech/voice/wake.go:950-971`, `internal/speech/voice/wake.go:281-323`, `internal/speech/voice/wake.go:1025-1037`
- **Origin:** staged
- **Change:** `StartWake` compares `wakeSpec`. On a mismatch it calls `StopWake()`, which now runs `closeAnd(l.release)`, then `fsx.TryLock` on `wake-word.lock`.
- **Defect:** `closeAnd` releases the lock synchronously only when the reader loop ends within `end()`'s two `haltJoin` waits (`wake.go:338-358`). Otherwise it releases from a goroutine after the loop exits. `fsx.TryLock` opens a new descriptor (`pkg/fsx/lock.go:34-49`) and conflicts with the old flock still held by this process. `StartWake` then returns `WakeOwned` with "Another icebath terminal is already listening for the wake word.", which is false, and the wake word stays off. `Host.Arm` waits for its `after` callback (`host.go:229-240`). `Mode` does not.
- **Trace:** settings change → `StartWake` `wake.go:954` spec differs → `wake.go:962` `StopWake` → `wake.go:1035` `closeAnd` → `wake.go:316-322` asynchronous release → `wake.go:966` `TryLock` fails → `wake.go:971` `WakeOwned`.
- **Fix:**
  1. Change `StopWake` into `stopWake() <-chan struct{}`, which returns a channel closed by `closeAnd`'s `after` once `l.release()` has run. The public `StopWake` keeps its signature by calling it and returning without waiting.
  2. In `StartWake`'s mismatch branch, wait on that channel with `startTimeout` and return `WakeStart{Reason: WakeUnavailable, Hint: "The previous wake word listener is still shutting down. Try again in a moment."}` on timeout.
  3. Add a `wake_test.go` case with a fake hotword and a detector whose loop is held past `haltJoin`.
- **Confidence:** Confirmed

<a id="t171"></a>
### T171 · Medium · Resident Python worker requests cannot be cancelled, and Close deadlocks behind a hung request

- **Status:** open
- **Source:** C1-11 (Speech core)
- **Files:** `internal/speech/worker.go:84-124`, `internal/plugins/defaults/speech/kittentts/service/service.go:140-160`, `internal/speech/resident.go:121-129`
- **Origin:** pre-existing, reached by the change (the resident cache now keeps a `*Worker` alive across requests and closes it on Evict/Clear)
- **Change:** KittenTTS holds a Worker through `Resident.Acquire` and calls `Evict` after an `Ask` failure.
- **Defect:** `Worker.Ask` holds `w.mu` across a blocking `ReadBytes('\n')` with no context or deadline. A hung Python process blocks the TTS request forever, and every concurrent request queues on `w.mu`. `Close` also takes `w.mu`, so `Evict`/`Clear` → `go model.Close()` (`resident.go:127`) waits forever and the process is never killed. A worker that crashed while idle is found only by the next request, which fails and evicts without retrying.
- **Trace:** TTS → `kittentts synthesize` `service.go:152` `w.Ask` → `worker.go:97` `ReadBytes` blocks → request hangs; idle release → `resident.go:162` `go model.Close()` → `worker.go:106` `w.mu.Lock()` blocks.
- **Fix:**
  1. Change `Ask` to `Ask(ctx context.Context, request, reply any) error`. Run the write and read on a goroutine and `select` on its result and `ctx.Done()`. On cancellation, kill the process (`w.cmd.Process.Kill()`), mark the worker dead and return `ctx.Err()`.
  2. `Close` no longer takes `w.mu` before signalling. It sets an atomic `closed`, closes stdin, kills after 5 s, and only then waits on `mu`.
  3. Add `Alive() bool`, backed by a `done` channel closed by a `cmd.Wait` goroutine started in `Job.Worker`.
  4. In `Resident.Acquire`'s cached path, an entry whose model implements `interface{ Alive() bool }` and reports false is evicted and reloaded transparently.
  5. Update kittentts to pass `ctx`.
  6. Add worker tests with a script that sleeps forever.
- **Confidence:** Confirmed

<a id="t173"></a>
### T173 · Medium · `safety.go` has no caller-policy API: four bool predicates and a client hard-wired to the web setting, so callers that need another policy fall back to string checks or plain transports

- **Status:** open
- **Source:** C2-02 (Speech plugins and web)
- **Files:** `internal/web/safety.go:415-437`, `internal/web/safety.go:480-522`, `internal/web/safety.go:567-670`, `internal/web/floor.go:19-61`, `internal/generation/cache.go:196-208`, `internal/plugins/defaults/tools/browser/tools/steps.go:1268-1294`, `internal/plugins/defaults/tools/camofox/tools/policy.go:161-169`, `internal/plugins/defaults/tools/browser/tools/urlpolicy.go:157-189`, `internal/plugins/defaults/webbackends/firecrawl/web/web.go:142-203`
- **Origin:** staged (adds `SafeRemote`, a fourth predicate); pre-existing shape reached by the change
- **Change:** `SafeRemote(cfg, raw, private)` was added beside `SafeURL`, `SafeFor` and `SafeDirect`. All four return `bool` and differ only in where the private flag comes from and whether an unresolved name passes. The dial-time guard (`shielded` → `vetted`) still reads `cfg.GetBool(webconfig.PrivateURLs)` itself (safety.go:495, 622), and the redirect check calls `SafeURL` (safety.go:665).
- **Defect:** Only callers whose policy is exactly "the web tool's private setting" get the dial-time guarantee. No guarded client exists for any other policy, so those callers check, then dial in a separate step. The callers, by what they get:
  - Dial-time guarded (`web.Client`/`web.Direct`, policy = web setting): `internal/api/content.go:244`, `internal/acp/content.go:145`, `internal/gateway/media.go:91`, `internal/generation/source.go:113`, `internal/generation/cache.go:207` (foreign hosts), `internal/extensions/{packs.go:245,signed.go:104,presence.go:80,catalog.go:291,serve.go:376}`, `internal/sessions/server/portable.go:183`, `internal/trajectories/{save.go:202,security/security.go:84}`, `internal/web/request.go:112` (`Configured`, used by ddgs, firecrawl and parallel for cross-origin hops), `memory/retaindb/memory/memory.go:184`, `hooks/shellhooks/hooks/webhooks.go:337`, `skills/skills/skills/hub.go:146` (with string pre-checks at :398, :444), `automation/batch/server/dataset.go:236`, `automation/kanban/{tools/attach.go:168,dispatch/attempt.go:370}`, `automation/cron/server/script.go:88`, `agents/agent/server/delegate_child.go:1141`, `companions/pet/store/store.go:529`, `companions/widgets/service/service.go:414`, `tools/web/tools/extract.go:209`, `tools/vision/tools/source.go:239`, `platforms/a2a/gateway/gateway.go:275` (`Direct`, checked with `SafeDirect` at security.go:238), and the browser `http_get` cloud branch (`steps.go:1268`).
  - String or DNS check only, then a plain transport dials (rebinding gap): generation's own-origin download (`cache.go:198-201`, `AlwaysBlocked` + `httpx.Transport`) and the browser `http_get` local branch (`steps.go:1284-1294`, E4-02).
  - String check only, because another process fetches and no dial happens here: camofox `navigationPolicy` (`SafeRemote`); browser `policyError`/`urlPrivate` (`SafeFor`); firecrawl `SafeURL` on URLs sent to Firecrawl; `tools/web/tools/{reader.go:31,tools.go:221}` before a remote backend fetch; `tools/web/tools/cache.go:201` on a cached page's final URL; the ddgs redirect check (`ddgs/web/browser.go:62`). The OpenAI speech plugin uses `web.Private` only to classify a base URL for key routing (C2-01).
  The predicates also return no reason, so each caller invents its own refusal text (`BlockedPrivate`, "failed the SSRF safety check", camofox's own messages). E4-02 asks for a `Guarded(…, private)` client and E4-04 for a `Navigation(…)` check. Both need the same policy value inside `vetted`, `connectIPs`, `directTarget`, `proxiedTarget`, the `proxyOnlyConn` decision and the redirect check, and `safety.go` has no such value.
- **Trace:** `generation.Job.Download` (cache.go:167) → `own` → `web.AlwaysBlocked(current)` (lookup #1, floor.go:50) → `http.Client{Transport: httpx.Transport(...)}` (cache.go:201) → dial resolves again (lookup #2) → a name that answers public first and `169.254.169.254` second reaches the metadata service.
- **Fix:** In `safety.go`, add one policy type and make every check and client take it:
  1. `type Policy struct { Private bool; Remote bool }` (`Private`: allow private/internal addresses, metadata stays refused; `Remote`: another process resolves the name, so a name this host cannot resolve passes). `func WebPolicy(cfg *config.Config) Policy { return Policy{Private: cfg.GetBool(webconfig.PrivateURLs)} }`.
  2. `type Refusal struct { Reason, Message string }` and `func Judge(cfg *config.Config, raw string, p Policy) *Refusal`, built from the body of `permitted`, returning the specific reason (scheme, ambiguity text, metadata host, or `refusal()` text with the address) instead of `false`. `unresolved` becomes `p.Remote || httpx.Proxied(cfg.Getenv)`.
  3. `func Guarded(cfg *config.Config, timeout time.Duration, follow bool, p Policy) *http.Client` and `func GuardedDirect(…)`: today's `shielded`, with `p` threaded into `vetted(ctx, cfg, host, scheme, proxied, p.Private)`, `connectIPs`, `directTarget`, `proxiedTarget`, the `proxyOnlyConn` condition at safety.go:622 (`!p.Private`) and the redirect check (`Judge(cfg, target, p) != nil` in place of `SafeURL`).
  4. Keep `SafeURL(cfg, raw)` = `Judge(cfg, raw, WebPolicy(cfg)) == nil`, `Client` = `Guarded(cfg, …, WebPolicy(cfg))` and `Direct` = `GuardedDirect(cfg, …, WebPolicy(cfg))`. Delete `SafeFor`, `SafeDirect` and `SafeRemote`, and move their callers to `Judge`: `a2a/gateway/security.go:238` → `Judge(cfg, address, Policy{Private: WebPolicy(cfg).Private, Remote: true}) == nil`; camofox `policy.go:169` → `Judge(s.cfg, raw, web.Policy{Remote: true})`; browser `urlpolicy.go:160,189` → `Judge` with the route's policy (E4-04 step 2).
  5. Replace the plain transport in `generation/cache.go:201` with `web.Guarded(j.Config, f.Timeout, false, web.Policy{Private: true})`, so the service's own origin keeps private access while the metadata floor is enforced on the dialed address. The browser `http_get` local branch uses the same call (E4-02).
  6. Tests in `safety_test.go`: `Guarded` with `Private: true` refuses a dial to `169.254.169.254` and allows `10.0.0.1`; `Judge` returns distinct reasons for scheme, userinfo, metadata host and private address; `Remote: true` passes an unresolvable name, and `Remote: false` with no proxy refuses it.
- **Confidence:** Confirmed

<a id="t174"></a>
### T174 · Medium · The private-address guard lets site-local IPv6 (`fec0::/10`) through, and the metadata floor does not unwrap IPv4-compatible or local-use NAT64 IPv6

- **Status:** open
- **Source:** C2-03 (Speech plugins and web)
- **Files:** `internal/web/safety.go:56-64`, `internal/web/safety.go:78-86`, `internal/web/safety.go:115-123`, `internal/web/safety.go:135-145`
- **Origin:** pre-existing, reached by the change (every new `directTarget`/`proxiedTarget` verdict goes through `refusal` → `blockedIP`)
- **Change:** `directTarget` and `checkRequestURL` route NO_PROXY and proxied targets through `vetted`, so `blockedIP` now decides those paths too.
- **Defect:** `reserved` (safety.go:121-122) treats every address with `a[0] == 0xfe && a[1]&0x80 != 0` as routable. That is `fe80::/9`, which covers both link-local `fe80::/10` and site-local `fec0::/10`. `special6` (safety.go:61-62) lists only `fe80::/10`, so `fec0::1` is not `private`, `reserved`, `shared` or multicast, and is outside `2001::/23`: `blockedIP(fec0::1)` is false. `http://[fec0::1]/`, and any name that resolves to a site-local address, passes `SafeURL`, `connectIPs`, `directTarget` and `proxiedTarget` with private URLs off. Separately, `reached` (safety.go:79-86) unwraps only IPv4-mapped (`Unmap`), IPv4-translated (`::ffff:0:0:0/96`) and well-known NAT64 (`64:ff9b::/96`) addresses. With private URLs on, `metadata()` (safety.go:136-139) does not recognize the IPv4-compatible form `[::a9fe:a9fe]` (= `::169.254.169.254`) or the local-use NAT64 form `[64:ff9b:1::a9fe:a9fe]` as metadata, so the always-on floor depends on how the host routes those forms.
- **What the guard refuses today:** In the URL string: non-HTTP(S) schemes, control characters, an authority not introduced by `//`, a backslash in the authority, NFKC-delimiter hosts, IPvFuture literals and bracketed IPv4. Userinfo, percent-encoding, whitespace and bad ports are refused only in `permitted`, not in the floor or the transport-side `checkRequestURL`. In the host: the metadata names (`metadata.google.internal`, `metadata.goog`); trailing dots (`bare`); decimal, octal, hex and shortened IPv4 (`literal` → `lenientIPv4`, floor.go:87-126). Zone identifiers are stripped before judging (`literal`, `lookup`). By address: `0/8`, `10/8`, `127/8`, `169.254/16`, `172.16/12`, `192.168/16`, `192.0.0/24` (except `.9` and `.10`), `192.0.2/24`, `192.88.99.2`, `198.18/15`, `198.51.100/24`, `203.0.113/24`, `240/4`, `100.64/10`, multicast, `::`, `::1`, `fc00::/7`, `fe80::/10`, `2001::/23`, `2001:db8::/32`, `2002::/16`, `3fff::/20`, `5f00::/16`, `100::/64`, `64:ff9b:1::/48`, and every IPv6 address outside `2000::/3`, `fc00::/7`, `fe80::/9` and `ff00::/8`. The metadata IPs `169.254.169.254`, `169.254.170.2`, `169.254.169.253`, `100.100.100.200` and `fd00:ec2::254` are refused always. The checks run on the URL string (`permitted`, `AlwaysBlocked`), on the resolved addresses (`permitted`, `vetted`), on the dialed address (`shielded.DialContext` → `connectIPs`, which dials only vetted IPs), on proxied targets before the proxy is used (`proxiedTarget`), and on every redirect hop (`CheckRedirect` → `SafeURL` plus the dial check).
- **Trace:** `web_extract` → `extract.go:201` `SafeURL` → `permitted` → `refusal` → `blockedIP(fec0::1)` false → `web.Client` dial → `connectIPs` → `vetted` → `refusal` false → connect to `[fec0::1]:80`.
- **Fix:** In `safety.go`, add `"fec0::/10"` to `special6` and to `undeclarable` (so a fake-IP range cannot cover it either). In `reached`, also unwrap IPv4-compatible addresses: when `ip.Is6()`, the first 12 bytes are zero, and the address is not `::` or `::1`, return `netip.AddrFrom4([4]byte(a[12:16]))`. Unwrap `64:ff9b:1::/96` the same way as `nat64`, by adding `localNat64 = netip.MustParsePrefix("64:ff9b:1::/96")` beside it. Add a table test to `safety_test.go`: `refusal(cfg, ip, false)` refuses `fec0::1`, `::a00:1` (IPv4-compatible `10.0.0.1`) and `64:ff9b:1::a00:1`, and `refusal(cfg, ip, true)` refuses `::a9fe:a9fe` and `64:ff9b:1::a9fe:a9fe` as metadata.
- **Confidence:** Confirmed

<a id="t175"></a>
### T175 · Medium · With the key proxy on, a Docker sandbox still has direct network access, so anything that ignores the proxy variables bypasses the allowlist and the blocked networks

- **Status:** open
- **Source:** C2-04 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/terminals/docker/terminal/egress.go:47-86`, `internal/plugins/defaults/terminals/docker/terminal/args.go:127-135`, `internal/plugins/defaults/terminals/docker/config/defaults.go:20-21`, `internal/plugins/defaults/egress/ironproxy/terminal/proxy.go:467-475`, `internal/plugins/defaults/egress/ironproxy/terminal/proxy.go:556-571`, `internal/plugins/defaults/egress/ironproxy/config/defaults.go:17-36`
- **Origin:** pre-existing, reached by the change (the change widens `DefaultDeny`, which applies only to proxied traffic)
- **Change:** `DefaultDeny` gained `0.0.0.0/8`, `::/128`, NAT64 and `240.0.0.0/4`, and the proxy now also reserves port+2 for its management API.
- **Defect:** The proxy reaches a sandbox only through environment variables (`HTTPS_PROXY`, `HTTP_PROXY`, CA paths, egress.go:68-73) and `--add-host host.docker.internal:host-gateway`. The container stays on Docker's default bridge network (Network defaults to on, config/defaults.go:20-21). The only alternative is `--network=none` (args.go:127-128), which also cuts the sandbox off from the proxy. A tool that ignores the proxy variables (`curl --noproxy '*'`, raw sockets, Go or Rust clients without proxy support, DNS) reaches the internet and the host's LAN directly, bypassing the proxy's domain allowlist (`transforms.allowlist`, proxy.go:566-567) and `upstream_deny_cidrs`. `Required` only refuses conflicting flags (egress.go:210-257). The setting copy promises to "Route sandbox traffic through a proxy" (defaults.go:17), which holds only for clients that honor the proxy variables.
- **Trace:** `terminal` tool in a Docker sandbox → `docker run` on the default network (args.go) → `curl --noproxy '*' http://192.168.1.1/` → host bridge NAT → the LAN host answers, and iron-proxy never sees the request.
- **Fix:** Add a proxy-only network mode, used whenever the key proxy is enabled and `Required` is on:
  1. In the Docker terminal plugin, create (once per engine, idempotently) a user-defined network `icebath-egress` with `docker network create --internal --subnet <a free /24, validated the way bridgeAddress validates> --gateway <its .1>`. Start sandboxes with `--network icebath-egress` instead of the default bridge, and point the proxy variables at the gateway address instead of `host.docker.internal`.
  2. In `ironproxy/terminal`, make `defaultListen` bind the tunnel and plain listeners to that network's gateway address on Linux (read with `docker network inspect icebath-egress`), so the host-side proxy is the only endpoint the internal network can reach.
  3. On Docker Desktop (macOS, Windows), where the host is reached through the VM, start a forwarder container attached to both `icebath-egress` and the default bridge that relays the two proxy ports to `host.docker.internal`, and point the variables at its name. When the forwarder cannot start and `Required` is on, refuse sandbox start with a message that says why.
  4. `egress.checkExtra` keeps refusing `--network` flags, and `args.go` treats proxy-only as a third mode beside on and none.
  5. Tests: the args builder emits `--network icebath-egress` and gateway-based proxy variables when the proxy is required, and keeps today's flags when the proxy is off.
- **Confidence:** Confirmed that the sandbox has direct network access. The internal-network design still has to be validated on each Docker engine while implementing.

<a id="t176"></a>
### T176 · Medium · Generation responses, base64 images, video content and local image inputs are read into memory without a size cap

- **Status:** open
- **Source:** C2-05 (Speech plugins and web)
- **Files:** `internal/generation/http.go:95`, `internal/generation/http.go:146-174`, `internal/generation/openai.go:144-149`, `internal/generation/openai.go:243`, `internal/generation/cache.go:88-106`, `internal/generation/source.go:93-102`, `internal/generation/source.go:117-124`, `internal/plugins/defaults/generators/xai/generate/videos.go:482`, `internal/plugins/defaults/generators/openrouter/generate/videos.go:445`, `internal/plugins/defaults/generators/deepinfra/generate/calls.go:259-262`, `internal/plugins/defaults/generators/openai/generate/codex.go:275-283`
- **Origin:** pre-existing, reached by the change (`Idle` was rewritten; FAL and Codex replies gained a 64 MiB cap in the same change set, but the shared path did not)
- **Change:** `Idle` gained a timeout flag, `Post` maps its deadline to a timeout failure, and the FAL (`queue.go:329-335`) and Codex reads gained `maxReplyBytes`/`maxCodexReplyBytes`.
- **Defect:** `Idle` appends every chunk to a `bytes.Buffer` with no limit. It backs `generation.Post` (xAI, Krea, and OpenRouter images and chat), `OpenAI.send` (OpenAI, DeepInfra and every OpenAI-compatible images endpoint), xAI `sendWithHeaders` and OpenRouter `request`. Through `OpenAI.send` it also backs `OpenAI.Content`, which downloads a whole generated video into memory before `Job.Save` writes it (`deepinfra/calls.go:259-262`). `Job.Unpack` and `Job.Save` write base64 image data without checking `stores[kind].max`, though `Download` enforces 25 MB for images and 200 MB for videos (cache.go:46-52, 280-288). `Job.Local` reads any local file whole (`os.ReadFile`, source.go:101), while URL inputs stop at `maxSource` (50 MB). `Job.Fetch` reads up to 50 MB of the body before it looks at the status (source.go:118-124). A misbehaving or hostile OpenAI-compatible base URL, or a mistaken local path to a large file, exhausts memory.
- **Trace:** `video_generate` → DeepInfra `makeVideo` → `client.Content` (openai.go:148) → `send` → `attempt` → `Idle(response.Body, 600s, cancel)` (openai.go:243) → unbounded buffer → `job.Save` (no cap).
- **Fix:**
  1. Change `Idle` to `Idle(r io.Reader, limit time.Duration, most int64, cancel context.CancelFunc) ([]byte, error)`. It stops once `out.Len() > most` and returns a typed `*TooLarge{Most int64}` error (`"The response exceeded the %d MB limit."`). Export `MaxReply = 64 << 20` and `MaxVideo = stores[Video].max`.
  2. `Post` and `OpenAI.attempt` pass `MaxReply`. `OpenAI.Content` passes `MaxVideo` (add a `most` parameter to `send`/`attempt`; JSON calls pass `MaxReply`). xAI `videos.go:482` and OpenRouter `videos.go:445` pass `generation.MaxReply`. Delete the private `maxReplyBytes` (FAL) and `maxCodexReplyBytes` (Codex) constants and use `generation.MaxReply`.
  3. `Job.Save` refuses `int64(len(data)) > stores[kind].max` with the same text `keep` uses. This covers `Unpack` and `Picture`.
  4. `Job.Local` stats the file first, refuses sizes above `maxSource` with `"Image input file exceeds the 50MB cap: <path>"`, and then reads through `io.LimitReader`.
  5. `Job.Fetch` checks the status before reading the body, and drains at most 64 KiB of an error body.
  6. Tests in `http_test.go`: `Idle` over a reader longer than `most` returns `*TooLarge`; `Post` against a stub streaming 65 MiB fails with that error; `Save` above the image cap fails and leaves no file.
- **Confidence:** Confirmed

<a id="t177"></a>
### T177 · Medium · FAL: a job that hits the 30-minute wait keeps running and billing, permanent errors such as the size limit are retried ten times, and the key check queries a hardcoded `fal-ai/ping` endpoint

- **Status:** open
- **Source:** C2-06 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/generators/fal/generate/queue.go:170-219`, `internal/plugins/defaults/generators/fal/generate/queue.go:234-242`, `internal/plugins/defaults/generators/fal/generate/queue.go:255-282`, `internal/plugins/defaults/generators/fal/generate/queue.go:329-335`, `internal/plugins/defaults/generators/fal/generate/probe.go:18-22`, `internal/plugins/defaults/generators/fal/doctor/doctor.go:25`, `internal/plugins/defaults/generators/fal/generate/images.go:229-242`
- **Origin:** staged
- **Change:** `wait` gained `maxWait` (30 min) and a per-poll `pollTimeout`, `attempt` gained a 64 MiB reply cap, and the key check moved from the public model listing to the authenticated pricing endpoint. Its `endpoint_id` is the configured image model, else the video model, else `"fal-ai/ping"`.
- **Defect:**
  1. When `waitCtx` expires, `wait` returns `"FAL job timed out after 30m0s"` (queue.go:179-181, 214-215) but never sends the cancel request. `stopped` cancels only when the caller's `ctx` has ended (queue.go:235-237). The queued or running job completes and is billed, and nothing collects the result. The error is also not `context.DeadlineExceeded`, so `failed` (images.go:238) reports it as `api_error` rather than `timeout`, and its text is not a sentence.
  2. `send` retries whenever `err != nil && ctx.Err() == nil` (queue.go:258). The new size-limit error, an `http.NewRequest` error and a JSON-shape error are all permanent, yet each is retried `maxRetries` (10) times with backoff. An oversize reply is downloaded 11 times (up to 704 MiB).
  3. `"fal-ai/ping"` is an endpoint ID written into code (RULES §3.1). With default settings, both model settings are empty, which means "first model in FAL's listing" (config.go:14-15), so the doctor's live check always asks pricing for that literal. If FAL answers 404 for an unknown endpoint, a valid key is reported as "Could not verify the FAL key". The doctor comment still says the check "asks FAL's model listing" (doctor.go:25).
- **Trace:** `video_generate` → `makeVideo` → `submitted` → `run` → `h.wait(ctx)` → 30 minutes pass → `waitCtx.Done()` → the error is returned without a `PUT cancel_url` → the job finishes on FAL and is charged.
- **Fix:**
  1. In `wait`, on every exit where `waitCtx.Err() != nil && ctx.Err() == nil`, send the cancel the way `stopped` does. Extract `func (h *handle) abandon(ctx context.Context)`, which PUTs `h.cancelling` under `context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)`, and have `stopped` call it too. Then return `fmt.Errorf("FAL did not finish the job within %s, so it was canceled: %w", maxWait, context.DeadlineExceeded)`, so `failed` and `makeVideo` classify it as `timeout`.
  2. In `attempt`, return a `permanent` error type for the size cap and for request-construction errors. In `send`, retry a transport error only when it is not `permanent` and is neither a JSON nor a URL error. Add a `queue_test.go` case: a stub that answers 65 MiB is requested once.
  3. In `probe.go`, drop the literal. Resolve the endpoint the way generation does: the configured image model, else the configured video model, else `imageDefault(ctx, cfg)` (images.go:36-38, the first text-to-image endpoint generation uses as the automatic model). When that returns "" (the listing could not be read), return an error, so the doctor reports "Could not reach FAL". Fix the doctor comment to name the pricing request. Add a `probe_test.go` case that the pricing request carries the listing's first model when no model is configured.
- **Confidence:** Confirmed for 1, 2 and the literal. Plausible for the 404 answer: settle it by calling `GET https://api.fal.ai/v1/models/pricing?endpoint_id=fal-ai/ping` with a valid key.

<a id="t178"></a>
### T178 · Medium · `image_generate` silently honors an undeclared `model` argument that overrides the configured model, while the same call reports `model` as not a parameter; video, the RPC and the schema never offer it

- **Status:** open
- **Source:** C2-07 (Speech plugins and web)
- **Files:** `internal/generation/draw.go:33-38`, `internal/generation/arguments.go:14`, `internal/plugins/defaults/tools/generate/tools/schema.go:57-101`, `internal/plugins/defaults/tools/generate/tools/tools.go:238-247`, `internal/plugins/defaults/tools/generate/tools/tools.go:421`, `internal/plugins/defaults/tools/generate/server/generate.go:76`, `internal/tools/args.go:62-71`, `proto/icebath/plugins/generate/v1/generate.proto:129-140`
- **Origin:** staged
- **Change:** `Draw` now takes `request.Model`, else `given["model"]`, else the service's configured model.
- **Defect:** `imageSchemaFor` never declares `model`, and `Properties()` drops it as a shared name, so the model is never told the parameter exists. If a model sends `model` anyway, `checkArgs` lets the call run but records it as a stray (`args.go:62-71`). The tool result then tells the model that `model` is not a parameter, although `Draw` used it to switch the paid image model away from the one the user configured. The tool builds `request` with an empty `Model` (`tools.go:238`), so no caller ever sets `request.Model`. The RPC passes `given == nil` (`generate.go:76`) and `GenerateRequest` has no model field, so clients cannot pick a model at all. `video_generate` always uses the configured model (`tools.go:421`) and ignores `model`. `Draw`'s own doc comment says it runs "the same way for the model tool and for clients", but it behaves differently for each.
- **Trace:** model → `image_generate {prompt, model:"vendor/model-b"}` → `checkArgs` records `model` as a stray → `tools.go:247` `Draw(ctx, job, request, args)` → `draw.go:33` sets `request.Model = "vendor/model-b"` → `service.Images.Generate` bills that model → the result envelope lists `model` as an unknown parameter.
- **Fix:** Make the override a declared, validated parameter on every path:
  1. In `schema.go`, `imageSchemaFor` and the video schema builder add `"model": tools.Property("string", "Model ID for this call only, from the service's model list. Omit to use the configured model.")`.
  2. In `Draw`, take `given["model"]` only when it is a non-empty string. When the service has a model listing (`generation.Listed` through the service's listing, where present), refuse an ID that is not listed with a `Refusal` that names the configured model. `request.Model` keeps precedence.
  3. In the `tools.go` video path, set `request.Model` from `args["model"]` with the same validation before falling back to `service.Model(cfg, generation.Video)`.
  4. Add `string model = 6;` to `GenerateRequest` in `generate.proto` (regenerate `pkg/gen`), and pass `generation.ImageRequest{…, Model: strings.TrimSpace(request.GetModel())}` at `generate.go:76`.
  5. Tests: `Draw` with `given{"model":"model-b"}` sends `model-b` and the result names it; an unlisted ID is refused; `checkArgs` no longer reports `model` as a stray for `image_generate`.
- **Confidence:** Confirmed

<a id="t179"></a>
### T179 · Medium · whisper.cpp runs its templates through a private formatter and `strs.Shell`, diverging from the core command templates: Windows paths in a custom template are mangled, `${VAR}` aborts the run, and bundled paths containing braces break

- **Status:** open
- **Source:** C2-08 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/speech/whispercpp/service/service.go:82-86`, `internal/plugins/defaults/speech/whispercpp/service/service.go:111-136`, `internal/plugins/defaults/speech/whispercpp/service/service.go:143-210`, `internal/plugins/defaults/speech/whispercpp/service/service.go:273-283`, `pkg/strs/shell.go:11-69`, `internal/speech/command.go:204-270`, `internal/plugins/defaults/speech/whispercpp/service/format_test.go`
- **Origin:** staged (`format` gained quote-aware escaping and `quoteForShell`); pre-existing execution model, reached by the change
- **Change:** Placeholder values are no longer pre-quoted. `format` tracks quote state and escapes each value for the quote it lands in, ready for `strs.Shell` to tokenize.
- **Defect:** The commands plugin and the core run user templates through `Job.ShellTemplate`: a platform shell runs them, values are bound as `__ICEBATH_ARG_N` environment variables, and `${name}` is left alone. whisper.cpp's custom `LocalCommand` template instead goes through `format`, then `strs.Shell` (POSIX word splitting, no shell), then `speech.Run` as argv. The same user template therefore behaves differently in the two plugins:
  1. On Windows, a template such as `C:\whisper\main.exe -f {input_path}` loses its backslashes, because `strs.Shell` treats an unquoted `\` as an escape (shell.go:45-46), which gives `C:whispermain.exe`.
  2. `format` reads `${HOME}`, or any `$`-brace text, as the placeholder `{HOME}`, and the run fails with `missing placeholder: HOME`.
  3. Pipes, redirects and `&&` become literal arguments.

  Separately, `managed` and the PATH template write the binary, weights and VAD paths into the template text itself (service.go:83-85, 132), so `format` reads any `{` or `}` in those paths as a placeholder or collapses it.
- **Trace:** STT provider `local_command` → `transcribe` → `run` → `template` returns `c.own` → `format` → `strs.Shell(line)` → `speech.Run(ctx, argv, …)`.
- **Fix:** In `run`, call `job.ShellTemplate(ctx, template, values, deadline, nil, "stt-command")` for `c.own`, the core path the commands plugin uses, and keep the transcript glob. For the bundled and PATH runners, build the argv slice directly in Go and call `speech.Run` with it, so no path is ever parsed as template text. The bundled form is `[]string{binary, "-m", weights, "-f", audio, "-l", language, "-t", "4", …, "-of", filepath.Join(output, "transcript"), "--vad", "-vm", vad, "-vsd", "500"}`; the PATH form adds `--model` only when a model is set. Delete `format`, `quoteForShell` and `missingError`. Replace `format_test.go` with tests that:
  1. The bundled argv keeps a weights path containing spaces, quotes and `{x}` as one argument.
  2. A custom template with `${HOME}` and a quoted path runs through `ShellTemplate`, and the placeholder values reach the command unchanged. Use a template that writes `{input_path}` to `{output_dir}/transcript.txt`.
- **Confidence:** Confirmed

<a id="t180"></a>
### T180 · Medium · `DefaultDeny` blocks the whole NAT64 prefix, which on DNS64 networks blocks every IPv4-only destination, and it is a second, diverging copy of the address classes `internal/web` refuses

- **Status:** open
- **Source:** C2-09 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/egress/ironproxy/config/config.go:20-22`, `internal/plugins/defaults/egress/ironproxy/terminal/proxy.go:87-88`, `internal/plugins/defaults/egress/ironproxy/terminal/proxy.go:536-540`, `internal/web/safety.go:56-64`, `internal/web/safety.go:92-113`
- **Origin:** staged
- **Change:** Added `0.0.0.0/8`, `::/128`, `64:ff9b::/96`, `64:ff9b:1::/48` and `240.0.0.0/4`.
- **Defect:** On an IPv6-only host with DNS64, every IPv4-only name resolves to `64:ff9b::a.b.c.d`. With `64:ff9b::/96` in `upstream_deny_cidrs`, the proxy then refuses every IPv4-only API host the sandbox uses. `internal/web` instead unwraps NAT64 and judges the embedded IPv4 address (`reached`, safety.go:79-86). The list also misses classes that `internal/web` refuses: `192.0.0.0/24`, `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, multicast `224.0.0.0/4` and `ff00::/8`, `2002::/16` (6to4, which embeds private IPv4), `fec0::/10`, `2001::/23` and `2001:db8::/32`. `DefaultDenyCIDRs` (proxy.go:87-88) is the same slice under a second name.
- **Trace:** `/proxy` setup → `turn.setup` → plan `DenyCIDRs` from the setting default → `config()` writes `upstream_deny_cidrs` (proxy.go:563) → iron-proxy resolves `api.ipv4-only.example` to `64:ff9b::…` → denied.
- **Fix:** Export the address classes from `internal/web`:
  - `func Unroutable() []netip.Prefix`: the IPv4 blocks behind `private`, `shared` and `reserved`, plus `special6` (including C2-03's `fec0::/10`).
  - `func Embedded(prefix netip.Prefix) []netip.Prefix`: each IPv4 block mapped into the NAT64 well-known and local-use prefixes (for example `64:ff9b::a00:0/104` for `10.0.0.0/8`).

  Build `DefaultDeny` from `web.Unroutable()`, plus `web.Embedded` for both NAT64 prefixes and the 6to4 form (`2002:a00::/24` for `10/8`, and so on), formatted with `prefix.String()`, in place of the whole `/96` and `/48`. Delete `DefaultDenyCIDRs` and use `ironconfig.DefaultDeny`. Add a `config_test.go` asserting that `64:ff9b::808:808` (8.8.8.8) is not covered, and that `64:ff9b::a00:1` and `2002:a00:1::` are.
- **Confidence:** Confirmed for the list contents. Plausible for the DNS64 impact: settle it by running iron-proxy with the default list on a DNS64 resolver and fetching an IPv4-only host.

<a id="t181"></a>
### T181 · Medium · A bare `data:` SSE frame now fails chat-completions streams

- **Status:** open
- **Source:** C3-04 (Transports and providers)
- **Files:** `internal/transport/sse.go:28`, `internal/transport/sse.go:90-92`, `internal/plugins/defaults/transports/chatcompletions/transport/stream.go:93-101`, `internal/transport/refusal_test.go:396-399`
- **Origin:** staged
- **Change:** `Frame.HasData` is new, and `Empty()` is now false for a frame whose only field is an empty `data:`. Chat completions skips frames with `!f.HasData`.
- **Defect:** A keepalive `data:\n\n` (or `data: \n\n`) used to be `Empty()` and was skipped. Now it passes the `Empty`/`HasData` gate and reaches `strings.TrimSpace(f.Data) == ""`, which returns `transport.FrameError("")`. That fails the whole stream. `codexresponses` (`transport.go:872-875`) and `gemininative` (`transport.go:769-773`) skip empty data, and Anthropic skips it when no event is named (`stream.go:210-213`). Chat completions is now the only transport that dies on it. The new test asserts the parser behaviour but no consumer behaviour.
- **Trace:** provider SSE `data:\n\n` → `Events.Next` sets `HasData` (`sse.go:91`) → `Watch.Run` → `stream.frame` (`stream.go:93`) → `FrameError` (`stream.go:100`) → `failed` → `refused.Stream`.
- **Fix:** In `chatcompletions/transport/stream.go` `frame`, treat a whitespace-only `f.Data` with an empty or non-error `f.Event` as a keepalive and return `false, false, nil`. Keep `FrameError` only for an `event: error` frame without data. Extend `TestZeroStreamReadTimeoutAndBareDataFrames`, or add a chat-completions stream test, to feed `data:\n\n` between two valid chunks and assert that the stream completes.
- **Confidence:** Confirmed

<a id="t182"></a>
### T182 · Medium · Rotated refresh tokens whose save failed are kept only in one process, in only two providers, one of them through a package global

- **Status:** open
- **Source:** C3-05 (Transports and providers)
- **Files:** `internal/plugins/defaults/modelproviders/anthropic/credentials/credentials.go:27-67`, `internal/plugins/defaults/modelproviders/anthropic/credentials/credentials.go:296-330`, `internal/plugins/defaults/modelproviders/openai/credentials/credentials.go:39-85`, `internal/plugins/defaults/modelproviders/openai/credentials/credentials.go:161-195`, `internal/plugins/defaults/modelproviders/qwenoauth/credentials/credentials.go:232-237`, `internal/plugins/defaults/modelproviders/xai/credentials/oauth.go:109`, `internal/plugins/defaults/modelproviders/minimax/credentials/oauth.go:55`, `internal/credentials/pool.go:1224-1245`
- **Origin:** staged
- **Change:** When `account.Rewrite` fails after a successful refresh, Anthropic now stores the rotated tokens in a package-level `uncommittedRotations` map, and OpenAI stores them in `source.uncommitted`. Later `Credential`/`Due`/`Renew` calls in the same process read them.
- **Defect:**
  - The single-use refresh token is already spent at the server. The new one lives only in this process's memory, so a restart loses it and the account needs a fresh sign-in.
  - Another icebath process takes the same cross-process lock (`pool.hold`), reloads config, and still sees the spent refresh token. Its refresh fails with `invalid_grant`, and `refresh` marks the account `Dead` in the shared ledger (`pool.go:1248-1256`), which also stops the process that holds the valid token.
  - `qwenoauth`, `xai` and `minimax` declare rotating refresh tokens (`Rotates`) and still lose the token on a failed `Rewrite` (`qwenoauth/credentials.go:237`).
  - The Anthropic copy is a package-level mutable global, which RULES.md §4.2 bans.
- **Trace:** `Registry.refresh` (`pool.go:1224`) → `Renew` → token endpoint rotates → `account.Rewrite` error → in-memory map only → other process `refresh` → `config.Load` → `Renew` with the spent token → `invalid_grant` → `saveWith(... Dead)`.
- **Fix:**
  - Move the mechanism into `internal/credentials`. Add a `pending` store on `pool`: a 0600 JSON file under `ProfileDir(profile)/state/pending-rotations.json`, written with `fsx` atomic write while the credential lock from `pool.hold` is held, and keyed by the ledger key from `entry()`.
  - Wrap `Account.Rewrite`: when the save fails for a source that `Rotates`, persist the field map to the pending store before returning the error.
  - In `Registry.refresh`, after `config.Load()` and before `r.Due`, apply any pending fields with `Rewrite`, then delete them from the store on success. In `Registry.Credential`, overlay pending fields onto `account.Fields`, so every source reads them without code of its own.
  - Delete `uncommittedRotation`, `lookupUncommitted`, `saveUncommitted` and `clearUncommitted` from the Anthropic plugin, and `uncommitted`, `effectiveTokens` and the helper methods from the OpenAI plugin. Restore direct `Fields` reads in both.
  - Add a test in `internal/credentials` with a rotating test source whose first `Rewrite` fails. Assert that a second `Registry` on the same profile directory gets the rotated token.
- **Confidence:** Confirmed

<a id="t183"></a>
### T183 · Medium · Gemini progressive function-call arguments are detected but never assembled

- **Status:** open
- **Source:** C3-06 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/gemininative/transport/convert.go:575-585`, `internal/plugins/defaults/transports/gemininative/transport/convert.go:756-792`, `internal/plugins/defaults/transports/gemininative/transport/convert.go:793-799`
- **Origin:** staged
- **Change:** `translate` now tracks `partialArgs` and `willContinue`, keeps a continuing slot across frames, and re-emits full arguments with `replace: true`.
- **Defect:** `callArguments` reads only `fc["args"]`, so a progressive call's `partialArgs` are never merged. The slot is created with `last = "{}"`, and every later frame without `args` re-sends `"{}"`. If the stream finishes with only partial arguments, the call carries `{}`, and the finish mapping turns any slot into `tool_calls` (`convert.go:795-796`), even on `MAX_TOKENS` or while `willContinue` is still true. The agent then runs the tool with empty arguments. Nothing in the tree requests argument streaming (`rg streamFunctionCallArguments` finds nothing), so the code half-implements a protocol feature. No test covers progressive calls or the `replace` path.
- **Trace:** Gemini SSE `functionCall{name, partialArgs:[...], willContinue:true}` → `source.next` → `translate` → `s.of` (`convert.go:675`) → `callArguments` returns `{}` (`convert.go:577`) → `toolCall(..., "{}", replace)` → chat-completions `Feed` with replace (`accumulate.go:165`) → `finishReason` → `tool_calls`.
- **Fix:** Give `slot` a `parsed map[string]any`. In `translate`, when `partialArgs` is present, apply each entry to `sl.parsed`: follow its `jsonPath` (for example `$.a.b[0]`) and set its value field (`stringValue`, `numberValue`, `boolValue`, `nullValue`), concatenating `stringValue` pieces when the entry's own `willContinue` is true. Emit `json.Marshal(sl.parsed)` as the replaced arguments. Treat `args`, when present, as authoritative. In the finish mapping, return `length` when any slot is still `continuing` or `finishReason` is `MAX_TOKENS`, and `tool_calls` only when all slots are closed. Add a request field `toolConfig.functionCallingConfig.streamFunctionCallArguments = true` only when the model's `provider.Facts` lists the capability, and drop it on the provider's refusal through the existing refusal-learning path. Add `stream_test.go` cases for a progressive call over three frames, for a call left open at `MAX_TOKENS`, and for two non-progressive calls with the same name.
- **Confidence:** Confirmed

<a id="t184"></a>
### T184 · Medium · Provider streams and replies are read without any size bound

- **Status:** open
- **Source:** C3-07 (Transports and providers)
- **Files:** `internal/transport/sse.go:37-105`, `internal/plugins/defaults/transports/chatcompletions/transport/transport.go:339-341`, `internal/plugins/defaults/transports/chatcompletions/transport/transport.go:488`, `internal/plugins/defaults/transports/anthropicmessages/transport/stream.go:80-86`, `internal/plugins/defaults/transports/chatcompletions/transport/accumulate.go:168-170`
- **Origin:** pre-existing, reached by the change (the change edits `Events.Next`, `final`, `whole` and both accumulators)
- **Change:** `Events.Next` gained `HasData`. `final` and `whole` gained the embedded-error check and the gzip closer.
- **Defect:** `Events.Next` uses `bufio.Reader.ReadString('\n')` and appends every `data:` line to `data`, with no cap on a line or a frame. `final` and `whole` read the entire body with `io.ReadAll`. The tool-argument builders (`partial[i]`, `parts[slot]`) and the text accumulators grow without limit. A misbehaving endpoint, a relay or a proxy that sends a long run without newlines, or a runaway stream faster than the stale watchdog, grows memory until the process dies. Only error bodies are capped (`ErrorBodyLimit`).
- **Trace:** provider body → `transport.NewEvents(response.Body)` (`chatcompletions/transport.go:312`, `anthropicmessages/transport.go:289`, `codexresponses/transport.go:806`, `gemininative/transport.go:757`) → `Events.Next` `ReadString` (`sse.go:55`) → unbounded string.
- **Fix:**
  - In `internal/transport/sse.go`, add `const LineLimit = 16 << 20` and `FrameLimit = 64 << 20`. Read with `reader.ReadSlice('\n')` in a loop that accumulates up to `LineLimit`, and return a `*StreamError` with status 0 and message "The provider sent a stream line larger than 16 MB, so the reply was stopped." when the line or the summed `data` exceeds its limit.
  - Add `const ReplyLimit = 64 << 20` and use `io.ReadAll(io.LimitReader(reader, ReplyLimit+1))` in `chatcompletions` `final` and `whole`, and in every sibling non-streaming read (`anthropicmessages`, `gemininative` `bounded.go`/`answered`, `bedrockconverse`, `codexresponses`). Fail with a clear sentence when the limit is exceeded.
  - Cap the accumulated tool arguments per call at `FrameLimit` in both accumulators.
  - Add `sse` tests for an over-long line and an over-long frame.
- **Confidence:** Confirmed

<a id="t185"></a>
### T185 · Medium · After a credential recovery, the next client is built without its `prepared` wrapper

- **Status:** open
- **Source:** C3-08 (Transports and providers)
- **Files:** `internal/transport/kept.go:55-69`, `internal/transport/transport.go:141-155`
- **Origin:** pre-existing, reached by the change (the change rewrote this exact swap under a new mutex)
- **Change:** `kept` and `prepared` now guard `client` with a mutex and read it through `current()`.
- **Defect:** `Registry.Client` wraps the made client in `prepared` when the spec has `Prepare` (starting a local server or loading a model), then wraps that in `kept`. On recovery, `kept.Stream` builds the replacement with `k.registry.make(next)`, which does not apply `prepared`. Every later stream through this `kept` skips `spec.Prepare` for the new account, so a local runtime is never started or loaded for it.
- **Trace:** `Registry.Client` (`transport.go:141-148`) → `kept{client: prepared{...}}` → auth failure → `Keeper.Recover` → `k.registry.make(next)` (`kept.go:55`) → `k.client = client` (`kept.go:68`) → next `Stream` calls the raw client.
- **Fix:** Factor the `prepared` wrapping out of `Registry.Client` into `func (r *Registry) wrapped(route provider.Route) (provider.Client, error)`, which returns `make` plus `prepared` when `RouteSpec(route).Prepare != nil`. Call it from `Client` and from `kept.Stream` in place of `make`. Add a test in `internal/transport` with a spec whose `Prepare` counts calls and a `Keeper` that rotates once, and assert that `Prepare` runs for the rotated route.
- **Confidence:** Confirmed

<a id="t186"></a>
### T186 · Medium · An unconfigured Copilot reports a usable credential that always fails

- **Status:** open
- **Source:** C3-09 (Transports and providers)
- **Files:** `internal/plugins/defaults/modelproviders/githubcopilot/credentials/credentials.go:188-192`, `internal/plugins/defaults/modelproviders/githubcopilot/credentials/credentials.go:247-255`, `internal/credentials/credentials.go:75-77`
- **Origin:** staged
- **Change:** With Copilot not configured, `raw` reads only `COPILOT_GITHUB_TOKEN`. For an OAuth (`gho_`/`ghu_`) token, `Credential` now returns `APIKey ""` with a `Token` function that always fails with "Add GitHub Copilot in /providers before exchanging OAuth tokens."
- **Defect:** `Credential.held()` is true whenever `Token != nil`, so the pool, `Limits`, pickers and detection all treat this credential as usable. Every request and every model listing then fails. The credential both claims availability and guarantees failure. The only Copilot-specific variable is an explicit user choice, yet the exchange that would make it work is refused.
- **Trace:** `Registry.Credential` → `source.Credential` (`credentials.go:247`) → `held()` true (`internal/credentials/credentials.go:76`) → `routed` builds `route.Token` (`pool.go:1388`) → `Token()` error on every request.
- **Fix:** Treat a supported token read from `COPILOT_GITHUB_TOKEN` as explicit configuration. Change `chosen(account)` to `account.Name != "" || account.Provider.Settings.Prefix() != "" || fromCopilotVariable(account)`, where `fromCopilotVariable` reports that `raw` resolved the token from `githubcopilotconfig.CopilotTokenEnv`; have `raw` return the variable name it used. Exchange and cache exactly as for a configured account, and delete the always-failing `Token` branch at lines 247-253. `GH_TOKEN`/`GITHUB_TOKEN` stay ignored while Copilot is unconfigured. Add a test that sets `COPILOT_GITHUB_TOKEN=gho_...` against an `httptest` exchange server and asserts that the credential carries the exchanged token.
- **Confidence:** Confirmed

<a id="t187"></a>
### T187 · Medium · `Cooldown.Resets` is persisted and never read

- **Status:** open
- **Source:** C3-10 (Transports and providers)
- **Files:** `internal/credentials/cooldown.go:66-72`, `internal/credentials/cooldown.go:258-278`, `internal/credentials/pool.go:875-883`, `internal/credentials/pool.go:963-972`
- **Origin:** staged
- **Change:** `Cooldown` gained `Resets` (the provider-reported reset, capped at `windowCap`), which `cool` writes.
- **Defect:** Nothing reads `Cooldown.Resets`. `rg '\.Resets\b'` finds only `Status.Resets` and unrelated packages. The ledger stores data that no view, refusal message, `Limits` result or hook ever uses.
- **Trace:** `recover` → `cool` (`cooldown.go:278`) → `saveWith` → ledger JSON; readers `vet` (`pool.go:876`), `refusal` (`pool.go:966`), `Limits` (`cooldown.go:109`) and `benched` (`pool.go:1809`) never touch it.
- **Fix:** Carry it to every reader of a model cooldown:
  - Add `resets time.Time` to `blocked`, filled from `cooldown.Resets` in `vet`.
  - In `refusal`, when `b.cooled && !b.resets.IsZero()`, append " The provider says the limit resets at <local time>." to `why(b)`.
  - Change `Limits.Models` to `map[string]Cooldown`, or add a parallel `Resets map[string]time.Time`, and show the provider's reset in the provider status view that reads `Limits`.
  - Fire the `AccountExhausted` hook from `cool` too, with `Resets` set from `cooldown.Resets` (or `Until` when that is zero) and the model named.
  - Extend `TestAModelBillingQuotaSetsOnlyThatModelAsideUnlessAccountWide` to assert that the refusal text contains the reset.
- **Confidence:** Confirmed

<a id="t188"></a>
### T188 · Medium · ACP agents' permission requests are cancelled outright, and terminal requests are unsupported

- **Status:** open
- **Source:** C3-11 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/acp/transport/session.go:422-447`
- **Origin:** pre-existing, reached by the change (the change reworked this session's error classification and prompt extraction)
- **Change:** `session.call` now classifies refusals through `transport.Refused`. `extract` now parses bare JSON calls with a decoder.
- **Defect:** `Request` answers every `session/request_permission` with `Cancelled: true`, and every `terminal/*` method falls through to `MethodNotFound`. The agent's permission requests never reach the harness's approvals. An ACP agent that can only act through its own tools (edit, shell) cannot do anything, even when the user would approve it, and file writes are refused outright unless `s.writes` is set.
- **Trace:** agent JSON-RPC `session/request_permission` → `acp` connection → `session.Request` (`session.go:425`) → `Cancelled`.
- **Fix:**
  - Route `MethodSessionRequestPermission` through `internal/approvals`. Build an approval request from the ACP `ToolCall` (kind, title, locations, raw input) under the session's profile and platform, and wait for the answer under `ctx`.
  - Map approve-once, always and deny to the agent's offered `PermissionOption` IDs, and keep `Cancelled` only when ctx ends.
  - Implement `terminal/create`, `terminal/output`, `terminal/wait_for_exit`, `terminal/kill` and `terminal/release` on the harness terminal facility, rooted in `s.l.dir` and gated by the same approvals and command guards the harness shell tool uses.
  - Allow `fs/write_text_file` through the same approval instead of a hard refusal.
  - Advertise the `terminal` client capability only when these are wired.
  - Extend `transport_test.go` with a fake agent that requests permission and a terminal, and assert that the approval is consulted.
- **Confidence:** Confirmed

<a id="t189"></a>
### T189 · Medium · One vendor registers several provider types (RULES.md §3.3)

- **Status:** open
- **Source:** C3-12 (Transports and providers)
- **Files:** `internal/plugins/defaults/modelproviders/qwenoauth/config/config.go:4`, `internal/plugins/defaults/modelproviders/qwenoauth/credentials/credentials.go:38`, `internal/plugins/defaults/modelproviders/alibaba/config/config.go:4-10`, `internal/plugins/defaults/modelproviders/githubcopilot/provider/provider.go:20-63`, `internal/plugins/defaults/modelproviders/githubcopilot/credentials/credentials.go:98-133`
- **Origin:** pre-existing, reached by the change (the change edits both credential sources)
- **Change:** The `qwenoauth` and `githubcopilot` credential sources changed their detection rules.
- **Defect:** Alibaba registers `alibaba`, `alibaba-cn`, `alibaba-coding-plan`, `alibaba-coding-plan-cn` and `qwen-oauth`. `qwen-oauth` is a separate registration for the OAuth mechanism, and its own message tells the user to "configure a Qwen API-key provider". GitHub Copilot registers `copilot` (chat completions) and `copilot-acp` (program), each with its own credential source. §3.3 requires one provider type per vendor, with account types for OAuth, API key, program and region.
- **Trace:** `modelproviders.go` registration → `provider.Registry` specs → `/providers` add flow lists each separately → credentials resolve per spec.
- **Fix:**
  - Merge Alibaba into one provider type, `alibaba`. Its account types are `api-key` (DashScope, international or China region chosen by an account field), `coding-plan` (with the same region field) and `qwen-oauth` (the device flow plus Qwen CLI borrowing from `qwenoauth/credentials`). Account fields select the base URL.
  - Merge Copilot into one `copilot` type with account types `sign-in` (token exchange) and `program` (the ACP CLI). Extend `Registry.mode` (`internal/credentials/pool.go:1620`), which today returns `ModeACP` only when `Spec.Mode` is ACP, to return `ModeACP` when the routed account's `Program()` is set.
  - Move each plugin's credential sources under the merged plugin, update `/providers` copy, and delete the extra specs.
  - Google's `gemini`, `codeassist`, `antigravity` and `vertex` carry the same defect and follow the same merge into one `google` type with API-key, Code Assist sign-in, Antigravity sign-in and IAM account types.
- **Confidence:** Confirmed

<a id="t190"></a>
### T190 · Medium · The chat-completions tool-call accumulator can merge two calls, can split one call, and has no tests

- **Status:** open
- **Source:** C3-13 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/chatcompletions/transport/accumulate.go:68-82`, `internal/plugins/defaults/transports/chatcompletions/transport/accumulate.go:136-157`
- **Origin:** staged (the rewrite of `starts` and the `replace` path); pre-existing (slot defaulting)
- **Change:** `starts` now opens a new slot when a new ID arrives on a slot with empty arguments, or with an argument chunk that begins with `{`. A function `replace` flag now overwrites the buffered arguments.
- **Defect:**
  - Merge: `a.slot[index]` defaults to `index`. When index 0 is remapped to slot `max+1`, for example slot 1, a later delta that really uses index 1 maps to slot 1 too and merges into the remapped call.
  - Split: a provider that sends a different `id` on each chunk, with the name and empty arguments first and the arguments next, now has the first argument chunk start a new nameless slot (`emptyArgs` is true), so one call becomes two broken calls.
  - Undocumented contract: `replace` is produced only by `gemininative` (`convert.go:613`).
  - No tests: the package has no tests at all for `Feed`/`starts`/`closed`.
- **Trace:** SSE chunk `delta.tool_calls[]` → `stream.chunk` (`stream.go:398-411`) → `accumulator.Feed` (`accumulate.go:126`) → `starts` → slot choice → `assembled` (`stream.go:469`).
- **Fix:** Keep `slot map[int]int` and add `taken map[int]bool`, which marks every slot already handed out. When an index is first seen, assign `a.next()`, the lowest slot not in `taken`, instead of `index`. In `starts`, drop the `emptyArgs` term when the incoming delta has no name and the current call has a name and no arguments yet: that is the second chunk of the same call. Open a new slot on a new ID only when the name differs, the slot is `closed`, or the chunk opens a fresh object while the current one is closed. Document `replace` on `Feed`. Add `accumulate_test.go` cases for interleaved indexes 0/1, index-0 reuse followed by index 1, rotating per-chunk IDs, a call with no arguments, duplicate IDs, arguments split mid-UTF-8 and mid-escape, and `replace`.
- **Confidence:** Confirmed

<a id="t191"></a>
### T191 · Medium · Transports disagree on whether a truncated or unfinished tool call runs

- **Status:** open
- **Source:** C3-14 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/gemininative/transport/convert.go:793-799`, `internal/plugins/defaults/transports/codexresponses/transport/convert.go:1010`, `internal/plugins/defaults/transports/codexresponses/transport/convert.go:1056-1067`, `internal/plugins/defaults/transports/codexresponses/transport/convert.go:1114-1128`, `internal/plugins/defaults/transports/codexresponses/transport/stream.go:183-185`, `internal/plugins/defaults/transports/codexresponses/transport/stream.go:440-446`
- **Origin:** staged (the custom tool call handling in `stream.go` and the new `exhausted` → `length` case); pre-existing (the `convert.go` precedence)
- **Change:** The Responses assembler now builds `custom_tool_call` items and their `input`. `normalize` maps an `exhausted` reply to `length`, but only after the `len(out.calls) > 0` case.
- **Defect:**
  - `normalize` accepts `custom_tool_call` items whatever their status, while it rejects unfinished `function_call` items. An `in_progress` or `incomplete` custom call is therefore executed.
  - Because `tool_calls` is decided before `exhausted`, a reply cut at `max_output_tokens` that carries calls reports `tool_calls`. Gemini does the same: any slot means `tool_calls`, even on `MAX_TOKENS`. Anthropic, Bedrock and chat completions report `length` in the same situation.
  - `toolCall` passes a custom call's freeform `input` (not JSON) as `ToolCall.Arguments`. The request side never declares a custom tool, so this assembly code cannot be reached by a harness-declared tool.
- **Trace:** Responses SSE `response.incomplete` → `assembler.result` → `normalize` (`convert.go:1010`) → `out.finish = "tool_calls"` (`convert.go:1058`) → agent runs the calls.
- **Fix:**
  - In `normalize`, apply `!unfinished[itemState]` to `custom_tool_call` too. Set `finish = "length"` when `out.exhausted`, whether or not calls are present.
  - In Gemini, return `length` on `MAX_TOKENS` or a continuing slot, and `tool_calls` otherwise.
  - Finish custom tools end to end:
    - When a `tools.Def` declares a single freeform string input, declare it as `{"type":"custom","name":...,"format":{"type":"text"}}` in `request.go`.
    - In `toolCall`, wrap `input` as `{"<param>": input}` for the harness tool.
    - Replay these calls as `custom_tool_call` and `custom_tool_call_output` items, keyed by a carrier field that records the kind.
  - Add `codexresponses` stream tests for an incomplete reply that carries a done `function_call`, and for an `in_progress` custom call.
- **Confidence:** Confirmed

<a id="t192"></a>
### T192 · Medium · Resuming after an external SIGSTOP/SIGCONT no longer restores alt screen, mouse, paste and keyboard modes, and the new `suspended` branch can never run

- **Status:** open
- **Source:** Z1-05 (UI kit)
- **Files:** `pkg/ui/tty/program.go:449-455`, `pkg/ui/tty/program.go:510-525`, `pkg/ui/tty/terminal_unix.go:152-180`, `pkg/ui/tty/terminal_unix.go:205-217`, `pkg/ui/tty/renderer.go:282-287`, `pkg/ui/tty/flush.go:156-160`, `pkg/ui/tty/flush.go:256-270`
- **Origin:** staged
- **Change:** HEAD answered every `tea.ResumeMsg` that reached the filter with `release()` + `reclaim()`. Now the filter runs `release`/`reclaim` only when `p.suspended.CompareAndSwap(true, false)` succeeds and otherwise calls the new `refresh()`, which re-applies raw termios and calls `r.Clear()`.
- **Defect:** (1) `suspended` is true only while `suspend` blocks in `stopGroup` (`terminal_unix.go:168-177`). `suspend` runs on the event loop (from `host.Update` or from the filter itself), and the filter also runs only on the event loop, so no `ResumeMsg` can reach the filter while the flag is set. The `release`/`reclaim` branch at `program.go:450-452` is unreachable, and every filtered `ResumeMsg` (external SIGCONT, `contSignal`, `terminal_unix.go:214-216`) takes `refresh`. (2) `refresh` → `r.Clear()` only sets `repaint` (`renderer.go:282-287`). It leaves `r.entered` and `r.shown` alone, so the next frame neither re-enters the alt screen (`flush.go:158-160`, `enter` at `:256-270`) nor re-emits any terminal mode (`modeDelta` against the unchanged `r.shown`). After `kill -STOP`, whatever the shell or a program run in between did to the terminal (leaving the alt screen, `reset`, turning off mouse reporting, bracketed paste or the kitty keyboard flags) stays undone. The window then paints onto the main screen and loses mouse, paste and keyboard enhancements. HEAD's `release`+`reclaim` re-entered from scratch.
- **Trace:** `kill -STOP <pid>`; shell `fg` → SIGCONT → `terminal_unix.go:136-137` `contSignal` → `conts == 0` → `tea.ResumeMsg` → `program.go:449` CAS fails → `refresh` (`:511-525`) → `r.Clear` → next flush skips `enter` and `modeDelta` emits nothing.
- **Fix:** Delete the `suspended` field (`program.go:62`), its stores (`terminal_unix.go:168`, `:170`, `:177`) and the CAS branch, and handle a filtered `ResumeMsg` with `refresh` only. Add `func (r *Renderer) Reenter()` in `pkg/ui/tty/renderer.go`, which sets `r.entered = false`, `r.shown = nil` and `r.repaint = true` under `r.mu` and calls `r.poke()`, so the next flush runs `enter` (alt screen, autowrap off, handshake) and a full `modeDelta` from nil. Call it from `refresh` in place of `r.Clear()`. Keep `refresh` non-draining, which matches its comment. Add a `pkg/ui/tty` renderer test: render a view with alt screen and mouse mode on, call `Reenter`, flush into an `emu.Emulator`, and assert the output again contains `ansi.SetModeAltScreenSaveCursor` and the mouse mode set sequence.
- **Confidence:** Confirmed

<a id="t193"></a>
### T193 · Medium · Searching a terminal pane's text copies the whole scrollback on the UI loop at every keystroke

- **Status:** open
- **Source:** Z1-06 (UI kit)
- **Files:** `pkg/ui/cards/terminal.go:1891-1903`, `pkg/ui/cards/reader.go:233-249`, `pkg/term/emu/selection.go:113-136`
- **Origin:** staged
- **Change:** `Terminal.ReadAll` used to return the row count and a lazy reader that the background search command called per row. It now calls `Emu.PlainLines()` immediately and returns a closure over the result.
- **Defect:** `Reader.find` calls `s.ReadAll()` synchronously on the UI loop (`reader.go:241`) for every query change. `PlainLines` takes the emulator lock and builds a string for every retained scrollback and screen row (`selection.go:113-136`). With the scrollback the terminal settings allow (tens of thousands of rows), each typed character stalls frames and input on the UI loop and blocks the PTY reader on `e.mu` for the same time. The comment at `terminal.go:1891` still promises an off-loop search.
- **Trace:** leader `v` (`view.start`) on a terminal → `Reader` → typing in the query → `reader.go:233` `find` → `:241` `s.ReadAll()` → `terminal.go:1896` `PlainLines()` (UI loop).
- **Fix:** Change `Searchable` (`pkg/ui/cards/reader.go`) to `ReadAll() func() []string`, which returns a snapshot function that is cheap to create. `Terminal.ReadAll` captures `sess := t.sess` and returns `func() []string { return sess.Emu.PlainLines() }` (or nil when `sess == nil`). `Reader.find` calls that function inside the returned `tea.Cmd`, then runs `matches(q, len(lines), func(i int) string { return lines[i] })` there. Update the interface at `reader.go:42-45` and every implementer of it (grep `ReadAll() (` under `pkg/ui` and `internal`) to the new signature. Add a `pkg/ui/cards` test asserting that `find` does not call the snapshot function before its command runs.
- **Confidence:** Confirmed

<a id="t194"></a>
### T194 · Medium · Joining a tab group into a neighbour nests one `*Tabs` inside another; the inner windows are lost on restore and their sheets are never shown

- **Status:** open
- **Source:** Z1-07 (UI kit)
- **Files:** `pkg/ui/wm/tabs_ops.go:53-91`, `pkg/ui/wm/persist.go:106-119`, `pkg/ui/wm/sheet.go:189-209`, `pkg/ui/wm/tabs_ops.go:217-228`
- **Origin:** pre-existing, reached by the change (the change moved sheets and focus inside `JoinTab`)
- **Change:** `JoinTab` now moves the joining entry's sheets to the target and sets the new group's `focused`.
- **Defect:** `moving := e.card` is appended to the target group as-is (`:63`, `:82`). When the focused tile is itself a tab group, the target gets a `*Tabs` as one of its tabs. `layoutOf` saves the inner group as a tab key `TABS n` (`persist.go:115-116`), no screen's `Reopen` recreates it, and on the next start every window of the inner group is gone. `showing` compares sheets against `g.current()`, which is now the inner `*Tabs`, so sheets of the inner windows never match (`sheet.go:194-204`) and their questions stay hidden. `groupOf(c)` for an inner window returns the outer group, which does not list `c` (`tabs_ops.go:217-228`), so closing or focusing it misbehaves.
- **Trace:** leader `I` (`tabs.join`) on a focused tab group → `JoinTab` → `tabs_ops.go:82` `g.cards = append(g.cards, moving)`.
- **Fix:** In `JoinTab`, when `moving` is a `*Tabs`, append its `cards` instead (in order) and carry its active index. Send `FocusMsg{}` to its active card, move its sheets as already done, and let the emptied group be removed with `ws.remove(e)`. Apply the same flattening wherever a card is added to a group (`OpenTab`, `tabs_ops.go:185`, and `RestoreWorkspace`'s `place`, `persist.go:404-408`). Add a `pkg/ui/wm` test: make a two-tab group, join it into a neighbour, and assert the result is one group with three non-`*Tabs` cards whose saved `Groups` entry lists three card keys.
- **Confidence:** Confirmed

<a id="t195"></a>
### T195 · Medium · Refused default shortcuts and saved shortcuts that fail to apply are only written to the log; `Map.Refused` has no production caller

- **Status:** open
- **Source:** Z1-08 (UI kit)
- **Files:** `pkg/ui/keys/keys.go:139-144`, `pkg/tui/tui.go:748-760`, `pkg/tui/tui.go:675-679`, `pkg/tui/tui.go:1337-1345`
- **Origin:** pre-existing, reached by the change (the change added locking to `Refused`, applies `Refuse` hooks to defaults and parked chords in `Register` at `keys.go:241-246` and `:275-280`, and so creates new refusals)
- **Change:** `Register` now runs the action's `Refuse` predicate on default and parked chords, adding entries to `m.refused` and to its return value.
- **Defect:** A person whose saved shortcut conflicts after an update, or whose default is refused, gets no message. `ready` logs refusals (`tui.go:756-760`), `newModel` and `Add` log failed saved bindings (`:1343`, `:677`), and the binding silently does not apply. `Map.Refused()` exists for this and is only called from `pkg/ui/keys/keys_test.go:25,38`.
- **Trace:** startup → `newModel` → `ready` → `keys.Map.Register` → refusal appended (`keys.go:284`) → `tui.go:757` `log.Warn` → nothing on screen. Saved binding → `tui.go:1342` `bindings.Set` error → `:1343` `log.Warn`.
- **Fix:** Collect the messages on the Kit (`shared.unapplied []string`, each built as `lang.T("%s: %s", action.LabelText(), why)`, with `why` from `Refusal.Why` or the `Set` error stripped of `keys: `) in `ready`, `Add` and `newModel`. In `model.Init` (and in `Kit.Add` for runtime screens), return `m.kit.WM.Toast(lang.T("Some shortcuts were not applied. %s", strings.Join(unapplied, " ")), wm.Warn, wm.DefaultToastTTL)` once when the list is non-empty, then clear it. In the Shortcuts settings page (`internal/app/app/keys.go`), list `kit.Env.Keys.Refused()` entries under the action with their reason, so they stay visible after the toast. Add a `pkg/tui` test: `newModel` with `Options.Keys` binding two actions to the same chord yields a non-empty warning from `Init`.
- **Confidence:** Confirmed

<a id="t196"></a>
### T196 · Medium · Path completion renders raw file names, so control characters and string escape sequences in a name reach the terminal

- **Status:** open
- **Source:** Z1-09 (UI kit)
- **Files:** `pkg/ui/cards/paths.go:99-115`, `pkg/ui/cards/paths.go:196-226`, `pkg/ui/cards/form.go:229-247`, `pkg/ui/cards/form.go:409`, `pkg/ui/tty/frame.go:196-230`, `pkg/ui/tty/frame.go:444-454`, `pkg/ui/tty/flush.go:538-575`
- **Origin:** pre-existing, reached by the change (`readFolder` and `Offers` were rewritten for symlinks and empty bases)
- **Change:** `readFolder` now stats symlink targets, and `Offers` scans `.` for bare words.
- **Defect:** `Offers` sets `Display: name` from `entry.Name()` with no sanitizing (`paths.go:112`). The form puts these strings straight into its completion line (`form.go:240-245`). The frame parser keeps APC, PM and SOS sequences and DCS `$q`/`+q`/`=1s`/`=2s` as "riders" that are written to the terminal (`frame.go:444-454`, `flush.go:538-551`, `:554-575` returns `effect{}` for any non-`G` APC). A file named with `ESC P=1s ESC \` starts synchronized output, which freezes the display until the terminal's timeout. `ESC _Ga=d ESC \` deletes every kitty image, and `ESC P+q… ESC \` makes the terminal type a reply into the input. A newline in a name splits the row and breaks the layout. Any directory the person completes into, such as a cloned repository, can carry such names.
- **Trace:** form field with `Path: PathFile` → Tab → `form.go:409` `Folders.Offers` → `paths.go:112` `Display: name` → `form.go:240-245` → view → `frame.go:226-227` rider → `flush.go` writes it.
- **Fix:** In `Offers`, set `Display: render.CleanLine(name)` and keep `Text` as the real name. Skip entries whose name contains a C0/C1 control or bidi control (check with `term.SanitizeDisplay(name) != name || term.StripToolMetadata(name) != name`), because `field.Clean` would strip them on insert and the completion could never resolve. In `pkg/ui/tty/frame.go` `rideable`, accept only sequences the renderer itself emits: kitty graphics `APC G` placements and transmissions that carry the renderer's own image ids, and the sixel DCS. Treat everything else as non-rideable. Add a `pkg/ui/cards` test with a temp directory holding a file named `"a\x1b_Ga=d\x1b\\b"` and assert that no offer's `Display` contains `\x1b`. Add a `pkg/ui/tty` frame test that a view containing `"\x1bP=1s\x1b\\"` produces no rider.
- **Confidence:** Confirmed

<a id="t197"></a>
### T197 · Medium · Attachment reads check the size with `Stat` and then read the whole path, so a special file means an unbounded read or a blocked worker

- **Status:** open
- **Source:** Z1-10 (UI kit)
- **Files:** `pkg/ui/cards/drop.go:49-75`, `pkg/ui/cards/drop.go:77-98`, `pkg/ui/cards/drop.go:100-119`, `pkg/ui/cards/chips.go:50-104`, `pkg/ui/cards/chips.go:108-125`, `pkg/ui/cards/composer.go:1712-1767`
- **Origin:** staged (`readAttachment` and the `readImage` call in `attach` are new; `inspect` is pre-existing)
- **Change:** `reread`, `loaded` and `attach` now go through `readAttachment`/`readImage` instead of a plain `os.ReadFile`.
- **Defect:** `readAttachment` does `os.Stat` → size check → `os.ReadFile` on the same path (`drop.go:107-117`). `inspect`+`readImage` do the same around `image.DecodeConfig` (`:50-74`, `:82`). Paths come from drafts, history entries and stash files saved earlier (`chips.go:38-47` `recalled` → `reread`). Suppose such a path is later a symlink to `/dev/zero` or `/dev/urandom`, or names a FIFO, which needs only write access to the folder of a file attached earlier, such as `/tmp/shot.png`. `Stat` then reports size 0, the cap passes, and `ReadFile` reads without bound until memory runs out, or `Open`/`DecodeConfig` blocks the worker forever. A regular file that grows between `Stat` and `ReadFile` also slips past the 20 MiB cap.
- **Trace:** history recall → `chips.go:38-47` `recalled` → `reread` → `:68` `readAttachment` → `drop.go:107` `os.Stat` → `:115` `os.ReadFile`.
- **Fix:** In `pkg/ui/cards/drop.go`, add `func openRegular(path string) (*os.File, os.FileInfo, error)`. It opens with `os.Open`, calls `f.Stat()`, rejects `!info.Mode().IsRegular()` with `lang.Errorf("%s is not a regular file.", filepath.Base(path))` and rejects sizes over `maxImage`. Read through `io.ReadAll(io.LimitReader(f, maxImage+1))` and fail when the result exceeds `maxImage`. Use it in `inspect` (decode the config from the same handle, then `Seek(0, 0)`), `readImage` and `readAttachment`, so the size check and the read happen on one descriptor. Add tests in `pkg/ui/cards`: a symlink `x.png` → `/dev/zero` fails fast with the not-regular error, and a 21 MiB regular file is refused by size.
- **Confidence:** Confirmed

<a id="t198"></a>
### T198 · Medium · OSC 52 inside tmux is always wrapped for passthrough, even when tmux drops passthrough, and GNU screen wrapping is never split into chunks

- **Status:** open
- **Source:** Z1-11 (UI kit)
- **Files:** `pkg/ui/clip/clip.go:195-225`, `pkg/ui/clip/clip.go:146-153`, `internal/app/doctor/notify.go:56`
- **Origin:** staged
- **Change:** HEAD wrapped the sequence in tmux passthrough only when `tmux load-buffer` succeeded and emitted plain OSC 52 otherwise. The new `copyWith` always calls `wrapForMultiplexer`, which wraps for tmux whenever `TMUX` is set and wraps for screen as one `ESC P … ESC \` string whenever `STY` is set.
- **Defect:** Sequences are emitted inside a multiplexer only over SSH or when forced (`emitsSequence`, `:148-153`). (1) tmux 3.3 and later default `allow-passthrough` to off, and the doctor only turns it on as a notification fix (`internal/app/doctor/notify.go:56`). With it off, tmux discards the DCS-wrapped sequence. When the buffer load also failed, nothing reaches the outer terminal, whereas HEAD's plain OSC 52 went through tmux's own `set-clipboard` handling. When the load succeeded with `-w`, tmux already forwards the clipboard, and the extra passthrough writes it a second time. (2) GNU screen limits a DCS passthrough string to 768 bytes, so a copy of more than about 500 characters is cut off and the clipboard is not set.
- **Trace:** SSH session inside remote tmux → copy in any card → `clip.Copy` (`:228-236`) → `copyWith` → `:216` `tmuxLoad` → `:224` `wrapForMultiplexer` → `:198-199` passthrough.
- **Fix:** In `copyWith`, when `TMUX` is set: return "" if `tmuxLoad` succeeded with `-w`, because tmux forwards it. Otherwise emit plain OSC 52 (tmux's `set-clipboard` handles it). Add the passthrough form only when `tmux show -gv allow-passthrough` (run once with `start` and cached in a package-level `sync.Once`-guarded value) prints `on` or `all`. When `STY` is set, split the plain sequence into chunks of at most 512 bytes, wrapping each as `"\x1bP" + chunk + "\x1b\\"`. Apply the same rules in `Send` and `Query` (or delete them, see Z1-16). Add `pkg/ui/clip/clip_test.go` cases with a fake `Start` and a fake `Lookup`: tmux with load success returns "", tmux with load failure returns an unwrapped sequence, and screen with a 4 KiB payload returns several DCS chunks, none longer than 516 bytes.
- **Confidence:** Confirmed for the code paths. The tmux and screen limits are documented multiplexer behaviour.

<a id="t199"></a>
### T199 · Medium · `pasted.Unfolded` backtracks without memoization, so a crafted message takes exponential time in the window and in server title generation

- **Status:** open
- **Source:** Z2-04 (App shell and shared packages)
- **Files:** `pkg/pasted/pasted.go:87-174`, `pkg/pasted/pasted.go:144-166`, `internal/plugins/defaults/agents/agent/app/pastes.go:13-18`, `internal/plugins/defaults/agents/agent/server/titles.go:32-36`, `internal/plugins/defaults/agents/agent/server/server.go:414`, `internal/plugins/defaults/agents/agent/server/turn.go:410`
- **Origin:** staged
- **Change:** The greedy left-to-right matcher (31 removed lines) became a recursive `match(i, cur)`. For each label without a character count, it tries every later occurrence of the next literal segment and recurses on each candidate.
- **Defect:** `reads(label, paste)` compares `Label(paste)`, which collapses whitespace, so for an inline label such as `[[ a [1 line] ]]` every split that differs only in leading or trailing whitespace is a candidate. With m such labels separated by `" "` in `shown` and runs of k spaces between the pastes in `sent`, each label has about k candidates. If the last label never matches, every combination is tried: about k^m calls of `reads`, with no state cache. `Shown` is client-supplied (`SendRequest.Shown` → `chipped` → stored as `Message.Shown`, `server.go:414`, `turn.go:410`), so any connected client can store such a message. The terminal then hangs on the UI path that draws it (`pastes.go:18`), and the server burns a goroutine in `titleParts` (`titles.go:36`). The old greedy matcher was linear, but it could not recover from an early wrong split, which is why backtracking was added.
- **Trace:** `AgentService.Send` with crafted `text`/`shown` → `chipped` → message stored with `Shown` → server `title` → `titleParts` → `pasted.Unfolded` → exponential `match`. The window draws the transcript → `drawer.pasted` → `pasted.Unfolded`.
- **Fix:** Memoize failures in `Unfolded`: `failed := map[[2]int]bool{}`. At entry to `match(i, cur)`, return false when `failed[[2]int{i, cur}]`, and set it before every `return false`. That bounds the work to O(labels × len(sent)) states, each scanning once. Also cap labels at 256 (`len(at) > 256` returns `nil, false`). Add a test with 40 inline labels separated by spaces, a `sent` with eight spaces between pastes and a last paste that does not match. Assert `Unfolded` returns false. Without memoization this test does not finish within the default test timeout. Keep the existing cases that motivated backtracking.
- **Confidence:** Confirmed

<a id="t200"></a>
### T200 · Medium · `pasted.Sanitize` lets TAG characters, bidi controls and escape sequences reach the model while every screen strips them

- **Status:** open
- **Source:** Z2-05 (App shell and shared packages)
- **Files:** `pkg/pasted/sanitize.go:75-79`, `pkg/tui/tui.go:1429-1432`, `internal/plugins/defaults/agents/agent/server/server.go:293-295`, `internal/plugins/defaults/agents/agent/app/paint.go:698-700`, `pkg/term/tags.go:13-42`
- **Origin:** pre-existing, reached by the change (the diff edited `Sanitize`)
- **Change:** `Sanitize` now replaces invalid UTF-8 with U+FFFD before stripping paste wrappers and artifacts.
- **Defect:** `Sanitize` is the one cleaning step for text that is typed or pasted on its way to the transcript and the model (`server.go:294`, `queue.go:544`, `sides.go:111`, `subagents.go:763`, `redirect.go:132`, `tui.go:1431`). It removes only bracketed-paste markers and the `~[[e` artifact. TAG characters (U+E0000–E007F), bidi controls, C0/C1 controls and ANSI/OSC sequences pass through unchanged. The transcript draws user text through `safe` (`paint.go:698-700`: `StripToolMetadata(SanitizeDisplay(…))`), so the person never sees them. Text copied from a web page with ASCII-smuggled instructions in TAG characters therefore reaches the model while the screen shows only the visible part. The model obeys text its user never read.
- **Trace:** paste in the window → `tea.PasteMsg` → `pasted.Sanitize` (`tui.go:1431`) → chip/label → `AgentService.Send` → `pasted.Sanitize` (`server.go:294`) → stored and sent to the provider with the hidden characters. The transcript draws through `safe`, which hides them.
- **Fix:** In `Sanitize`, after `StripWrappers`, apply `term.SanitizeDisplay` (drops escape sequences and C0/C1 except TAB and LF, normalizes CR/CRLF) and `term.StripToolMetadata` (TAG characters other than emoji flag sequences, bidi embedding/override/isolate), then `CollapseArtifacts`. Remove U+200B, U+2060–U+2064 and U+FEFF as well, keeping ZWJ and ZWNJ. `pkg/pasted` may import `pkg/term` (both headless). Apply `pasted.Sanitize` to `request.Shown` next to every `request.Text = pasted.Sanitize(...)` in `agent/server` (`server.go`, `queue.go`, `redirect.go`, `subagents.go`), so labels still match the text in `Unfolded`. Add `sanitize_test.go` cases for a TAG-smuggled line, an OSC title sequence, a bidi override and a ZWSP, and one asserting `Sanitize(Sanitize(x)) == Sanitize(x)` on all existing cases.
- **Confidence:** Confirmed

<a id="t201"></a>
### T201 · Medium · `clock.ISO` now refuses offsets that Python's `fromisoformat` reads, and the test was moved to match

- **Status:** open
- **Source:** Z2-06 (App shell and shared packages)
- **Files:** `pkg/clock/clock.go:48-50`, `pkg/clock/clock.go:62-78`, `pkg/clock/clock.go:80-98`, `pkg/clock/clock.go:284-293`, `pkg/clock/clock_test.go:95-115`, `pkg/clock/clock_test.go:143-152`, `/usr/lib/python3.14/_pydatetime.py:409-451`, `/usr/lib/python3.14/_pydatetime.py:493-506`
- **Origin:** staged
- **Change:** `moment` rejects offset hour > 23, minute > 59 or second > 59. A new `validZoneTail` applies the same rule to the Go-layout fallback. The test row `"+05:60" → 00:07:08 UTC, 21600` was deleted, and `+05:60`, `+00:99` and `+05:30:60` were added to `TestISORefusesWhatNeitherReads`.
- **Defect:** `ISO` is documented as "following Python's datetime.fromisoformat rules", and the tests are named for it ("Reads what fromisoformat reads", "Refuses what neither reads"). CPython 3.14 `_parse_hh_mm_ss_ff` does no range check on offset parts, and `_parse_isoformat_time` builds `timedelta(hours, minutes, seconds)` and accepts it when it is under 24 hours. So Python reads `+05:60` as +06:00, `+00:99` as +01:39 and `+05:30:60` as +05:31. The new refusal list therefore holds three strings that Python does read, and the deleted row was correct parity. Provider rate-limit reset headers and usage timestamps go through `ISO` (`internal/provider/ratelimit.go:106`, `:219`, `internal/provider/usage.go:257`, `internal/credentials/command/command.go:292`), and they now parse to "unknown" where the upstream harness reads a time. The useful part of the change is that `validZoneTail` refuses offsets of 24 hours or more, which the Go layouts accepted.
- **Trace:** provider response header `x-ratelimit-reset: 2024-03-05T06:07:08+05:60` → `ratelimit.go:106` `clock.ISO` → `isoformat` → `moment` refuses at `clock.go:287` → layouts → `validZoneTail` refuses at `clock.go:94` → `false`.
- **Fix:** In `moment`, keep only `if !ok || offset >= 24*time.Hour` (the HEAD check). In `validZoneTail`, drop the per-part limits and refuse only a total of 24 hours or more, keeping the length rule. Restore the test row `{"2024-03-05T06:07:08+05:60", time.Date(2024, 3, 5, 0, 7, 8, 0, time.UTC), 21600}` and add `{"2024-03-05T06:07:08+00:99", time.Date(2024, 3, 5, 4, 28, 8, 0, time.UTC), 5940}` and `{"2024-03-05T06:07:08+05:30:60", time.Date(2024, 3, 5, 0, 36, 8, 0, time.UTC), 19860}`. Remove those three from the refusal list. Add `"2024-03-05T06:07:08+23:60"` and `"2024-03-05 06:07:08+24:00"` to it, both totals of 24 hours.
- **Confidence:** Confirmed

<a id="t204"></a>
### T204 · Medium · TIFF strips and tiles are decoded at their own declared size, so one small file decodes thousands of full-size pieces

- **Status:** open
- **Source:** Z2-09 (App shell and shared packages)
- **Files:** `internal/images/images.go:1166-1214`, `internal/images/images.go:688-700`, `internal/images/images.go:966-976`, `internal/images/images.go:1018-1056`
- **Origin:** staged (the new tile bounds and the strip `break`), on pre-existing piece decoding
- **Change:** Tile sizes are limited to `2*max(width, 4096)` per side and `MaxPixels` per tile, strips stop once past the image height, and the per-block byte need is capped at `16*MaxPixels`.
- **Defect:** In JPEG-in-TIFF, each strip or tile goes through `embedded`, which checks the piece's own JPEG header only against `MaxPixels`, never against the strip or tile size. A 1-pixel-wide image with 100,000 one-row strips that all point at the same JPEG of about 2 MB, declaring 12,000×12,000 pixels, decodes that JPEG 100,000 times, each time into about 216 MB, and draws a one-pixel slice of each. In the uncompressed path, tiles may be 8,192 pixels wider than a 1-pixel image, and each tile inflates up to its full size. Thousands of tiles can again point at the same compressed bytes. The per-tile caps do not bound the total work.
- **Trace:** chat attachment → `images.Decode` → `Size` (`readIFD`, image size only) → `bounded` → `decodeTIFF` → `d.jpeg()` → loop over `offsets` → `tiffJPEG` → `embedded` → `jpeg.Decode` per piece.
- **Fix:** In `d.jpeg()`, run `jpeg.DecodeConfig` on each spliced piece before decoding. Refuse with `tiff: a strip or tile is larger than its declared size` when `cfg.Width > tileWidth` or `cfg.Height > tileHeight` (strips: `tileWidth = width`, `tileHeight = rows`). In `samples()` and `jpeg()`, keep a running total of decoded bytes and pixels across all pieces, and refuse once it exceeds `MaxPixels*16` bytes or `2*MaxPixels` pixels. Limit tiles to at most the image size rounded up to the next multiple of 16 (TIFF requires tile sizes to be multiples of 16), in place of `max(width, 4096)*2`. Add tests for a repeated-strip JPEG TIFF and for a 1×1 image with 8,192-wide tiles.
- **Confidence:** Confirmed

<a id="t205"></a>
### T205 · Medium · A sign-in proxy bound to a network address gives the operator's provider sign-in to anyone who can reach it

- **Status:** open
- **Source:** Z2-10 (App shell and shared packages)
- **Files:** `internal/proxy/guard.go:21-27`, `internal/proxy/guard.go:42-66`, `internal/proxy/forward.go:84-99`, `internal/proxy/forward.go:203-207`, `internal/proxy/proxy.go:303-330`, `internal/proxy/doctor/doctor.go:38-44`, `internal/proxy/config/defaults.go:23-25`
- **Origin:** pre-existing, reached by the change (the diff edits the guard, the stripped headers and `Standing`)
- **Change:** `canonical` unmaps IPv4-mapped IPv6 addresses, client `X-Api-Key`, `Api-Key`, `X-Goog-Api-Key` and `Cookie` are stripped, and `Standing` reports the bound address.
- **Defect:** The proxy checks only the Host, Origin and Sec-Fetch-Site headers. There is no client credential at all. When Address is set to a non-loopback or wildcard address, which the setting and the guard both allow (`guard.go:25-27`), every host on that network can send `/v1/...` requests and spend the operator's subscription or API account. All the operator gets is a doctor warning (`doctor.go:40-44`).
- **Trace:** LAN host → `POST http://<lan-ip>:8653/v1/chat/completions` → `gate.ServeHTTP` → `guard.refusal` (wildcard: any host, no Origin) → `forward` → `send` attaches `route.KeyForm()` with the operator's key → upstream.
- **Fix:** Give each profile's proxy an access key. Generate 32 random bytes as hex on the first non-loopback open, and keep it in the profile's credentials store under one name declared in `internal/proxy/config`. In `gate.ServeHTTP`, when the guard is not loopback-only (`!Loopback(bound)`), require `Authorization: Bearer <key>` or `X-Api-Key: <key>` with a constant-time compare before `forward`, and answer 401 `proxy_key_required` otherwise. The header is then stripped by `hopHeaders` as now. Show the key and how to send it in `/proxy` status and in the doctor's `remote` finding, and replace that finding's warning with a Good finding when a key is in force. Keep loopback binds keyless. Add forward tests for a wildcard-bound gate refusing a keyless request and accepting a keyed one.
- **Confidence:** Confirmed

## Low

<a id="t206"></a>
### T206 · Low · `swapTarget` ignores rollback failures, and `.replacing-` files are never cleaned up

- **Status:** open
- **Source:** A1-09 (Storage)
- **Files:** `pkg/sqlitex/copy.go:571-599`, `pkg/sqlitex/copy.go:679-702`
- **Origin:** staged
- **Change:** Before renaming the staged copy over `target`, journals are renamed aside to `<journal>.replacing-<pid>-<nanos>`, and they are renamed back if that rename fails.
- **Defect:** `restore()` drops the errors from `os.Rename(aside, original)` (line 576). If a journal cannot be put back, the caller gets only the staged-rename error, and the old database stays in place without its hot WAL or rollback journal: committed WAL frames are lost, or an incomplete transaction is never rolled back. After a successful swap, `os.Remove(m.aside)` errors are dropped too (line 596). After a crash between the moves, `*.replacing-*` files stay beside the database forever, because `reclaim` only matches `.restore` staging names.
- **Trace:** `RestoreWith` `copy.go:402` → `replace` `copy.go:560` → `swapTarget`.
- **Fix:** Collect the `restore()` rename errors with `errors.Join`. When any journal could not be restored, return an error that names each aside path and says the journal must be renamed back before the database is opened. Log a warning for aside files that could not be removed after success. Extend `reclaim` to also remove `<base><sidecar>.replacing-<pid>-<nanos>` files whose pid is not this process and whose modification time is older than `abandonedStaging`. Test: make the staged rename fail and make one restore rename fail, and assert the error names the aside file.
- **Confidence:** Confirmed

<a id="t209"></a>
### T209 · Low · `OpenRegular` lists every process descriptor up to three times per open

- **Status:** open
- **Source:** A1-12 (Storage)
- **Files:** `pkg/sqlitex/safeopen_unix.go:197`, `pkg/sqlitex/safeopen_unix.go:221`, `pkg/sqlitex/safeopen_unix.go:239`, `pkg/sqlitex/guard_bsd.go:15`, `pkg/sqlitex/guard_unix.go:52-80`
- **Origin:** staged
- **Change:** Each `OpenRegular` call runs `descriptorOpenElsewhere` before the open, after it, and again on `Close`.
- **Defect:** Each call lists every descriptor and `fstat`s each one. On BSD, `ownNumbers` is `guardProbed`, which polls up to `min(RLIMIT_NOFILE, 1<<20)` descriptors in 1024-entry batches, so a single file read by the files tool can cost about 3,000 `poll` system calls.
- **Trace:** files tool read → `OpenRegular` → `descriptorOpenElsewhere` ×2 → `Close` → ×1.
- **Fix:** In `OpenRegular`, list descriptors once after the open (`nonSafeDescriptors`) and reuse that result for both the pre-open and post-open identity checks, by matching the stat id and the opened id against the same slice. In `done`, list again only when the file is not already known to be SQLite-like. In `guard_bsd.go`, list descriptors through `fdescfs` `/dev/fd` when it is mounted, as `guard_darwin.go` does, before falling back to `guardProbed`.
- **Confidence:** Confirmed

<a id="t210"></a>
### T210 · Low · `State.Connected` takes a variadic bool, and the Server screen copy mixes terms

- **Status:** open
- **Source:** A1-13 (Storage)
- **Files:** `internal/state/state.go:71-77`, `internal/kernel/start.go:651`, `internal/kernel/start.go:740`, `internal/state/app/app.go:67-70`, `internal/state/app/app.go:209-213`
- **Origin:** staged
- **Change:** `Connected(profile, running, unreached string, local ...bool)`, plus Server screen copy that covers the local-server case.
- **Defect:** Both callers always pass the fourth argument, so the variadic form is an optional-argument shim, and a call that leaves it out silently records `local=false`. `intro` now calls the in-process built-in server "icebath's local server" (line 210), while the next case says "built-in server" (line 212) and the new `local` case uses "this computer's icebath server" for a different thing (line 214). When `s.state()` is nil, the screen's open function returns `nil` and selecting Server does nothing (lines 67-70).
- **Trace:** `kernel/start.go:651` → `State.Connected` → `stateapp` page `intro`.
- **Fix:** Change the signature to `Connected(profile, running, unreached string, local bool)` and keep both callers as they are. In `intro`, restore "Using icebath's built-in server until restart." for the `p.using == ""` case and keep the "this computer's" wording only for `p.local`. When `st` is nil, open the page with `unreached` set to "The connection state of this window is unavailable." instead of returning nil.
- **Confidence:** Confirmed

<a id="t211"></a>
### T211 · Low · `checkFile` rejects legitimate file names that start with `-` or `:`

- **Status:** open
- **Source:** A1-14 (Storage)
- **Files:** `internal/checkpoints/restore.go:190-193`, `internal/checkpoints/restore.go:359`, `internal/checkpoints/restore.go:592-596`
- **Origin:** staged
- **Change:** File names starting with `-` or `:`, after trimming, are refused.
- **Defect:** Every git call that takes `file` passes it after `--` with `GIT_LITERAL_PATHSPECS=1`: `slow` at line 359 and `inspect` at line 592. Neither option parsing nor pathspec magic can act on such a name, so the new rule only stops users from restoring real files such as `-notes.md` or `:memo.txt`.
- **Trace:** `/rollback N -notes.md` → `checkFile` → error.
- **Fix:** Delete the two `HasPrefix` cases in `checkFile`. Test: restore a file named `-x.txt` and a file named `:y.txt`.
- **Confidence:** Confirmed

<a id="t214"></a>
### T214 · Low · Low-disk advice prints the cleanup interval setting's title instead of its value (sibling of the `/autoprune` fix)

- **Status:** open
- **Source:** A2-11 (Sessions)
- **Files:** `internal/sessions/advisor.go:128`, `internal/sessions/advisor.go:145-146`, `internal/sessions/slash/slash.go:56-60`
- **Origin:** pre-existing, reached by the change
- **Change:** `/autoprune` now prints `strs.Span(MinIntervalHours)` instead of `every.Title`, and omits the periodic clause when the interval is 0.
- **Defect:** `Advice` still renders "...once per Cleanup interval while running", using `every.Title`.
- **Fix:** In `Advice`, use `interval := cfg.GetDuration(sessionsconfig.MinIntervalHours)`. Render `strs.Span(interval)`, and drop the "once per … while running" clause when `interval <= 0`, matching slash.go:56-60. Delete the `every` lookup.
- **Confidence:** Confirmed

<a id="t215"></a>
### T215 · Low · Prune and Archive dry runs preview sessions that the guarded run will refuse

- **Status:** open
- **Source:** A2-12 (Sessions)
- **Files:** `internal/sessions/server/upkeep.go:47`, `internal/sessions/server/upkeep.go:98`
- **Origin:** staged
- **Change:** The guard runs only when `!request.GetDryRun()`.
- **Defect:** The storage page and the CLI preview with `DryRun: true` (`internal/sessions/app/storage.go:507`, `internal/sessions/cli/upkeep.go:236`). The preview counts sessions held by other windows or by the server, then the real run skips them under Owned or Skipped, so the confirmation shows the wrong number.
- **Fix:**
  1. Run the same guard on dry runs. For Prune, filter `response.Sessions` through `guardDelete` and add the refused IDs to `Owned` and `Skipped`. For Archive, filter `planned.Sessions` through `guardConversation` and add the count to `Owned`.
  2. Extend `upkeep_test.go` to cover a dry run with a refusing guard.
- **Confidence:** Confirmed

<a id="t216"></a>
### T216 · Low · `localHostClient` duplicates `install/server.Here`; Restore errors name internal RPCs and misdescribe login tickets

- **Status:** open
- **Source:** A2-13 (Sessions)
- **Files:** `internal/sessions/server/portable.go:147-155`, `internal/install/server/verbs.go:38-45`, `internal/update/server/verbs.go:41`, `internal/sessions/server/portable.go:434-436`, `internal/sessions/server/portable.go:452-453`
- **Origin:** staged
- **Defect:**
  1. `localHostClient` is a line-for-line copy of `install/server.Here`. The same condition appears again, inverted, in `update/server`. Three copies of one authorization rule can drift.
  2. The user-facing errors say "Use SessionService.Import". That is RPC jargon, which RULES §7.1 bans.
  3. "Not permitted for scoped tickets" is wrong for host-scope login tickets, which are refused too.
- **Fix:**
  1. Add `func Here(ctx context.Context) bool` to `internal/server/grants.go` with the shared body. Use it from `sessions/server`, `install/server`, and `update/server` (as `!server.Here(ctx)`). Delete the copies.
  2. Reword the errors to "Restoring a backup from a file on the server is allowed only from this computer. Import the backup from the Sessions page instead." and "Restoring from another computer works only for backups in this profile's exports folder. Import the file from the Sessions page instead."
- **Confidence:** Confirmed

<a id="t218"></a>
### T218 · Low · `awaitUp` busy-polls `t.up` every 100 ms

- **Status:** open
- **Source:** A2-15 (Sessions)
- **Files:** `internal/trajectories/jobs.go:624-645`, `internal/trajectories/jobs.go:229-233`
- **Origin:** pre-existing, reached by the change (`Hold` now sets `t.up` after the first reconcile)
- **Defect:** `Begin`, `Follow` and the CLI wait on a 100 ms ticker for a flag, where a channel would do. RULES §2.3 bans busy-wait polling.
- **Fix:** Add `upped chan struct{}` to `Trajectories`, created in `New` and closed once in `Hold` where `t.up` becomes true. Recreate it when `Hold` exits. `awaitUp` selects on `ctx.Done()`, the one-minute deadline, and the channel read under `t.mu`.
- **Confidence:** Confirmed

<a id="t219"></a>
### T219 · Low · The rewritten security audit scheduler misses a profile that another process creates after the server starts

- **Status:** open
- **Source:** B1-09 (Approvals and secrets)
- **Files:** `internal/security/start.go:21-71`, `internal/security/start.go:74-131`, `internal/config/follow.go:125-146`, `internal/config/follow.go:270-312`, `internal/config/file.go:431-439`
- **Origin:** staged
- **Change:** `Start` follows the root config and, once per round, adds `cfg.Follow(wake)` for each profile it lists. A round runs only on a wake or when the timer fires.
- **Defect:** A follower's stamp covers the files of its own view: the shared and active-profile `config.yaml`, `.env` and managed files (`follow.go:271-283`). It also covers the shared `told` counter (`follow.go:307`), which goes up only when this process re-reads a config file whose bytes changed (`file.go:437-438`). In-process writes therefore wake `Start`. A profile created or configured by another process is not seen, because nothing in this process watches or re-reads `profiles/<new>/config.yaml`. Examples are the `icebath` command line run against the same folder, a text editor, or a restored backup. When no listed profile has an interval there is no timer either (`start.go:50-55`), so the new profile is never audited until restart or an unrelated change.
- **Trace:** another process writes `profiles/work/config.yaml` with `security.audit_interval: 1h` → the server's watcher only looks at followed paths → no stamp changes → no `wake` → `Start` blocks in the `select` at `start.go:56-68`.
- **Fix:**
  - In `internal/config/follow.go`, add `func (c *Config) FollowProfiles(changed func()) (stop func())`. It registers a follower flagged `every: true`, whose stamp adds the sorted profile directory names plus `c.In(name).Files()` and `EnvPath()` for each name. Creating, deleting or editing any profile then fires it.
  - In `security.Start`, replace the root `Follow` and the per-profile `watching` map with one `FollowProfiles(wake)`, and delete the `watching` bookkeeping in `round`.
  - Add a test in `internal/config` (`follow_test.go`): `FollowProfiles` fires after a new `profiles/x/config.yaml` is written and after an existing one is removed.
- **Confidence:** Confirmed

<a id="t220"></a>
### T220 · Low · Reusing a prepared smart verdict checks the child's session mode, not the session whose mode governs the gate

- **Status:** open
- **Source:** B1-10 (Approvals and secrets)
- **Files:** `internal/plugins/defaults/tools/terminal/tools/guards.go:269`, `internal/approvals/lease.go:127-135`, `internal/approvals/gate.go:461-475`
- **Origin:** staged (the new `EffectiveMode` caller)
- **Change:** `prepared` reuses a smart verdict only while `EffectiveMode(cfg, call.SessionID)` is smart.
- **Defect:** For an async child holding a lease, `Command` decides with `a.home(c)`, the parent session (`gate.go:462`, `lease.go:128-133`), but this check reads the child's own session ID. Suppose the parent moves from smart to manual between preparation and execution while the child's profile mode is smart. The command that smart approved runs without the manual prompt the governing session now requires.
- **Trace:** async child → prepared verdict `Smart` → parent `SetSessionMode(manual)` → `prepared` → `EffectiveMode(cfg, childID)` = profile smart → reuse (`guards.go:269`).
- **Fix:**
  - Add `Approvals.Governing(c Context) string`, returning `EffectiveMode(c.Config, a.home(c))`.
  - In `Bind` (`gate.go:719`), set a new `env.Mode = func() string { return a.Governing(c) }` next to `env.Command`, and use `call.Env.Mode()` at `guards.go:269`.
  - Add a gate test: a leased child with the parent changed to manual is not reused.
- **Confidence:** Confirmed

<a id="t221"></a>
### T221 · Low · The secrets Order page keeps an optimistic swap the server refused

- **Status:** open
- **Source:** B1-11 (Approvals and secrets)
- **Files:** `internal/secrets/app/order.go:28-54`, `pkg/tui/hub.go:332-342`, `internal/secrets/app/app.go:449-455`
- **Origin:** staged
- **Change:** `move` swaps `p.state.Sources` locally before it sends `Reorder`.
- **Defect:** `tui.Call` only runs `hub.Fail` on error and never reloads (`hub.go:336-338`). After a failed `Reorder`, the page keeps showing the rejected order. The next successful move then sends `names` built from that local state, so it also applies the change the server refused.
- **Trace:** `hub.down` → `move` swaps `p.state.Sources` (`order.go:37-41`) → `p.change(Reorder)` fails → `hub.Fail` → the state stays swapped.
- **Fix:** Before swapping, keep `before := p.state.Sources`. Give `p.change` an error path: add `failed func() tea.Cmd`, implemented with a `tui.Async` that, on error, returns `tea.Batch(p.hub.Fail(lang.Reason(err)), p.load(nil))` after restoring `p.state.Sources = before` and calling `p.refresh()`. Use it from `move`.
- **Confidence:** Confirmed

<a id="t225"></a>
### T225 · Low · The new security-relevant behavior has no tests

- **Status:** open
- **Source:** B1-15 (Approvals and secrets)
- **Files:** `internal/approvals/allowed.go:522-557`, `internal/approvals/approvals.go:276-319`, `internal/approvals/skilllock.go:175-207`, `internal/approvals/skilllock.go:456-669`, `internal/approvals/detect/exec.go:146-204`, `internal/plugins/defaults/secrets/command/secrets/secrets.go:21-45`, `internal/plugins/defaults/secrets/command/secrets/helper_windows.go`, `internal/security/start.go`
- **Origin:** staged
- **Change:** No test file in the partition except `ask_test.go` and `floors_test.go` changed. `skilllock_test.go`, `gate_test.go`, `allowed_test.go` and the detect tests were not touched.
- **Defect:** None of these has a test:
  - `SessionMode`, `EffectiveMode` precedence and `SetSessionMode` notes and hooks.
  - The skill-lock backslash, backtick, `--command=`/`--eval=`, bundled-flag and quoted-substitution paths.
  - `bashOptionCursor`, where the B1-01 regression went unnoticed for lack of a test.
  - The runtime `maxWordBytes` caps.
  - `limitedBuffer` overflow and the timeout kill.
  - The Windows `cmd.exe` command line.
  - Scheduler re-arming.
- **Trace:** `git status --short internal/approvals` lists only `ask_test.go` and `floors_test.go` among the tests.
- **Fix:** Besides the tests named in B1-01, B1-03, B1-06 and B1-07, add:
  - `gate_test.go`: a session manual on a smart profile asks, and a session smart on a manual profile sends the command through smart.
  - `skilllock_test.go`: `` echo `rm <root>/SKILL.md` ``, `bash --command='rm <root>/SKILL.md'`, `bash -lc 'rm <root>/SKILL.md'` and `echo "$(rm <root>/SKILL.md)"` are refused, and `echo \`rm\`` (escaped) is not.
  - `runtime_test.go`: a word built past 64 KiB through `${x//a/…}` marks the scan unread.
  - `command/secrets/secrets_test.go` (unix): `yes` exceeds 1 MiB and returns "Secrets command output exceeds 1 MiB.", and `sleep 10` with a 100 ms timeout returns `secrets.Timeout` and leaves no child in the process group.
  - `helper_windows_test.go`: `echo A=1& echo B=2` parses two variables.
- **Confidence:** Confirmed

<a id="t226"></a>
### T226 · Low · YAML merge keys hide declared-Secret status from the export strip and the rekey merge

- **Status:** open
- **Source:** B2-06 (Profiles and config)
- **Files:** `internal/profile/archive.go:216-233`, `internal/config/config.go:1233-1252`, `internal/config/keys.go:1234-1246`
- **Origin:** staged
- **Change:** `stripNode` builds the schema path by appending each mapping key, `<<` included, and asks `secret(path)` and `declaredSecret(path)`.
- **Defect:**
  - Under `<<: *base`, children are checked at `[…, "<<", field]`. `declaredAt` steps into `"<<"` through `declared.step` and gets `nil` (or a wrong entry, under a table), so a declared Secret field supplied through a merge key is no longer declared.
  - It is stripped only if its leaf name is credential-shaped (`credentialNamed`) or its value matches a `redact` pattern. Neither holds, for example, for values in a Secret-declared `env` table whose variable names are not credential-shaped.
  - The declared-secret pruning at `archive.go:228` and `246` misses such groups for the same reason.
  - The config loader honors merge keys (`document.go:72-100`), so users can write them.
- **Trace:** Export → `scrub` → `stripSecrets` → `stripNode` (mapping) → key `<<` → `at = path+"<<"` (`archive.go:219`) → recursion → `scalarCredential(secret, [..,"<<",f], …)` → `declaredAt` → `step("<<")` = nil → false.
- **Fix:**
  - In `stripNode`, when `merging(keyNode)` holds (export a `config.Merging(*yaml.Node) bool` wrapper for the unexported `merging`), recurse into each merged mapping with the parent `path`, not `path+"<<"`. The value is either a mapping or a sequence of mappings.
  - Do the same in `holdsCredentials` and `putBack` (`keys.go:45-67`, `87-125`).
  - Add a test: a declared Secret field set only through `<<: *base` is absent from the `Unkeyed` output.
- **Confidence:** Confirmed

<a id="t227"></a>
### T227 · Low · Record matching in `putBackSeq` uses a credential-valued `key` field as identity, so such records never get their credentials back

- **Status:** open
- **Source:** B2-07 (Profiles and config)
- **Files:** `internal/profile/keys.go:13-14`, `internal/profile/keys.go:69-84`, `internal/profile/keys.go:136-155`
- **Origin:** staged
- **Change:** `listIdentities = {"name", "id", "key"}` picks a record's identity, and positional matching applies only when both records lack an identity.
- **Defect:**
  - `key` is itself a credential name (`internal/config/credential/names.go:15`), so `stripNode` removes it from the backup copy.
  - Take a live record `{key: sk-1, label: a}` restored from a stripped `{label: a}`:
    - The stripped side's identity is `""` and the live side's is `key=sk-1`.
    - The identity branch (`keys.go:139-145`) is skipped, and the positional branch requires the live identity to be empty (`keys.go:147`).
  - The credential is not restored.
- **Trace:** restore → `Rekeyed` → `putBack` → sequence → `putBackSeq` → `mapIdentity(into)=""` and `mapIdentity(from)="key=sk-1"` → no match.
- **Fix:**
  - Give `mapIdentity` the `secret` predicate and the item path. Skip any identity field whose value `scalarCredential(secret, path+field, val)` reports as a credential.
  - Then either drop `"key"` from `listIdentities` or keep it for non-credential values only.
  - Add a test with `[{key: sk-…, label: a}, {key: sk-…, label: b}]` confirming both keys come back in order.
- **Confidence:** Confirmed

<a id="t229"></a>
### T229 · Low · `followAlias` can leave a launcher opening the old profile name, and `SetAlias` silently takes another profile's command

- **Status:** open
- **Source:** B2-09 (Profiles and config)
- **Files:** `internal/profile/wrappers.go:308-344`, `internal/profile/wrappers.go:139-184`, `internal/profile/aliasing.go:60-73`
- **Origin:** staged (`followAlias`); pre-existing, reached by the change (`SetAlias`)
- **Change:** `followAlias` rewrites every alias of the renamed profile. It skips a custom alias equal to the new name when the profile also had its own profile-named alias (`wrappers.go:312-314`), because the own-alias branch will recreate it.
- **Defect:**
  - Stale launcher: if that branch then fails, the skipped custom alias is never rewritten and keeps opening the deleted name. Failure means `collision` reports a conflict, such as a `which` hit earlier on PATH than AliasDir, or `collision` or `makeAlias` errors (`wrappers.go:330-341`).
  - Silent takeover: `collision` treats an alias that already opens a different profile in the same data folder as no conflict (`wrappers.go:157`), so `SetAlias(name="job", alias="w")` silently retargets `w` away from `work`.
- **Trace:**
  - Rename work→job with aliases {work, job→work} → loop skips `job` → `removeAlias(work)` → `collision(job)` conflict → `job` still opens `work`.
  - Alias RPC → `SetAlias("job","w")` → `collision` passes → `makeAlias` overwrites.
- **Fix:**
  - In `followAlias`, when `slices.Contains(list, renamed)`, rewrite `renamed` with target `""` before removing `old`, and skip the collision check for it, since it is already ours in this folder. Never skip it.
  - In `collision`, return "%s already opens profile %s." when the existing alias belongs to the same folder and `alias.profile` is not the target profile. Pass the target profile in as a parameter.
  - In `SetAlias`, treat that as a refusal unless the caller is updating its own alias.
  - Add tests for both cases with a temporary `install.Bin` (HOME override).
- **Confidence:** Confirmed

<a id="t230"></a>
### T230 · Low · A wasm extension that calls the host during `_initialize` crashes on a nil pipe instead of getting a clear refusal

- **Status:** open
- **Source:** B2-10 (Profiles and config)
- **Files:** `internal/plugins/defaults/extensions/wasm/runtime/runtime.go:109-123`, `internal/plugins/defaults/extensions/wasm/runtime/runtime.go:371-405`
- **Origin:** pre-existing, reached by the change (init now runs under `initBudget`)
- **Change:** Instantiation runs under a separate `initBudget`, and `g.budget` stays nil during `_initialize`.
- **Defect:**
  - `_initialize` runs package `init` functions. The host pipes `g.toHost` and `g.fromHost` are created only after `InstantiateModule` returns (`runtime.go:121-122`).
  - A host call from guest `init` code, such as an SDK log notice, reaches `g.send` → `wire.Write(nil *io.PipeWriter)` (`runtime.go:382` or `403`) and dereferences a nil pointer inside a host function. The extension fails to load with an internal panic message.
  - The SDK documents nothing that forbids host calls in `init`.
- **Trace:** `module.Start` → `InstantiateModule` (`_initialize`) → guest `init` → `host_call` → `hostCall` → `g.send` → nil `toHost`.
- **Fix:**
  - Create both pipes before `InstantiateModule`.
  - Set a `g.initializing` flag while `_initialize` runs. In `hostCall`, when it is set, return `g.hold(wire.Reply(id, nil, errors.New("host calls are not available while the module initializes; call the host from Load instead")))`, and drop notifications.
  - Clear the flag after instantiation.
  - Add a runtime test with a tiny `testdata` wasm module (prebuilt and committed) that calls `host_call` from `init`. Assert that `Start` returns that sentence.
- **Confidence:** Confirmed (the nil writer); Plausible for the exact failure text, which depends on how wazero reports host panics. Settle it with the test above.

<a id="t232"></a>
### T232 · Low · The rewritten credential walks and the `required` parsing have no tests

- **Status:** open
- **Source:** B2-12 (Profiles and config)
- **Files:** `internal/profile/archive.go:192-254`, `internal/profile/keys.go:44-178`, `internal/profile/distribution.go:145-170`, `internal/profile/archive_test.go`, `internal/profile/distribution_test.go`
- **Origin:** staged
- **Change:** These behaviors are new:
  - sequence stripping;
  - pruning emptied declared-Secret groups;
  - keeping `${env:NAME}` references;
  - `redact`-pattern values counted as credentials;
  - `putBackSeq` identity and positional matching;
  - restoring whole declared-Secret groups;
  - `env_requires.required: false`, which used to parse as true.
- **Defect:** The only new test in this area is `keys_cycle_test.go`, which covers recursive aliases only. `archive_test.go` tests profile-value masking only, and nothing covers `required`. Each behavior above could regress unseen.
- **Trace:** n/a
- **Fix:**
  - Add `internal/profile/keys_test.go` with table cases for `Unkeyed` and `Rekeyed`:
    - a list of literal keys;
    - a declared Secret table emptied, then removed;
    - `${env:X}` kept;
    - a record list matched by `name` after reordering;
    - a record list without identity matched by position.
  - Extend `distribution_test.go`: `required: false`, `required: "no"` and `required: 0` give `false`; `required: maybe` is refused.
- **Confidence:** Confirmed

<a id="t233"></a>
### T233 · Low · `TestListingOfEvictsOnEnvContextCancel` depends on scheduler timing

- **Status:** open
- **Source:** B2-13 (Profiles and config)
- **Files:** `internal/config/app/app_test.go:117-141`
- **Origin:** staged
- **Change:** The new test cancels the context and polls the package maps every 5 ms, for up to 1 s, for the `context.AfterFunc` eviction.
- **Defect:** Eviction runs on a separate goroutine with no completion signal, so the test passes only if it runs within the deadline. That makes it timing-dependent on a loaded runner.
- **Trace:** n/a
- **Fix:** Store the `stop` function returned by `context.AfterFunc`, and have the eviction closure close a package-level per-env `evicted` channel kept in `watchedEnvs` (`map[*cards.Env]chan struct{}`). The test then waits on that channel with `t.Context()` and asserts the maps are empty.
- **Confidence:** Confirmed

<a id="t234"></a>
### T234 · Low · Comment, prose and error-text rule violations in the new hunks

- **Status:** open
- **Source:** B2-14 (Profiles and config)
- **Files:** `internal/profile/archive.go:161`, `internal/profile/archive.go:210`, `internal/profile/acts.go:94-95`, `internal/plugins/defaults/extensions/wasm/runtime/runtime.go:136-138`, `internal/plugins/defaults/extensions/wasm/runtime/runtime.go:158`, `internal/plugins/defaults/extensions/program/runtime/runtime.go:121`, `pkg/extensionsdk/chat.go:115-120`, `internal/config/app/app.go:158`
- **Origin:** staged
- **Change:** New fields and functions, and an error fallback.
- **Defect:**
  - Missing comments: `secretBlocking` lost its comment, and `stripNode`, `newBudget`, the `frozen`, `callLimit`, `budget`, `frameHeld` and `drained` fields, and `listingKey` have none. Their siblings all carry one.
  - `ChatLater.Error` falls back to "temporary chat failure", which is returned to the host as the user-facing `Refused` text (`chat.go:527`). It is not a sentence and does not end with a period (`RULES.md` §7.1).
- **Trace:** `ChatConnect` → `ChatLater{}` with nil `Err` → `Refused: "temporary chat failure"` → gateway status text.
- **Fix:**
  - Add one-line comments:
    - `secretBlocking`: "matches a whole ${NAME} or ${env:NAME} reference, which is kept in exports"
    - `stripNode`: "removes credential scalars and emptied declared-secret groups under node at path"
    - `newBudget`: "returns a call budget that cancels the module when the call limit runs out"
    - `frozen`: "Profiles held by the current freeze"
    - `callLimit`: "Per-call execution limit"
    - `budget`: "Budget of the frame running now, nil outside a call"
    - `frameHeld`: "Reply tokens issued during the current invoke, deleted when it returns"
    - `drained`: "Closed when the stderr copier stops"
    - `listingKey`: "identifies one profile listing within one app run"
  - Change the fallback to "The chat app is temporarily unavailable. Try again shortly."
- **Confidence:** Confirmed

<a id="t235"></a>
### T235 · Low · User approval answers still resolve against the caller's session ID instead of the run's current session

- **Status:** open
- **Source:** U1-04 (Unstaged: sessions and permissions)
- **Files:** `internal/plugins/defaults/agents/agent/server/commands.go:300-363`, `internal/plugins/defaults/agents/agent/server/chats.go:459-483`, `internal/approvals/ask.go:317-335`, `internal/approvals/ask.go:488-505`
- **Origin:** pre-existing, reached by the change
- **Change:** `resolve` and `ObserveSettle` no longer search every session for a prompt ID (claim 23). This is a correct scoping fix. Internal transport answers now follow their lease under `a.mu` (`ask.go:324-330`, `ask.go:1031-1032`).
- **Defect:** `Agent.Approve`, `Deny`, `ApproveCard` and `AnswerCards` authorize through `a.run(id)`, which follows the compaction tip (`agent.go:1395`). They then call `a.approvals.Resolve(id, …)` with the caller's original `id`, not `r.sessionID()` (`commands.go:304`, `318`, `334`, `353`). `Continue` moves a background child's lease prompts to the new session ID (`lease.go:95-125`). After compaction, an ID-targeted answer or a card observer that still names the earlier session ID finds no prompt and reports "No command is waiting for your approval." The removed cross-session fallback used to cover this. `Chats.Approve`, `Chats.ApproveCard` and `Chats.ObserveCard` pass the gateway's stored session unchanged. The AgentService RPCs are unaffected because they already pass `r.sessionID()` (`server.go:665`, `689`).
- **Trace:** gateway card → `Chats.ApproveCard(session=old)` (`chats.go:470`) → `Agent.ApproveCard` → `a.run(old)` ok → `ResolveCard(old, …)` (`commands.go:334`) → `a.sessions[old]` was forgotten by `Continue` (`ask.go:240`) → 0.
- **Fix:**
  - In each of the four `Agent` methods, keep `r` from `a.run(id)` and pass `r.sessionID()` to `Resolve`, `ResolveCard` and `ResolveCards`.
  - In `Chats.ObserveCard` and `Chats.RestrictCard`, resolve the current session first with `a.serving(ctx, session)`, falling back to `session`, and pass `r.sessionID()` to `ObserveSettle` and `Restrict`.
  - Add an agent-server test:
    1. Acquire a lease on session A and queue a lease-owned prompt.
    2. Run `approvals.Continue(A, B)` and register the run under B.
    3. `Agent.Approve(A, Answer{ID})` returns 1.
- **Confidence:** Confirmed

<a id="t237"></a>
### T237 · Low · A guarded replay target in a receipted archive is dropped silently without counting as owned

- **Status:** open
- **Source:** U1-06 (Unstaged: sessions and permissions)
- **Files:** `internal/sessions/server/upkeep.go:145-156`
- **Origin:** unstaged
- **Change:** `archiveReceipted` now guards the planned sessions and adds each blocked one to `planned.Owned` (`upkeep.go:138-144`).
- **Defect:** Named, already-archived replay targets go through `guardConversation` (`upkeep.go:152`). When one is guarded, it is skipped without incrementing `Owned`. A retried archive whose session is now open in another window returns `Archived: 0, Owned: 0`. The client reads that as "nothing matched" instead of "held by a window". Unarchived blocked targets, by contrast, increment `Owned`.
- **Trace:** SessionService.Archive (RequestId set, IncludeArchived, Ids) → `archiveReceipted` → named loop → guard refusal → no count.
- **Fix:**
  - In the named loop, when `session.GetArchived() && session.GetProfile() == filter.GetProfile()` and `guardConversation` returns an error, increment `planned.Owned`.
  - Add a case to `upkeep_test.go`: an already-archived named session, a request ID and a guard refusing it. Assert `Owned == 1` and no receipt.
- **Confidence:** Confirmed

<a id="t238"></a>
### T238 · Low · Claim 2's service path and claim 20's `writable` change have no regression tests

- **Status:** open
- **Source:** U1-08 (Unstaged: sessions and permissions)
- **Files:** `internal/sessions/server/upkeep_test.go`, `internal/plugins/defaults/agents/agent/server/lifecycle.go:599-611`
- **Origin:** unstaged
- **Change:** The prune fix tests only the store method (`prune_test.go:330-360`). Removing `server.SharesHost` from `writable` (`lifecycle.go:602`, `605`) has no test.
- **Defect:** The claim 2 defect was in `service.Prune` narrowing to IDs, and nothing exercises that service path with a guard. The `archiving` fake does not implement `PruneGuarded`. Nothing asserts that a host-sharing window not showing a held session is now refused, or that a window showing it still writes beside the holder.
- **Trace:** SessionService.Prune → `upkeep.go:47-54` (untested). Session write guard → `writable` (`lifecycle.go:588`) (untested branch).
- **Fix:**
  - Add a service test in `internal/sessions/server`: an in-memory store implementing `PruneGuarded` by recording the `allow` verdicts, a registered guard that refuses one ID, and an assertion on `Skipped`, `Owned` and the released IDs.
  - Add agent-server tests for `writable`, with contexts built through `internal/server` the same way as the existing attach tests. One window shares the host but does not show the session, and must be refused. One window shows the session, and is allowed except on `sessions.WithEnd`.
- **Confidence:** Confirmed

<a id="t239"></a>
### T239 · Low · Comment and error-text rule violations in the new hunks

- **Status:** open
- **Source:** U1-10 (Unstaged: sessions and permissions)
- **Files:** `internal/plugins/defaults/sessions/sqlite/sessions/prune.go:181-182`, `internal/profile/archive.go:171-172`, `internal/plugins/defaults/agents/agent/server/server.go:224`, `internal/plugins/defaults/sessions/sqlite/sessions/mutate.go:452`
- **Origin:** unstaged
- **Change:** New comments and a new refusal message.
- **Defect:**
  - The `PruneGuarded` comment explains why the earlier design was wrong ("Adding IDs to a sweep filter would turn it into…"). It should state what the function does (RULES §7.1).
  - The `omitRecursiveAliases` comment says it rejects those edges, but it replaces them with a null scalar.
  - `scopedTip` lost its doc comment.
  - The `end_reason` refusal "invalid conversation end reason" reaches HTTP clients as a 400 message that is not a sentence ending in a period.
- **Trace:** PATCH `/api/sessions/{id}` with a bad `end_reason` → `Writer.Mark` → `Mutate` → `applyMetadata` (`mutate.go:449-453`) → `refusedBy` (`internal/api/wire.go:136`) → response message.
- **Fix:**
  - `prune.go:181` comment: "PruneGuarded prunes like Prune, but drops every candidate allow refuses before any write, keeping sweep retention and never-active checks."
  - `archive.go:171` comment: "omitRecursiveAliases replaces each alias that points back into an enclosing anchor with null, leaving shared anchors elsewhere intact."
  - Restore the `scopedTip` comment: "scopedTip returns the ID of the live run or continuation tip for session id in profile."
  - Change both `end_reason` refusals (`mutate.go:452` and `lifecycle.go:41` in `sqlite/sessions`) to "The end reason is not a valid way to end a conversation."
- **Confidence:** Confirmed

<a id="t240"></a>
### T240 · Low · CLI commands of the standard binary declare themselves as a "tui" client, and frontends without an identity default to "tui"

- **Status:** open
- **Source:** H1-07 (Harness and kernel)
- **Files:** `internal/kernel/local.go:110-118`, `internal/kernel/start.go:754`, `internal/kernel/app/app.go:91-94`, `internal/server/clients.go:17-18`, `internal/server/presence.go:383-387`
- **Origin:** staged
- **Change:** `hello` now copies `info.Kind` onto non-window declarations, and window declarations fall back to `"tui"`.
- **Defect:** `kernelapp.Frontend.ClientInfo` returns `Kind: "tui"`, so `icebath chat -z ...`, `icebath sessions ...` and every other CLI
  command that declares a window ID now labels itself `tui`. At HEAD it declared no kind. Any session it views is listed in
  `Windows.Viewers` as a TUI viewer. An outside frontend that does not implement `Identifier` is labeled `tui` too.
- **Trace:** `runWindowOrCommand` → `hello(command, conn, false, p.clientInfo())` (`start.go:754`) → `declare.Client.Kind = info.Kind` (`local.go:117-118`) → `Windows.Viewers` (`presence.go:385-386`).
- **Fix:** Add `"cli"` to `clientKinds` (`internal/server/clients.go:18`) and to the `Client.kind` comment in
  `proto/icebath/server/v1/server.proto:88` (regenerate). In `hello`, set `Kind = "cli"` for non-window declarations whatever the
  frontend says. For windows, use `info.Kind` and leave the kind empty when the frontend declares none, instead of guessing `tui`.
  `kernelapp` keeps declaring `tui`. Add a kernel test asserting a CLI declaration's label kind is `cli` and a window's is the frontend's.
- **Confidence:** Confirmed

<a id="t242"></a>
### T242 · Low · A publish refused for a server switch or shutdown is told to the user as a sharing failure with "context canceled"

- **Status:** open
- **Source:** H1-10 (Harness and kernel)
- **Files:** `internal/kernel/host.go:108-119`, `internal/kernel/host.go:158-166`, `internal/kernel/host.go:152-157`
- **Origin:** unstaged (the `context.Canceled` return); the staged version returned `(false, nil)` here and would have panicked on `err.Error()`
- **Change:** `publish` returns `context.Canceled` when the folder is unhosted or the window uses another server.
- **Defect:** `host()` checks `p.st.Running()` before `publish`. The recheck goroutine can switch the window to a remote server between
  that check and `publish`, and the run context can end while `host()` runs. In both cases `host()` takes the
  `!errors.Is(err, server.ErrControlConflict)` branch: it logs a warning and tells the user "This window could not share its sessions
  ...: context canceled They show the sessions running here read-only." The `publish` doc still describes one `ctx` and says nothing of
  `gateCtx`.
- **Trace:** `launchSession` loop → `p.host` (`host.go:108`) → `publish` → `return false, context.Canceled` (`host.go:165`) → `p.say(... + err.Error() + ...)` (`host.go:115`).
- **Fix:** In `host.go`, add `var errUnhosted = errors.New("this window no longer hosts its settings folder")` and have `publish`
  return it, instead of `context.Canceled`, when `p.share.unhosted` or `p.st.Running() != ""`. In `host()`'s switch, before the
  `ErrControlConflict` case, add `case ctx.Err() != nil: return conn, nil`, then
  `case errors.Is(err, errUnhosted) && p.st.Running() != "": continue` (the next iteration takes the `Running() != ""` branch and
  unshares), then `case errors.Is(err, errUnhosted): p.settled(false); return conn, nil`. In `claim`'s switch (`host.go:226`), add
  `errors.Is(err, errUnhosted)` to the silent case. Rewrite the `publish` doc to name `runCtx` (the window's run, which the hand-over watcher lives as long
  as) and `gateCtx` (the claim's watch, whose end refuses the publish).
- **Confidence:** Confirmed

<a id="t243"></a>
### T243 · Low · New tests leave the adapter's conversions untested and assert little in places

- **Status:** open
- **Source:** H1-11 (Harness and kernel)
- **Files:** `pkg/harness/harness_test.go:38-43`, `pkg/harness/frontend_test.go:23-64`, `internal/kernel/app/app_test.go:49-63`
- **Origin:** staged
- **Change:** New `TestHeadlessRunHelp`, `TestCustomFrontendPlugsIn` and `TestAdaptPreservesOptionalInterfaces`; `TestTheTerminalAppAttaches`
  was updated to the harness interfaces. All of them compile against the real API. The baseline `make test` passes `pkg/harness`,
  `internal/kernel/app` and `cmd/icebath`.
- **Defect:** `TestHeadlessRunHelp` asserts only a nil error. It never checks that help was printed, so a `Run` that returned early with
  nil would pass. `TestAdaptPreservesOptionalInterfaces` checks only the Mover/Consenter/Attacher type switches. Untested: the returned
  `*Rejoin` translation, `Reach.Move` conversion, `convertDecision` mapping, `ClientInfo` conversion, the `Say` log fallback, and the nil
  returns of `Markdown()` and `Picker()` when the frontend lacks them. `TestTheTerminalAppAttaches` checks every optional interface
  except `harness.Identifier`. Its interface checks are type assertions on a concrete type, which the compiler already proves.
- **Trace:** `go test ./pkg/harness` → three tests above → no assertion on those adapter paths.
- **Fix:** In `TestHeadlessRunHelp`, redirect `os.Stdout` through a pipe for the call and assert the output names `server` and `chat`.
  In `frontend_test.go`, add table cases. A frontend returning `&Rejoin{Profile: "p"}` makes the adapted `Run` return
  `*kernel.Rejoin{Profile: "p"}`. A `Reacher` receives `Reach.Move` and calling it passes the converted `[]kernel.Open`. Each
  `DeviceDecision` maps to the matching `client.DeviceDecision`, and an unknown value maps to deny. `ClientInfo` fields carry over. A
  frontend without `MarkdownDrawer` or `SessionPicker` yields nil from `Markdown()` and `Picker()`, and with them yields adapters that
  call through. Add `harness.Identifier` to the list in `TestTheTerminalAppAttaches` and assert
  `front.ClientInfo() == harness.ClientInfo{Name: "icebath", Kind: "tui"}`.
- **Confidence:** Confirmed

<a id="t244"></a>
### T244 · Low · Comment, hand-over-comment and line-length rule violations in the new code

- **Status:** open
- **Source:** H1-12 (Harness and kernel)
- **Files:** `internal/kernel/app/app.go:60`, `internal/kernel/app/app.go:79-80`, `internal/kernel/app/app.go:68`, `internal/kernel/app/app.go:175`, `internal/kernel/frontend.go:284-290`, `internal/kernel/start.go:72-83`, `internal/kernel/start.go:247`, `internal/kernel/compose.go:461-463`, `pkg/harness/frontend.go:128-129`, `pkg/harness/frontend.go:73`, `pkg/harness/frontend.go:517`, `pkg/harness/run.go:32`, `pkg/harness/run.go:126`, `internal/kernel/app/app_test.go:61`, `internal/kernel/app/boundary_test.go:183`, `internal/kernel/local.go:63`, `internal/kernel/start.go:718`
- **Origin:** staged (frontend.go:284-290 pre-existing)
- **Change:** New frontend plumbing and hand-overs.
- **Defect:** The `kernelapp.Module` comment says "New finds it", but `Attach` does. `New`'s comment says `Attach` is "invoked
  automatically by the harness before Start", but `kernel.Start` invokes it. The `reached` doc comment sits above `remote`'s, leaving
  `reached` undocumented and `remote` with a foreign first line. RULES §4.2 wants a one-line comment above every hand-over; the new ones
  have none: `Attach`, `p.c.Draw`, `p.ssc.Picking` in `Start`, `p.rn.Dedicated(true)`, and the `stopStatus` call in `stopFn`.
  `DeviceDeny` has no comment while its siblings do. The listed lines exceed the 140-column wrap.
- **Trace:** read of the cited lines.
- **Fix:** Rewrite the two `kernelapp` comments to name `Attach` and `kernel.Start`. Move the `reached` line above `func (p *Program) reached`.
  Add one-line purpose comments above each listed hand-over. Comment `DeviceDeny` ("DeviceDeny refuses the tool call."). Rewrap the
  listed lines at or under 140 columns.
- **Confidence:** Confirmed

<a id="t245"></a>
### T245 · Low · `e2e/controller.go` shadows the imported `emu` package with local variables

- **Status:** open
- **Source:** H1-13 (Harness and kernel)
- **Files:** `e2e/controller.go:18`, `e2e/controller.go:83-99`, `e2e/controller.go:110-111`
- **Origin:** staged
- **Change:** The emulator moved from `pkg/term` to `pkg/term/emu`. `Press` and `Click` renamed their local to `em`, because they need the
  package.
- **Defect:** `Screen` and `settle` still declare `emu := c.Seat.Emulator()`, shadowing the package of the same name inside those
  functions. It compiles today, but any later use of `emu.X` there fails with a confusing error, and the file now uses two names for
  the same thing.
- **Trace:** `e2e/controller.go:83` and `:110` declare `emu`; the package is imported at `:18`.
- **Fix:** Rename the locals in `Screen` and `settle` to `em`, matching `Press` and `Click`.
- **Confidence:** Confirmed

<a id="t246"></a>
### T246 · Low · The redemption HEAD is capped at two seconds, including the dial, for every first connection and every streaming call

- **Status:** open
- **Source:** U2-08 (Unstaged: hosts and clients)
- **Files:** `internal/client/local.go:21-22`, `internal/client/local.go:208-216`, `internal/client/local.go:284-293`, `internal/client/local.go:72-91`
- **Origin:** unstaged (claim 11)
- **Change:** `redeemHost` now wraps its context in `context.WithTimeout(ctx, ticketWait)` (2 s). It is used for the first redemption and for the probe before every non-replayable stream.
- **Defect:** The HEAD includes the dial, which `vouched` brackets with two control-channel `Identify` queries (`local.go:78-88`). The staged probe before a stream (`ensure`) and the staged `redeemHost` were bounded by the request's own context, which carries the window's request wait. On a busy host (a server doing startup recovery, a slow named pipe on Windows) a stream open or the first RPC now fails with a deadline error that the caller's own wait would have allowed.
- **Trace:** window opens `Watch` → `RoundTrip` (streaming) → `ticket(…, true)` → `redeemHost` → `WithTimeout(2s)` → dial plus two Identify queries plus HEAD → `context deadline exceeded`.
- **Fix:** Bound `redeemHost` by the request context alone, as the staged probe was, and keep `ticketWait` for the control-channel `Ticket` call only (`local.go:106-113`). Update the `ticketWait` comment to "ticketWait bounds one ticket request on the control channel."
- **Confidence:** Confirmed

<a id="t248"></a>
### T248 · Low · Yield parameters are decoded leniently and a decoding failure reaches the server as a raw Go error, and `localSchedules` carries a dead term

- **Status:** open
- **Source:** U2-10, H2-07 (Unstaged: hosts and clients)
- **Files:** `internal/server/host.go:385-411`, `internal/server/control.go:270-283`, `internal/kernel/host.go:377-389`
- **Origin:** unstaged (claims 4 and 5)
- **Change:** `Server.yield` unmarshals `params` with `json.Unmarshal`. `localSchedules` starts from `alone := !p.hosts() && !p.otherLocalHost(ctx)`.
- **Defect:** Every other control verb with parameters uses `strict` (unknown keys and trailing data refused). A malformed yield returns `json: cannot unmarshal …`, which `takeOver` embeds in its user-facing refusal (`host.go:470-471`), against RULES §7.1. The comment on `yieldRequest` says why the type exists, not what it is. In `localSchedules`, `!p.hosts()` can only be true when `share.hosted` is nil, where it adds nothing, and when a publication exists both terms are overwritten. The function still runs a control-channel `Observe` on every run of a hosting window for a value it throws away.
- **Trace:** `takeOver` → `query(VerbYield, request)` → window `answer` → `Server.yield` → `json.Unmarshal` error → `ControlError` text → `takenError`.
- **Fix:** Decode with `strict(params, &request)` and return `errors.New("The hand-over request is malformed. Start the server again.")` on failure. Replace the type comment with "yieldRequest is what a starting server sends with VerbYield: the features it offers, which the window applies once it has let go of the folder." In `localSchedules`, take the lock first. When `share.hosted` is non-nil use `hosted.Publishing() || hosted.SuccessorOffers(...)`. Otherwise release the lock, run `!p.otherLocalHost(ctx)`, then retake the lock and recheck `unhosted`, `Running` and `Unreached` before applying the result.
- **Confidence:** Confirmed

#### Also reported as H2-07 (Low): `yield` verb: misplaced type comment, an undescribed field, and a raw JSON error returned to the peer

- **Files:** `internal/server/host.go:139-140`, `internal/server/host.go:385-388`, `internal/server/host.go:404-409`
- **Origin:** unstaged
- **Change:** The `yield` verb takes `{"features": [...]}` params, and `Hosted.successor` keeps them for `SuccessorOffers`.
- **Defect:**
  - The comment on `type yieldRequest` reads "The successor cannot serve Hello until the window releases the socket.", which says nothing about the type (RULES §7.1).
  - The `successor` field comment says only when it is written, not what it holds.
  - A params object that fails `json.Unmarshal` returns the raw Go decoder error as the control-channel answer (`host.go:406-407`), where RULES §7.1 requires a plain sentence. The parse is also looser than the `strict()` parse the `ticket` verb uses (`control.go:303`, `control.go:307`).
- **Trace:** `takeOver` → `query(..., VerbYield, yieldRequest{...})` (`host.go:461-462`) → `answer` → `s.yield(peer, request.Params)` (`control.go:241`) → `json.Unmarshal` error returned as is.
- **Fix:**
  - Comment `yieldRequest` as "yieldRequest is the parameter object of VerbYield: the features the server taking the folder over offers."
  - Comment `successor` as "Features the server that took the folder over offers, written before yielded closes and read only after".
  - Parse with `strict(params, &request)` and return `errors.New("The hand-over request must carry only a list of features.")` on failure.
- **Confidence:** Confirmed

<a id="t249"></a>
### T249 · Low · `Own` gained an unreachable fallback that duplicates `windowed`'s rule

- **Status:** open
- **Source:** H2-05 (Server and API)
- **Files:** `internal/server/window.go:62-71`, `internal/server/window.go:33-41`, `internal/server/server.go:291`
- **Origin:** staged
- **Change:** `Own` checks `connect.CallInfoForServerContext(ctx).PeerAddr == ""` when no `ownKey` is in the context.
- **Defect:** `windowed` already sets `ownKey` from the same `PeerAddr == ""` test on every Connect request (`window.go:39-41`). The one Connect server always installs `windowed` (`server.go:291`), and HTTP API contexts carry no `CallInfo`. So the fallback never changes the result: dead code that leaves a second definition of an in-process request.
- **Trace:** any handler → `server.Own(ctx)` → `ownKey` is present whenever `CallInfo` is → fallback unreachable.
- **Fix:** Restore `Own` to `own, _ := ctx.Value(ownKey{}).(bool); return own`.
- **Confidence:** Confirmed

<a id="t250"></a>
### T250 · Low · Stale contracts and comments after `Tickets.Outstanding` started counting recent redemptions

- **Status:** open
- **Source:** H2-06 (Server and API)
- **Files:** `internal/server/tickets.go:187`, `internal/server/window.go:173`, `internal/server/control.go:116-117`, `internal/gateway/sleep.go:72`
- **Origin:** staged
- **Change:** `Outstanding` is now also true for `TicketLife` after any `Spend` (`tickets.go:192-194`).
- **Defect:**
  - `Server.Attaching` still says "a ticket was minted for it and not yet redeemed" (`window.go:173`).
  - The external control-protocol field `Status.Attaching` still documents "set while a minted ticket waits to be redeemed" (`control.go:116`).
  - The gateway hand still says "a client is attaching right now" (`gateway/sleep.go:72`).
  - The new `Outstanding` comment line is 147 columns (`tickets.go:187`; RULES §7.1 wraps near 140).

  External control-channel readers of the status verb are told something narrower than what the server now reports.
- **Trace:** control-channel `VerbStatus` → `control.go:237` → `Status.Attaching = tickets.Outstanding()` → true for 30 s after every redemption, against the field's doc.
- **Fix:** Reword `window.go:173`, `control.go:116` and `gateway/sleep.go:72` to say "a ticket was minted and not yet redeemed, or one was redeemed within TicketLife while its client finishes attaching". Wrap the `tickets.go:187` comment onto two lines under 140 columns.
- **Confidence:** Confirmed

<a id="t251"></a>
### T251 · Low · Watch streams register their view twice, through the presence interceptor and through `server.Viewing`, and `server.MoveViews(ctx)` is a second entry point for the same move

- **Status:** open
- **Source:** H2-08 (Server and API)
- **Files:** `internal/server/presence.go:473-487`, `internal/server/presence.go:524-528`, `internal/server/attached.go:51-68`, `internal/plugins/defaults/agents/agent/server/agent.go:1126-1145`, `internal/plugins/defaults/agents/agent/server/lifecycle.go:58-75`, `internal/plugins/defaults/agents/agent/server/greeting.go:40-41`
- **Origin:** staged
- **Change:** `AgentService.Watch` is a declared view procedure (`greeting.go:41`), so the `presenced` interceptor registers an attending view for it (`presence.go:526`). That view is retargeted by `RetargetView` and moved by `Windows.MoveViews`. The agent's `watch` also registers a second, non-attending view through `server.Viewing(ctx, ...)` (`agent.go:1128`) and re-registers it on every `Continued` event (`syncViewing`, `agent.go:1129-1137`). `moveViews` calls `Windows.MoveViews` through an anonymous-interface assertion and falls back to the package-level `server.MoveViews(ctx, ...)`.
- **Defect:** Two independent records track one stream's session. Every compaction moves both entries (`presence.go:304-312`), and `syncViewing` then replaces the second, so every path that changes the shown ID must keep both in step. The package-level `server.MoveViews(ctx)` runs only when `Agent.Attended` was never handed the windows, and then only with a request context. `Attended` always receives `registries.Windows` (`internal/plugins/defaults/agents/agent/agent.go:49`), and compaction runs on the turn's context, so the fallback is dead.
- **Trace:** `Watch` → `presenced` → `Windows.viewing` (entry 1) → `watchSession` → `Agent.watch` → `server.Viewing` → `Windows.Viewing` (entry 2) → compaction → `moveViews` → `Windows.MoveViews` moves both → `Continued` → `syncViewing` replaces entry 2.
- **Fix:**
  - Delete `server.Viewing` (`attached.go:51-59`) and the `stopViewing` and `syncViewing` code in `Agent.watch` (`agent.go:1128-1144`), so the interceptor's entry is the one record. `RetargetView` and `MoveViews` already keep it on the session shown.
  - Delete the package-level `server.MoveViews` (`attached.go:61-68`). Add `MoveViews(profile, from, to string)` to the agent's `Windows` interface (`lifecycle.go:40-45`) and call `windows.MoveViews` directly in `moveViews`, without the anonymous-interface assertion.
  - Keep `presence_test.go` and add a case asserting that `Shows(window, next)` is true after `MoveViews` with only the interceptor entry registered.
- **Confidence:** Plausible. Before deleting the second registration, check that every path in `Agent.watchSession`, `Agent.watch` and `view.go` that switches the shown session ID calls `server.RetargetView`. The current calls are `agent.go:1063` and `view.go:264`; any switch that lacks one must gain it.

<a id="t252"></a>
### T252 · Low · HTTP API idle accounting and refusal comments drifted

- **Status:** open
- **Source:** H2-09 (Server and API)
- **Files:** `internal/api/turn.go:196-198`, `internal/api/api.go:206-232`, `internal/api/chat.go:260`, `internal/api/responses.go:374-376`, `internal/api/sessionroutes.go:1109`
- **Origin:** staged and unstaged
- **Change:** `refusing` and `begin` also refuse paused profiles. `API.Attached` adds `a.attached` (streams and delivery waits) to `a.answering` (admitted turns).
- **Defect:**
  - The `refusing` doc still says it refuses only when "the server is shutting down or the profile is at MaxRuns" (`turn.go:196`).
  - A streaming chat, response or session-chat request holds both an `attend()` (`chat.go:260`, `responses.go:375`, `sessionroutes.go:1109`) and an admitted turn, so one request counts as 2 in `Attached()`. The gateway then logs "2 clients attached" (`gateway/sleep.go:170-171`) for one caller.
- **Trace:** streaming POST `/v1/chat/completions` → `attend()` (+1) → `begin` → `admit` (+1) → `API.Attached` = 2 → kernel `Clients` (`internal/kernel/start.go:267-272`) → `Gateway.awake`.
- **Fix:**
  - Reword the `refusing` doc to name all three reasons (shutdown, Emergency Stop, MaxRuns).
  - Make `answering` an admission counter only, and count presence once per unit of work:
    1. Move `defer a.attend()()` in `chatCompletions` above the `if Flag(body.Stream, false)` branch (`chat.go:259`), so the buffered `once` path is counted too. Do the same in `respond`: take it out of the `if streaming` block at `responses.go:374`. Add `defer a.attend()()` to the non-streaming session chat handler that calls `a.begin` at `sessionroutes.go:1071`.
    2. Add a `detached int` field to `API`, guarded by `a.mu`. In `startRun`, increment it just before the follow goroutine at `runs.go:745`, and decrement it with `lastDone = time.Now()` when that goroutine returns. This counts `/v1/runs` turns that outlive their request.
    3. In `API.Attached` (`api.go:220-232`), sum `a.attached + a.detached` and stop adding `answering`.
  - Extend `attached_test.go` with a streaming chat completion and a buffered one, asserting `Attached()` returns 1 while each runs and 0 with a fresh `lastDone` afterwards.
- **Confidence:** Confirmed

<a id="t253"></a>
### T253 · Low · Accepted coalesced events are dropped for good on a transient route-load or hold failure

- **Status:** open
- **Source:** U3-09 (Unstaged: supervision)
- **Files:** `internal/plugins/defaults/automation/webhooks/server/ingress.go:339-366`
- **Origin:** unstaged (claim 7 fix)
- **Change:** When routes cannot be loaded, or `holdCount` fails while paused, the latest and superseded entries are marked failed and the group is discarded.
- **Defect:** The senders already received `202 coalesced` and will not retry. A momentary store read error or a full disk during settle loses every event of the group, while the held-replay path in held.go keeps and retries its files. Dispatching on uncertain state was the bug, but failing without retry loses accepted work.
- **Trace:** `coalescer.settle` → `settled` (ingress.go:336) → `s.routes` error (ingress.go:344-348) or `holdCount` error (ingress.go:362-366) → `fail(…)` → group gone.
- **Fix:** On either failure, hand the group back to the coalescer for a retry instead of failing it. Add `coalescer.retry(group *pending, after time.Duration)`, which re-inserts it under its key with a timer, using exponential backoff from 5 s capped at `coalesce_max_wait`. Only after that deadline, mark the entries failed with the current reason. `stop`/`dropHook` already fail re-inserted groups on shutdown or route removal. Test: a store that fails once, then settles successfully on retry.
- **Confidence:** Confirmed

<a id="t254"></a>
### T254 · Low · Held-event replay runs on the webhooks maintenance goroutine and stalls inbox and listener upkeep

- **Status:** open
- **Source:** U3-10 (Unstaged: supervision)
- **Files:** `internal/plugins/defaults/automation/webhooks/server/listener.go:157-192`, `internal/plugins/defaults/automation/webhooks/server/listener.go:259-278`
- **Origin:** unstaged (claim 7 fix)
- **Change:** `keep` replays held events for every scheduled, unpaused profile, synchronously and inside the `Start` loop.
- **Defect:** A replay runs scripts (each up to the webhook script limit) and dispatches for every queued event. During that time the loop does not create inboxes for newly claimed profiles (forwarded events for them get `503 No icebath process is running profile`), does not rebind the listener after an address change, and does not react to `Enabled=false`.
- **Trace:** `Service.Start` (listener.go:172-191) → `keep` → `runHeldOf` loop (held.go:179-202) → `retake` → `script`/`dispatch`.
- **Fix:** In `keep`, start each profile's replay in a goroutine tracked by a `sync.WaitGroup` on `Service`, with the `Start` ctx. `replay.lock` already makes overlapping attempts no-ops. `Start` waits on the group before returning, inside its `Limit`. Replay then runs alongside the maintenance tick.
- **Confidence:** Confirmed

<a id="t255"></a>
### T255 · Low · `connect` abandons a dial that is still running when the attempt fails, and a parked link keeps it running indefinitely

- **Status:** open
- **Source:** U3-11 (Unstaged: supervision)
- **Files:** `internal/gateway/link.go:1050-1063`, `internal/gateway/link.go:942-960`
- **Origin:** unstaged (claim 6 added the `link.failed` path; the timeout path is pre-existing)
- **Change:** `connect` returns as soon as `Lost` closes `link.failed` during the dial, leaving `closeLate` to close whatever `Connect` returns.
- **Defect:** The dialing goroutine still runs `Platform.Connect(link.ctx, link)` with a live `link.ctx`. If the loss parked the link (a `Stop` error or a given-up contention), `ensure` never replaces it (link.go:958), so nothing cancels `link.ctx` until settings change, `Reconnect` or shutdown. A `Connect` blocked in a pairing wait, and any worker it started on `link.Context()`, keeps running against a link that is Failed and parked.
- **Trace:** adapter worker → `Link.Lost(Stop(err))` (link.go:339) → `fail` sets `outage.parked` → `close(l.failed)` → `connect` `case <-link.failed` (link.go:1060-1062) → return; `ensure` skips parked links (link.go:958).
- **Fix:** In `connect`, when the attempt ends in the `link.failed` or timeout branches and `link.parked()` is true, call `link.cancel()` after starting `closeLate`. A parked link takes no further work until a new link replaces it, and the canceled context stops the abandoned dial and its workers. Non-parked failures are already dropped, and their context canceled, by `ensure` at the retry time.
- **Confidence:** Confirmed

<a id="t256"></a>
### T256 · Low · `connect` raises a chat app list change for a Pending connection that is already ready

- **Status:** open
- **Source:** U3-12 (Unstaged: supervision)
- **Files:** `internal/gateway/link.go:1066-1078`
- **Origin:** unstaged (claim 6)
- **Change:** The staged code raised `platformsMoved` only when `Ready()` was not yet closed (`default:` branch). The new code raises it whenever `Ready()` is non-nil.
- **Defect:** When `Ready()` is already closed, the link's status has not changed (still Connecting), and promotion or failure raises its own change a few lines later. That is a redundant state delta on every Pending connect, which RULES.md §2.3 bans.
- **Trace:** `connect` → `Pending.Ready()` → `platformsMoved` (link.go:1071) → `hooks.ChangedPlatforms` to every watcher → promotion → `platformsMoved` again (link.go:1106).
- **Fix:** Raise the change only when the ready channel is not closed yet: `select { case <-ready: default: …platformsMoved…; select { case <-ready: case <-link.failed: case <-link.ctx.Done(): } }`.
- **Confidence:** Confirmed

<a id="t257"></a>
### T257 · Low · The update restart mark is set before the service manager's answer, and it is missing on the fallback stop path

- **Status:** open
- **Source:** U3-13, G2-09 (Unstaged: supervision)
- **Files:** `internal/kernel/start.go:251-254`, `internal/kernel/start.go:294-295`, `internal/install/ask.go:352-367`, `internal/kernel/stopping.go:101-117`, `internal/kernel/compose.go:1093`
- **Origin:** unstaged (claim 31 wiring)
- **Change:** `Deciding` calls `here.MarkUpdateRestart()` and then `p.stopOrdered(ctx)`.
- **Defect:** The mark (`rn.Restarting`, via `daemon.mark`) is set as soon as the update request is still live. That holds even when systemd reports an ordered `stop` job (`StopOrdered`, for example `systemctl stop` issued while the updater waits in `cameBack`). `settleStop` does not clear the mark, so chats are told icebath is restarting and it stays stopped. The fallback `p.stopOrdered(ctx)` after `Server.Serve` (start.go:294-295), which covers a stop the runner never wound down for, does not call `MarkUpdateRestart`, so a non-systemd supervisor's update restart on that path is announced as a shutdown.
- **Trace:** SIGTERM → runner `wind` (runner.go:505-511) → `decide` → `MarkUpdateRestart` → `p.restart(id)` → `daemon.mark` → `rn.Restarting` → `stopOrdered` → `update.Stopped` = `StopOrdered` → `Exiting(0, reasonStop)` with the restart mark still set → `notifyHalting` tells chats "restarting".
- **Fix:** Have `settleStop` return the `update.Stop` it settled, then call `here.MarkUpdateRestart()` from `settleStop` only when the answer is not `StopOrdered`. That covers both the `Deciding` path and the post-`Serve` fallback, because both go through `stopOrdered` → `settleStop` once. Remove the separate call in `Deciding`. Add a kernel test where an update ask is live and `Stopped` reports `StopOrdered`: the runner must not be marked restarting.
- **Confidence:** Confirmed

#### Also reported as G2-09 (Low): `MarkUpdateRestart` depends on the presence watcher having already processed `Go`

- **Files:** `internal/install/ask.go:352-367`, `internal/install/ask.go:417-427`, `internal/kernel/start.go:251-254`, `internal/kernel/stopping.go:99-116`
- **Origin:** unstaged
- **Change:** A supervised server spared by an update records the request ID in `p.updateRestart` when its watcher sees `Go`. `MarkUpdateRestart`, called by the runner's `Deciding` hook as a stop begins, marks the stop as a planned restart only when that ID's request is still live.
- **Defect:** The mark is lost when the stop signal arrives before the server's watcher has handled `Go`. `handOver` waits at most 3 s in `WaitNoticed` and then restarts the server from outside regardless. On launchd and Windows, `update.Stopped` returns `StopUnknown` (it only asks systemd), so `MarkUpdateRestart` is the only restart signal. Such a restart is then announced to chats as a stop, not as a restart.
- **Trace:** `run.restartServer` `handover.go:539` → `restartOther` (launchd `kickstart -k`) → SIGTERM → runner `Deciding` → `Presence.MarkUpdateRestart` `ask.go:354` → `p.updateRestart == ""` → return without calling `p.restart`.
- **Fix:** Make `MarkUpdateRestart` decide by itself. It reads `asksDir()`, and for every request with `Reason == Updating`, `State == going` and `held(r.By)` for which `r.names(self) && sparedRestart(r.Reason, r.wantOf(self.PID), self)` holds, it calls `p.restart(id)`. Remove the `updateRestart` field and its write in `answer`; the acknowledgment stays as it is. Extend `internal/install/ask_linux_test.go` with a case that calls `MarkUpdateRestart` without a prior `answer()` and expects one mark.
- **Confidence:** Confirmed (the dependency); the timing window is narrow

<a id="t258"></a>
### T258 · Low · The unit environment model still departs from systemd.exec for environment files and the system manager

- **Status:** open
- **Source:** U3-14 (Unstaged: supervision)
- **Files:** `internal/install/unit_linux.go:212-232`, `internal/install/unitfile_linux.go:102-107`, `internal/install/unitfile_linux.go:205-224`
- **Origin:** unstaged (claim 18) and pre-existing, reached
- **Change:** File values now override `Environment=`, specifiers are expanded only in inline values, and the manager environment is consulted only when neither names `ICEBATH_HOME`.
- **Defect:** (1) `EnvironmentFile=` accepts glob patterns that systemd expands. The code opens the literal pattern and rejects the unit. (2) With the `-` prefix systemd skips the file on any load error. The code skips only a missing file and rejects the unit when the file exists but cannot be read. (3) For system units (`own == false`), the system manager's environment (`DefaultEnvironment=` in system.conf, `systemctl set-environment`) is never consulted, though systemd passes it to every unit beneath `Environment=`. A system unit pinned only through the manager environment is misattributed.
- **Trace:** `systemdUnits` → `unitFile.unit` (unit_linux.go:188) → `fileEnvironment` per `envFiles` (unit_linux.go:219-225) → `getenv` (unit_linux.go:234-246) → `folderOf`.
- **Fix:** In `unit()`, expand each environment-file path with `filepath.Glob` after `specified`, reading matches in order (no match, without `-`, rejects). With `-`, skip on any read error. Fetch `systemctl show-environment` for the system manager too (cache it per scope in `systemdUnits`) and use it as the lowest layer for both scopes. When U3-05's `systemctl show` path is used, this fallback matters only when the manager does not answer.
- **Confidence:** Confirmed

<a id="t259"></a>
### T259 · Low · Weak spots in the new tests

- **Status:** open
- **Source:** U3-16 (Unstaged: supervision)
- **Files:** `internal/mcp/stdio_test.go:28-60`, `internal/terminal/stdin_test.go:18-43`, `internal/plugins/defaults/automation/teamspipeline/pipeline/pause_test.go:11-33`, `internal/runner/services_test.go:406-426`
- **Origin:** untracked / unstaged
- **Change:** New regression tests for claims 26, 24, 21 and 15.
- **Defect:** (1) `TestStdioCloseInterruptsBlockedSend` cannot fail at its 3 s guard without the fix. `Close` blocks on `sync.Mutex`, which is not durably blocking under `synctest`, so fake time never advances and the test hangs until the global `go test` timeout. (2) `TestPTYReaderFinishesWhenADescendantKeepsTheSlaveOpen` relies on `time.Sleep(100ms)` for the reader to enter the alive-phase read. If the reader starts after `done` closes, the staged code also passes, so the test does not reliably catch the regression. (3) `TestPauseBlocksNewMeetingJobsUntilTheDispatcherInterruptsActiveWork` exercises `admit` only, so a pause watcher re-added inside `Run` would not fail it. (4) The `AwaitVisible` subtest never exercises the `gone`/`until=down` path or the server's `visibleStandings` filter.
- **Trace:** each test file at the lines listed.
- **Fix:** (1) Wait for the result with a `select` on `closed` and on a channel that the fake stdin closes when `Close` is called, and assert `Close` returned before `stdin.closed` is signaled by anything else; or run it outside `synctest` with a real 3 s timer. (2) Replace the sleep with a hook-free synchronization: write one byte into `slave` and wait for it to appear in `j.output` before closing `done`, which proves the reader is inside the alive loop. (3) Drive `Run` with a job whose `run` blocks on its context (a `Client` returning a blocking Graph stub through `Helpers`) and assert that it keeps running after `Pausing` until `Halt`. (4) Add the profile-scoped cases from U3-02 against `service.Wait` with a context carrying a profile grant.
- **Confidence:** Confirmed

<a id="t260"></a>
### T260 · Low · Comment hygiene in the unstaged hunks

- **Status:** open
- **Source:** U3-17 (Unstaged: supervision)
- **Files:** `internal/install/unit_linux.go:165-166`, `internal/update/stopmark.go:82`, `internal/gateway/link.go:1064-1065`, `internal/runner/services.go:865-866`, `internal/install/ask.go:352-353`, `internal/terminal/jobs.go:797-798`, `internal/plugins/defaults/automation/teamspipeline/pipeline/pipeline.go:315-316`
- **Origin:** unstaged
- **Change:** New comments and functions.
- **Defect:** `unitDropIns`'s doc comment is an imperative ("Keep the first occurrence…") rather than saying what the function returns. `restartPolicy` has no doc comment. The listed comments wrap at about 100 columns instead of near 140 (RULES.md §7.1).
- **Trace:** n/a
- **Fix:** `// unitDropIns returns the drop-ins systemd applies to name: the first file of each basename in folder order, including masks, sorted by basename.` Add `// restartPolicy reads systemctl show output into the unit's active state and whether it restarts the server after launch.RestartExit.` Rewrap the listed comments to near 140 columns.
- **Confidence:** Confirmed

<a id="t262"></a>
### T262 · Low · `drive` calls the pause callback, which can read the disk, while holding the runner's main lock

- **Status:** open
- **Source:** G2-05 (Runtime operations)
- **Files:** `internal/runner/run.go:565-586`, `internal/runner/pause.go:30-36`, `internal/pause/pause.go:270-283`, `internal/pause/pause.go:326-331`
- **Origin:** staged
- **Change:** After `admit` succeeds, `drive` takes `r.mu` and calls `heldLocked`, which calls `r.holding(profile)`, so a pause that lands between admission and the `Running` state is honored.
- **Defect:** `r.holding` is `pause.Pause.Held`. Its `stop` method rereads the stop file with `os.ReadFile` whenever the cached reading is older than `fresh` (1 s), once for the global stop and once for the profile's. That disk I/O runs under `Runner.mu`, which `Halt`, `Awaiting`, `Scheduling`, `save` and every RPC snapshot also take. The run start also invokes a foreign callback under the lock, which the brief flags as a lifecycle hazard.
- **Trace:** `Runner.Dispatch`/`Run` `run.go:400,417` → `complete` → `drive` `run.go:558` → `r.mu.Lock()` `:576` → `heldLocked` `pause.go:31` → `Pause.Held` `pause.go:326` → `Pause.stop` → `readStop` → `os.ReadFile`.
- **Fix:** Keep the race closed without I/O under the lock. Under `r.mu`, set `run.State, run.Started = Running, time.Now()` and unlock. Then call `r.Held(run.Profile)` outside the lock. If it reports a pause, set `run.State = Waiting` under `r.mu`, call `r.free(run)` and `continue` the loop. `Halt` stops runs that are `Running`, and a pause writes its stop file before it calls `Halt`, so a pause either sees the run as `Running` and stops it, or `drive`'s later `Held` check sees the pause. Delete `heldLocked`.
- **Confidence:** Confirmed

<a id="t263"></a>
### T263 · Low · `Runner.Holds` consults registrants through an anonymous interface, top-level only, so each holder runs twice

- **Status:** open
- **Source:** G2-06 (Runtime operations)
- **Files:** `internal/runner/lifecycle.go:368-392`, `internal/runner/runner.go:327-348`, `internal/kernel/compose.go:637`, `internal/profile/profile.go:269-277`, `internal/plugins/defaults/automation/teamspipeline/runner.go:9-33`, `internal/plugins/defaults/agents/rooms/runner.go:11-14`, `internal/plugins/defaults/agents/rooms/profile/profile.go:25-40`, `internal/plugins/defaults/agents/bots/runner.go:9-25`, `internal/plugins/defaults/agents/bots/profile/profile.go:50-56`
- **Origin:** staged
- **Change:** `Runner.Holds` now also asks every element of `r.registrants` that satisfies `interface{ Holds(string) string }`.
- **Defect:** The loop iterates `r.registrants` instead of `r.all()`, so registrants inside nested `*runner.Registry` values are skipped, unlike every other capability lookup in the runner. The ability is an anonymous interface instead of a named capability (RULES §4.2). It also duplicates existing wiring. `Runner.Holds` is only reached through the profile registry (`compose.go:637` registers the runner as a `profile.Holder`). Every runner registrant that implements `Holds` is already wrapped by a profile registrant of its plugin: Teams `*pipeline.Pipeline` by `profileHost`, rooms `*turns.Runtime` by the rooms profile `registrant`, and bots `*relay.Relay` by the bots profile `registrant`. Each profile hold check therefore runs each of these `Holds` twice.
- **Trace:** `profile.Registry.Holds` `profile.go:269` → `Runner.Holds` `lifecycle.go:369` → loop `:383-389` → `Pipeline.Holds`, `Runtime.Holds`, `Relay.Holds`; the same function also calls each plugin's profile registrant → the same `Holds` again.
- **Fix:** Remove the registrant loop and the `registrants` clone from `Runner.Holds`, so it reports only the runner's own runs and background work. The profile registry stays the single host for profile holders, and no holder loses coverage, because each one is registered there.
- **Confidence:** Confirmed

<a id="t264"></a>
### T264 · Low · `Dedicated` leaves the schedule handoff machinery effectively unreachable, with comments that contradict it

- **Status:** open
- **Source:** G2-07 (Runtime operations)
- **Files:** `internal/runner/lifecycle.go:117-129`, `internal/runner/lifecycle.go:168-172`, `internal/runner/lifecycle.go:210-236`, `internal/runner/lifecycle.go:330-344`, `internal/runner/runner.go:386-389`, `internal/kernel/start.go:247`, `internal/kernel/start.go:281`
- **Origin:** staged
- **Change:** `Scheduling` requests a handoff (`want`) only when `!r.serving && r.dedicated`, and the kernel calls `Dedicated(true)` only in `serve()`, shortly before `Serve()`.
- **Defect:**
  - Terminals no longer request handoffs, but `wantPath` ("used by a terminal claiming profile from the server"), `wanted` ("whether a terminal process is requesting") and the yield branch ("Yield schedule ownership to the requesting terminal process") still describe one.
  - The only remaining requester is a standalone server between `Dedicated(true)` and `Serve()`. The only process that yields on a want is a serving one. A second serving process for the same profile folder cannot exist, because the control socket enforces one server per settings folder (`ErrControlConflict`). So no want ever makes another process yield.
  - When a want is still held at the moment `Serve()` flips `serving`, `Scheduling` sees its own want lock through `fsx.Locked` (a new descriptor conflicts with its own `flock`) and calls `letGo` on itself for one tick.
  - `Dedicated(false)` is never called, so its release branch (`lifecycle.go:121-127`) is dead code.
- **Trace:** `kernel.serve` `start.go:247` `Dedicated(true)` → scheduler tick → `Scheduling` `lifecycle.go:228` `want` → `start.go:281` `Serve()` → next tick `lifecycle.go:212` `r.serving && r.wanted(profile)` is true for its own lock → `letGo`.
- **Fix:** Remove the dead handoff machinery: the `dedicated` field, `Dedicated`, `want`, `wanted`, `wantPath`, the `wants` map with its release loops (`lifecycle.go:122-126`, `:158-160`, `:234-237`, `:354-357`, `runner.go:472-476`), the yield branch at `:212-216` and the `p.rn.Dedicated(true)` call in `internal/kernel/start.go:247`. Profile ownership between windows and servers is already settled by `localSchedules` and the host handoff in `internal/kernel/host.go:360-389`, which call `Schedules`. Rewrite the `Serve` and `serving` comments to say that the server claims schedules for every profile whose lock is free.
- **Confidence:** Plausible. Running `rg -n 'schedules.want|wantPath' --type go` and finding no reader outside `lifecycle.go`, plus confirming that `ErrControlConflict` is returned for a second server on one settings folder (`internal/kernel/start.go:288`), settles that no process ever yields to the want.

<a id="t265"></a>
### T265 · Low · `Asked.WaitNoticed` busy-polls every 50 ms, with the 3-second bound duplicated at both callers

- **Status:** open
- **Source:** G2-08 (Runtime operations)
- **Files:** `internal/install/ask.go:304-331`, `internal/install/ask.go:246-254`, `internal/update/apply.go:347`, `internal/update/handover.go:302`
- **Origin:** staged
- **Change:** `WaitNoticed` waits for each target's acknowledgment of `Go`/`Off` before `Close` removes the request. It is called with a literal `3*time.Second` in `callOff` and in `handOver`.
- **Defect:** The loop wakes every 50 ms, and each pass calls `a.Ack(p)` per process, which rereads every acknowledgment file through `a.Acks()`. That is N² file reads per tick and a busy-wait polling loop (RULES §2.3). The presence watcher on the other side already uses `fsx.NewWatch`. The same bound is repeated as a bare literal in two packages.
- **Trace:** `run.handOver` `handover.go:298-302` → `Asked.WaitNoticed` `ask.go:305` → the 50 ms loop → `Ack` → `Acks` → `os.ReadFile` for each target.
- **Fix:**
  - Rewrite `WaitNoticed` to read the acknowledgments once per pass (`acks := a.Acks()`, indexed by PID). It should wait on `fsx.NewWatch(answersDir(a.record.ID)).Changed()`, with `askPoll` as the fallback timer when `!watch.Trusted()`, the same way `Presence.watch` does (`presence.go:420-458`).
  - Apply the same change to `Asked.Wait` (`ask.go:257-284`).
  - Add a named constant `noticeGrace = 3 * time.Second` to the handover timings block in `internal/update/handover.go:21-31` and use it at both call sites.
- **Confidence:** Confirmed

<a id="t266"></a>
### T266 · Low · `Daemon.Install` decides whether to warn by matching a sentence written in another file

- **Status:** open
- **Source:** G2-10 (Runtime operations)
- **Files:** `internal/install/daemon.go:383-393`, `internal/install/unit_darwin.go:833-835`
- **Origin:** staged
- **Change:** `Install` appends "The running service still uses the old definition..." unless a line containing "still holds the earlier definition" is already present.
- **Defect:** The duplicate check depends on the exact wording of a user-facing sentence in `unit_darwin.go`. Rewording that sentence, or emitting a similar one from another backend, silently changes the output (a duplicate or a missing warning).
- **Trace:** `Daemon.Install` `daemon.go:364` → `Enroll` → darwin `enroll` `unit_darwin.go:833` appends the launchd line when `unit.outdated` → back in `daemon.go:388` the substring search.
- **Fix:** Drop the substring test. In `unit_darwin.go` `enroll`, stop appending the "launchd still holds..." line. Instead, let `Daemon.Install` compose the warning from structured state for every backend, `unit.Outdated()` together with `changed` and `before.Stale()`, using the backend's own manager name through `unit.Said()`.
- **Confidence:** Confirmed

<a id="t267"></a>
### T267 · Low · The update-restart acknowledgment test runs only on Linux

- **Status:** open
- **Source:** G2-12 (Runtime operations)
- **Files:** `internal/install/ask_linux_test.go:1-53`
- **Origin:** untracked
- **Change:** New test of `answer` plus `MarkUpdateRestart`. The file name restricts it to Linux.
- **Defect:** The contract under test (`ask.go`, `presence.go`) has no build tag and runs on darwin and windows. The test is Linux-only because it isolates the registry with `XDG_CACHE_HOME`, which `os.UserCacheDir` reads only on Linux.
- **Trace:** `install.Cache` `presence.go:65` → `os.UserCacheDir` (`$XDG_CACHE_HOME` on Linux, `$HOME/Library/Caches` on darwin, `%LocalAppData%` on windows).
- **Fix:** Rename the file to `internal/install/ask_test.go` and isolate the cache on every OS: `t.Setenv("XDG_CACHE_HOME", dir)`, `t.Setenv("HOME", dir)` and `t.Setenv("LocalAppData", dir)`.
- **Confidence:** Confirmed

<a id="t268"></a>
### T268 · Low · `run.close` goroutines sleep 5 s with no cancellation, delaying `Updater.Close`

- **Status:** open
- **Source:** G2-13 (Runtime operations)
- **Files:** `internal/update/apply.go:420-444`, `internal/update/update.go:145-150`
- **Origin:** pre-existing, reached by the change
- **Change:** The `close` step of the reworked update finalization is otherwise untouched.
- **Defect:** The `endSelf` and forced `stopsSelf` branches start `u.group` goroutines that call `time.Sleep(5 * time.Second)` and then `here.End(words)`. They ignore `u.ctx`, so `Updater.Close` (`u.cancel(); u.group.Wait()`) blocks for up to 5 s during shutdown, and `End` then runs on a presence that is already closing (RULES §2.3).
- **Trace:** `run.apply` `apply.go:284` → `close` `:411` → `go func(){ time.Sleep(5s); here.End(...) }` → shutdown → `Updater.Close` waits on `u.group`.
- **Fix:** In both goroutines, replace `time.Sleep(5 * time.Second)` with `select { case <-u.ctx.Done(): return; case <-time.After(5 * time.Second): }` and call `End` only on the timer branch.
- **Confidence:** Confirmed

<a id="t270"></a>
### T270 · Low · The share notice's wording fits only the terminal app but is also posted into chats

- **Status:** open
- **Source:** G2-15 (Runtime operations)
- **Files:** `internal/debug/debug.go:189-216`, `internal/debug/slash/slash.go:103-106`, `internal/debug/slash/slash.go:129-133`
- **Origin:** staged
- **Change:** `Notice` now opens with "Nothing has been uploaded yet. Choosing Share uploads ... Review the preview below before sharing."
- **Defect:** The `/debug` slash command posts the same `Notice` into chat apps, where nothing named Share can be chosen. It then appends its own "Nothing was uploaded. Use /debug share within 15 minutes...", so the message says nothing was uploaded twice. For `/debug full`, the chat message holds only the size and line count of the report, so "Review the preview below" points at a preview that is not there.
- **Trace:** `/debug` in a chat → `commands.summary` `slash.go:103` and `commands.collect` `slash.go:133` → `Debug.Notice`.
- **Fix:** Have `Notice(full bool)` return only the destination and contents sentences, starting at "This uploads ... to <first>". In `internal/debug/app/app.go`, prepend "Nothing has been uploaded yet. Choosing Share uploads it. Review the report below before sharing." when the terminal app renders the notice. The slash text keeps its own "Nothing was uploaded. Use /debug share..." sentence.
- **Confidence:** Confirmed

<a id="t271"></a>
### T271 · Low · A full status report can make network calls to delete pastes

- **Status:** open
- **Source:** G2-16 (Runtime operations)
- **Files:** `internal/debug/status/status.go:21-27`, `internal/debug/share.go:198-232`, `internal/debug/debug.go:116-121`
- **Origin:** staged
- **Change:** The debug status section calls `r.debug.Sweep(ctx)` before listing pending pastes.
- **Defect:** `Sweep` sends HTTP DELETEs, each bounded only by `debug.timeout`, for every overdue paste. Producing a status report, a read, now performs network side effects and can stall for that long. The `Tend` runner service already sweeps every 10 minutes (`debug.go:92`, `:116`).
- **Trace:** `StatusService` full report → `Status.Report` → the debug `report.Sections` `status.go:21` → `Debug.Sweep` → `service.Delete` over HTTP.
- **Fix:** Remove the `Sweep` call from `Sections`. List `Pending()` and mark overdue entries (`Due` before now) in the row as "Deleting on the next sweep", or filter them out, so the status stays accurate without I/O.
- **Confidence:** Confirmed

<a id="t272"></a>
### T272 · Low · The Windows uninstall finisher treats a dangling link as already removed

- **Status:** open
- **Source:** G2-17 (Runtime operations)
- **Files:** `internal/uninstall/finish_windows.go:49-63`
- **Origin:** staged (`Remove-TreeSafe` added), pre-existing existence test
- **Change:** Removal now goes through `Remove-TreeSafe`, which deletes reparse points without following them.
- **Defect:** The existence checks around it use `Test-Path -LiteralPath`, which returns `$false` for a symbolic link or junction whose target is gone. Such a path is logged as "was already removed" and left in place, and the post-removal check `-not (Test-Path ...)` likewise counts a link that is still there as removed. The Unix sibling checks `[ -e ] || [ -L ]`.
- **Trace:** `launch` `finish_windows.go:103` → the script's `foreach ($path in $paths)` → `Test-Path` `:50`.
- **Fix:** Add a helper `function Exists-Item([string]$p) { $null -ne (Get-Item -LiteralPath $p -Force -ErrorAction SilentlyContinue) }`. `Get-Item -Force` returns link items whose target is missing. Use it in both checks (`:50` and `:61`).
- **Confidence:** Plausible. Running PowerShell 5.1 `Test-Path -LiteralPath <dangling symlink>` and seeing `False` settles it.

<a id="t273"></a>
### T273 · Low · `launch.Registry.Take` hardcodes the sessions facet's `-r/--resume/-c/--continue` flags

- **Status:** open
- **Source:** G2-18 (Runtime operations)
- **Files:** `internal/launch/launch.go:150-158`, `internal/sessions/cli/launch.go:44-53`, `internal/kernel/local.go:74`
- **Origin:** staged
- **Change:** `Take` now stops at the first non-flag argument and copies the value following `-r`, `--resume`, `-c` or `--continue` without stopping.
- **Defect:** The generic launch registry names another facet's flags by literal, and the same list is repeated in `internal/kernel/local.go:74` and `internal/sessions/cli/launch.go`. Any other value-taking flag the sessions facet adds stops the scan at its value, and launch flags after it are no longer taken.
- **Trace:** `kernel.Start` `start.go:710` → `Launch.Take` → literal flag names at `launch.go:154`.
- **Fix:** Declare `--resume` (`-r`) and `--continue` (`-c`) as `launch.Flag` entries with `Value: "session"` in the sessions launch registrant, so `Take` handles them generically through `r.Flags()`. Remove the literal check from `launch.go` and read the values from `Given` in `internal/kernel/local.go` and `internal/sessions/cli/launch.go` instead of rescanning argv.
- **Confidence:** Confirmed

<a id="t274"></a>
### T274 · Low · Backup's nil ProfileStore and nil config branches exist only for tests, and the profile hold is skipped there

- **Status:** open
- **Source:** G1-16 (Backup and primitives)
- **Files:** `internal/backup/backup.go:319-345`, `internal/backup/plan.go:313`, `internal/backup/mend.go:285`, `internal/backup/plan_test.go:21`
- **Origin:** staged
- **Change:** `profileNames`, `profileExists` and `hold` fall back when `b.profiles == nil` (`hold` just runs `work`), and `buildParts` checks `b.config != nil`.
- **Defect:**
  - The only production constructor passes `backupProfileAdapter{p.pr}` (`kernel/compose.go:727`), and `b.config` is used unconditionally everywhere (`b.root()`).
  - These branches serve only `planHost`'s `New(cfg, nil, nil)`, so tests run restore and mend without the active-window hold they exist to protect.
  - `heal` still calls `b.profiles.Names()` directly (`mend.go:285`).
- **Trace:** Test → `planHost` → `New(cfg, nil, nil)` → `restore` → `hold` → bare `work()`.
- **Fix:**
  - Remove the nil branches. `profileNames` and `profileExists` become `b.profiles.Names()` and `Exists`, and `hold` always uses `b.profiles.Hold`.
  - Drop `b.config != nil`.
  - In the test files, add a `heldProfiles` type implementing `ProfileStore` over `config.Profiles()` and `config.Exists`, whose `Hold` counts calls and refuses when told to. Use it in `planHost`, and assert in a restore test that `Hold` ran with the scope's profiles.
- **Confidence:** Confirmed

<a id="t275"></a>
### T275 · Low · `TightenFile` differs between platforms and checks one file but tightens another

- **Status:** open
- **Source:** G1-17 (Backup and primitives)
- **Files:** `pkg/fsx/acl_windows.go:354-381`, `pkg/fsx/acl_windows.go:411-416`, `pkg/fsx/acl_other.go:15-25`, `pkg/fsx/lock.go:626-631`
- **Origin:** staged
- **Change:** New `TightenFile` on both platforms. Windows `tightenLockACL` calls it by path.
- **Defect:**
  - Windows `tightenLockACL` inspects the locked handle `f` but tightens whatever `path` names when it reopens it. Lock files are now opened with `FILE_SHARE_DELETE`, so they can be renamed away in between, and the DACL lands on a planted file.
  - Unix `TightenFile` runs `Lstat` and then a path-based `os.Chmod`, which follows a link swapped in between.
  - Unix refuses directories while Windows applies an inheritable DACL to them.
  - Both return `UnsafeLockError`, whose text says "The lock file …", for callers that are not lock files (`sqlitex/copy_windows.go:26`, xai notice marker).
- **Trace:** `openChecked` → `tighten` → `tightenLockACL(f, path)` → `TightenFile(path)` → `openEntry(path)`.
- **Fix:**
  - Windows: in `tightenLockACL`, open with `openEntry`, compare `VolumeSerialNumber` and file index with `f`'s handle, then `writeDACL` on that handle. Factor this as `tightenHandle(h)` and have `TightenFile` call it.
  - Unix: open with `O_RDONLY|O_NOFOLLOW|O_NONBLOCK`, `fstat` for a regular file, then `f.Chmod(0o600)`.
  - Both refuse directories.
  - Return a new `UnsafeFileError{Path}` ("… is not a regular file, so icebath did not change its permissions.") with `Unwrap` to `fs.ErrPermission`. `tighten` maps it to `UnsafeLockError`.
- **Confidence:** Confirmed

<a id="t276"></a>
### T276 · Low · Windows `Writers` asks for the owner but ignores it, while Unix reports a foreign owner

- **Status:** open
- **Source:** G1-18 (Backup and primitives)
- **Files:** `pkg/fsx/writers_windows.go:36-60`, `pkg/fsx/writers_unix.go:19-38`, `pkg/clipimage/find.go:39-42`
- **Origin:** staged
- **Change:** Windows `Writers` requests `OWNER_SECURITY_INFORMATION` and reports any non-admin writer SID.
- **Defect:** A file owned by another non-admin account implicitly lets that owner rewrite the DACL, yet Windows reports `""`. Unix reports "user X" for the same case. So the clipboard helper lookup trusts a binary that another user controls.
- **Trace:** `clipimage.Find` → `guarded` → `fsx.Writers`.
- **Fix:** After `sd.DACL()`, read `sd.Owner()`. If the owner is not self, Administrators, SYSTEM or TrustedInstaller, return `describeSID(owner)`. Add a Windows test with a file whose owner is set to a test account.
- **Confidence:** Confirmed

<a id="t277"></a>
### T277 · Low · Windows `discard` leaves `*.broken` lock files behind for good when the delete fails

- **Status:** open
- **Source:** G1-19 (Backup and primitives)
- **Files:** `pkg/fsx/lock_windows.go:61-71`
- **Origin:** staged
- **Change:** A failed `os.Remove(aside)` is now ignored.
- **Defect:** A scanner or indexer holding the renamed file without delete sharing leaves `<lock>.<hex>.broken` next to the lock forever. Nothing sweeps these files.
- **Trace:** `LockRecorded` → `breakLock` → `discard`.
- **Fix:**
  - In `discard`, open the aside file with `DELETE` access and call `SetFileInformationByHandle(FileDispositionInfoEx, FILE_DISPOSITION_FLAG_DELETE|FILE_DISPOSITION_FLAG_POSIX_SEMANTICS)`, falling back to `os.Remove`.
  - In `openLock`, sweep `path+".*.broken"` siblings that `os.Remove` can delete.
- **Confidence:** Confirmed

<a id="t278"></a>
### T278 · Low · `Adopt` leaves the child subreaper on when `Main` is already ending

- **Status:** open
- **Source:** G1-20 (Backup and primitives)
- **Files:** `pkg/proc/reap_linux.go:158-164`
- **Origin:** staged
- **Change:** `Adopt` returns `errUnkept` when `onFirst` fails.
- **Defect:** `PR_SET_CHILD_SUBREAPER` was already set at line 158. Orphans now reparent to this process with nobody reaping them, while `Adopted()` reports `Unadopted`.
- **Trace:** `server.Adopt` → `proc.Adopt` → prctl → `onFirst` returns false.
- **Fix:** On `!onFirst`, call `unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)` before returning.
- **Confidence:** Confirmed

<a id="t279"></a>
### T279 · Low · Process start times on macOS and BSD come from `ps` with one-second resolution, and the new `psWait` cannot stop a stuck `ps`

- **Status:** open
- **Source:** G1-21 (Backup and primitives)
- **Files:** `pkg/proc/standing_unix.go:20-50`, `pkg/proc/standing_unix.go:70-82`, `pkg/proc/standing.go:4-9`, `pkg/fsx/lock_darwin.go:16-28`
- **Origin:** staged (`psWait` added)
- **Change:** `ps` now runs under a 3-second context.
- **Defect:**
  - Every `Fares` or `Standing` call outside Linux forks `ps`. `running` and `update` call them in loops.
  - `lstart` has one-second resolution, and `startDrift` (200 units, 2 s) treats a reused PID started within 2 s as the same process.
  - `exec.CommandContext` kills `ps` on timeout, but `cmd.Output` still waits for a `ps` stuck in uninterruptible sleep.
  - `fsx/lock_darwin.go` already reads `kinfo_proc` through `sysctl` with microsecond start times.
- **Trace:** `running.ended` → `proc.Fares` → `Standing` → `StartTime` → `ps`.
- **Fix:**
  - Add `standing_darwin.go` and `standing_bsd.go` that read `unix.SysctlKinfoProc("kern.proc.pid", pid)` (start time and zombie state), keeping `ps` only for other Unix systems.
  - Make `SameStart` exact where the source is exact (Linux ticks, sysctl, Windows creation time), and keep the drift only for the `ps` fallback.
  - Run `ps` in a goroutine abandoned on the timeout.
- **Confidence:** Confirmed

<a id="t280"></a>
### T280 · Low · Copies saved from damaged databases pile up and are archived, and `MendPath` reports an unknown path as intact

- **Status:** open
- **Source:** G1-22 (Backup and primitives)
- **Files:** `internal/backup/mend.go:235-238`, `internal/backup/mend.go:179-181`, `internal/backup/doctor/doctor.go:74-76`, `internal/backup/plan.go:176-188`
- **Origin:** pre-existing (the damaged copy), reached through the new `MendPath`. The `MendPath` result is staged.
- **Change:** The doctor repairs one path through `MendPath`.
- **Defect:**
  - Each repair leaves `<db>.damaged-<stamp>.bak` next to the database. These are never pruned (emergency copies keep two, `update.go:150`), not excluded by `passing`, and archived as Data.
  - `MendPath` returns `damaged=false` for a path that no longer matches any registered database, and the doctor then says "… is now intact."
- **Trace:** Doctor repair → `checks.mend` → `MendPath` → `mendOne` → `sqlitex.Copy(db.path, aside)`.
- **Fix:**
  - Add `damagedInfix = ".damaged-"`, prune to the newest two with the emergency-copy helper, and add the infix to `passing`.
  - Make `MendPath` return `errors.New("<path> is no longer a registered database, so it was not repaired.")` when nothing matches.
- **Confidence:** Confirmed

<a id="t281"></a>
### T281 · Low · The package history detail view collapses multi-line step details into one line

- **Status:** open
- **Source:** G1-23 (Backup and primitives)
- **Files:** `internal/packages/app/history.go:133`
- **Origin:** staged
- **Change:** The detail text passes through `render.CleanLine`.
- **Defect:** `CleanLine` is `strs.Line`, which joins all fields with single spaces. A failure detail (`InstallError` keeps newlines, `package.go:292`) shows as one run-on line in the expanded view meant for full text.
- **Trace:** Packages app → history → `run` → `Detail`.
- **Fix:** `Detail: func(i int) []string { return strings.Split(strs.Full(render.Clean(steps[i].GetDetail())), "\n") }`.
- **Confidence:** Confirmed

<a id="t282"></a>
### T282 · Low · OSV pagination has no limit, and the cache writers write without the file lock after a timeout

- **Status:** open
- **Source:** G1-24 (Backup and primitives)
- **Files:** `internal/osv/audit.go:120-150`, `internal/osv/audit.go:280-287`, `internal/osv/osv.go:553-560`
- **Origin:** staged (locks), pre-existing (pagination)
- **Change:** `store` and `keepRecords` take `fsx.Lock` with `cacheLockWait`.
- **Defect:**
  - A configured endpoint that keeps returning `next_page_token` loops forever.
  - When the lock wait ends, both writers proceed without the lock, so a concurrent process's entries are overwritten.
  - Both writers hold the process mutex for the whole wait.
- **Trace:** `Audit` → `batch` loop. `Check` → `store`.
- **Fix:**
  - Cap pagination at 100 rounds and return "OSV kept paging past 100 pages; the audit stopped." when it is hit.
  - On a lock error, log at debug level and skip the write.
  - Load the file before taking the process mutex, and re-read it under the file lock.
- **Confidence:** Confirmed

<a id="t283"></a>
### T283 · Low · The startup watchdog exits without flushing queued log records, because `proc.Exit` flushes nothing

- **Status:** open
- **Source:** G1-25 (Backup and primitives)
- **Files:** `pkg/proc/service.go:46-49`, `internal/launch/startup.go:538-549`, `internal/logs/route.go:488-505`, `internal/kernel/start.go:88-91`
- **Origin:** pre-existing, reached by the change (`proc` exit path touched)
- **Change:** `Execute` clears `leaving` on return.
- **Defect:**
  - `proc.Exit` only sends the Windows service Stopped report and calls `os.Exit`.
  - The liveness and shutdown watchdogs call `kill`, which includes `p.lg.Spill()`.
  - `Startup.fire` logs "icebath server did not start serving …" and exits without a spill. A record queued while profile secrets were still loading (`route.go:495-503`), which is likely during startup, is lost.
- **Trace:** Startup watchdog → `fire` → `log.Error` → `proc.Exit`.
- **Fix:**
  - Give `Startup` a hand-over `Flushing(func())`, wired in `kernel/start.go` with `p.lg.Spill` and a one-line comment.
  - `fire` and `escort` call it before `proc.Exit`.
- **Confidence:** Confirmed

<a id="t284"></a>
### T284 · Low · New behaviour in this partition has no tests

- **Status:** open
- **Source:** E1-13 (Terminal)
- **Files:** `internal/terminal/sync.go`, `internal/terminal/needs.go:67-108`, `internal/terminal/terminal.go:821-846`, `internal/terminal/terminal.go:954-1000`, `internal/terminal/sudoask.go:168-316`, `internal/plugins/defaults/terminals/device/bridge/bridge.go:45-137`, `internal/plugins/defaults/terminals/device/bridge/route.go:90-104`, `internal/terminal/ledger.go:80-92`, `internal/terminal/streams.go:255-342`
- **Origin:** staged
- **Change:** These were added with no test: sync-back containment, `DirOnly` rules, `lockCreation` reference counting, `Lease.HostMounts`/`HostPath`, `SudoAsksFor` filtering and its retry when a listener subscribes, bridge `servingFor`/`fallbackWindowLocked`/`rebindRoutesFromLocked` and the new `noteLocked` rebind rule, `UnregisterChild`, and `Forward.close`.
- **Defect:** `rg -n "FileSync|SyncBack|writeSyncedFile|inferHostDir|lockCreation|HostMounts|HostPath|SudoAsksFor|servingFor|fallbackWindow|rebindRoutes|UnregisterChild" -g '*_test.go'` finds nothing. `route_test.go` tests only `grants`. The race-sensitive code in this list is unverified: the creation-lock refcount, the stamp-and-retry loop in `askWindows`, and route rebinding on `Unserve`/`Declared(nil)`/`Showing(off)`.
- **Trace:** n/a
- **Fix:** Add `internal/terminal/sync_test.go`. It drives `FileSync` with a `Transport` whose `BulkDownload` writes a tar built in the test, and covers: a `DirOnly` rule that is never uploaded or deleted, a new file in an empty `skills` folder, a target behind a host symlink ancestor, and `..` in an inferred path. Add the cases from E1-01, E1-02 and E1-04 to E1-08. Add `terminal_test.go` cases: concurrent `Acquire` on one key creates once and leaves `t.creating` empty afterwards, and `HostPath` resolves the longest mount first. Add `sudoask_test.go` cases: a `hears` that rejects returns `sudoUnheard` at once, and a listener subscribing during an ask receives it. Add `bridge_test.go` cases: a route falls back to a second serving window of the same device on `Unserve`, prefers a window that shows the session, and never picks a window whose stream cannot reach the profile.
- **Confidence:** Confirmed

<a id="t285"></a>
### T285 · Low · The bridge's `Moved` overwrites an existing continuation route without withdrawing it, and moves views that `MoveViews` already moved

- **Status:** open
- **Source:** E1-14 (Terminal)
- **Files:** `internal/plugins/defaults/terminals/device/bridge/bridge.go:289-318`, `internal/plugins/defaults/terminals/device/bridge/bridge.go:368-381`, `internal/server/presence.go:288-336`
- **Origin:** staged
- **Change:** `Moved` no longer returns when `b.routes[next]` exists. It also moves `c.views[old]` to `c.views[next]` and re-parents delegated children.
- **Defect:** (1) A route already stored for `next` is replaced silently. During compaction, `Windows.MoveViews` calls `Showing(to, true)` first, which creates a fresh route for `next`. That route is not withdrawn, and any `b.envs` entry bound to it keeps pointing at a route that is no longer in `b.routes`. `Declared(off)` and `Release` iterate `b.routes` only, so they never withdraw it. (2) `MoveViews` already moves the bridge's views through `Showing(to, true)` and `Showing(from, false)` (`presence.go:326-333`), so the view loop in `Moved` is redundant. On the compaction path it finds nothing to move, because the `PostCompaction` hook fires after `moveOnto`. If the hook ever ran first, the counts would double and `c.views[next]` would never drop to zero, which would keep the client record alive and bias `fallbackWindowLocked`'s preference for windows that show the session.
- **Trace:** compaction → `moveOnto` → `moveViews` → `Windows.MoveViews` → `bridge.Showing(window, profile, to, true)` → `noteLocked` → new route for `next` → `PostCompaction` hook → `bridge.Moved` → `b.routes[next] = route` (`bridge.go:317`).
- **Fix:** In `Moved`, when `b.routes[next]` exists and differs from `route`, call `withdrawLocked()` on it and repoint every `b.envs` entry bound to it to `route`. Delete the `c.views` loop, because views are maintained by `Showing` alone. Add a bridge test for this sequence: `Showing(to, true)`, then `Moved(from, to)`, then `Declared(window, off)`. The env bound to either route is withdrawn.
- **Confidence:** Confirmed (1); the view double count in (2) is Plausible. Settle it by checking whether any caller fires `hooks.Compacted` before `Agent.moveViews` for the same pair (`rg -n "hooks.Compacted\{" internal` and compare call order with `moveOnto`).

<a id="t288"></a>
### T288 · Low · Singularity tracks its remote kills but never waits for them at teardown

- **Status:** open
- **Source:** E1-17 (Terminal)
- **Files:** `internal/plugins/defaults/terminals/singularity/terminal/environment.go:43`, `internal/plugins/defaults/terminals/singularity/terminal/environment.go:197-217`, `internal/plugins/defaults/terminals/singularity/terminal/environment.go:219-235`, `internal/plugins/defaults/terminals/ssh/terminal/environment.go:313`, `internal/terminal/remote.go:90-127`
- **Origin:** staged
- **Change:** `killInside` adds each `LaunchRemoteKill` to `i.kills`.
- **Defect:** `Cleanup` runs `instance stop` without calling `i.kills.Wait`. The tracked list is never read, and a kill in flight (TERM, one second of grace, then KILL) is cut short by the instance stop. The SSH sibling waits (`ssh/.../environment.go:313`), and `RemoteKills`' own doc says this is what it exists for.
- **Trace:** `instance.Kill` → `killInside` → `i.kills.Add` … `Cleanup` → `instance stop`.
- **Fix:** In `instance.Cleanup`, call `i.kills.Wait(terminal.RemoteKillTimeout)` before `instance stop`, matching SSH.
- **Confidence:** Confirmed

<a id="t291"></a>
### T291 · Low · `term.CleanText` is added with no callers while eighteen sites spell out the same composition

- **Status:** open
- **Source:** E2-14 (Term package and tools core)
- **Files:** `pkg/term/strip.go:61-65`, `pkg/ui/render/content.go:18`, `pkg/ui/render/content.go:23`, `internal/tools/app/results.go:43`, `pkg/ui/field/field.go:107`, `pkg/tui/flow.go:89`, `pkg/ui/wm/intent.go:150`, `pkg/ui/cards/composer.go:606`, `pkg/ui/cards/form.go:433`, `internal/mcp/oauth.go:1825`, `internal/terminal/app/sudo.go:94`, `internal/sessions/status/status.go:27`, `internal/trajectories/app/app.go:370`, `internal/plugins/defaults/automation/batch/app/app.go:239`, `internal/plugins/defaults/automation/teamspipeline/app/app.go:125`, `internal/plugins/defaults/automation/kanban/app/app.go:488`, `internal/plugins/defaults/agents/bots/app/app.go:209`, `internal/plugins/defaults/agents/agent/app/paint.go:699`, `internal/plugins/defaults/agents/rooms/app/app.go:290`
- **Origin:** staged
- **Change:** `CleanText` = `StripToolMetadata(SanitizeDisplay(text))` was added.
- **Defect:** `rg CleanText` finds only the definition; every listed site still writes `term.StripToolMetadata(term.SanitizeDisplay(x))` (`oauth.go` in the reverse order).
- **Trace:** `rg -n 'StripToolMetadata\(term.SanitizeDisplay|SanitizeDisplay\(term.StripToolMetadata'`.
- **Fix:** Replace each composition with `term.CleanText(x)` (in `render.Clean`/`render.CleanLine` too, so UI callers keep using those).
- **Confidence:** Confirmed

<a id="t293"></a>
### T293 · Low · `term.Environ` case-folds variable names on Unix

- **Status:** open
- **Source:** E2-16 (Term package and tools core)
- **Files:** `pkg/term/shell.go:18-35`, `pkg/ui/cards/terminal.go:435`
- **Origin:** staged
- **Change:** The drop test now compares `strings.ToUpper(key)`.
- **Defect:** Windows environment names are case-insensitive, so folding is right there. On Unix `term`, `Lines` or `columns` are distinct variables from `TERM`, `LINES` and `COLUMNS`, and a user's exported lowercase variable is now dropped from every pane.
- **Trace:** pane start → `terminal.go:435` `term.Environ(os.Environ(), …)` → `shell.go:22-24`.
- **Fix:** Fold only when `runtime.GOOS == "windows"`; compare the key as is elsewhere.
- **Confidence:** Confirmed

<a id="t295"></a>
### T295 · Low · Reflow keeps a wide glyph in a one-column cell while printing replaces it with a space

- **Status:** open
- **Source:** E2-18 (Term package and tools core)
- **Files:** `pkg/term/emu/reflow.go:103-125`, `pkg/term/emu/print.go:83-87`
- **Origin:** staged
- **Change:** `print` now writes a blank cell when a width-2 rune meets a one-column region; `wrapCells` clamps `c.Width` to `w` and no longer emits an empty row first.
- **Defect:** After a resize to width 1, `wrapCells` stores the original two-column content with `Width = 1`, so the drawn glyph overflows into the neighboring cell, while text printed at that width shows a space. The two paths disagree for the same screen.
- **Trace:** `Emulator.Resize` → `reflow` (`reflow.go:8`) → `wrapCells` (`:110-112`).
- **Fix:** In `wrapCells`, when `c.Width > w` replace the cell with `uv.Cell{Content: " ", Width: 1, Style: c.Style, Link: c.Link}`, matching `print.go:85`.
- **Confidence:** Confirmed

<a id="t296"></a>
### T296 · Low · The SQLite reader re-implements `strs.Thousands` and leaves other object names unescaped

- **Status:** open
- **Source:** E2-19 (Term package and tools core)
- **Files:** `internal/tools/document/sqlite.go:102`, `internal/tools/document/sqlite.go:204-230`, `internal/tools/document/sqlite.go:131-135`, `pkg/strs/strs.go:170`
- **Origin:** staged
- **Change:** `formatCount64` was added because `strs.Thousands(int(count))` truncated on 32-bit; `sqliteHeader` escapes names, headers and messages.
- **Defect:** `strs.Thousands` is generic over `~int64` and already handles negatives, so `formatCount64` duplicates it. Index, view and trigger names at `:133` are written raw, so a name with a newline breaks the Markdown list the way table names no longer do.
- **Trace:** `sqliteOverview` → `formatCount64` (`:102`); `others` loop (`:132-134`).
- **Fix:** Delete `formatCount64` and call `strs.Thousands(count)`. Write `"- " + o.kind + " " + sqliteHeader(o.name)`.
- **Confidence:** Confirmed

<a id="t297"></a>
### T297 · Low · `appleUndo` exists only to undo a marker that no current code writes

- **Status:** open
- **Source:** E2-20 (Term package and tools core)
- **Files:** `pkg/termsetup/mac.go:25-26`, `pkg/termsetup/mac.go:153-170`, `pkg/termsetup/termsetup.go:141`
- **Origin:** pre-existing, reached by the change (the staged change rewrote `appleUndo`'s key quoting)
- **Change:** `appleUndo` now quotes the profile with `plistKey`.
- **Defect:** `applePlan` never modifies Terminal and nothing sets `icebathOptionAsMeta`; only an older release did (`git show 128cb00cf -- pkg/termsetup/mac.go`). `appleUndo` is a shim for existing installations, which RULES §1.2 voids.
- **Trace:** `rg -n appleMark` → `mac.go:26`, `:163`, `:167` only.
- **Fix:** Delete `appleMark` and `appleUndo`; make `Undo` for the Apple terminal return `Plan{Terminal: t, Notes: []string{"/terminal-setup never changes Terminal, so there is nothing to undo."}}`. Keep the test assertion that undo has no changes.
- **Confidence:** Confirmed

<a id="t298"></a>
### T298 · Low · A failed plist edit leaves the temporary copy behind, now possibly in `~/Library/Preferences`

- **Status:** open
- **Source:** E2-21 (Term package and tools core)
- **Files:** `pkg/termsetup/mac.go:51-70`, `pkg/termsetup/here.go:34-80`
- **Origin:** staged (the stop-at-first-error behavior is pre-existing)
- **Change:** When `TMPDIR` is empty the temporary copy is written next to the real plist instead of `/tmp`, under an unpredictable name.
- **Defect:** `Apply` returns at the first failing change, so if `PlistBuddy` or `defaults import` fails the trailing `{Path: copied}` removal never runs and `icebath-<domain>-<hex>.plist` stays in `TMPDIR` or in `~/Library/Preferences`, where it is read as an extra preference domain.
- **Trace:** `/terminal-setup` → `Apply` (`here.go:35`) → step 3 or 4 fails → `return` (`:77`) before step 5.
- **Fix:** Add `Cleanup bool` to `Change`; `throughCopy` sets it on the removal step. In `Apply`, when a change fails, still run every later change with `Cleanup` set before returning the error.
- **Confidence:** Confirmed

<a id="t299"></a>
### T299 · Low · The native V4A move can overwrite or truncate a destination and leaves partial copies

- **Status:** open
- **Source:** E3-11 (File tools)
- **Files:** `internal/plugins/defaults/tools/files/tools/opswrite.go:600-624`, `internal/plugins/defaults/tools/files/tools/opswrite.go:528-568`, `internal/plugins/defaults/tools/files/tools/v4a.go:416-421`, `internal/plugins/defaults/tools/files/tools/v4a.go:619-624`, `pkg/fsx/fsx.go:88-113`, `internal/plugins/defaults/tools/workspace/server/rename_darwin.go:11-22`
- **Origin:** staged
- **Change:** On the host, `move` replaced `mv` with `os.Lstat(dst)`, `os.MkdirAll` and `os.Rename`, plus an `fsx.Copy`-then-`os.Remove` fallback on `EXDEV` for regular files. `entryExists`, `applyDelete` and the move simulation inspect host paths natively.
- **Defect:** (1) The no-overwrite check and the rename are separate steps. `os.Rename` replaces a destination created in between, and on Windows it always passes `MOVEFILE_REPLACE_EXISTING`. (2) `fsx.Copy` opens the destination with `O_TRUNC` and no `O_EXCL`, so the cross-device fallback truncates a destination that appeared meanwhile. On a copy error it leaves a partial file. When `os.Remove(src)` fails after a good copy, it reports the original `EXDEV` error and leaves both files. (3) A symlink moved across filesystems now fails, where `mv` recreated it. (4) These host paths check `o.host`, not `o.native`, so they ignore the `native_read` setting that the rest of the tool honors (`tools.go:467`).
- **Trace:** `patch` V4A `*** Move File: a -> b` → `applyMove` `v4a.go:640` → `move` `opswrite.go:600-623`.
- **Fix:** Move the workspace plugin's no-replace rename (`renameFresh`: `renameat2(RENAME_NOREPLACE)` on Linux, `renamex_np(RENAME_EXCL)` on Darwin, `MoveFileEx` without the replace flag on Windows, link-then-unlink elsewhere) into `pkg/fsx` as `fsx.RenameFresh(src, dst string) error` with its `_linux`, `_darwin`, `_windows` and `_other` files. Both the workspace server and `move` call it. For `EXDEV`, copy to a temp file in the destination folder with `O_EXCL`, preserving mode. For a symlink, recreate it with `os.Readlink` and `os.Symlink`. Then `fsx.RenameFresh` the temp file into place and remove the source. On any failure remove the temp file and report the step that failed. Switch the host branches in `move`, `entryExists`, `applyDelete` and `validateV4A` to `o.native`, so the shell path serves when `native_read` is off. Tests: a move onto a destination created after the check fails with "destination already exists"; a cross-device move of a symlink recreates it.
- **Confidence:** Confirmed

<a id="t300"></a>
### T300 · Low · The checkpoints app's restore page has its own unconditional safety-snapshot claim and no place for removed files

- **Status:** open
- **Source:** E3-12 (File tools)
- **Files:** `internal/plugins/defaults/tools/checkpoints/app/app.go:684-711`, `internal/plugins/defaults/tools/checkpoints/server/server.go:245-269`
- **Origin:** staged (the page was reworked); adds a second claim site to A1-03 and A1-07
- **Change:** `report` sanitizes paths and is now evaluated lazily on each render.
- **Defect:** `report` prints "Your files were saved in a new checkpoint first, so you can undo this rollback." for every successful restore (`app.go:703`), independently of `server.Report`. A1-03's fix (a `safety` field) and A1-07's fix (a `deleted` list) name only `server.Report`, so the TUI page would keep claiming a snapshot that was skipped and would still never list removed files.
- **Trace:** checkpoints page → `rollback.restore` `app.go:611` → `CheckpointsService.Restore` → `report` `app.go:684`.
- **Fix:** Together with A1-03 and A1-07, change `report` to print the undo line only when `restored.GetSafety() != ""`, naming the short hash ("Your files were saved in checkpoint <hash> first, so you can undo this rollback."). Add `files("Removed (not in the checkpoint)", restored.GetDeleted())` to the `render.Blocks` call. Update the toast text in `restore` (`app.go:635-638`) to count removed files.
- **Confidence:** Confirmed

<a id="t301"></a>
### T301 · Low · A managed linter whose descendant keeps the output pipe open blocks the write call with no timeout

- **Status:** open
- **Source:** E3-13 (File tools)
- **Files:** `internal/plugins/defaults/tools/files/tools/lint.go:351-376`, `internal/terminal/proc.go:50-86`, `internal/terminal/proc_unix.go:205-213`
- **Origin:** staged
- **Change:** `managedLint` starts the linter with `terminal.Start`, reads at most 1 MiB, and runs a goroutine that kills the tree when the 30 s context expires.
- **Defect:** The goroutine also returns as soon as the direct child exits (`watched.Done()`). If a descendant still holds the pipe, `io.ReadAll` blocks until that descendant exits, and nothing kills it, because `killTree` on an exited leader signals the group only when `pgid` and `pgidStart` were recorded, which `terminal.Start` never does. Output over 1 MiB stops the read, the linter blocks writing to the full pipe, and the call is reported as "timed out after 30s" instead of as a lint result.
- **Trace:** `write_file x.ts` → `writeFile` `opswrite.go:339` → `lintDelta` → `lint` → `managedLint` `lint.go:351`.
- **Fix:** Have the watcher wait only on `ctx.Done()` and `stopWatch`, then call `watched.KillTree()`. Record the group in `terminal.Start` the same way `Watch` does (`groupOf`, `StartTime`) so an exited leader's group can still be signalled. After `io.ReadAll` returns on the limit, drain the rest with `io.Copy(io.Discard, …)` while the 30 s context still applies, and report "<program> output exceeded 1 MiB" when the limit was hit.
- **Confidence:** Plausible (settle with a test linter script that backgrounds `sleep 120 &` holding stdout and exits 0: `write_file` should return within 30 s).

<a id="t302"></a>
### T302 · Low · Verify's output tail counts dropped bytes but reports them as characters

- **Status:** open
- **Source:** E3-14 (File tools)
- **Files:** `internal/plugins/defaults/tools/verify/recipes/runner.go:42-97`
- **Origin:** staged
- **Change:** `drainTail` keeps the last 64 KiB of output and returns `dropped = total - tailBytes + trim`. `tailClipped` adds it to a rune count and prints "[N earlier characters omitted …]".
- **Defect:** `dropped` is a byte count, but the comment on `drainTail` says runes, and it is summed with `total - tailChars`, a rune count. For multibyte output the reported number is too high.
- **Trace:** `runPhase` `runner.go:265` → `drainTail` → `tailClipped` `runner.go:302`.
- **Fix:** Count runes in the dropped prefix while draining: before each overwrite of ring bytes, add `utf8.RuneCount` of the bytes being overwritten to a `droppedRunes` counter, handling the partial-rune boundary with the existing `trim` logic. Return that count in `capturedTail.dropped`, and fix the comment. Test: 100 KiB of a three-byte rune reports exactly the omitted rune count.
- **Confidence:** Confirmed

<a id="t303"></a>
### T303 · Low · The code-execution RPC reader now processes truncated lines, and its UTF-8 check can never fire

- **Status:** open
- **Source:** E3-15 (File tools)
- **Files:** `internal/plugins/defaults/tools/codeexec/tools/rpc.go:212-250`, `pkg/lines/lines.go:56-88`
- **Origin:** staged
- **Change:** `serveOne` reads with `lines.Next(reader, 16 MiB)`.
- **Defect:** `lines.Next` returns the bytes read before EOF or a read deadline, even with no newline. The old code dropped such a partial line. It also passes them through `strings.ToValidUTF8`, so the `!utf8.Valid(text)` branch at `rpc.go:232` is dead, and invalid input is rewritten to U+FFFD instead of being rejected.
- **Trace:** sandbox client → RPC socket → `serveOne` → `lines.Next` → `b.handle`.
- **Fix:** Act on a line only when it ended with `\n`. Have `lines.Next` report that with a fourth return value, or check `err == nil` before handling, as the old code did. Add a raw-bytes variant `lines.NextBytes` that skips `ToValidUTF8`, so the existing validity check rejects malformed requests. Test: a request cut off by a closed connection is not dispatched.
- **Confidence:** Confirmed

<a id="t304"></a>
### T304 · Low · Small staged defects in the file tools

- **Status:** open
- **Source:** E3-16 (File tools)
- **Files:** `internal/plugins/defaults/tools/files/tools/v4a.go:371`, `internal/plugins/defaults/tools/files/tools/tracking.go:360-375`, `internal/plugins/defaults/tools/files/tools/tracking.go:726`, `internal/plugins/defaults/tools/files/tools/tracking.go:782`, `internal/plugins/defaults/tools/files/tools/tracking.go:824`, `internal/plugins/defaults/tools/files/tools/paths.go:232-235`
- **Origin:** staged
- **Change:** These lines are part of the validation and tracking rewrite.
- **Defect:** (1) The delete case tests `pending[op.path] != ""` and then a closure checking key presence, which covers the first test (dead condition). (2) `pruneWritersLocked` scans every writer record, up to 4,096 paths times 16 entries, under the global `memory.mu` on every `noteWrite`, `writesSince` and `staleCheck`. A single `write_file` runs `staleCheck` twice (`staleBlock` and `editWarnings`). (3) `hostTilde` gained a nil guard on `o.r.terminal`, but `homes` (`guards.go:251`) dereferences the same field unguarded, so the guard protects nothing.
- **Trace:** `patch` → `validateV4A`; every write → `staleBlock`/`editWarnings` → `staleCheck` → `pruneWritersLocked`.
- **Fix:** (1) Reduce the case to `case hasPending(op.path), present[op.path]:` with a single key-presence check. (2) Track the oldest writer timestamp in `memory` (`oldest time.Time`) and skip the scan unless `now.Sub(oldest) > writerTTL`, recomputing `oldest` during the scan. (3) Remove the nil guard in `hostTilde`, since `registrant` always has a terminal (`tools.go:82`).
- **Confidence:** Confirmed

<a id="t306"></a>
### T306 · Low · The todo tool reads session history with a background context

- **Status:** open
- **Source:** E3-18 (File tools)
- **Files:** `internal/plugins/defaults/tools/todo/tools/tools.go:117`, `internal/plugins/defaults/tools/todo/tools/tools.go:196-210`
- **Origin:** staged (the signature of `current` changed)
- **Change:** `current` now takes `env` so it reads the call's profile.
- **Defect:** `handle` discards its `ctx` (`func (r registrant) handle(_ context.Context, …)`) and `current` calls `store.LatestResult(context.Background(), …)`, so a cancelled turn cannot stop the read.
- **Trace:** `todo` tool → `handle` → `current` → `LatestResult`.
- **Fix:** Name the context in `handle`, add a `ctx context.Context` parameter to `current`, and pass it to `LatestResult`. Change the carrier method in `internal/tools/tools.go:763` to `Carried(ctx context.Context, env *Env, session string) string`, and do the same for `Registry.Carried` (`tools.go:975`). Its one caller, `agent/server/compress.go:1476`, passes its compression context, and `todo`'s `Carried` passes the context to `current`.
- **Confidence:** Confirmed

<a id="t307"></a>
### T307 · Low · Probes no longer retry transient initial failures, and the sign-in probe ignores a configured connect timeout above 30 s

- **Status:** open
- **Source:** E4-06 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/mcp/tools/api.go:369-378`, `internal/plugins/defaults/tools/mcp/tools/server.go:262-264`, `internal/plugins/defaults/tools/mcp/tools/server.go:304-311`, `internal/plugins/defaults/tools/mcp/tools/server.go:935-941`
- **Origin:** staged
- **Change:** `probeWith` sets `srv.retries = 0` for every probe, and `run` parks after `initial > s.retries`. For the sign-in probe, it clamps `ConnectTimeout` to at most 30 s. `serveHTTP` uses `ConnectTimeout` as the probe's `ResponseHeaderTimeout`.
- **Defect:**
  - (1) The retry change is unconditional, so every Probe (`/mcp add` checks, `Probe` RPC, the sign-in probe) parks on the first non-permanent failure. Examples are "connection refused" while a just-started stdio or HTTP server is still binding, or a `npx`/`uvx` first-run download that exits once. At HEAD these were retried up to `maxInitialRetries` within the connect timeout. Retries cannot re-prompt the user, because `run` clears `signer` after the first attempt (server.go:262-263).
  - (2) A server configured with `connect_timeout: 120` gets only 30 s for its dial and TLS during sign-in, and, through `readTimeout`, 30 s for each response header. A slow server that works in the pool fails its sign-in probe after the user has already approved, even though the probe's overall budget (`waitTimeout`) is the full OAuth timeout.
- **Trace:** `Probe` RPC → `Manager.Probe` → `probe` → `probeWith` (api.go:375 `srv.retries = 0`) → `srv.start` → `run` → first transient error → `initial++ > 0` → `park` → probe fails. Sign-in: `Manager.signIn` → `probeWith(…, 0, loginTimeout)` → `s.ConnectTimeout = min(…, 30s)` (api.go:370) → `serveHTTP` `readTimeout = ConnectTimeout` (server.go:937) → `ResponseHeaderTimeout` 30 s.
- **Fix:**
  - (1) Remove `srv.retries = 0` from `probeWith`, so probes keep `maxInitialRetries` from `newServer`, bounded by `connectCtx`.
  - (2) Replace the clamp with `s.ConnectTimeout = cmp.Or(s.ConnectTimeout, 30*time.Second)`, which honors a configured value.
  - (3) Add tests. A probe against an HTTP stub that refuses the first connection and answers the second must succeed. A sign-in probe with `connect_timeout: 60` against a stub whose response headers take 40 s must succeed.
- **Confidence:** Confirmed

<a id="t308"></a>
### T308 · Low · Progress callbacks run after the tool call has returned

- **Status:** open
- **Source:** E4-07 (Browser and MCP)
- **Files:** `internal/mcp/session.go:241-251`, `internal/mcp/session.go:295-323`, `internal/mcp/inputs.go:106-114`, `internal/plugins/defaults/agents/agent/server/executor.go:854-873`
- **Origin:** staged
- **Change:** Progress notifications are queued (capped at 256, oldest dropped) and run on a background worker instead of on the read loop.
- **Defect:** The `defer delete(s.progress, key)` in `roundTrip` (inputs.go:110-114) removes the sink lookup, but callbacks already queued keep running after `CallTool` returns. The agent then publishes `WatchResponse_Progress` events for a tool call whose result is already published (executor.go:866-872), and frontends show progress on a finished call. Under a burst, the 256 cap drops the oldest updates, including another call's final `progress == total`.
- **Trace:** server `notifications/progress` → `Session.read` → `notified` → `dispatchProgress` queue → `CallTool` returns → worker runs `sink` → `executor.progress` → `publish`.
- **Fix:** Key the queue by progress token: `progressQueue map[string][]ProgressParams` plus an order slice, with the worker draining per key. In `roundTrip`'s deferred cleanup, under `s.mu`, delete the key's queued items, then wait for an in-flight callback of that key to finish. Track `progressBusy string` and a `sync.Cond` signaled when the worker finishes a callback. When dropping for the cap, drop the oldest non-final item of the busiest key, never an item with `total != nil && progress >= *total`. Add a session test: queue progress, finish the call, and assert no callback runs after `CallTool` returns.
- **Confidence:** Confirmed

<a id="t309"></a>
### T309 · Low · The `browser_exec` approval gate is skipped for isolated terminals, which is dead code and wrong in principle

- **Status:** open
- **Source:** E4-08 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/exec.go:672-693`, `internal/plugins/defaults/tools/browser/tools/tools.go:85-100`
- **Origin:** staged
- **Change:** `execute` looks up the terminal backend and skips the gate when `backend.Isolated`.
- **Defect:** `browser_exec` always runs Python on this computer. `hostExecBlocked` (called first, exec.go:657) already refuses every backend that is Remote, Container or sandboxed, and every `Isolated: true` backend (docker, modal, daytona, vercel, singularity) is also Remote and Container. So `isolated` is never true at exec.go:680, and the second `r.terminal.Configured` call and its error branch are redundant. If a backend is ever marked Isolated without being Remote or Container, host Python would run ungated, because the terminal's isolation says nothing about where `browser_exec` runs.
- **Trace:** `browser_exec` → `execute` → `hostExecBlocked` (refuses isolated backends) → `isolated` lookup (exec.go:672-679), always false → `Gate`.
- **Fix:** Delete the `isolated` lookup and gate whenever `call.Env.Gate != nil`.
- **Confidence:** Confirmed

<a id="t310"></a>
### T310 · Low · The sign-in link wait is duplicated in the RPC and the slash command

- **Status:** open
- **Source:** E4-09 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/mcp/server/server.go:589-642`, `internal/plugins/defaults/tools/mcp/slash/servers.go:117-151`
- **Origin:** staged
- **Change:** Both added `const prepareWait = 30 * time.Second`, the same watcher goroutine over `signin.Done`, and the same timeout and cancel text.
- **Defect:** There are two copies of one verb. RULES.md §2.2 requires rich verbs to share one layer called by `slash/` and `server/`. A change to one (for example, a different wait, or the case where `Link` returns after `Done` closed) will drift from the other.
- **Trace:** `Login` RPC → `signin.Login.Link(linkCtx)`. `/mcp-servers login` → `signIn` → the same code copied.
- **Fix:** Add `func (s *Signin) Prepared(ctx context.Context) (link, code string, err error)` in `tools/mcp/tools`, holding the 30 s wait, the `Done` watcher, the cancel-on-timeout and the two messages. Call it from both sites and delete both `prepareWait` constants. Add a `tools` test for `Prepared` covering three cases: the link becomes ready, the sign-in finishes before any link, and the 30 s wait expires (with `synctest`).
- **Confidence:** Confirmed

<a id="t311"></a>
### T311 · Low · `releaseSession` duplicates `ownerCfg` and does config I/O under `sessions.mu`

- **Status:** open
- **Source:** E4-10 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/sessions.go:441-460`, `internal/plugins/defaults/tools/browser/tools/sessions.go:523-583`
- **Origin:** staged
- **Change:** `stores.OnRelease` calls the new `releaseSession`, which groups the task's keys by owner profile and calls `cleanupTask` once per profile.
- **Defect:** `cleanupTask` ignores the profile when it collects keys and resolves each key's owner itself through `ownerCfg`, so the first call closes every session and later calls find none. The per-profile loop and its copy of `ownerCfg`'s three-step owner lookup are redundant. `releaseSession` also calls `r.config.Of(…)` (a profile config load) while holding `r.sessions.mu`, which blocks every browser call for the length of a disk read.
- **Trace:** session store release → `OnRelease` (tools.go:74) → `releaseSession` → `config.Of` under lock (sessions.go:567-568) → `cleanupTask` ×N.
- **Fix:** Delete `releaseSession` and register `stores.OnRelease(func(ctx context.Context, session string) { r.cleanupTask(ctx, r.config, session) })`. The improved `ownerCfg` already resolves each key's profile outside the lock.
- **Confidence:** Confirmed

<a id="t312"></a>
### T312 · Low · `http_get` lost the Browser Use fetch path

- **Status:** open
- **Source:** E4-11 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/exec.go:184-185`, `internal/plugins/defaults/tools/browser/tools/steps.go:1252-1253`, `internal/plugins/defaults/browsers/browseruse/browser/browser.go:43-89`
- **Origin:** staged
- **Change:** The Python `http_get` with `BROWSER_USE_API_KEY` set used `fetch_use.fetch_sync(url, headers=…, timeout_ms=…)`, Browser Use's cloud fetch, when that package was importable. It became a call to the Go helper, which always fetches from this computer.
- **Defect:** A feature is removed without replacement. Scripts that relied on Browser Use's fetch for pages that block plain clients now get the direct response.
- **Trace:** Python `http_get` → `call("http_get")` → `httpGet` → direct `client.Do`.
- **Fix:** Add an optional `Fetch func(ctx context.Context, cfg *config.Config, url string, headers map[string]string, timeout time.Duration) (string, error)` field to `browser.Provider`. Implement it in the `browseruse` plugin with the HTTP request the `fetch_use` package's `fetch_sync` issues to the Browser Use API, using the same `X-Browser-Use-API-Key` header as `create`. In `httpGet`, after `checkURL`, when `r.reg.browserUseByKey(r.cfg)` is true and the provider has `Fetch`, return its text, and otherwise fetch directly as in E4-02. Add a test with a provider stub.
- **Confidence:** Confirmed (the removal). The Browser Use endpoint is taken from the `fetch_use` package source when implementing.

<a id="t313"></a>
### T313 · Low · Dead and duplicated helpers

- **Status:** open
- **Source:** E4-12 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/browser/tools/realprofile.go:661-675`, `internal/plugins/defaults/tools/browser/server/server.go:33-39`, `internal/botdesktop/server/server.go:50-56`, `internal/plugins/defaults/tools/web/tools/reader.go:27-30`, `internal/plugins/defaults/tools/web/tools/tools.go:217-220`, `internal/mcp/session.go:282`, `internal/mcp/session.go:311`
- **Origin:** staged
- **Change:** `closeHolding` moved to `waitHeldGone`. The browser server copied botdesktop's `here`. The web tool added the same blocklist pre-check in `Fetch` and `extract`. The dispatch workers check `s.ctx != nil`.
- **Defect:** `waitGone` has no callers left. `here` is the fifth copy of the local-caller predicate (botdesktop, references, diagnostics, MCP serve, browser), and the copies differ in form. The botdesktop and browser copies re-check `PeerAddr == ""` after `server.Own`, which already falls back to that check (window.go:63-71), while the MCP copy does not. The blocklist loop is pasted twice. `s.ctx` is never nil outside `session_test.go:107`'s bare literal, so the guard serves only that test.
- **Trace:** n/a
- **Fix:** Delete `waitGone`. Add `func Here(ctx context.Context) bool` to `internal/server/window.go` (grant, `Own`, or empty peer address), and replace all five local `here` functions with it. Move the blocklist pre-check into a `func (r *registrant) screened(cfg *config.Config, asked request) (fixed map[int]*web.Page, safe []string, positions []int)` helper used by both `Fetch` and `extract`. Drop the `s.ctx != nil` guards and build the test's session with `NewSession` on a stub transport.
- **Confidence:** Confirmed

<a id="t314"></a>
### T314 · Low · The firecrawl browser plugin imports the firecrawl web-backend plugin

- **Status:** open
- **Source:** E4-13 (Browser and MCP)
- **Files:** `internal/plugins/defaults/browsers/firecrawl/browser/browser.go:19`
- **Origin:** pre-existing, reached by the change (the file's `create` was edited)
- **Change:** `create` now closes a session that came back without a CDP URL.
- **Defect:** The file imports `internal/plugins/defaults/webbackends/firecrawl/config`. RULES.md §4.3 bans plugin-to-plugin imports, with exceptions only for generator/speech pairs and `agents/agent` → `sessions/sqlite`.
- **Trace:** `browsers/firecrawl/browser` → `webbackends/firecrawl/config` (API key and base URL keys).
- **Fix:** Make Firecrawl one plugin. Move `internal/plugins/defaults/browsers/firecrawl/browser` to `internal/plugins/defaults/webbackends/firecrawl/browser`, and merge `browsers/firecrawl/config` (`Key`, `APIKeyEnv`) into `webbackends/firecrawl/config`. Export `RegisterBrowser(registries *plugins.Registries)` from `webbackends/firecrawl/firecrawl.go` to register the browser facet. In `internal/plugins/defaults/browsers/browsers.go`, call it in place of `firecrawl.Register(registries)`, so the cloud provider auto-detection order (browseruse, browserbase, firecrawl) is unchanged. Then delete `internal/plugins/defaults/browsers/firecrawl`. The browser facet then reads its own plugin's `config.APIKey`/`config.APIURL`, users keep one shared key, and no plugin imports another. Move `browsers/firecrawl` tests with the package and update the import paths.
- **Confidence:** Confirmed

<a id="t315"></a>
### T315 · Low · The first bridge for a profile reads every waiting approval session from the store while holding the service mutex

- **Status:** open
- **Source:** E4-14 (Browser and MCP)
- **Files:** `internal/plugins/defaults/tools/mcp/server/serve.go:330-361`, `internal/plugins/defaults/tools/mcp/server/serve.go:497-544`
- **Origin:** staged
- **Change:** `bridge()` marks every session in `approvals.Waiting()` dirty and calls `b.drainApprovals(ctx)` synchronously before returning.
- **Defect:** `drainApprovals` → `reconcileSession` → `b.store.Get(ctx, id)` runs once per waiting session inside `s.mu` (taken at serve.go:335, held by `defer`). Every concurrent `Bridge` call for any profile blocks on `s.mu` for the length of those store reads. The background `watchApprovals` worker started on the next line exists to do this work off the caller's path.
- **Trace:** `Bridge` RPC (serve.go:683) → `s.bridge(cfg)` → `s.mu.Lock()` → `drainApprovals` → `reconcileSession` → `store.Get` per session.
- **Fix:** Remove the synchronous `b.drainApprovals(ctx)` call. After `go b.watchApprovals(ctx)`, signal `b.notify` once (`select { case b.notify <- struct{}{}: default: }`) so the worker drains the sessions marked dirty above. A `permissions_list_open` that arrives first would then see an empty list until the worker finishes. To avoid that, change `open()` to `open(ctx context.Context)`, which calls `b.drainApprovals(ctx)` (outside `s.mu`) before reading `b.pending`, and pass the request context from its caller in `run` (serve.go:800). Add a test with a slow session store: a second profile's `Bridge` call returns while the first profile's drain is in progress.
- **Confidence:** Confirmed

<a id="t316"></a>
### T316 · Low · Stop, Steer, Interrupt and Redirect look the run up three times, so a compaction or take in between drops a stop or skips the write check

- **Status:** open
- **Source:** D1-05 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/server.go:522-542`, `internal/plugins/defaults/agents/agent/server/subagents.go:741-779`, `internal/plugins/defaults/agents/agent/server/redirect.go:100-111`, `redirect.go:131-150`, `internal/plugins/defaults/agents/agent/server/agent.go:990-1006`
- **Origin:** staged. Each handler now calls `scopedTip`, then `here(id)`, then `gate`, then an `Agent` method that calls `here(id)` again.
- **Change:** The handlers resolve an ID with `scopedTip` and then test `s.agent.here(id)` separately.
- **Defect:**
  - A compaction can run `moveOnto` between `scopedTip` and the handler's `here(id)` (`compress.go:1755`). Stop then sees no run under the old ID. `elsewhere` returns nil, because the old record's owner is empty or this process (`agent.go:1025-1027`). Stop returns an empty success while the turn keeps running under the new ID (`server.go:527-532`).
  - Redirect and Interrupt skip `gate` when `here(id)` is nil. `Agent.Redirect` then looks the run up again (`redirect.go:105`), and if a take registered it meanwhile, it writes the correction into a run the caller was never gated for. Interrupt does the same through `a.tree.find` (`subagents.go:308`).
- **Trace:** AgentService.Stop → `scopedTip` (returns old ID) → `moveOnto` runs → `here(old)` nil → `elsewhere(old)` nil → `StopResponse{}`.
- **Fix:**
  - Resolve the run once in each handler with `r := s.agent.serving(ctx, id)`.
  - If `r` is nil, keep the `elsewhere` path.
  - Otherwise call `gate(ctx, profile, r.sessionID())` and pass the gated run into new run-taking variants: `stopRun(r, turn)`, extracted from `StopTurn`; `redirectRun(ctx, r, text)`, extracted from `Agent.Redirect`; and `Interrupt`/`Steer` taking `r`.
  - The `Agent.*` ID-taking wrappers keep their behavior for in-process callers by resolving the run first.
  - Add a test that runs `moveOnto` between resolution and Stop. The simplest form calls `stopRun` on a run whose ID changed, and asserts that the turn halts.
- **Confidence:** Confirmed (the interleaving is narrow, but nothing prevents it)

<a id="t317"></a>
### T317 · Low · Nil guards and lazy initializers added to production code only to tolerate partial `&Agent{}` test fixtures

- **Status:** open
- **Source:** D1-06 (Agent server)
- **Files:**
  - `internal/plugins/defaults/agents/agent/server/lifecycle.go:126-156`, `200`, `297-300`, `580`, `698`, `758`, `797`, `808`
  - `server.go:126`, `493`
  - `agents.go:50`, `94`
  - `admit.go:823`
  - `queue.go:476`
  - `outgrown.go:252`
  - `hooks.go:747`, `854`
  - `enter.go:159`
  - `fixed.go:144`
  - `greeting.go:154`
  - `profiles.go:30`, `84`
  - `compress.go:1751`
  - `closes.go:488`
  - `withdrawn.go:86`
  - `crash.go:199`, `203`, `206`, `214`
- **Origin:** staged
- **Change:** The staged diff adds `lifeLocked`, `ensureLife` and nil checks on `a.life`, `a.runs`, `a.left`, `a.ended`, `a.commands`, `a.ctx`, `a.async` and `a.tree`. It also adds `cmp.Or(a.ctx, context.Background())` and `r != nil` checks in `unwound`.
- **Defect:**
  - `Register` builds every one of these (`server.go:70-106`, including `newAgentLife()`). In production the guards never fire. They exist because about 20 tests build bare `&Agent{…}` literals (`lifecycle_test.go:79`, `closes_test.go:85`, `view_test.go:58`, `goal_test.go:95`, `compaction_test.go:112`, and others).
  - This is production code shaped for tests, which RULES §6 bans. It also hides wiring mistakes that would otherwise fail loudly.
  - `take` calls `a.lifeLocked()` and discards the result (`lifecycle.go:300`).
  - `carryCloses` checks `a.closes.pending == nil` inside a branch that just read a non-nil value from it (`closes.go:488`).
  - In `unwound`, `r != nil` is dead: both callers dereference `r` right after (`crash.go:166`, `179`).
- **Trace:** `Register` (`server.go:71-102`) → every map and sub-struct already set → the guards are unreachable.
- **Fix:**
  - Add `func newTestAgent(t *testing.T, cfg *config.Config, stores *sessions.Registry) *Agent` to an existing `_test.go` helper file (for example `view_test.go`). It must build the same fields `Register` builds that do not need registries: `ctx`, `cancel`, `life: newAgentLife()`, `runs`, `ended`, `commands`, `left`, `rechecks`, `tree: newSpawnTree()`, `async: newDelegations(a)`, and the named memlocks.
  - Convert every `&Agent{…}` literal in the package's tests to it, setting the extra fields each test needs on the result.
  - Delete `lifeLocked` and `ensureLife`, use `a.life` directly as HEAD did, and remove every guard listed above.
  - In `withdrawn.go:86`, pass `a.ctx`.
- **Confidence:** Confirmed

<a id="t318"></a>
### T318 · Low · `moveViews` asserts an anonymous interface and keeps a fallback that can never act

- **Status:** open
- **Source:** D1-07 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/lifecycle.go:39-45`, `lifecycle.go:58-76`, `internal/plugins/defaults/agents/agent/server/compress.go:1782`, `internal/server/attached.go:61-68`
- **Origin:** staged
- **Change:** The new `moveViews` reads `a.life.windows`, type-asserts `interface{ MoveViews(profile, from, to string) }`, and otherwise calls `server.MoveViews(ctx, …)`.
- **Defect:**
  - `Attended` always stores the `*server.Windows` (`internal/plugins/defaults/agents/agent/agent.go:49`), which has `MoveViews`. So the assertion always succeeds.
  - The fallback looks for the request's server in `ctx` (`attached.go:63`). `moveOnto` passes a turn context (`compress.go:1782`, from `enter.go:224`, `outage.go:91` and others), which never carries `sharingKey`, so the fallback can do nothing.
  - `server.MoveViews` has no other caller.
  - The ad hoc single-method interface is the pattern RULES §6 bans.
- **Trace:** `moveOnto` → `moveViews(ctx, …)` → assertion on `*server.Windows` → `Windows.MoveViews`. The fallback is unreachable.
- **Fix:**
  - Add `MoveViews(profile, from, to string)` to the package's `Windows` interface (`lifecycle.go:40-45`) and give the test fakes that implement `Windows` the method.
  - Rewrite `moveViews(profile, previous, next string)` without `ctx`: read `windows` under `a.mu`, and call `windows.MoveViews` when it is non-nil.
  - Update the call at `compress.go:1782`.
  - Delete `server.MoveViews` from `internal/server/attached.go:61-68`.
- **Confidence:** Confirmed

<a id="t319"></a>
### T319 · Low · `carryWaits` drops a running wait when the file update fails or the wait lives in another profile's file

- **Status:** open
- **Source:** D1-08 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/logins.go:32-36`, `logins.go:432-440`, `logins.go:603-633`, `internal/plugins/defaults/agents/agent/server/commands.go:713-722`
- **Origin:** staged
- **Change:** `carryWaits` stops and deletes the timer under `previous`, then re-arms only the records it finds in the current profile's `account-waits.json`.
- **Defect:**
  - `storeWaits` logs and swallows write errors (`logins.go:437-439`). On any error, `moved` stays empty and the stopped timer is never re-armed, so the wait silently vanishes.
  - After `/profile` moves the session (`commands.go:713`), the record stays in the old profile's file (`w.Profile`), while `carryWaits` reads `r.profileName()`. Again the timer is stopped and nothing re-arms it.
- **Trace:** `moveOnto` → `carryWaits(profile, previous, next)` → timer stopped → `storeWaits` error, or no record in that file → no `arm`.
- **Fix:**
  - Change `accountWaits.timers` to `map[string]*armedTimer`, where `type armedTimer struct { timer *time.Timer; wait armedWait }`, and set both in `arm`.
  - `carryWaits` takes the in-memory `armedWait`, sets `Session = next`, re-arms it whatever the file outcome, and updates the file named by `wait.Profile`.
  - `fire`, `cancelWait` and `arm` follow the new type.
  - `Agent.Profile` rewrites the armed wait's `Profile` and moves its record between the two files.
  - Test: arm a wait, make the waits path unwritable (or move the profile), call `carryWaits`, and assert that a timer exists under `next`.
- **Confidence:** Confirmed

<a id="t320"></a>
### T320 · Low · `carryCloses` leaves the earlier session's stored close behind when the continuation already has one

- **Status:** open
- **Source:** D1-09 (Agent server)
- **Files:** `internal/plugins/defaults/agents/agent/server/closes.go:479-531`
- **Origin:** staged
- **Change:** New `carryCloses` moves the pending close and the orphan timer from `previous` to `next`.
- **Defect:**
  - When `a.closes.pending[next]` or `a.closes.orphans[next]` already exists, the entry for `previous` is deleted from memory, but its stored record (`keepClose`) for `previous` is never forgotten.
  - The record stays in the store until the next start's `ForgetFinishedViewerCloses` removes it.
  - A stopped orphan timer whose `close` was a restart end loses that end in memory without the record being removed.
- **Trace:** `moveOnto` → `carryCloses` → `pending[next] != nil` → `movedClose` stays nil → the `work` closure skips `forgetClose(previous, …)`.
- **Fix:**
  - Track `droppedClose` and `droppedOrphan` for the not-moved cases.
  - In `work`, call `a.forgetClose(ctx, previous, dropped…)` for them.
  - Test: pend closes on both IDs, call `carryCloses`, and assert that the runtime has no stored close for `previous`.
- **Confidence:** Confirmed

<a id="t322"></a>
### T322 · Low · The new carry, end and exhaustion paths have no tests

- **Status:** open
- **Source:** D1-11 (Agent server)
- **Files:**
  - `internal/plugins/defaults/agents/agent/server/closes.go:479`
  - `logins.go:224-305`, `logins.go:603`
  - `reacted.go:39`
  - `lifecycle.go:59`
  - `server.go:465`
  - `renew.go:74-84`
  - `delegate_child.go:1347-1355`, `1446-1456`, `1736`
- **Origin:** staged
- **Change:** These functions and branches are new or rewritten. `rg` over `*_test.go` finds a reference only to `scopedTip` (`view_test.go:207`).
- **Defect:** Nothing exercises the following:
  - `carryCloses`, `carryWaits`, `carryNotesLocked` and `moveViews` on `moveOnto`;
  - `mayEnd` (all branches);
  - `accountLimitFailure`, `limitResetAt`, `reportedAccountReset` and `cooldownMessage`;
  - the new `exhaustedAccount` gating and message;
  - the Renew orphan arming;
  - `goroutineStack`;
  - `siblingWrites` on failed children.

  The defects in D1-01, D1-08 and D1-09 went unnoticed for this reason.
- **Trace:** none, because no test reaches these paths.
- **Fix:** Add the following to existing test files in the package:
  - `compaction_test.go`: hold a run with a pending close, an orphan timer, an armed wait and next-turn notes, call `moveOnto`, and assert that each one is keyed under the child ID and gone from the parent.
  - `delegate_child_test.go`: a timed-out child with zero calls writes a diagnostic whose worker section is not empty, and a failed child that wrote a file the parent read sets `Stale`.
  - A table test in the same package for `accountLimitFailure` and `limitResetAt` over `*exhausted`, `Unready{StopWaiting}`, `Unready{StopBilling}`, `AuthError` (limited and entitlement), and `APIError` (rate limit, quota, overloaded with Retry-After).
  - The `mayEnd` and Renew cases described in D1-02 and D1-04.
- **Confidence:** Confirmed

<a id="t323"></a>
### T323 · Low · Pauses are reported with the wrong reasons: the bots relay uses the folder-move text and branches on it, and rooms report a pause as a busy database

- **Status:** open
- **Source:** D2-08 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/bots/relay/follow.go:25`, `follow.go:330-372`, `follow.go:417-419`, `internal/plugins/defaults/agents/bots/relay/outcome.go:85`, `internal/plugins/defaults/agents/rooms/seats/seats.go:286-288`, `seats.go:299-301`, `seats.go:342-344`, `internal/plugins/defaults/agents/rooms/turns/run.go:358-359`, `internal/plugins/defaults/agents/rooms/room/store.go:32`
- **Origin:** staged
- **Change:**
  - `follow` stops an unstarted reply with `heldWhy` when `r.host.Held(target)` reports a pause.
  - `judge` and `reconsider` detect the pause by comparing `reply.Failure == heldWhy`.
  - `Seats.Offer`, `Chunk` and `Dispatch`, and the worker's `answer`, return `room.ErrBusy` for a paused profile.
- **Defect:**
  - `heldWhy` reads "The profile folder is being moved, so the message is waiting until the move finishes." A user pause is shown with that text.
  - Control flow depends on comparing that sentence.
  - A guest host told the profile is paused sees "The rooms database is busy with another writer. Try again shortly."
- **Trace:** `/pause` → `Runner.Held` → relay `follow` → `f.stop(heldWhy, …)` → run failure text. Seat `Dispatch` → `room.ErrBusy` → API `busy` with the database message.
- **Fix:**
  - In the relay, add `pausedWhy = "The profile is paused, so the message waits until it is resumed."` and use it where the cause is `Held`.
  - Record the cause on `follow` as a field (`f.held bool`, set inside `stop`), and make `judge` and `reconsider` read that field instead of comparing failure strings.
  - In rooms, add `room.ErrPaused = errors.New("The profile is paused. The reply starts when it is resumed.")`, return it from the three seat methods and from `answer`, map it in `classified` (`rooms/api/members.go:63-107`) to 503 with code `busy`, and add it to the requeue set in `unstarted` (`run.go:448`).
- **Confidence:** Confirmed

<a id="t324"></a>
### T324 · Low · The bots and rooms profile registrants re-expose `Holds` methods the runner already reports, behind nil guards that cannot fire

- **Status:** open
- **Source:** D2-09 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/bots/profile/profile.go:50-56`, `internal/plugins/defaults/agents/rooms/profile/profile.go:30-43`, `internal/runner/lifecycle.go:368-391`, `internal/plugins/defaults/agents/bots/runner.go:9-11`, `internal/plugins/defaults/agents/rooms/runner.go:12`, `internal/kernel/compose.go:637`
- **Origin:** staged
- **Change:**
  - The bots profile registrant gained `Holds`, which delegates to `Relay.Holds`.
  - The rooms registrant gained `Holds`, which delegates to `Runtime.Holds` and `Seats.Holds`, and gained `runtime` and `seats` fields.
- **Defect:**
  - `Relay` and `Runtime` are runner registrants, and the runner is a profile registrant (`compose.go:637`). `Runner.Holds` already discovers their `Holds` by type assertion (`lifecycle.go:384`), so the two delegations repeat the same check.
  - The only new reach is `Seats.Holds`.
  - The `r.relay == nil`, `r.runtime != nil` and `r.seats != nil` guards cannot be false, because `Register` always passes the values (`bots.go:34`, `rooms.go:34`).
- **Trace:** `Profiles.Busy` → `Registry.Holds` → `Runner.Holds` → `Relay.Holds` and `Runtime.Holds`, and again → bots or rooms registrant → the same methods.
- **Fix:**
  - Delete the bots registrant's `Holds`.
  - The rooms registrant's `Holds` keeps only `r.seats.Holds(name)`, and its `runtime` field and parameter are removed (update `rooms.go:34`).
  - Drop the nil guards.
- **Confidence:** Confirmed

<a id="t325"></a>
### T325 · Low · ACP keeps a request ID in flight until after its reply and `After` step have run, so a client that reuses the ID at once is refused as a duplicate, and nothing tests the new keying

- **Status:** open
- **Source:** D2-10 (Agent app and worktrees)
- **Files:** `pkg/acp/conn.go:294-345`, `pkg/acp/conn.go:348-385`, `internal/acp/editor.go:595-614`
- **Origin:** staged
- **Change:**
  - `requestKey` normalizes IDs: decoded text for strings, raw text for numbers.
  - `answer` rejects an ID already in `serving` with "duplicate in-flight request id".
- **Defect:**
  - `respond` writes the reply and runs `Then.After` before `answer`'s deferred function deletes the key. For `session/new`, `session/load` and `session/fork`, `After` advertises commands and starts the watch.
  - JSON-RPC 2.0 lets a client reuse an ID once it has the response. A client that does so at once can get the duplicate error for a valid request.
  - Numeric IDs `1` and `1.0` get different keys.
  - The detail string is not a sentence.
  - No test covers string and numeric cancel keys or duplicate rejection.
- **Trace:** peer `session/new` id 7 → `answer` → `respond` writes the result → peer sends id 7 again → read loop → `answer` finds `serving["n:7"]` → error.
- **Fix:**
  - Move the `delete(c.serving, key)` into the `reply` closure in `respond`, before `c.write`. Pass `key` into `respond`. Keep the deferred `cancel()`.
  - Normalize numbers in `requestKey` by decoding them with `json.Number` and formatting the canonical integer when the value is integral.
  - Make the detail "The request id is already in use by a request that has not finished.".
  - Add `pkg/acp/acp_test.go` cases:
    - `$/cancel_request` with `"requestId":"a"` cancels a request sent with id `"a"`.
    - A second request with an in-flight id gets `CodeInvalidRequest`.
    - An id reused right after its response is served.
- **Confidence:** Confirmed

<a id="t326"></a>
### T326 · Low · `pkg/calls.opens` hand-types the procedure names that this diff had to correct, and nothing tests `Restartable` or the restart replay it enables

- **Status:** open
- **Source:** D2-11 (Agent app and worktrees)
- **Files:** `pkg/calls/calls.go:107-116`, `internal/client/bound.go:102-109`, `internal/client/restart.go:84-200`
- **Origin:** staged (the corrected names) on top of a pre-existing hand-written list
- **Change:** The names change from `SessionsService` to `SessionService`. That makes `restarts` reachable for Create, Branch, Get and Resolve for the first time.
- **Defect:**
  - The list duplicates generated constants, and the earlier typo kept the replay path dead without any test noticing.
  - Neither `pkg/calls/calls_test.go` nor `internal/client` has a case for `Restartable` or `restarted.replay`.
- **Trace:** client unary call → `bounds.intercept` → `calls.Restartable(spec.Procedure)` → `restarts`.
- **Fix:**
  - Build `opens` from `sessionsv1connect.SessionServiceCreateProcedure`, `SessionServiceBranchProcedure`, `SessionServiceGetProcedure` and `SessionServiceResolveProcedure`.
  - Add `TestRestartableNamesSessionOpens` to `calls_test.go`, asserting true for the four and false for `SessionServiceDeleteProcedure`.
  - Add a client test that drives `restarted.Receive` with a lost-connection error and a request without `request_id`, asserting that no replay happens.
- **Confidence:** Confirmed

<a id="t327"></a>
### T327 · Low · The Windows tree kill is written twice, and the Windows copy fallback for `.worktreeinclude` fails on the first symlink

- **Status:** open
- **Source:** D2-12 (Agent app and worktrees)
- **Files:** `internal/git/proc_windows.go:14-29`, `internal/client/device_windows.go:15-31`, `internal/worktrees/gitops.go:115-157`
- **Origin:** staged (`proc_windows.go`, and `copyTree` touched). The symlink failure is pre-existing, reached by the change.
- **Change:** `git.group` on Windows now adds `CREATE_NEW_PROCESS_GROUP` and a `taskkill /T /F` cancel. `copyTree` now skips non-regular files. The file compiles: the `windows.CREATE_NEW_PROCESS_GROUP` constant is untyped, and `proc.Helper` exists with that signature.
- **Defect:**
  - The same `taskkill` tree kill exists in `internal/client/device_windows.go:21-31`.
  - `copyTree` is the Windows fallback for when `os.Symlink` fails (`gitops.go:116-124`), and it calls `os.Symlink` again for every symlink inside the folder (`gitops.go:141-146`). That fails for the same reason and aborts the whole copy.
- **Trace:** `copyIncludes` → `os.Symlink` fails (no Developer Mode) → `copyTree` → symlink entry → `os.Symlink` error → the copy stops.
- **Fix:**
  - Add `func KillTree(cmd *exec.Cmd) error` to `pkg/proc` (`proc_windows.go`: `taskkill /T /F` with a five-second context, falling back to `Process.Kill`; `proc_unix.go`: `syscall.Kill(-pid, SIGKILL)`). Use it in `git.group` (both platforms) and in `client.killGroup`.
  - In `copyTree`, when `os.Symlink` fails, copy the link's target with `fsx.Copy` if it resolves to a regular file inside `src`. Otherwise skip it with a debug log, and continue either way.
- **Confidence:** Confirmed

<a id="t328"></a>
### T328 · Low · Agent chat screen: the WaitAccount result lands on a window that moved on, nil checks come after the dereference, and owner text is matched by substring

- **Status:** open
- **Source:** D2-13 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/agent/app/chat.go:2186-2212`, `chat.go:740-747`, `internal/plugins/defaults/agents/agent/app/app.go:373-375`, `app.go:409-410`, `internal/plugins/defaults/agents/agent/app/sessions.go:466-469`, `sessions.go:581-583`, `sessions.go:1160-1164`, `internal/plugins/defaults/agents/agent/app/goals.go:285-289`
- **Origin:** staged (the closure existed before, and its new cases were added in this diff)
- **Change:**
  - The failure card's "Send it again at" action handles the `retried` state and the missing `retry_at`.
  - `rekeyed` and `hold` notify registry watchers.
  - `closed` batches `d.registry.notify()`.
  - Owner notices skip the clone advice when the text already contains "Clone it".
- **Defect:**
  - The WaitAccount callback captures `id` but has no `epoch` check. When the window has switched sessions or compacted before the RPC returns, `c.log.note` and `c.dropFailure()` act on the new session.
  - `rekeyed` checks `c.kit != nil` after dereferencing `c.kit.WM` on the line above.
  - `hold` guards `d.registry != nil`, while `closed` calls `d.registry.notify()` without that guard.
  - `strings.Contains(said, "Clone it")` decides copy by substring in four places.
- **Trace:** failure card → "Send it again at …" → `WaitAccount` → the user switches sessions → the callback drops the new session's failure card.
- **Fix:**
  - Capture `epoch := c.epoch` with `id, on`, and return nil from the callback when `epoch != c.epoch || id != c.id`.
  - Remove the dead `c.kit != nil` and `d.registry != nil` checks, because both are always set in `Screens` and `newChat`.
  - Make `sessionRunBy` return `(said string, cloneAdvised bool)`. Return true for `kanbanRunBy`, and have the four callers append their advice when it is false.
- **Confidence:** Confirmed

<a id="t329"></a>
### T329 · Low · The `/subgoal` usage text was not updated for the new verbs

- **Status:** open
- **Source:** D2-14 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/agent/slash/slash.go:307`, `internal/plugins/defaults/agents/agent/slash/goal.go:142-174`
- **Origin:** staged
- **Change:** `/subgoal` gained `add <criterion>`, `-- <text>` and `rm N`, and now refuses `remove` and `clear` with extra text.
- **Defect:**
  - `SubgoalUsage` still reads `[<text> | remove N | clear]`, so help and completion never show `add`, `--` or `rm`. The error messages point users at `/subgoal -- <text>`, which help does not list.
  - `GoalUsage` lists `-- <text>`, so the two commands now disagree.
- **Trace:** `/help subgoal` → `SubgoalUsage`.
- **Fix:** Set `SubgoalUsage = "[<text> | -- <text> | add <criterion> | remove N | clear]"`, which lists `rm` through its `remove` form as `QueueUsage` does.
- **Confidence:** Confirmed

<a id="t330"></a>
### T330 · Low · Nil guards and fallbacks that cannot fire in production were added to serve partial values

- **Status:** open
- **Source:** D2-15 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/agent/references/documents.go:39-45`, `internal/plugins/defaults/agents/agent/references/url.go:28-30`, `internal/plugins/defaults/agents/agent/summary/summary.go:102-105`, `summary.go:117`, `internal/plugins/defaults/agents/agent/summary/summary_test.go:61-65`, `internal/plugins/defaults/agents/agent/app/splash.go:166-174`, `internal/plugins/defaults/agents/bots/relay/follow.go:330-335`, `internal/plugins/defaults/agents/rooms/turns/runtime.go:257-259`
- **Origin:** staged
- **Change:**
  - `documentText` checks `ask.Config` and `b.pages` for nil, and `page` checks `b.pages`.
  - `Tally.Tools` and `Tally.Record` accept a nil receiver, and a test calls them on nil.
  - `splash` falls back to `time.Sleep` when `kit.Env.Ctx` is nil.
  - The relay and rooms loops check `r.host != nil`.
- **Defect:**
  - Each guard is unreachable in production:
    - `expand` returns before the plugin when `cfg == nil` (`references.go:354`).
    - `Register` always passes `registries.Web` (`agent.go:67`).
    - `Tallied` always builds a `&Tally{}` (`turns/turns.go:31`), and `Line` dereferences `t` anyway.
    - `Kit.Env.Ctx` is always set.
    - The relay and rooms loops dereference `r.host` unconditionally on the next lines (`follow.go:349`, `runtime.go` throughout).
  - The guards hide wiring mistakes, and the nil-tally test asserts behavior production never has.
- **Trace:** `Register` (`agent/agent.go:67`) → every `builtin` field set. `Tallied` → `&summary.Tally{}`.
- **Fix:**
  - Remove the eight guards and the `splash` sleep fallback.
  - Delete the nil-tally lines from `TestRecordSkipsFailuresAndOwnWork`.
- **Confidence:** Confirmed

<a id="t331"></a>
### T331 · Low · The new failure, worktree, reference and git behavior has no tests

- **Status:** open
- **Source:** D2-16 (Agent app and worktrees)
- **Files:** `internal/plugins/defaults/agents/agent/failure/surface.go:94-111`, `surface.go:68-88`, `internal/worktrees/sweep.go:236-300`, `internal/worktrees/live.go:177-206`, `internal/worktrees/archive.go:226-310`, `internal/worktrees/subagent.go:59-74`, `internal/references/references.go:460-545`, `internal/git/git.go:158-394`
- **Origin:** staged
- **Change:**
  - `HasLimitReset` is new, and the non-retryable and layer sets grew.
  - The worktree, reference and git behavior listed above is new.
- **Defect:**
  - The failure package has no `_test.go` file at all.
  - `rg` over `internal/worktrees/*_test.go` finds no reference to any of these:
    - `orphanBranches` and `pruned`;
    - `stores`;
    - the containment checks in `writeRaw`;
    - `cleanupFailedAdd` on the subagent path;
    - the subagent pid lock.
  - `internal/references` has no test files.
  - `git_test.go` does not exercise `execDriverKey`.
  - The defects in D2-01 to D2-05 went unnoticed for this reason.
- **Trace:** none, because no test reaches these paths.
- **Fix:**
  - Add `internal/plugins/defaults/agents/agent/failure/surface_test.go`: a table of `HasLimitReset` over `ErrRateLimit`, `ErrQuota`, `ReasonOverloaded` with Retry-After, `ReasonBilling` and nil, and `NonRetryable` for `ReasonEntitlement`, `ReasonPayloadTooLarge` and `local_processing_error`.
  - Add the worktree tests from D2-02 and D2-05.
  - Add a `writeRaw` test whose archive index holds `a/b` where `a` is a symlink in the destination, asserting the "traverses symbolic link" error.
  - Add a `SubagentFor` test asserting the tree is locked with a `pid=` reason and that `FinishSubagent` removes it.
  - Add the reference tests from D2-03 and the git tests from D2-01 and D2-04.
- **Confidence:** Confirmed

<a id="t332"></a>
### T332 · Low · Archive restore errors reach the user as lowercase fragments

- **Status:** open
- **Source:** D2-17 (Agent app and worktrees)
- **Files:** `internal/worktrees/archive.go:267-299`, `internal/worktrees/archive.go:741`
- **Origin:** staged
- **Change:** `writeRaw` gained the errors "archive entry %q escapes destination" and "archive entry %q traverses symbolic link %q".
- **Defect:** These reach the restore caller through `Restore` → `/worktree`, against RULES §7.1.
- **Trace:** `/worktree` restore → `Restore` (`archive.go:741`) → `writeRaw` error → shown.
- **Fix:** Use "The archive entry %s points outside the restored folder, so the restore stopped." and "The archive entry %s passes through the symbolic link %s, so the restore stopped. Remove the link and restore again.".
- **Confidence:** Confirmed

<a id="t333"></a>
### T333 · Low · References `Complete` treats every remote window as a chat-app user and ignores the folder the window sends

- **Status:** open
- **Source:** D2-18 (Agent app and worktrees)
- **Files:** `internal/references/server/server.go:37-66`, `internal/server/window.go:63-71`
- **Origin:** staged
- **Change:** `here(ctx)` marks a call as local through `Granted`, `Own` or an empty peer address. Non-local calls get `Chat: true` and no `Folder`, unless a session is named.
- **Defect:**
  - A remote terminal attached over TCP is not a chat app. Its draft window, which has no session yet, gets no file completions at all, and `ask.Chat` applies chat-only restrictions to every prefix's completion.
  - `here` repeats `server.Own`'s own peer-address fallback (`window.go:67-69`).
- **Trace:** remote window types `@` → `ReferencesService.Complete` → `here` false → `Folder` empty → no offers.
- **Fix:**
  - Delete `here`.
  - Set `Chat` only when the request comes from a gateway or chat connection: use the existing `server.From`/`Chat` convention that the projects verbs use (`internal/plugins/defaults/tools/projects/slash.go:29-31`), or a `chat` field on `CompleteRequest` that the gateway sets.
  - Take `Folder` from the request for every terminal client whose profile is not hosted.
- **Confidence:** Confirmed

<a id="t334"></a>
### T334 · Low · The usage-carrying logic is copied into two plugins beside the core original, and the curator imports speech config for one constant

- **Status:** open
- **Source:** D3-11 (Memory and skills)
- **Files:** `internal/plugins/defaults/skills/curator/server/curator.go:992-1045`, `internal/plugins/defaults/memory/notes/runner/runner.go:951-1034`, `internal/sessions/insights/insights.go:383-419`, `internal/plugins/defaults/skills/curator/server/curator.go:33`
- **Origin:** staged
- **Change:** The curator gained `curatorOwnRow`, `curatorCarryRow`, `curatorSumUsage` and `curatorBeyond`. They are line-for-line copies of the notes runner's `ownRow`, `carry`, `sum` and `beyond`, which this change also edited. Both mirror `insights.owned`/`beyond`.
- **Defect:** There are three implementations of the rule for which rows a session's counters already hold, and two of the change's edits (`CostSource`, keeping `CostStatus`) had to be applied in two places. A future rule change, such as a new routed task, will drift. The curator now imports `internal/speech/config` only to name `VoiceChat`, and its rounding threshold `1e-12` differs from notes' `1e-9`.
- **Trace:** n/a
- **Fix:**
  - Add to `internal/sessions` an exported `func Carried(session *sessionsv1.Session, rows []insights.Row, profile string) []AuxiliaryCall`, built on an exported `insights.Owned(row) bool` that `insights.owned` also uses, plus one `insights.Beyond`.
  - Add `func CarryLineage(ctx context.Context, store Store, profile, fork string) ([]AuxiliaryCall, error)` for the lineage loop both plugins repeat.
  - Delete the plugin copies, call the shared functions from `preserveMergeSpend` and `spent`, drop the speech-config import, and move `runner_test.go`'s `Carried*` tests to `internal/sessions`.
- **Confidence:** Confirmed

<a id="t335"></a>
### T335 · Low · A failed hub refresh leaves a mixed-commit tokenizer in the live folder and still serves it

- **Status:** open
- **Source:** D3-12 (Memory and skills)
- **Files:** `internal/tokenizers/fetch.go:407-411`, `internal/tokenizers/fetch.go:416-461`, `internal/tokenizers/sources.go:293-311`
- **Origin:** pre-existing, reached by the change (the change made a successful `fetchHub` mark the folder whole in `checks.looked`)
- **Change:** After `writeRecord`, `fetchHub` records `looked[folder] = {whole: true}`, copying the block in `saved`.
- **Defect:** A refresh of a cached branch downloads straight into the live folder (`Dest: filepath.Join(folder, …)`). It then deletes stale files, and on a blob checksum mismatch it deletes the bad file. If any step fails, `hub` logs the failure and returns the folder anyway (`fetch.go:407-411`). The folder can now hold some files from the new commit and some from the old, or be missing one. `saved` may keep answering `whole: true` for up to a minute from `looked`, because the failure paths never invalidate it. The `looked` update is also duplicated between `saved` and `fetchHub`.
- **Trace:** stale branch → `hub` → `fetchHub` → `Download` partially succeeds or a checksum fails → `hub` returns `folder, nil` → `tokenize.Load` reads a mixed snapshot.
- **Fix:**
  - Download into a sibling staging folder (`folder + ".fetch-<random>"`), verify every file there, write the record, then swap it in with `os.Rename(folder, old)` + `os.Rename(staging, folder)` + `fsx.RemoveTree(old)`. On any failure, remove the staging folder and keep the old snapshot intact.
  - Add `func (t *Tokenizers) mark(folder string, whole bool)` used by `saved`, the `fetchHub` success path and every failure path, which marks `false`.
  - Add a test with a failing second file that asserts the old snapshot is untouched.
- **Confidence:** Confirmed

<a id="t336"></a>
### T336 · Low · Model family names appear as GGUF tokenizer kinds and in comments, and a model-keyed pre-tokenizer table is reached from `gguf.go`

- **Status:** open
- **Source:** D3-13 (Memory and skills)
- **Files:** `pkg/tokenizers/gguf.go:324`, `pkg/tokenizers/gguf.go:377-389`, `pkg/tokenizers/gguf.go:433`, `internal/tokenizers/fetch.go:219`, `pkg/tokenizers/gguf_pre.go:34-55`
- **Origin:** pre-existing, in changed files
- **Change:** none on these lines
- **Defect:** RULES §3 bans model family names and model-keyed tables in code and comments. `gguf.go` switches on `"llama"`, `"t5"`, `"gpt2"` and `"bert"` and names them in comments (`324`, `433`), and `fetch.go:219` names a family in a comment. `gguf.go` also reaches `ggufPre` (`gguf_pre.go:34-55`), a table keyed by names such as `"llama3"`, `"falcon3"` and `"gpt-4o"`.
- **Trace:** `GGUF.Tokenizer` → `switch kind` / `ggufPre(g.String("tokenizer.ggml.pre"))`
- **Fix:**
  - Declare the four `tokenizer.ggml.model` values once, as format-named constants (`ggufSentencePieceBPE`, `ggufUnigram`, `ggufByteBPE`, `ggufWordPiece`), with one comment saying they are the GGUF spec's tokenizer-model values, and switch on those.
  - Rewrite the comments at `gguf.go:324`/`433` and `fetch.go:219` in format terms ("SentencePiece BPE", "byte-level BPE", "a GGUF runtime").
  - Replace the `ggufPre` name table with the hub path `fetch.go:219-233` already has. When `tokenizer.ggml.pre` is set to anything other than `default`, load the source repository's `tokenizer.json` from `g.Repos()`, whose `pre_tokenizer` carries the exact split rules, and keep the GGUF chat template. Use the generic default split only when no repository is reachable.
- **Confidence:** Confirmed

<a id="t337"></a>
### T337 · Low · `ended` has a branch that does nothing, and the theme variable is named `now`

- **Status:** open
- **Source:** D3-14 (Memory and skills)
- **Files:** `internal/plugins/defaults/memory/notes/runner/runner.go:842-847`, `internal/plugins/defaults/skills/curator/app/curator.go:122`, `internal/plugins/defaults/skills/curator/app/snapshots.go:145`, `internal/plugins/defaults/skills/curator/app/snapshots.go:305`, `internal/plugins/defaults/skills/skills/app/bundles.go:49`, `internal/plugins/defaults/skills/skills/app/bundles.go:195`, `internal/plugins/defaults/skills/curator/app/snapshots.go:336-338`
- **Origin:** staged
- **Change:** `ended` gained a two-level preempt condition. The app files read the theme live into local variables.
- **Defect:**
  1. `if preempted != "" && (Halt == "" || …) { if Halt != "" { requeue; return } }` has a `Halt == ""` arm with no effect. It is equivalent to `preempted != "" && Halt == HaltAsked && HasPrefix(Why, preemptReason)` and reads as if a finished preempted review were handled.
  2. Several new locals named `now` hold a `theme.Theme`, while the same files use `now` for `time.Now()` (`curator/app/curator.go:733`).
  3. The snapshot page picks the Restore row's detail by comparing the display title with `"Restore"` (`snapshots.go:336-338`), duplicating the `lines: summary()` already set on that row.
- **Trace:** n/a
- **Fix:**
  - Collapse the condition to the single equivalent test.
  - Rename the theme locals to `cur`, as `changed.go`, `skill.go` and `updates.go` already do.
  - Give `job` a `detail func() []string`, set it to `summary` for the Restore row, and remove the title comparison and the `lines` field use there.
- **Confidence:** Confirmed

<a id="t338"></a>
### T338 · Low · None of the new behaviour in this partition has a test

- **Status:** open
- **Source:** D3-15 (Memory and skills)
- **Files:** `internal/plugins/defaults/skills/curator/server/curator.go`, `internal/plugins/defaults/skills/curator/pause.go`, `internal/plugins/defaults/memory/notes/runner/runner.go`, `internal/memory/store.go`, `internal/memory/profiles.go`, `pkg/tokenizers/chat/eval.go`, `pkg/tokenizers/chat/filters.go`, `pkg/tokenizers/chat/values.go`, `pkg/tokenizers/gguf.go`, `pkg/tokenizers/added.go`, `pkg/tokenizers/tekken.go`, `pkg/tokenizers/truncation.go`, `pkg/tokenizers/normalizers.go`, `internal/tokenizers/sources.go`
- **Origin:** staged
- **Change:** 24 files, +1003 −205, with no test file changed or added.
- **Defect:** `rg -n "preserveMergeSpend|HaltPaused|foldedSpan|splitlines|rindex|repeatString|ggufMax|SingleWord|Unanswered" -g '*_test.go'` finds nothing. Nothing exercises the new paths: the curator ledger, pause halting, review release, `Continued` transfer, the `Stop` wait, preemption during dispatch, lineage attribution with its fallback ledger, folded patches, worker draining in `forget`, the template limits and Python-faithful string methods, the GGUF caps, the tekken and truncation guards, the charsmap size check, and the hub 4xx/5xx handling.
- **Trace:** n/a
- **Fix:** Add the tests listed in D3-01 through D3-10 and D3-12. In addition:
  - `chat_test.go` cases for `splitlines` (with `keepends` and every Python line break), `index`/`rindex` not found, `MinInt64 // -1` and `% -1`, `2 ** 62`, `zfill`/`center` over the limit, `tojson` with `NaN`, and the float dict keys `1.0`, `NaN` and `1e300`.
  - A `tokenizers_test.go` case for negative tekken counts and negative truncation values.
  - A `sources_test.go` case: a 401 from the hub is not persisted and is retried after `retryAfter`.
  - A `profiles_test.go` case for `forget`: queued work drains, and the worker is removed even with no open service.
- **Confidence:** Confirmed

<a id="t339"></a>
### T339 · Low · Graph `Stop` does not wait for in-flight notification requests, and lifecycle work can start again after it returns

- **Status:** open
- **Source:** F1-08 (Gateway)
- **Files:** `internal/msgraph/service.go:85-101`, `internal/msgraph/receive.go:259-330`, `internal/msgraph/store.go:40-59`, `pkg/fsx/lock.go:30-34`
- **Origin:** staged
- **Change:** `Stop(profile)` cancels and waits for the profile's lifecycle goroutines before its folder moves or is deleted. `spawnLifecycle` refuses profiles that no longer exist.
- **Defect:** `Serve` itself writes into the profile folder (`update` for `noticed`, `remember` for receipts, `Take`, which writes Teams `state.json`), and `Stop` does not wait for requests already inside `Serve`. A request that passed `g.config.Exists` before `Stop` took `g.mu` creates a fresh `profileLifecycle` after `Stop` deleted the old one, and runs `Reauthorize` or `Keep` against a folder being moved. `fsx.TryLock` and `fsx.Write` create missing parents, so a write after deletion recreates `<profile>/msgraph`. Lifecycle goroutines spawned after `Watch` returned are never cancelled (bounded only by `lifecycleLimit`).
- **Trace:** Graph POST → `Serve` → `update` / `spawnLifecycle` ‖ `runner.halt` → `keeper.Stop` → `Graph.Stop` → returns → profile folder moved or deleted → `update` or `Keep` recreates the folder.
- **Fix:** Add `stopped map[string]bool` and a per-profile in-flight counter on `Graph`, both under `g.mu`. `Serve` registers itself for `cfg.Profile()` at entry (refusing with 503 when `stopped`) and unregisters on return, and `spawnLifecycle` refuses when `stopped` is set. `Stop` sets `stopped[profile]`, waits on a `sync.Cond` until the counter is zero, then cancels and waits for lifecycle goroutines. A `Use(profile string) error` method on the keeper (`profile.User`) clears `stopped` when the profile becomes active again. `Watch`'s deferred teardown sets a `closed` flag under `g.mu` that `spawnLifecycle` also honors. Test in `internal/msgraph/client_test.go`: a `Serve` blocked in a fake `Taker` delays `Stop` until released, and a notification after `Stop` returns 503 and spawns nothing.
- **Confidence:** Plausible (settle it by running a test that starts `Serve` with a blocking `Taker`, calls `Stop` concurrently, and checks that `Stop` returns while `Serve` is still writing)

<a id="t340"></a>
### T340 · Low · A Teams job interrupted by a pause repeats transcript download and summarization on resume

- **Status:** open
- **Source:** F1-09 (Gateway)
- **Files:** `internal/plugins/defaults/automation/teamspipeline/pipeline/pipeline.go:348-352`, `internal/plugins/defaults/automation/teamspipeline/pipeline/pipeline.go:379-448`, `internal/plugins/defaults/automation/teamspipeline/pause.go:26-29`
- **Origin:** pre-existing, reached by the change (the new `Halt` interrupt makes the path routine)
- **Change:** A pause with interrupt now cancels running jobs, and `Run` re-queues them with `Status = Received`.
- **Defect:** The re-queued job keeps `Summary` but loses its stage. On resume `run` starts again at Resolving and repeats `Transcript` or the recording download and speech-to-text, then `summarize`, paying the model call again. Sinks and places already delivered are skipped and keep the first summary, while the rest get the second, so recipients can receive two different summaries of one meeting.
- **Trace:** `/pause` with interrupt → `held.Halt` → `Pipeline.Halt` → `runCtx` cancelled during `Delivering` → `Run` saves `Received` → `/unpause` → `Resume` → `Wake` → `pass` → `Run` → `run` from the start.
- **Fix:** In `Run`'s cancellation branch, save `Status = Delivering` when `job.Summary != nil`, otherwise `Received`. In `run`, when `!force && job.Summary != nil && job.Status == Delivering`, skip resolve, fetch, summarize and file writes and go straight to the sink loop and `p.deliver`. Add a case to `pipeline/pause_test.go`: a job saved as `Delivering` with a summary runs with a `Helpers` whose summarizer fails the test if called, and completes.
- **Confidence:** Confirmed

<a id="t341"></a>
### T341 · Low · The Teams pipeline is registered twice for profile stop and hold

- **Status:** open
- **Source:** F1-10 (Gateway)
- **Files:** `internal/plugins/defaults/automation/teamspipeline/runner.go:9-33`, `internal/plugins/defaults/automation/teamspipeline/teamspipeline.go:24`, `internal/runner/runner.go:305-314`, `internal/runner/lifecycle.go:368-393`, `internal/kernel/compose.go:637`
- **Origin:** staged
- **Change:** A `profileHost` wrapper registers `Delete`, `Stop` and `Holds` with the profile registry.
- **Defect:** `Pipeline` is already a runner registrant with `Stop(string) error` and `Holds(string) string`. The runner, itself a profile registrant (`compose.go:637`), calls `Stop` through `stopProfile` (`runner.go:305-314`) and consults `Holds` (`lifecycle.go:384-389`). The wrapper makes every move or delete run `Pipeline.Stop` twice and every busy check ask `Holds` twice. `Delete` mapped to `Stop` cleans no state. The `registerProfile` comment claims the registration is what makes syncs "block idle sleep", which the runner path already does.
- **Trace:** profile delete → `profile.Registry.Stop` → `runner.Stop` → `halt` → `stopProfile` → `Pipeline.Stop`; and → `profileHost.Stop` → `Pipeline.Stop`.
- **Fix:** Delete `profileHost`, `registerProfile` and the `profile` import from `runner.go`, and the `registerProfile` call from `teamspipeline.go`. Restore the `registerRunner` comment to the runner registration alone.
- **Confidence:** Confirmed

<a id="t342"></a>
### T342 · Low · The enable refusal always says "credentials", and nothing tests it

- **Status:** open
- **Source:** F1-11 (Gateway)
- **Files:** `internal/gateway/server/server.go:117-120`, `internal/gateway/server/server_test.go:120-145`
- **Origin:** staged
- **Change:** `Turn(on)` is refused with `FailedPrecondition` when the platform's `Ready` is false.
- **Defect:** `Ready` checks things that are not credentials for many apps: Photon needs Autostart or a port and token, raft a profile, ntfy a topic, connector a URL, WeCom callback mode a declared app. The answer "Configure X credentials in /settings ... before enabling it" misleads there. `server_test.go` has no case for the new branch.
- **Trace:** frontend toggle → `GatewayService.Turn` → `platform.Ready(cfg)` false → refusal text.
- **Fix:** Change the text to `fmt.Sprintf("%s is missing required settings. Fill them in under /settings %s, then turn it on.", platform.Title, gatewayconfig.Platform(platform.Name))`. Add a `server_test.go` case with a platform whose `Ready` returns false: `Turn(on)` returns `CodeFailedPrecondition` and leaves Enabled unchanged, and `Turn(off)` still succeeds.
- **Confidence:** Confirmed

<a id="t343"></a>
### T343 · Low · The half-entered credential errors name internal keys instead of the setting titles

- **Status:** open
- **Source:** F1-12 (Gateway)
- **Files:** `internal/plugins/defaults/platforms/weixin/gateway/gateway.go:181-186`, `internal/plugins/defaults/platforms/wecom/gateway/gateway.go:190-195`, `internal/plugins/defaults/platforms/qqbot/gateway/gateway.go:162-167`, `internal/plugins/defaults/platforms/photon/gateway/gateway.go:218-223`
- **Origin:** staged
- **Change:** New `gateway.Stop` errors when only one half of a credential pair is set.
- **Defect:** Users see `account_id`, `token`, `bot_id`, `secret`, `app_id`, `client_secret`, `project_id` and `project_secret`, while the settings screen shows "Account ID", "Token", "Bot ID", "Secret", "App ID", "Client secret", "Project" and "Project secret". "Photon Project ID" names a setting titled "Project".
- **Trace:** settings with one half → `Platform.Connect` → `gateway.Stop(...)` → `link.fail` → status `Problem` and alert text.
- **Fix:** Use the titles, for example "WeChat Account ID is missing. Fill in Account ID in Weixin settings, or clear Token to link by QR code." Write the same for WeCom (Bot ID, Secret), QQ (App ID, Client secret) and Photon (Project, Project secret).
- **Confidence:** Confirmed

<a id="t344"></a>
### T344 · Low · The held webhook queue has no size bound

- **Status:** open
- **Source:** F1-13 (Gateway)
- **Files:** `internal/plugins/defaults/automation/webhooks/server/held.go:62-75`, `internal/plugins/defaults/automation/webhooks/server/ingress.go:135-146`, `internal/plugins/defaults/automation/webhooks/config/defaults.go:20-23`
- **Origin:** pre-existing, reached by the change (coalesced groups are now also held)
- **Change:** Paused coalesced groups are written to the held folder as well.
- **Defect:** Every accepted event during a pause is written as a file holding all headers and the body, with no cap on count or bytes. At the defaults (30 events a minute, 1 MiB each) one webhook can write about 43 GiB a day, so a long pause and a chatty sender fill the disk. Unsigned loopback routes let any local process do it.
- **Trace:** POST while paused → `receive` → `hold` → `fsx.Write(<entry>.json)`.
- **Fix:** Add a `held_most` setting (default 1000 events, `Counts: "events"`) and a byte budget (default 256 MiB, `Counts: config.Bytes`) under Webhooks. Before writing, `hold`/`holdCount` total the held folder. Past either limit, refuse with 503 "The paused queue for this profile is full. Retry after it is resumed." and journal the refusal. Report the count and bytes in the webhooks pause `Holds` entry. Add a case to `ingress_test.go`: with `held_most` 2, the third paused event is refused and nothing is written.
- **Confidence:** Confirmed

<a id="t345"></a>
### T345 · Low · The listener status records the configured address, not the bound socket, so other processes judge loopback from a string

- **Status:** open
- **Source:** F1-14 (Gateway)
- **Files:** `internal/plugins/defaults/automation/webhooks/server/listener.go:56-62`, `internal/plugins/defaults/automation/webhooks/server/listener.go:107-123`, `internal/plugins/defaults/automation/webhooks/server/listener.go:385-390`
- **Origin:** staged
- **Change:** `loopback()` uses the bound address when this process listens, and otherwise the status file's `Address`.
- **Defect:** `say` stores `address` (the configured string), not `listener.Addr()`. A process that only runs an inbox decides whether to accept unsigned events from that string, for example `localhost:8644` mapped to a LAN address in `/etc/hosts`, or a hostname that resolves to loopback on the holder and elsewhere on another account.
- **Trace:** forwarded unsigned event → inbox `handle` → `receive` → `loopback()` → status file `Address`.
- **Fix:** Add `Bound string \`json:"bound,omitempty"\`` to `listenerStatus`, set it to `bound` in `listen`, and have `loopback()` use `status.Bound` when it is set, refusing unsigned events when a status exists without `Bound`. Extend `listener_test.go` with a status file whose `Address` is `localhost:1` and `Bound` is `192.0.2.1:1`: unsigned events are refused.
- **Confidence:** Confirmed

<a id="t346"></a>
### T346 · Low · Outgoing file copies strip everything before a backslash on Unix, re-implementing part of `Clean`

- **Status:** open
- **Source:** F1-15 (Gateway)
- **Files:** `internal/mediacache/cache.go:227-231`, `internal/mediacache/mediacache.go:117-121`, `internal/gateway/files.go:395-399`
- **Origin:** staged
- **Change:** `Copy` turns backslashes into slashes before `filepath.Base` and rejects `..`, separators and NUL.
- **Defect:** The only caller passes `filepath.Base(path)` of an existing local file (`files.go:395`), which cannot contain a separator. On Linux and macOS a backslash is an ordinary filename character, so `report\2024.pdf` is sent as `2024.pdf`. The new check also repeats the first half of `Clean` inline.
- **Trace:** agent sends a file → `Gateway.Unsendable` → `mediacache.Copy(cfg, resolved, filepath.Base(path), ...)` → `Kept.Name` shown to the recipient.
- **Fix:** In `Copy`, use `name = filepath.Base(strings.TrimSpace(name))` (on Windows `filepath.Base` already splits on both separators), keep the `.`, `..`, separator and NUL rejection, and add a `cache_test.go` case that `Copy` of a file named `a\b.txt` on Unix keeps the name `a\b.txt`.
- **Confidence:** Confirmed

<a id="t347"></a>
### T347 · Low · The idle-exit look computes the busy reason twice

- **Status:** open
- **Source:** F1-16 (Gateway)
- **Files:** `internal/gateway/sleep.go:506-513`, `internal/gateway/sleep.go:155-167`, `internal/kernel/stopping.go:167-178`
- **Origin:** staged
- **Change:** `idleExit` calls `awake(0)` and then `awake(window)`.
- **Defect:** Each `awake` calls `hands.Busy`, which lists profiles from disk and asks every profile registrant for `Holds`, `Pending` and `Backgrounds` (`stopping.go:172`). When the server is idle, both calls run every 30 s and return the same answer.
- **Trace:** `Sleeper.Start` → `idleExit` → `awake(0)` → `Busy` → `awake(window)` → `Busy`.
- **Fix:** Split `awake` into `active() string` (Busy, attached clients, attaching) and `recent(window) string` (client last active, last heard, `lastBusy`). `idleExit` calls `active()` once and `recent(window)` only when it is empty; `suspending` calls `cmp.Or(g.active(), g.recent(window))`.
- **Confidence:** Confirmed

<a id="t349"></a>
### T349 · Low · Stale and missing comments and non-standard names in the changed code

- **Status:** open
- **Source:** F1-18 (Gateway)
- **Files:** `internal/gateway/recovery.go:74`, `internal/gateway/recovery.go:92`, `internal/gateway/recovery.go:99`, `internal/gateway/message.go:509-513`, `internal/plugins/defaults/platforms/weixin/gateway/gateway.go:161`, `internal/plugins/defaults/platforms/qqbot/gateway/gateway.go:145`, `internal/plugins/defaults/platforms/wecom/gateway/gateway.go:176`, `internal/msgraph/msgraph.go:118-122`, `internal/msgraph/receive.go:310`, `internal/plugins/defaults/automation/teamspipeline/pipeline/pipeline.go:80-84`, `internal/plugins/defaults/automation/webhooks/server/listener.go:93-94`, `internal/plugins/defaults/automation/webhooks/server/service.go:39-44`
- **Origin:** staged
- **Change:** New types, fields and helpers, and a new reason to park a link.
- **Defect:** `outage.parked`, `parked()` and `attention` still say a link parks only when another program keeps its account, but `Stop` errors and access refusals park it too. `Pending` does not state its contract: `connect` promotes a connection whose `Ready` closed unless `Lost` was called first, and the adapters' `Ready` comments say "closed once ... completes" although they close it on failure too. `profileLifecycle`, `runningJob` and `spawnLifecycle` have no doc comments. Names do not follow RULES.md §6: `profileName`, `baseCtx`, `shiftedFn`, `stopFollow`, `wasConnected`, `canTicket`, `isLoopbackAddr`, `publicAddr`, `boundWanted`, `profileLifecycle`, `spawnLifecycle`.
- **Trace:** n/a
- **Fix:** Reword: `// parked is set once the link stops reconnecting until settings change or someone asks: a given-up contended account, a Stop error, or an access refusal`, and the same for `parked()` and `attention`. On `Pending`: `// Ready returns a channel closed when provisioning ends. On failure the connection calls Link.Lost before closing it, so a closed channel with the link still connecting means success.` Change the three adapter comments to "closed when linking ends, after Lost on failure". Add one-line doc comments to the three identifiers. Rename `baseCtx` to `ctx`, `shiftedFn` to `shift`, `stopFollow` to `unfollow`, `wasConnected` to `was`, `canTicket` to `ticketed`, `isLoopbackAddr` to `loopbackAt`, `publicAddr` to `bound`, `boundWanted` to `boundFor`, the type `profileLifecycle` to `inflight` and the method `spawnLifecycle` to `relay`, and `profileName` to `profile` in files that do not import the `profile` package (`pipeline/pipeline.go`, `msgraph/receive.go`) or `named` in the file that does (`msgraph/service.go`).
- **Confidence:** Confirmed

<a id="t350"></a>
### T350 · Low · Batch `StopProfile` waits for batches with no bound, so a stuck row blocks the profile operation for good

- **Status:** open
- **Source:** F2-11 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/batch/server/batches.go:521-538`, `internal/plugins/defaults/automation/batch/server/batches.go:631-648`, `internal/plugins/defaults/automation/kanban/dispatch/dispatch.go:205-223`
- **Origin:** staged
- **Change:** New `StopProfile` halts each live batch and then blocks on `<-r.over`.
- **Defect:**
  - The wait at `:535` has no timeout. A row stuck in image preparation or a slow trajectory follow holds `Registry.Stop`, and with it the rename, delete or peer operation, indefinitely.
  - The user `Stop` path bounds the same wait with `stopLimit` (`:645`), and the kanban dispatcher bounds it with 30 s.
- **Trace:** `Registry.Stop` → `Runner.Stop` → `halt` → `stopProfile` → `runnerHost.Stop` → `StopProfile` → `<-r.over`.
- **Fix:** Wait on one `time.NewTimer(stopLimit)` across all batches. On expiry, return `errors.New("A batch did not stop in time before the profile changed. Stop it on the Batches screen and try again.")` so `act` logs it and the held recheck refuses the operation.
- **Confidence:** Confirmed

<a id="t351"></a>
### T351 · Low · Stop and Holds are registered twice for NeMo Relay, batches, cron and kanban (F1-10 and D2-09 pattern)

- **Status:** open
- **Source:** F2-12 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/nemorelay/runner/runner.go:51-54`, `internal/plugins/defaults/hooks/nemorelay/profile.go:1-26`, `internal/plugins/defaults/hooks/nemorelay/nemorelay.go:27`, `internal/plugins/defaults/automation/batch/runner.go:32-50`, `internal/plugins/defaults/automation/batch/batch.go:22`, `internal/plugins/defaults/automation/cron/runner.go:8-14`, `internal/plugins/defaults/automation/cron/server/definition.go:197-200`, `internal/plugins/defaults/automation/kanban/profile/profile.go:27-29`, `internal/runner/runner.go:305-314`, `internal/runner/lifecycle.go:368-425`, `internal/kernel/compose.go:636`
- **Origin:** staged
- **Change:**
  - NeMo Relay gained a runner `Stop` and a profile `Stop/Delete/Move`, all calling `StopProfile`.
  - Batches gained `runnerHost.Stop` and `profileHost.Stop/Delete`.
  - Cron gained `cronRunner.Stop` and `Distributor.Stop`, both calling `Distributor.Delete`.
- **Defect:**
  - The runner is a profile registrant (`compose.go:636`) whose `Stop` and `Delete` both run `halt`, and `halt` calls every runner `Stopper`. Each of these plugins therefore stops twice on Stop and again on Delete. NeMo Relay's `Move` stops a host already evicted.
  - The kanban profile registrant's `Holds` repeats `Dispatcher.Holds`, which the new `Runner.Holds` loop already asks (`lifecycle.go:383-389`).
  - The `if profile == ""` guards in `StopProfile` and the `Evict` methods cannot fire. Profile names are never empty.
- **Trace:** `Registry.Stop` → `Runner.Stop` → `halt` → `stopProfile` → `service.Stop` → `StopProfile`, and then → `profileHost.Stop` → `StopProfile` again.
- **Fix:**
  - Keep the runner `Stopper` as the single stop path for runner registrants, because it runs after live runs are halted.
  - Delete `nemorelay/profile.go` and its `registerProfile` call.
  - In batches, remove `profileHost.Stop`. Keep `profileHost` for `Holds`, with `Delete` returning nil and the comment "Batch state lives in the profile folder that the delete removes."
  - Remove `Distributor.Stop`.
  - For kanban, keep one `Holds` path, matching whichever side G2-06 settles on.
  - Drop the empty-name guards.
- **Confidence:** Confirmed

<a id="t352"></a>
### T352 · Low · The TUI re-sorts blueprints with a category table that differs from the server `Catalog`, and the new test pins categories no built-in blueprint uses

- **Status:** open
- **Source:** F2-13 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/cron/app/app.go:1078-1118`, `internal/plugins/defaults/automation/cron/app/app_test.go:248-274`, `internal/plugins/defaults/automation/cron/server/blueprints.go:112-141`, `internal/plugins/defaults/automation/cron/server/catalog.go`
- **Origin:** staged
- **Change:**
  - The server `Catalog` now orders daily, weekly, email, monitoring, engineering, reporting, business, personal, then custom categories, then general.
  - The app adds its own map with monitoring through personal at 0-4, general at 5, and custom categories after.
- **Defect:**
  - The built-in catalog uses only daily, weekly, email and general. The app ranks those three as custom, so the TUI lists General first and then Daily, Email, Weekly. `/cron blueprints` and the API list Daily, Weekly, Email and General last.
  - Two orderings now exist for one list.
  - The app test only exercises the app's own table.
  - `blueprintCategoryRank` has no doc comment and its name is long (RULES §6).
- **Trace:** `Blueprints` RPC → `Scheduler.Catalog` (sorted) → `app.blueprints` → `blueprintChoices` re-sorts.
- **Fix:**
  - Delete `blueprintCategoryOrder`, `blueprintCategoryRank` and the sort from the app. Keep the server order and map an empty category to "General" for `Group`.
  - Rename the server helper to `rank` with a doc comment.
  - Move the test to `server`: assert `Catalog` puts daily before weekly before email, custom categories before general, and keeps the order stable within a category.
  - Reduce the app test to checking that `Group` is capitalised and that an empty category reads "General".
- **Confidence:** Confirmed

<a id="t353"></a>
### T353 · Low · A due job held by a run or claim is now polled every scheduler Tick, a setting documented for external schedulers only

- **Status:** open
- **Source:** F2-14 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/cron/server/ticker.go:178-180`, `internal/plugins/defaults/automation/cron/config/defaults.go:58-59`, `internal/plugins/defaults/automation/cron/server/scheduler.go:625-629`, `internal/plugins/defaults/automation/cron/clocks/clocks.go:105-111`
- **Origin:** staged
- **Change:** `scheduledAt` returns `now + Tick` instead of zero for a due job that `store.held` reports.
- **Defect:**
  - With the built-in clock, a long run past its next fire makes the loop wake and run `due` for every profile once a minute.
  - Most ends are already signalled: a local run pokes on exit (`scheduler.go:628`), and a run in another process rewrites the watched `jobs.json`.
  - Only claim expiry, and a run lock that another process dropped by dying, are not signalled.
  - The setting copy still says "Maximum polling interval when using an external scheduler."
- **Trace:** `idle` → `lookAt` → `scheduledAt` → `store.held` true → `now + Tick` → timer.
- **Fix:**
  - When the claim is live, return `job.Claim.At.Add(clocks.Life)`.
  - When the run lock belongs to this process (`s.host.Live(profile)` has a `Source` run for the job), return zero.
  - Otherwise poll at `Tick`.
  - Change the `Tick` About to "Longest wait between checks for external schedulers and other processes."
- **Confidence:** Confirmed

<a id="t354"></a>
### T354 · Low · Delivery to the run's own session now reads ownership first, turning a no-op into a permanent failure when that session was deleted; tip errors are swallowed

- **Status:** open
- **Source:** F2-15 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/delivery/runner/runner.go:54-108`
- **Origin:** staged (the 15 removed lines are the early own-session skip, the plain ownership check and the unresolved `Note` target)
- **Change:**
  - `owned` resolves the continuation tip.
  - `note` resolves both the target and the run's own session before the skip.
- **Defect:**
  - The old code returned nil for a successful delivery to the run's own session before any store read. The new code calls `owned` first.
  - If that session was deleted after the run, the delivery records a permanent "Session ... not found for delivery. Choose another target." on a delivery that needed no action.
  - `Store.Tip` errors are dropped at `:60` and `:93`, so on a database error the note goes to the closed parent of a compression chain.
- **Trace:** run done → runner delivery → `targets.note` → `owned` → `store.Get` → `ErrNotFound` → `Permanent`.
- **Fix:**
  - Resolve `own` first. If `strings.TrimSpace(rest) == ""` or the resolved target equals `own`, and `!delivery.Failure`, return nil before `owned`.
  - In `owned`, return a non-`ErrNotFound` `Tip` error instead of continuing.
  - Add tests for both cases.
- **Confidence:** Confirmed

<a id="t356"></a>
### T356 · Low · The hookroutes duration cap lets the exact boundary overflow and ignores the int32 narrowing downstream; the new checks are untested

- **Status:** open
- **Source:** F2-17 (Automation and hooks)
- **Files:** `pkg/hookroutes/hookroutes.go:283-297`, `pkg/hookroutes/hookroutes.go:91-106`, `internal/plugins/defaults/automation/webhooks/server/coalesce.go:73-80`, `internal/plugins/defaults/automation/webhooks/server/service.go:183`
- **Origin:** staged
- **Change:**
  - `least` rejects NaN, infinities and values above `MaxInt64/1e9`.
  - `secret: null` now falls back to the shared secret.
- **Defect:**
  - `n == maxDurationSeconds` passes. `seconds(n)` then computes `float64(MaxInt64)`, which is 2^63 and overflows the `int64` conversion.
  - Any value above about 2^31 seconds passes too, and `service.go:183` truncates it into `int32` for the API and UI.
  - `hookroutes_test.go` has no case for NaN, infinity, the cap, or `secret: null`.
- **Trace:** `declared.go:38` → `Parse` → `number` → `least` → `Coalesce.Window` → `coalescer.add` → `seconds`, and → `service.go:183` → `int32`.
- **Fix:**
  - Cap at `float64(math.MaxInt32)` seconds with `n >= cap`, worded "duration must be a finite number of seconds below 68 years."
  - Add table tests for NaN, `+Inf`, the cap, a negative value, and `secret: nil` (expect `Shared` and the shared secret).
- **Confidence:** Confirmed

<a id="t357"></a>
### T357 · Low · Kanban rename and link changes leave stale comments and miss comment authors; the crontab OR fix has no test

- **Status:** open
- **Source:** F2-19 (Automation and hooks)
- **Files:** `internal/plugins/defaults/automation/kanban/board/graph.go:22`, `internal/plugins/defaults/automation/kanban/board/profiles.go:14`, `internal/plugins/defaults/automation/kanban/board/profiles.go:61-91`, `internal/plugins/defaults/automation/kanban/board/store.go:226`, `internal/plugins/defaults/automation/kanban/server/server.go:415`, `internal/plugins/defaults/automation/cron/crontab/crontab.go:664-700`, `internal/plugins/defaults/automation/cron/crontab/crontab.go:788-819`
- **Origin:** staged
- **Change:**
  - `Link` now also demotes Review children.
  - `renameIn` now rewrites the `implementer`, `reviewer` and `root_assignee` fields in event payloads.
  - `step` skips `W` and `#` when the field was replaced by `*` in the OR searches, and `Next` tolerates `errNever` per branch.
- **Defect:**
  - The `Link` doc comment still says "demoting a ready child".
  - The `Rename` and `renameIn` comments omit event payloads.
  - `task_comments.author`, which holds the profile name (`server.go:415`), is not renamed.
  - No test covers `"0 9 15W * 1"`, `"0 9 1 * fri#2"`, or an OR pair where one half never matches.
- **Trace:** `profile Move` → `board.Rename` → `renameIn`, with no `task_comments` update.
- **Fix:**
  - Update the three comments.
  - Add `UPDATE task_comments SET author = ? WHERE author = ?` to `renameIn`.
  - Add the three `Next` cases to `crontab_test.go` with expected instants.
- **Confidence:** Confirmed

<a id="t358"></a>
### T358 · Low · Shell hooks webhook eviction is undone by queued deliveries, and the delivery worker outlives `Close`

- **Status:** open
- **Source:** F2-20 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/shellhooks/hooks/webhooks.go:327-368`, `internal/plugins/defaults/hooks/shellhooks/hooks/webhooks.go:371-401`, `internal/plugins/defaults/hooks/shellhooks/hooks/hooks.go:395-401`
- **Origin:** staged
- **Change:** `evict` and `closeClients` were added.
- **Defect:**
  - A delivery still queued for an evicted or deleted profile calls `q.client(s.cfg)`, which creates the cached client again under the old name, where it stays.
  - `Close` clears the clients, but the `work` goroutine (`range q.posts`, never closed) keeps running and builds new clients for later puts (RULES §2.3).
  - The `kept.client != nil` guards cannot fail, because `web.Client` never returns nil.
- **Trace:** `profileHost.Delete` → `queue.evict` → worker → `send` → `q.client` → `q.clients[profile] = ...`.
- **Fix:**
  - Give `queue` a `closed bool`. `Close` sets it after `flush`, closes `q.posts`, and `put` drops new events once it is set.
  - `send` uses a one-off `web.Client` without caching when `cfg.Exists(cfg.Profile())` is false.
  - Remove the nil guards.
- **Confidence:** Confirmed

<a id="t359"></a>
### T359 · Low · NeMo Relay delete and rename leave the per-profile filtered plugins copy next to an external plugins file

- **Status:** open
- **Source:** F2-21 (Automation and hooks)
- **Files:** `internal/plugins/defaults/hooks/nemorelay/runtimes/kept.go:18-56`, `internal/plugins/defaults/hooks/nemorelay/runtimes/runtimes.go:165-178`, `internal/plugins/defaults/hooks/nemorelay/profile.go:20-26`
- **Origin:** staged (new Delete and Move), pre-existing file naming
- **Change:** `Delete` and `Move` only stop the runtime host.
- **Defect:** `Copied` writes `.<base>.icebath-<profile>.toml` beside the configured plugins file. When that file is outside the profile folder, deleting or renaming the profile leaves the old copy behind. It holds the profile's filtered plugin configuration.
- **Trace:** `activate` → `Copied` → `CopyOf(file, profile)` → `fsx.Write`. Profile delete → `StopProfile` only.
- **Fix:**
  - In `Runtimes.StopProfile`, capture `PluginsFile(r.settings(profile))` while the config exists. Have the profile `Delete` (kept after F2-12 for this purpose) remove `CopyOf(file, profile)` when the file lies outside `cfg.ProfileDir(profile)`.
  - `Move(old, renamed)` removes `CopyOf(PluginsFile(cfg.In(renamed)), old)`.
- **Confidence:** Confirmed

<a id="t362"></a>
### T362 · Low · `wakeSpec` misses the access key, the `listener` doc comment was displaced, and `detector.close` is used only by tests

- **Status:** open
- **Source:** C1-15 (Speech core)
- **Files:** `internal/speech/voice/wake.go:655-708`, `internal/speech/voice/wake.go:276-278`, `internal/speech/voice/wake_test.go:71-72`
- **Origin:** staged
- **Change:** `wakeSpec` was inserted between the `listener` comment and its type, and `close()` became a wrapper of `closeAnd(nil)`.
- **Defect:**
  1. Line 655's `// listener wraps …` now heads `wakeSpec`'s doc, and `type listener` (`:697`) has none.
  2. `wakeSpec` fingerprints the phrase, device, routes and settings but not the engine's access key (`e.KeyEnv` value), so a changed key keeps the old engine running until the listener is toggled off.
  3. `close()` has no production caller.
  4. The `wakeSpec` comment line runs past 140 columns.
- **Trace:** settings change of the Porcupine key → `StartWake` `wake.go:954` spec equal → old engine kept.
- **Fix:**
  1. Move the `listener` comment to `:697` and wrap the `wakeSpec` comment.
  2. Add `key string` to `wakeSpec`, set from a SHA-256 hex of `Here(sp, profile).Getenv(e.KeyEnv)` in `makeWakeSpec`. Pass `sp` and `cfg` in, and update both callers (`wake.go:951`, `host.go:204`).
  3. Delete `close()` and change `wake_test.go:71-72` to `closeAnd(nil)`.
- **Confidence:** Confirmed

<a id="t363"></a>
### T363 · Low · Path editor for listener model files, now reachable, gives a POSIX-only absolute-path hint on Windows

- **Status:** open
- **Source:** C1-16 (Speech core)
- **Files:** `internal/speech/app/wake.go:533-542`, `internal/speech/app/wake.go:569-574`, `internal/speech/app/wake.go:626-636`
- **Origin:** pre-existing, reached by the change
- **Change:** `hub.use` now runs `st.run` first, so `changePath` is reached for path settings and the engine's model setting. Before, it was dead for setting rows.
- **Defect:** Its validation message is "Enter an absolute path to the file, starting with / or ~.", which is wrong on Windows, where `C:\…` is absolute and `/x` is not.
- **Trace:** Wake › Listener › model row → `hub.use` → `wake.go:571` `changePath` → `wake.go:635` message.
- **Fix:** On `runtime.GOOS == "windows"`, use "Enter an absolute path to the " + what + ", starting with a drive letter such as C:\\ or with ~." and keep the current text elsewhere.
- **Confidence:** Confirmed

<a id="t364"></a>
### T364 · Low · Credential nil guard is partial; sibling accessors still dereference a missing host

- **Status:** open
- **Source:** C1-17 (Speech core)
- **Files:** `internal/speech/keys.go:42-55`, `internal/speech/keys.go:70-85`, `internal/speech/keys.go:94-96`, `internal/plugins/defaults/speech/sherpa/models/models.go:70-71`
- **Origin:** staged
- **Change:** `credentialAuth` returns not-found when `j.Speech`, `providers` or `credentials` is nil.
- **Defect:** Production code builds host-less jobs (`&speech.Job{Config: values}` in `sherpa/models.go:71`). `Provider` (`keys.go:72`) and `Accounts` (`keys.go:95`) still dereference `j.Speech.providers` and would panic on such a job. The guard covers one of three accessors.
- **Trace:** `sherpa/models.Names` → `&speech.Job{Config: values}` → any path reaching `job.Provider` → nil dereference.
- **Fix:** Make host-less jobs impossible.
  1. `sherpa/models.Names` and `Kept` take the `*speech.Speech` the plugin received at registration and use `sp.Job(values)`. Update their callers in the sherpa plugin to pass it.
  2. Remove the guard from `credentialAuth`.
  3. Update the tests that build `&Job{Config: cfg}` (`pieces_test.go:177,188,197`, `compatible/catalog_test.go:47`, `openai/service/route_test.go:40`) to build the job through `speech.New(...)`.`Job(cfg)`, following `gateway_test.go:131`.
- **Confidence:** Confirmed

<a id="t365"></a>
### T365 · Low · `directTarget` adds a blocking DNS lookup to every non-proxied request made through `web.Client`, and the new proxy-socket code has no test

- **Status:** open
- **Source:** C2-10 (Speech plugins and web)
- **Files:** `internal/web/safety.go:592-611`, `internal/web/safety.go:556-565`, `internal/web/safety.go:693-778`, `pkg/httpx/network.go:53-56`, `internal/web/safety_test.go`
- **Origin:** staged
- **Change:** The transport's `Proxy` hook now runs `directTarget` (resolve and judge) whenever the selector returns no proxy, and HTTP-proxy sockets are wrapped in `proxyOnlyConn`.
- **Defect:** `httpx.Proxy` always returns a non-nil selector (network.go:53-56), so `Client` always installs the hook. `net/http` calls `Transport.Proxy` once per request in `connectMethodForRequest`, even when the request reuses a pooled connection. With no proxy configured, which is the common case, every request through every `web.Client` caller listed in C2-02 now does a DNS lookup before the pool lookup, plus the dial-time lookup on new connections. The only case `directTarget` protects is a direct request whose `host:port` equals a recorded proxy address, because only then does `DialContext` skip `connectIPs` (safety.go:617). `directTarget`, `checkRequestURL`, `proxyOnlyConn`, `proxyWireVerdict` and `SafeRemote` have no test (`rg proxyOnlyConn internal/web/*_test.go` is empty).
- **Trace:** any `web.Client(cfg,…).Do` → `Transport.roundTrip` → `connectMethodForRequest` → `transport.Proxy` (safety.go:593) → `proxy(req)` returns nil → `directTarget` → `vetted` → `lookup` (on every request) → the pooled connection is reused anyway.
- **Fix:** In the `Proxy` hook, when `via == nil`, run `directTarget` only if `proxies[canonical target address]` is set, computing the address for `req.URL` the way `proxyAddress` does (lowercase IDNA host, default port for the scheme). Otherwise return `nil, nil`, so `DialContext` judges the dial as before. Add `safety_test.go` cases:
  - `proxyWireVerdict` accepts `CONNECT host:443`, `GET http://x/`, `GET https://x/` and their partial prefixes, and refuses `GET /`, `OPTIONS *`, a leading space and 32 bytes without a space.
  - A `Client` with `HTTP_PROXY=http://10.0.0.10:3128` and `NO_PROXY=10.0.0.10` refuses `http://10.0.0.10:3128/admin` with a `BlockedError`.
  - A direct request to an unrelated public name does not reach the resolver from the `Proxy` hook. Count lookups with a test resolver installed as `net.DefaultResolver` (`net.Resolver{PreferGo: true, Dial: …}`).
- **Confidence:** Confirmed

<a id="t366"></a>
### T366 · Low · `Registry.Active` gained an unreachable image branch, and the doctor's and tools' `Set` checks are now dead

- **Status:** open
- **Source:** C2-11 (Speech plugins and web)
- **Files:** `internal/generation/generation.go:407-412`, `internal/generation/choice.go:47-49`, `internal/generation/doctor/doctor.go:55-57`, `internal/generation/draw.go:67-70`, `internal/plugins/defaults/tools/generate/tools/tools.go:274-277`, `internal/plugins/defaults/companions/pet/hatchery/hatchery.go:266-268`
- **Origin:** staged
- **Change:** `Active` returns an error when the kind is off, and `*Unconfigured` when the picked service is not `Set`.
- **Defect:** `On(cfg, Image)` is always true (`kind != Video || …`), so `"Image generation is disabled. Enable it with /images."` can never be returned. Because `Active` no longer returns an unset service, these conditions are dead: the doctor's `case !service.Set(cfg)` (doctor.go:55-57), `Ready`'s `&& service.Set(cfg)` (draw.go:69), `upscaleOffered`'s `service.Set(env.Config)` (tools.go:276) and hatchery's `|| !service.Set(cfg)` (hatchery.go:267). The upscale path (tools.go:302-309) and `Draw` (draw.go:25-31) classify `*Unconfigured` as `no_provider_configured`, although a service is chosen and only its setup is missing.
- **Trace:** n/a
- **Fix:** Delete the image branch, so the guard reads `if kind == Video && !On(cfg, kind) { return Service{}, errors.New("Video generation is disabled. Enable it with /videos.") }`. Delete the dead `Set` conditions listed above (`Ready` becomes `_, err := r.Active(cfg, kind); return err == nil`). In `Draw`, `tools.go:302` and `tools.go:413`, map `*generation.Unconfigured` to the error type `provider_not_configured`.
- **Confidence:** Confirmed

<a id="t367"></a>
### T367 · Low · Generators keep helpers only tests still call, and three copies of the same job-ID validation

- **Status:** open
- **Source:** C2-12 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/generators/openrouter/generate/images.go:407-413`, `internal/plugins/defaults/generators/openrouter/generate/videos_redirect_test.go:82`, `internal/plugins/defaults/generators/xai/generate/videos.go:446-449`, `internal/plugins/defaults/generators/xai/generate/videos_redirect_test.go:68`, `internal/plugins/defaults/generators/deepinfra/generate/calls.go:296-303`, `internal/plugins/defaults/generators/openrouter/generate/videos.go:322-329`, `internal/plugins/defaults/generators/xai/generate/videos.go:437-444`
- **Origin:** staged
- **Change:** Production calls moved to `routeHeaders` (OpenRouter) and `sendWithHeaders` (xAI), and three generators each gained a `validJobID`/`validVideoID`.
- **Defect:** OpenRouter `requestHeaders` and xAI `send` have no production caller. Only the redirect tests call them, so those tests exercise header sets that production no longer sends; OpenRouter's test never covers `route.Headers` or a non-Bearer `KeyForm`. The three ID validators are identical apart from the service name; DeepInfra's skips `url.PathEscape` because `OpenAI.Video` escapes. Their errors are not full sentences (RULES §7.1).
- **Trace:** n/a
- **Fix:** Add `func JobID(service, id string) (string, error)` to `internal/generation/source.go`. It trims the ID, refuses empty, `.`, `..` and any ID containing one of `/\?#%\r\n` with `"<service> returned an invalid job ID %q."`, and returns the trimmed ID. Call it from all three generators, and apply `url.PathEscape` at the two call sites that build paths by hand. Delete OpenRouter `requestHeaders` and xAI `send`. In OpenRouter's `videos_redirect_test.go`, build `routeHeaders(provider.Route{APIKey: "key-a", Headers: map[string]string{"X-Extra": "x"}})` and assert that `X-Extra` stays on the origin. Change the xAI test to call `sendWithHeaders(…, headers("key-a"), …)`.
- **Confidence:** Confirmed

<a id="t369"></a>
### T369 · Low · Sherpa wake phrases that clean to the same spelling collide, and the last profile silently wins

- **Status:** open
- **Source:** C2-14 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/speech/sherpa/service/service.go:258-319`, `internal/plugins/defaults/speech/sherpa/service/service.go:336-389`
- **Origin:** staged
- **Change:** `spell` now strips leading and trailing punctuation from each word (`cleanPhrase`) and retries with all punctuation removed (`stripAllPunct`). `open` refuses when no phrase tokenizes. The threshold mapping was flipped to match the documented "higher sensitivity triggers more easily". Porcupine and openWakeWord got the same flip, so all three engines now agree with the help text of `speechconfig.WakeSensitivity`.
- **Defect:** Phrases are de-duplicated by their trimmed raw text before cleaning (service.go:338-344), but afterwards they are keyed by the cleaned, folded spelling (`e.owners[display]`, service.go:382-383). With profile routing on, `"Hey Nova"` for one profile and `"hey, nova!"` for another both become `hey_nova`. The keywords file gets two identical lines and `owners` keeps only the second profile, so the first profile's wake phrase routes to the wrong profile with no warning.
- **Trace:** wake start → `open` → `add` both phrases → `spell` → same `display` → `e.owners[display]` overwritten → detection → `Process` reports the second profile.
- **Fix:** In `open`, keep a `seen map[string]string` from `display` to the first phrase that produced it. When a later phrase yields the same `display` for a different profile, close and remove the keywords file and return `fmt.Errorf("Wake phrases %q and %q sound the same to the keyword model. Give the profiles different wake phrases.", first, phrase)`. When it is the same profile, skip writing the duplicate line. Add a test over a vocabulary stub with two colliding phrases.
- **Confidence:** Confirmed

<a id="t370"></a>
### T370 · Low · faster-whisper waits for another caller's model load without the request context, and spawns `sysctl` on every transcription on Intel Macs

- **Status:** open
- **Source:** C2-15 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/speech/fasterwhisper/service/service.go:164-182`, `internal/plugins/defaults/speech/fasterwhisper/service/service.go:230-236`, `internal/plugins/defaults/speech/fasterwhisper/service/service.go:258-307`, `internal/plugins/defaults/speech/fasterwhisper/service/service.go:436-453`, `internal/plugins/defaults/speech/fasterwhisper/service/service.go:489-496`
- **Origin:** staged
- **Change:** Loading moved out of `e.mu` with a per-spec `loading` map. Models are keyed by name, device and compute type, and failed handles are evicted. The reference counting across `acquire`, `onCPU`, `evict` and `expire` balances on every path.
- **Defect:** `acquire` blocks on `<-wait.done` (service.go:271) with no context, and `run` takes no context at all, although `transcribe` and `warm` receive one. A canceled voice turn therefore keeps waiting for a first-time model download that can take minutes. `requestedSpec` calls `forcedCPU()` on every `acquire` and `warm`, and on darwin/amd64 `forcedCPU` runs `/usr/sbin/sysctl` up to twice (service.go:172-181). Every transcription now spawns processes that used to run only when a model loaded.
- **Trace:** `transcribe(ctx, …)` → `run(job, …)` (no ctx) → `acquire` → `requestedSpec` → `forcedCPU` → `proc.Helper("/usr/sbin/sysctl")`; a second caller → `<-wait.done` keeps blocking after ctx is canceled.
- **Fix:** Cache the probe with `var forcedCPU = sync.OnceValue(func() bool { … })`, so the `forcedCPU()` call sites stay unchanged. Thread `ctx` through `run(ctx, job, path, hints)` and `acquire(ctx, job, name)`, and replace `<-wait.done` with `select { case <-wait.done: case <-ctx.Done(): return nil, ctx.Err() }`. The loader itself keeps running for the other waiters.
- **Confidence:** Confirmed

<a id="t371"></a>
### T371 · Low · Porcupine's `Supported` re-probes the processor on every engine listing and repeats the armv7 warning each time

- **Status:** open
- **Source:** C2-16 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/speech/porcupine/service/service.go:36-43`, `internal/plugins/defaults/speech/porcupine/service/service.go:91-153`, `internal/speech/engine.go:147`, `internal/speech/engine.go:217`, `internal/speech/voice/wake.go:773`
- **Origin:** staged
- **Change:** `Supported` now also requires `host()` to succeed. `Process` and `Close` are serialized, so a frame cannot run on a removed handle.
- **Defect:** `host()` reads `/proc/cpuinfo` (and runs `uname -m` for unlisted architectures), and on an unlisted armv7 CPU part it logs a warning (service.go:148-149). `Supported` is evaluated whenever engines are listed or chosen (engine.go:147, 217; wake.go:773), so settings pages and wake start repeat both the probe and the warning.
- **Trace:** settings → wake engine options → `engine.go:217` `builds(e)` → `Supported` → `host()` → `/proc/cpuinfo` read and warning.
- **Fix:** Run the probe once: `var probed = sync.OnceValues(func() (platform, error) { s, m, err := host(); return platform{s, m}, err })`, where `platform` is a two-string struct. Use it from `Supported` and from `open`, which calls `host()` for the library path.
- **Confidence:** Confirmed

<a id="t372"></a>
### T372 · Low · Speech plugin leftovers: real ElevenLabs voice IDs in a test, size-cap errors that are not sentences, and two hand-rolled copies of `speech.Body`

- **Status:** open
- **Source:** C2-17 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/speech/elevenlabs/service/voice_id_test.go:6`, `internal/plugins/defaults/speech/elevenlabs/service/models.go:190-206`, `internal/plugins/defaults/speech/elevenlabs/service/service.go:92-97`, `internal/plugins/defaults/speech/elevenlabs/service/service.go:182-185`, `internal/plugins/defaults/speech/elevenlabs/service/voices.go:200-206`, `internal/plugins/defaults/speech/mistral/service/service.go:211-218`, `internal/speech/http.go:167-180`
- **Origin:** staged
- **Change:** ElevenLabs validates voice IDs everywhere and caps the audio and voice-search bodies. Mistral caps replies at 64 MiB.
- **Defect:** The new test's accepted IDs include `21m00Tcm4TlvDq8ikWAM` and `JBFqnCBsd6RMkjVDRZzb`, which are vendor-assigned premade ElevenLabs voice IDs, not synthetic ones (RULES §3.1). `"ElevenLabs audio response exceeds %d bytes"`, `"ElevenLabs voice search response exceeds %d bytes"` and `"Mistral response exceeds maximum size"` are not full sentences (RULES §7.1). The voice-search read and Mistral's `call` reimplement `speech.Body(response, label, limit)` by hand. When the model passes an invalid `voice_id`, the error comes back as `speech.Misconfigured`, which presents it as a problem in the user's configuration.
- **Trace:** n/a
- **Fix:** Use synthetic IDs in the style of `voice-a1B2c3` in `voice_id_test.go`. Replace the voices.go read with `raw, err := speech.Body(response, "ElevenLabs voice search", 0)`, and Mistral's with `speech.Body(response, "Mistral", 64<<20)`, keeping its `ReadError` class. End `speech.Body`'s own message (`http.go:177`) and the ElevenLabs audio-cap text with a period. In `voice` (models.go:192-196), return a plain `fmt.Errorf` for an invalid `picked` ID, so the tool reports an invalid argument, and keep `Misconfigured` for the configured `VoiceID`.
- **Confidence:** Confirmed

<a id="t373"></a>
### T373 · Low · Key proxy leftovers: the doctor repair skips the start checks, `BearerNames` is dead, the port help is stale, and a theme variable is named `now`

- **Status:** open
- **Source:** C2-18 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/egress/ironproxy/doctor.go:38-47`, `internal/plugins/defaults/egress/ironproxy/server/server.go:74-116`, `internal/plugins/defaults/egress/ironproxy/terminal/proxy.go:93-101`, `internal/plugins/defaults/egress/ironproxy/config/defaults.go:29-31`, `internal/plugins/defaults/egress/ironproxy/app/app.go:506-513`
- **Origin:** staged
- **Change:** The doctor repair passes `Bitwarden` and `Fallback`; setup's error text lists `ProviderKeyNames`; the tokens list reads the theme at render time; and the port limit dropped to 65,533 for the management port.
- **Defect:** The repair sets `Bitwarden` whenever Source says Bitwarden, without the checks `service.start` makes: that the source is registered and enabled, that the token variable is present, that its settings are configured, and the Fallback note. It also forces `Install: true` regardless of `AutoInstall`. A repair can therefore download a binary the user opted out of, and start with a Bitwarden source that the server path would refuse. `BearerNames` lost its only caller. The Port help still says only "Plain HTTP uses the next port", although port+2 is now taken by the management API. The theme variable in `tokens` is named `now`.
- **Trace:** doctor → `proxy` check → Repair → `c.egress.Start(…{Install: true, Bitwarden: …})` (doctor.go:42).
- **Fix:** Move the validation in `service.start` (server.go:76-115) into `func Plan(cfg *config.Config, secrets *secrets.Secrets) (start ironterminal.Start, refusal, hint string, notes []string)` in the ironproxy `terminal` package. Call it from both `service.start` and the doctor repair, and return the refusal as the repair error. Delete `BearerNames`. Change the Port help to "Plain HTTP uses the next port and the management API the one after. Changes apply after re-running proxy setup." Rename `now` to `theme`, and drop the outer `t` if nothing else uses it.
- **Confidence:** Confirmed

<a id="t374"></a>
### T374 · Low · The fallback in `monitoring.Shown` can still show part of a credential, and none of the monitoring changes has a test

- **Status:** open
- **Source:** C2-19 (Speech plugins and web)
- **Files:** `internal/monitoring/settings.go:198-234`, `internal/monitoring/events.go:37-86`, `internal/monitoring/export.go:239-247`, `internal/monitoring/doctor/doctor.go:101-125`
- **Origin:** staged
- **Change:** `Shown` handles schemeless gRPC endpoints and falls back to stripping by hand when `url.Parse` fails. `Tell` became `record(event, enqueue)`, so `Test` records its event without queuing a duplicate export. The scrape doctor treats a missing token under Local access as fine, which matches `scrape.go:148`. Exported events carry only declared labels: enumerated values, plain short words, or opaque values hashed on export (`monitoring.go:315-346`). Prompts, file contents and secrets therefore do not leave the machine through monitoring.
- **Defect:** The fallback cuts the authority at the first `/` before it looks for `@`. An endpoint whose unescaped password contains `/` (`https://user:pa/ss@collector/`, which makes `url.Parse` fail) is shown as `https://user:pa/ss@collector/`, exposing `user:pa`. Nothing tests `Shown`, `record` with `enqueue == false` (that `Test` no longer queues `Tested`), or the Local-access doctor branch.
- **Trace:** `/monitoring` → target `Shown` (settings.go:154, 166) → fallback branch → UI and doctor text.
- **Fix:** In the fallback, after the `?#` cut, drop everything between `://` (or the start, when there is no scheme) and the last `@` in the remaining text, whatever comes before it. The function only builds display text, so losing an `@` inside a path is acceptable, and leaking a password is not. Add `settings_test.go` cases for `user:pass@collector:4317`, `collector:4317?k=v`, `dns:///collector:4317`, `https://user:pa/ss@collector/v1` (shown as `https://collector/v1`) and an IPv6 endpoint. Add an `events_test.go` case that `Test` leaves `Queued()` unchanged, and a doctor case for Local access with no token.
- **Confidence:** Confirmed

<a id="t375"></a>
### T375 · Low · `DialTunnel` reports a canceled CONNECT as an I/O timeout, and none of the changed `httpx` behaviors is tested

- **Status:** open
- **Source:** C2-20 (Speech plugins and web)
- **Files:** `pkg/httpx/tunnel.go:39-68`, `pkg/httpx/httpx.go:138-152`, `pkg/httpx/events.go:38-71`, `internal/monitoring/send.go:391-401`
- **Origin:** staged
- **Change:**
  - `DialTunnel` arms `context.AfterFunc` to expire the connection deadline on cancellation, and reports a cancellation that lands after a successful CONNECT.
  - `Loopback` accepts `host:port`, brackets, zones and a trailing dot. Callers whose behavior changed: `provider/target.reuses` (credential reuse on `http://127.0.0.1:8080`-style origins is now allowed), the IRC security check (`localhost:6667` is no longer flagged), and the peers doctor (`[::1]:8080` is now loopback).
  - `Events.Send` strips CR and LF from event names and turns a lone CR in data into a line break. This reaches the relay's three SSE endpoints.
  - The package's timeouts, size caps, redirect policy and proxy selection did not change. The package has no SSE reader; `Events` only writes.
- **Defect:** When the context is canceled while the CONNECT is being written or its answer read, the `AfterFunc` deadline makes `Write`/`ReadResponse` fail with `i/o timeout`. The function then returns `"proxy … failed to send CONNECT …: i/o timeout"` without `ctx.Err()`, so the OTLP gRPC dialer (its only caller) cannot tell a cancellation from a dead proxy. `rg 'Loopback|DialTunnel|Events' pkg/httpx/*_test.go` is empty: none of the three changed behaviors is tested.
- **Trace:** monitoring export shutdown → the gRPC dial ctx is canceled → `DialTunnel` → `AfterFunc` sets the deadline → `ReadResponse` times out → misleading error.
- **Fix:** In `DialTunnel`, on the `Write` and `ReadResponse` error paths, return `fmt.Errorf("proxy %s CONNECT for %s canceled: %w", proxy.Host, address, ctx.Err())` when `ctx.Err() != nil`. Add tests:
  - `pkg/httpx/tunnel_test.go`: a listener that never answers, then cancel; the error satisfies `errors.Is(err, context.Canceled)` within 1 s. A 200 answer followed by trailing bytes is readable through `tunneled`.
  - `httpx_test.go` cases for `Loopback`: `localhost:8080`, `[::1]:80`, `::1%lo`, `localhost.` and `::ffff:127.0.0.1` are loopback; `.localhost` is not.
  - An `events_test.go` case: a name containing `\r\n` and data containing a lone `\r` produce exactly one event.
- **Confidence:** Confirmed

<a id="t376"></a>
### T376 · Low · Web backends: DDGS truncates oversize bodies silently, two size-cap errors are not sentences, and Firecrawl repeats the web tool's pre-checks with the local-resolver policy

- **Status:** open
- **Source:** C2-21 (Speech plugins and web)
- **Files:** `internal/plugins/defaults/webbackends/ddgs/web/browser.go:118`, `internal/plugins/defaults/webbackends/ddgs/web/browser.go:151-166`, `internal/plugins/defaults/webbackends/parallel/web/client.go:116-130`, `internal/plugins/defaults/webbackends/firecrawl/web/web.go:142-147`, `internal/plugins/defaults/webbackends/firecrawl/web/web.go:188-210`, `internal/plugins/defaults/tools/web/tools/reader.go:27-36`
- **Origin:** staged
- **Change:** DDGS refuses more than four `Content-Encoding` layers, Parallel caps bodies at 64 MiB, and Firecrawl checks `SafeURL` and the blocklist before scraping and on the final URL, in both `read` and `freeExtract`.
- **Defect:** DDGS reads raw and decoded bodies through `io.LimitReader(…, maxBody)` without checking whether the limit was hit, so an oversize page is cut mid-document and later fails as a parse error instead of a size error. `"too many Content-Encoding layers (%d)"` and `"parallel response body exceeded %d bytes"` are not sentences (RULES §7.1). Firecrawl's new pre-checks repeat the checks that `tools/web/tools/reader.go:31-35` already ran on the same URLs, costing a second DNS lookup per URL. They also use `SafeURL`, which refuses a name this machine cannot resolve when no proxy is set, although Firecrawl's service resolves and fetches the URL remotely (the `Remote` policy of C2-02).
- **Trace:** `web_extract` → `reader.go` `SafeURL` per URL → backend `Extract` → firecrawl `read` → `SafeURL` again → `scrape`.
- **Fix:** In DDGS, read `maxBody+1` bytes, and when the limit is exceeded return `"The search response is larger than 64 MB, so it was not read."`, both for the raw read and for each decoded layer. Rewrite the two messages as sentences ending with a period. In Firecrawl, keep the final-URL checks, and make the pre-checks use `web.Judge(cfg, url, web.Policy{Private: web.WebPolicy(cfg).Private, Remote: true})` (C2-02), so the policy matches a remote fetcher.
- **Confidence:** Confirmed

<a id="t378"></a>
### T378 · Low · The relay passes any client-supplied effort through, and streams forward no rate-limit headers

- **Status:** open
- **Source:** C3-16 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/relay/server/messages.go:105-124`, `internal/plugins/defaults/transports/relay/server/handle.go:217-240`
- **Origin:** staged (`output_config.effort`); pre-existing (header forwarding)
- **Change:** The Messages dialect now reads `output_config.effort` and the `adaptive` thinking type.
- **Defect:** `outputEffort` is copied into `Reasoning.Effort` without checking it against `provider.Ladder`. `ClampEffort` returns unknown values unchanged (`internal/provider/reasoning.go:64`), so a typo reaches the provider and comes back as a provider refusal, not a 400 from the relay. Non-streaming responses forward rate-limit headers (`handle.go:234-238`), but streaming responses forward none, so streaming relay clients never see the provider's limits.
- **Trace:** client POST `/v1/messages` → `messages.read` → `Request.Reasoning.Effort` → transport. Streaming: `d.stream` → `out.event`, where `EventOpened` and its headers are ignored.
- **Fix:** In `messages.read`, reject an `output_config.effort` not in `provider.Ladder` with `invalid("Unsupported effort %q; expected one of ...")`. In each `*Stream.event`, on `provider.EventOpened` before `start()`, copy the `provider.LimitHeader` headers from `event.Header` into `s.w.Header()`. Add relay tests for both behaviours.
- **Confidence:** Confirmed

<a id="t379"></a>
### T379 · Low · `hasRemaining` duplicates `provider.positiveRemaining`

- **Status:** open
- **Source:** C3-17 (Transports and providers)
- **Files:** `internal/transport/classify.go:734-738`, `internal/provider/ratelimit.go:133-137`
- **Origin:** staged
- **Change:** The change adds two identical "finite positive remaining count" parsers.
- **Defect:** The duplicate logic can drift apart. It also means `classify.go` hard-codes the header name `x-ratelimit-remaining` in two places.
- **Trace:** `classing.transient` and `classing.stated` → `hasRemaining`. `provider.Wait` and `provider.MetadataReset` → `positiveRemaining`.
- **Fix:** Export `provider.Remaining(value string) bool`, plus `provider.RemainingHeader = "x-ratelimit-remaining"`. Use them in `classify.go` and delete `hasRemaining`.
- **Confidence:** Confirmed

<a id="t380"></a>
### T380 · Low · "Stream read timeout" Help does not say that 0 disables it

- **Status:** open
- **Source:** C3-18 (Transports and providers)
- **Files:** `internal/transport/config/defaults.go:31-33`, `internal/transport/timeouts.go:197-199`
- **Origin:** staged
- **Change:** The minimum is now 0, and `silence` maps 0 to `Forever`.
- **Defect:** Its siblings, "Response timeout" and "Stream idle timeout", end with "or set 0 to disable." This setting's Help does not, so the new behaviour is invisible.
- **Trace:** settings UI → `StreamReadTimeout` → `Limits.Stream` → `silence`.
- **Fix:** Change Help to "Leave blank to wait at least 2 minutes, or the Stream idle timeout if longer, or set 0 to disable. Local models use the full request timeout." (under 200 characters).
- **Confidence:** Confirmed

<a id="t381"></a>
### T381 · Low · `provider.RetryWait` is exported and used only by its test

- **Status:** open
- **Source:** C3-19 (Transports and providers)
- **Files:** `internal/provider/ratelimit.go:167-174`, `internal/provider/ratelimit_test.go:63`
- **Origin:** pre-existing, reached by the change (`Refill` and `Wait` semantics changed under it)
- **Change:** `Wait` and `Refill` changed.
- **Defect:** The function is dead, and the test keeps it alive.
- **Trace:** `rg 'RetryWait\('` finds only the definition and the test.
- **Fix:** Delete `RetryWait`, and port its test assertion to `Wait` plus `Refill` directly.
- **Confidence:** Confirmed

<a id="t382"></a>
### T382 · Low · Real model-family names in tests, prose and comments (RULES.md §3.1)

- **Status:** open
- **Source:** C3-20 (Transports and providers)
- **Files:** `internal/credentials/limits_test.go:77`, `internal/credentials/limits_test.go:84`, `internal/credentials/limits_test.go:154-172`, `internal/transport/classify_test.go:253`, `internal/plugins/defaults/modelproviders/anthropic/credentials/credentials.go:314`, `internal/plugins/defaults/transports/chatcompletions/transport/accumulate.go:18`
- **Origin:** pre-existing, reached by the change (each file is edited)
- **Change:** Each file has edits in this diff.
- **Defect:** The tests use the Gemini tier names `pro` and `flash` as model IDs, and the classifier test uses `acme-k2-thinking`, a real model-ID fragment. The user message says "This Claude sign-in", which names the model family. The comment says "Gemini thought signature", a model-family name in a generic transport.
- **Trace:** test fixtures and user-facing message text.
- **Fix:** Replace `pro`/`flash` with `model-a`/`model-b` throughout `limits_test.go`, and `acme-k2-thinking` with `acme-model-c`. Change the message to "This Anthropic sign-in is no longer valid and has been removed from rotation." Change the comment to "Thought signature from the `extra_content.google` field and the tool call's extra_content".
- **Confidence:** Confirmed

<a id="t383"></a>
### T383 · Low · `gemininative` imports the `chatcompletions` plugin (RULES.md §4.3)

- **Status:** open
- **Source:** C3-21 (Transports and providers)
- **Files:** `internal/plugins/defaults/transports/gemininative/transport/transport.go:24`, `internal/plugins/defaults/transports/gemininative/transport/stream_test.go:19`, `internal/plugins/defaults/transports/gemininative/transport/convert.go:611-616`
- **Origin:** pre-existing, reached by the change (the change adds the `replace` wire flag between the two)
- **Change:** `toolCall` now emits `function.replace`, which only the chat-completions accumulator understands.
- **Defect:** One plugin imports another, which is not among the listed exceptions. The two are coupled through an invented field in synthetic chunk JSON.
- **Trace:** `gemininative` `registrant.builder` is a `chatcompletions.NewBuilder` → `Built.Chunks` → `accumulator.Feed` reads `replace`.
- **Fix:** Move the shared builder, `Built`, `Chunks`, the accumulator and `Unstopped` into a core package, `internal/transport/chat`. Import it from both plugins, and type the replace contract as a field on a Go struct passed to `Chunks.Feed` instead of a JSON key.
- **Confidence:** Confirmed

<a id="t384"></a>
### T384 · Low · The doc comment names the wrong function

- **Status:** open
- **Source:** C3-22 (Transports and providers)
- **Files:** `internal/provider/app/pages.go:14`
- **Origin:** staged
- **Change:** The change adds `rememberKey`.
- **Defect:** The comment starts "pageKey builds ...", which names a function that does not exist.
- **Trace:** n/a
- **Fix:** "rememberKey builds a profile-scoped Remembered cache key, resolving the active profile when name is empty."
- **Confidence:** Confirmed

<a id="t385"></a>
### T385 · Low · Nothing enforces RULES.md §3, and `guards.go` is not a §3 guard

- **Status:** open
- **Source:** C3-23 (Transports and providers)
- **Files:** `internal/models/guards.go:26-36`, `internal/models/guards_test.go:11`
- **Origin:** staged (the change fixed an inverted `Stopping` there)
- **Change:** `Stopping` now keeps `Unasked && !Never` warnings, which matches the `Unasked` comment and the "Unattended training models" setting. HEAD had them inverted.
- **Defect:** `guards.go` implements the cost, deprecation, training and switch safeguards. No test, script or Makefile target scans for model identifiers, model families or vendor-keyed tables, which is how C3-20 went unnoticed.
- **Trace:** `rg -i 'gpt|claude|gemini' scripts Makefile` finds no such check.
- **Fix:** Add `internal/models/neutral_test.go`. It walks every `.go`, `.yaml` and `.json` file under the module root, excluding `pkg/gen` and `dev/`, and fails on a word-boundary, case-insensitive match of a maintained list of real model families and model-ID prefixes (for example `gpt-`, `claude-`, `gemini-`, `llama`, `qwen[0-9]`, `sonnet`, `opus`, `haiku`, `mistral`, `deepseek-`, `grok-`, `kimi-`, `glm-`, `o[1-9]-`). Allow vendor and product names only where a provider plugin identifies itself. Report file:line in the failure.
- **Confidence:** Confirmed

<a id="t386"></a>
### T386 · Low · `Refuse` hooks run under the map's write lock, and the voice hook goes through `lang.Keys` back into `Map.Display`

- **Status:** open
- **Source:** Z1-12 (UI kit)
- **Files:** `pkg/ui/keys/keys.go:204-287`, `pkg/ui/keys/keys.go:584-618`, `pkg/ui/keys/keys.go:373-398`, `internal/plugins/defaults/agents/agent/app/voice.go:64-69`, `pkg/ui/lang/lang.go:61-62`, `pkg/ui/lang/lang.go:81-90`, `pkg/tui/tui.go:1346`
- **Origin:** staged
- **Change:** `Register`, `setLocked` and `SetDefault` hold `m.mu.Lock()` while calling `a.Refuse(snap, c)`. Only the map argument is a snapshot.
- **Defect:** `refuseRecord` calls `act.LabelText()` (`voice.go:67-68`) → `lang.Copy` → `lang.Keys`, which calls the installed namer for every `{key:…}` placeholder. The namer is the real map's `Display` (`tui.go:1346`), and `Display` takes `m.mu.RLock()` (`keys.go:374`) while the same goroutine holds `m.mu.Lock()`, so it deadlocks the UI loop. Today no key label contains a placeholder, so the deadlock waits on the first translation or label that adds one.
- **Trace:** `/keys` rebind of the voice action → `Map.Set` (`keys.go:574-582`) → `setLocked` → `a.Refuse(snap, c)` (`:606`) → `voice.go:68` `LabelText` → `lang.go:62` `Keys` → `Map.Display` → `RLock`.
- **Fix:** Make `Display`, `DisplayAll`, `Sequence`, `Sequences` and `Reach` lock-free for readers. `changedLocked` publishes an immutable `*shownSet` (display strings per action, built from `sendableLocked`) through an `atomic.Pointer`, and the readers load it without `m.mu`. This also removes the `shown` mutex. Add a `pkg/ui/keys` test that registers an action whose `Refuse` calls `lang.Keys("{key:other}")` with `lang.InstallKeys(m.Display)` installed and asserts `Set` returns.
- **Confidence:** Confirmed path; the trigger needs a label containing a key placeholder

<a id="t387"></a>
### T387 · Low · The leader refusals show raw action ids to the person

- **Status:** open
- **Source:** Z1-13 (UI kit)
- **Files:** `pkg/ui/keys/leader.go:169-173`, `pkg/ui/keys/leader.go:178-183`
- **Origin:** staged (`refuseLeader` loop) and pre-existing (`refuseAfter`)
- **Change:** `refuseLeader` gained "already used after the leader by " + `a.ID`.
- **Defect:** The message reads "already used after the leader by leader.session.thinking", an internal id, where `refuseRecord` already uses `LabelText()`.
- **Trace:** `/keys` set the leader to `ctrl+t` → `Map.Set` → `setLocked` → `refuseLeader` → error shown in the toast built by `internal/app/app/keymap.go:74-79`.
- **Fix:** Use `"already used after the leader by “" + a.LabelText() + "”"`. Add a `keys_test.go` assertion that the refusal for `ctrl+t` contains `reasoning` and not `leader.`.
- **Confidence:** Confirmed

<a id="t388"></a>
### T388 · Low · `keepLayout` walks every workspace, card and tab on every message

- **Status:** open
- **Source:** Z1-14 (UI kit)
- **Files:** `pkg/tui/tui.go:1386-1400`, `pkg/tui/tui.go:1070-1090`
- **Origin:** staged
- **Change:** `keepLayout` calls `m.kit.Shown()` and compares it with `m.shown` on every `Update`, so it can notice when a chat window gets its session id in place.
- **Defect:** `Update` runs for every key, mouse motion, frame tick and async result. `Shown` allocates and runs quadratic `ContainsFunc` dedupe over every card each time, recomputing state when nothing changed, which `RULES.md` §2.3 forbids.
- **Trace:** any `tea.Msg` → `model.Update` (`tui.go:1384-1387`) → `keepLayout` → `Kit.Shown`.
- **Fix:** Add `func (k *Kit) Reshown()`, which sets `k.shared.reshown = true`. Call it from every place a `Sessioned` card changes its `Session()` value (`internal/plugins/defaults/agents/agent/app/chat.go:729` and the other assignments to `chat.id`). In `keepLayout`, recompute `Shown` only when `m.kit.WM.Reshaped()` or `k.reshown` is set, then clear the flag. Drop `model.shown`.
- **Confidence:** Confirmed

<a id="t389"></a>
### T389 · Low · Startup applies the saved window preferences twice

- **Status:** open
- **Source:** Z1-15 (UI kit)
- **Files:** `pkg/tui/tui.go:1545-1548`, `pkg/tui/tui.go:1566-1574`
- **Origin:** staged
- **Change:** `startup` now calls `m.kit.WM.Restore(*m.kept)` first.
- **Defect:** `reopen`, called later in the same `startup`, calls `Restore(*kept)` again (`:1573`), which repeats `silenceLiveToasts`, the ratio, mode and main loops and `retarget` for every workspace.
- **Trace:** `model.Init` → `startup` → `:1547` `Restore` → `:1556` `reopen` → `:1573` `Restore`.
- **Fix:** Delete the `Restore` call at `:1573` and keep the early one, so Start hooks see the preferences.
- **Confidence:** Confirmed

<a id="t391"></a>
### T391 · Low · Duplicate helpers: three `sameColor` copies, and `render.Clean` rebuilds `term.CleanText`

- **Status:** open
- **Source:** Z1-17 (UI kit)
- **Files:** `pkg/ui/theme/theme.go:422-432`, `pkg/ui/tty/modes.go:199-210`, `pkg/ui/wm/bar.go:1196-1203`, `pkg/ui/render/content.go:15-24`, `pkg/term/strip.go:63-65`
- **Origin:** staged (theme and tty copies, `render.Clean`), pre-existing (wm copy)
- **Change:** Two more private copies of the RGBA comparison were added, and `Clean`/`CleanLine` were added to `render`.
- **Defect:** Three identical helpers in three packages, and `render.Clean` is `Untab(term.CleanText(text))` written out by hand.
- **Trace:** `rg 'func sameColor'`.
- **Fix:** Export `theme.SameColor(a, b color.Color) bool` and use it from `pkg/ui/tty/modes.go` (tty imports no `pkg/ui` package that imports tty, so there is no cycle) and from `pkg/ui/wm/bar.go` and `wm.go:1196`. Write `render.Clean` as `Untab(term.CleanText(text))` and `CleanLine` as `strs.Line(term.CleanText(text))`.
- **Confidence:** Confirmed

<a id="t392"></a>
### T392 · Low · The color-reply tap treats UTF-8 continuation bytes `0x9d`/`0x9c` as C1 controls

- **Status:** open
- **Source:** Z1-18 (UI kit)
- **Files:** `pkg/ui/tty/tap.go:26-68`, `pkg/ui/tty/tap.go:70-101`
- **Origin:** staged
- **Change:** `osc1Start` matches a bare `\x9d1`, and the terminator scan accepts a bare `0x9c`.
- **Defect:** Input on a UTF-8 terminal never carries a bare C1 byte. `0x9d` and `0x9c` there are continuation bytes (`❝` ends in `9d`, and `✜` and `ќ` end in `9c`). Typed or pasted text such as `❝10;…ќ` produces a spurious `ColorAnswerMsg`. If such a prefix is held when a real OSC 11 reply arrives, the scan joins them into one unparsable reply and the real one is consumed, so background detection falls back to the timeout path.
- **Trace:** paste → `tappedInput.Read` (`tap_unix.go:20-29`) → `colorScan.scan` → `osc1Start` → `ColorAnswerMsg` → `Kit.colorAnswer` (`pkg/tui/background.go:88-91`).
- **Fix:** Match only `\x1b]1` and the two-byte `\xc2\x9d1`, and terminate only on BEL, `ESC \` and `\xc2\x9c`. Remove the bare forms from `osc1Start`, `partialOSC1Tail` and the terminator search. Add `tap_test.go` cases: `"❝10;xќ"` emits nothing, and `"\xc2\x9d11;rgb:0000/0000/0000\xc2\x9c"` emits one reply.
- **Confidence:** Confirmed

<a id="t393"></a>
### T393 · Low · `Kit.Move` resolves a relative folder against the process cwd and passes raw `os.Stat` errors to the person

- **Status:** open
- **Source:** Z1-19 (UI kit)
- **Files:** `pkg/tui/tui.go:899-922`, `internal/plugins/defaults/agents/agent/app/chat.go:963-964`, `internal/plugins/defaults/tools/projects/app/project.go:135-136`, `internal/plugins/defaults/tools/worktrees/app/app.go:560-562`
- **Origin:** staged (the `filepath.Abs` call) and pre-existing (the error)
- **Change:** `Move` now trims and makes the folder absolute with `filepath.Abs`.
- **Defect:** `filepath.Abs` resolves against the process cwd, but `Move` exists to change the window's own working folder without touching the process cwd. A relative folder therefore lands in the wrong place once the window has moved. `os.Stat` errors (`stat /x: no such file or directory`) are returned unchanged, and all three callers show them to the person with `strs.Full(err.Error())`, which breaks `RULES.md` §7.1.
- **Trace:** `/project` → `project.go:135` `kit.Move(folder)` → `tui.go:906` `os.Stat` → error text in `project.go:136`.
- **Fix:** Resolve a relative folder with `filepath.Join(k.Env.WorkDir(), folder)`. Map `fs.ErrNotExist` to `lang.Errorf("%s does not exist.", folder)`, `fs.ErrPermission` to `lang.Errorf("You do not have permission to open %s.", folder)` and anything else to `lang.Errorf("%s could not be opened.", folder)`.
- **Confidence:** Confirmed

<a id="t394"></a>
### T394 · Low · Self-deadlock detection covers `Lock` but not `RW`, contradicts the cross-goroutine unlock contract silently, and has no test

- **Status:** open
- **Source:** Z2-11 (App shell and shared packages)
- **Files:** `pkg/memlock/memlock.go:121-136`, `pkg/memlock/memlock.go:139-170`, `pkg/memlock/rw.go:20-55`, `pkg/memlock/memlock_test.go:333-352`
- **Origin:** staged
- **Change:** `checkSelfLock` panics when a non-reentrant `Lock` is taken again by its holder (in `Lock`, and in `LockContext` with a context that never ends). `Named` moved from `*Lock` to `*state`. `split` skips slashes inside brackets. `sections` and `String` read names under `tracks`.
- **Defect:** `RW.Lock`, `RW.RLock` while the goroutine holds the write lock, and `RW.Lock` while it holds a read lock still deadlock silently. `Lock` and `RW` share `state` and the same holder tracking, so the sibling is simply missing. `TestAnyGoroutineMayUnlockAPlainMemlock` documents that a plain lock may be released by another goroutine. A holder that waits for a hand-off by calling `Lock` again now panics, and nothing documents that limit. No test covers `checkSelfLock`, the `split` change or `Named`. `Named` has no caller in the tree. Callers and what they protect: gateway `g.mu` (links, routes, tallies) and `route.mu` (per-chat route state, `gateway/route.go:80`); agent `a.mu`, `run.mu`, `ongoing.mu`, `listings.mu`, `tree.mu` and `async.auto.mu` (`agent/server/agent.go:148`, `:191`, `ongoing.go:23`, `subagents.go:46`, `:627`, `autoresume.go:60`). The panic-recovery paths `agent/server/crash.go:192-221` and `gateway/crash.go:44-72` release them with `UnlockIfHeld`. `sqlite/sessions/write.go` calls `Check` before storage I/O. Each check point and recovery path was read and is consistent.
- **Trace:** a goroutine holding `RW` write → `RW.RLock` → `l.mu.RLock()` blocks forever, with no panic and no log.
- **Fix:** Add `checkSelfLock`-style guards to `RW.Lock` (panic if `holder == g && depth > 0`, or if `tracks.by[g]` holds a read entry for this lock) and to `RW.rlock` (panic if `holder == g && depth > 0`). Document on `Lock` that a goroutine must not wait on a lock it holds even when another goroutine will release it. Delete the unused `Named`. Add tests that assert the panic for `Lock`, `LockContext(context.Background())`, `RW.Lock` and `RW.RLock` (run each in a goroutine with `recover`), and a `split` case with a bracketed generic name.
- **Confidence:** Confirmed

<a id="t397"></a>
### T397 · Low · Without a seated host, every file the app persists is written relative to the working directory

- **Status:** open
- **Source:** Z2-14 (App shell and shared packages)
- **Files:** `internal/app/app.go:279-284`, `internal/app/windows.go:17-19`, `internal/app/background.go:23-25`, `internal/app/graphics.go:55-67`
- **Origin:** staged
- **Change:** `layoutsPath`, `backgroundsPath` and `rememberGraphics` use `a.hostDir()`, which returns "" when `host` is nil.
- **Defect:** At HEAD, `a.config.Dir()` was always valid. Now an `App` that runs without `Seat`, or after `Seat(nil)`, reads and writes `layouts.json`, `terminal-backgrounds.json` and `terminal-graphics.json` in the current directory, and `frameLog` returns "". Kernel paths always seat a host (`internal/kernel/start.go:552-554`). An embedder of `internal/app`, or a test, that does not seat one writes into its working directory.
- **Trace:** `App.Run` with `a.host == nil` → `a.windows()` → `fsx.ReadJSON("layouts.json")`. On exit, `keepWindows` → `fsx.UpdateJSON("layouts.json")`.
- **Fix:** Make `windows`, `keepWindows`, `background`, `rememberBackground` and `rememberGraphics` return early (nil or no-op) when `a.hostDir() == ""`. Add a test that runs those helpers on an unseated `App` in `t.TempDir()` as working directory and asserts no file appears.
- **Confidence:** Confirmed

<a id="t398"></a>
### T398 · Low · The two new app tests skip the paths they are named for

- **Status:** open
- **Source:** Z2-15 (App shell and shared packages)
- **Files:** `internal/app/app_test.go:17-38`, `internal/app/app.go:228-250`, `internal/app/app.go:331-347`
- **Origin:** unstaged
- **Change:** `TestAttachedWindowSharesLayoutButNotServerLifetime` and `TestReconnectDuringStartupIsConsumedOnce`.
- **Defect:** The reconnect test sets `end` and checks the immediate-cancel branch only. It never covers the queued branch (`end == nil` → `pendingReconnect`), its consumption at the start of `Run` (`app.go:343-346`), or the new deferred rewrite of `err` to the `*Reconnect` cause (`app.go:334-340`), which is the "consumed once" its name promises. The layout test never covers a remote, non-local server, whose key must be `state.Address(server) + " " + profile`, or that a later `Server` call keeps the first `home` and `started`.
- **Trace:** n/a
- **Fix:** Add `TestReconnectBeforeRunIsQueuedAndConsumed`. Call `a.Reconnect("work")` on a fresh `App` and assert `pendingReconnect` is set. Then call `a.Run` with any `*connect.Client`, for example one built by `client.Remote` for an unused loopback port. The consumed reconnect cancels the run context, so the first settings read fails before sending anything. Assert `Run` returns `*Reconnect{Profile: "work"}` and leaves `pendingReconnect` nil. Add a remote case to the layout test (`Server(harness.Reach{Profile: "work", Server: "https://host.example:7433"})` → key `"host.example:7433 work"`), and a second call with another profile that must not change the key.
- **Confidence:** Confirmed

<a id="t399"></a>
### T399 · Low · Prose and naming in the new code

- **Status:** open
- **Source:** Z2-16 (App shell and shared packages)
- **Files:** `internal/images/images.go:177-181`, `pkg/pet/hatch/image.go:31-34`, `pkg/pet/pet.go:16-17`, `internal/promptcache/economics.go:5`, `internal/promptcache/economics.go:76-90`, `pkg/registry/registry.go:61`, `pkg/registry/registry.go:211`
- **Origin:** staged
- **Change:** New error text, a new constant comment, a new import alias, and new doc comments.
- **Defect:** `bounded` returns `invalid image dimensions %dx%d`, lowercase with no package prefix, unlike every other error in the file (`bmp: …`, `tiff: …`). The pet hatch error `image dimensions 0x0 exceed 100000000-pixel limit` also fires for zero or negative sizes, which "exceed" nothing. `pet.MaxPixels` says it bounds "hatching or importing pet artwork", but importing (`pet.Decode`, `pet.Thumb`) never reads it. `math/big` is imported as `mathbig` in a file with no `big` to collide with. The `big.Rat` fallback in `decimal` accepts only `a/b` fractions, which no price source emits. It is harmless, but undocumented. The economics file holds no model names and no model-keyed tables (RULES §3), which was checked.
- **Trace:** n/a
- **Fix:** Return `fmt.Errorf("image: invalid size %dx%d", width, height)` from `bounded`. In `hatch/image.go`, split the message: `image: invalid size %dx%d` for non-positive sizes and `image: %dx%d is larger than the %d-pixel limit` otherwise. Reword the `MaxPixels` comment to "MaxPixels bounds the decoded size of hatched pet artwork." Import `math/big` without an alias and say in `decimal`'s comment that fractions such as `3/1000000` are read too.
- **Confidence:** Confirmed
