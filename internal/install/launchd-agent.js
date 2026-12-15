// Launchd wrapper executed via `/usr/bin/osascript -l JavaScript` (shared by install.wrapped and
// nix/homeManagerModules.nix). Arguments: [icebathBinary, stdoutLog, stderrLog, heldExitCode].
//
// macOS Local Network Privacy attributes launchd agent sockets to the binary launchd spawns and
// blocks local network access for binaries without an app identity. Spawning icebath via NSTask
// from Apple's signed osascript binary preserves local network access. This wrapper ignores stop
// signals itself, watches signals and child exit via kqueue (avoiding WindowServer polling),
// forwards SIGTERM to the server, and maps heldExitCode to exit 0 so KeepAlive does not respawn
// a server when another instance already owns the settings folder.
ObjC.import("Foundation");
ObjC.import("stdlib");
ObjC.bindFunction("signal", ["unsigned long", ["int", "unsigned long"]]);
ObjC.bindFunction("kill", ["int", ["int", "int"]]);
ObjC.bindFunction("kqueue", ["int", []]);
ObjC.bindFunction("kevent", ["int", ["int", "void *", "int", "void *", "int", "unsigned long"]]);
function ev(id, f, ff) { return [id & 255, (id >>> 8) & 255, (id >>> 16) & 255, (id >>> 24) & 255, 0, 0, 0, 0, f & 255, (f >>> 8) & 255, 1, 0, ff & 255, (ff >>> 8) & 255, (ff >>> 16) & 255, (ff >>> 24) & 255, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]; }
function bytes(b) { const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"; let s = ""; for (let i = 0; i < b.length; i += 3) { const n = (b[i] << 16) | ((b[i + 1] || 0) << 8) | (b[i + 2] || 0); s += a[(n >> 18) & 63] + a[(n >> 12) & 63] + (i + 1 < b.length ? a[(n >> 6) & 63] : "=") + (i + 2 < b.length ? a[n & 63] : "="); } return $.NSData.alloc.initWithBase64EncodedStringOptions($(s), 0); }
function filter(d) { const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"; const s = ObjC.unwrap(d.base64EncodedStringWithOptions(0)); return ((a.indexOf(s[10]) << 6) | a.indexOf(s[11])) & 255; }
function logHandle(path) { const fm = $.NSFileManager.defaultManager; const p = $(path); if (!fm.fileExistsAtPath(p)) fm.createFileAtPathContentsAttributes(p, $.NSData.data, null); const h = $.NSFileHandle.fileHandleForWritingAtPath(p); if (h && !h.isNil()) h.seekToEndOfFile(); return h; }
function run(argv) { const held = parseInt(argv[3], 10); const kq = $.kqueue(); const task = $.NSTask.alloc.init; task.launchPath = $(argv[0]); task.arguments = $(["server"]); if (argv[1]) { const h = logHandle(argv[1]); if (h && !h.isNil()) task.standardOutput = h; } if (argv[2]) { const h = logHandle(argv[2]); if (h && !h.isNil()) task.standardError = h; } try { task.launch(); } catch (e) { $.exit(1); } const pid = task.processIdentifier; $.signal(15, 1); $.signal(2, 1); $.signal(1, 1); if (kq >= 0 && pid > 0) { const buf = $.NSMutableData.dataWithLength(32); const watched = bytes(ev(15, -6, 0).concat(ev(2, -6, 0), ev(1, -6, 0), ev(pid, -5, 0x80000000))); if ($.kevent(kq, watched.bytes, 4, buf.mutableBytes, 0, 0) === 0) { for (;;) { const n = $.kevent(kq, buf.mutableBytes, 0, buf.mutableBytes, 1, 0); if (n < 0 || n > 0 && filter(buf) === 251) break; if (n > 0) $.kill(pid, 15); } } } task.waitUntilExit(); const status = task.terminationStatus; const code = task.terminationReason === 2 ? 128 + status : status; $.exit(code === held ? 0 : code); }
