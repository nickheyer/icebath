package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sandboxTools lists tool names exposed inside icebath_tools in schema order.
var sandboxTools = []string{"web_search", "web_extract", "read_file", "write_file", "search_files", "patch", "terminal"}

// stubs defines Python wrapper signatures, docstrings, and argument dicts for icebath_tools, built on first use.
var stubs = sync.OnceValue(func() map[string]struct{ sig, doc, args string } {
	return map[string]struct{ sig, doc, args string }{
		"web_search": {"query: str, limit: int = 5",
			`"""Search the web. Returns dict with data.web list of {url, title, description}."""`,
			`{"query": query, "limit": limit}`},
		"web_extract": {"urls: list, char_limit: int = None",
			`"""Extract content from URLs (no LLM summarization). Returns dict with results list of {url, title, content, error}. Pages over char_limit (default 15000) are head+tail truncated with the full text stored on disk; the content footer gives the path. content is markdown."""`,
			`{"urls": urls, "char_limit": char_limit}`},
		"read_file": {"path: str, offset: int = 1, limit: int = 2000",
			`"""Read a file (1-indexed lines). Returns dict with "content" and "total_lines"."""`,
			`{"path": path, "offset": offset, "limit": limit}`},
		"write_file": {"path: str, content: str, cross_profile: bool = False",
			`"""Write content to a file (always overwrites). Returns dict with status."""`,
			`{"path": path, "content": content, "cross_profile": cross_profile}`},
		"search_files": {`pattern: str, target: str = "content", path: str = ".", file_glob: str = None, limit: int = 50, offset: int = 0, output_mode: str = "content", context: int = 0, order: str = "discovery"`,
			`"""Search file contents (target="content") or find files by name (target="files"). Returns dict with "matches"."""`,
			`{"pattern": pattern, "target": target, "path": path, "file_glob": file_glob, "limit": limit, "offset": offset, "output_mode": output_mode, "context": context, "order": order}`},
		"patch": {`path: str = None, old_string: str = None, new_string: str = None, replace_all: bool = False, mode: str = "replace", patch: str = None, cross_profile: bool = False`,
			`"""Targeted find-and-replace (mode="replace") or V4A multi-file patches (mode="patch"). Returns dict with status."""`,
			`{"path": path, "old_string": old_string, "new_string": new_string, "replace_all": replace_all, "mode": mode, "patch": patch, "cross_profile": cross_profile}`},
		"terminal": {"command: str, timeout: int = None, workdir: str = None",
			`"""Run a shell command (foreground only). Returns dict with "output" and "exit_code"."""`,
			`{"command": command, "timeout": timeout, "workdir": workdir}`},
	}
})

// docs stores schema documentation lines for each sandbox tool.
var docs = []struct{ name, doc string }{
	{"web_search", "  web_search(query: str, limit: int = 5) -> dict\n" +
		"    Returns {\"data\": {\"web\": [{\"url\", \"title\", \"description\"}, ...]}}"},
	{"web_extract", "  web_extract(urls: list[str], char_limit: int = None) -> dict\n" +
		"    Returns {\"results\": [{\"url\", \"title\", \"content\", \"error\"}, ...]} where content is markdown.\n" +
		"    No LLM summarization. Pages over char_limit (default 15000) are head+tail truncated, with the full text stored on disk (path in the content footer)."},
	{"read_file", "  read_file(path: str, offset: int = 1, limit: int = 2000) -> dict\n" +
		"    Lines are 1-indexed. Returns {\"content\": \"...\", \"total_lines\": N}"},
	{"write_file", "  write_file(path: str, content: str) -> dict\n    Always overwrites the entire file. An existing file must be read_file'd first or the write is refused."},
	{"search_files", "  search_files(pattern: str, target=\"content\", path=\".\", file_glob=None, limit=50, order=\"discovery\") -> dict\n" +
		"    target: \"content\" (search inside files) or \"files\" (find files by name). Returns {\"matches\": [...]}"},
	{"patch", "  patch(path: str, old_string: str, new_string: str, replace_all: bool = False) -> dict\n" +
		"    Replaces old_string with new_string in the file."},
	{"terminal", "  terminal(command: str, timeout=None, workdir=None) -> dict\n" +
		"    Foreground only (no background/pty). Returns {\"output\": \"...\", \"exit_code\": N}"},
}

// helpers contains utility functions included in both socket and file RPC headers.
const helpers = `

def json_parse(text: str):
    if isinstance(text, str) and text.startswith("` + "\ufeff" + `"):
        text = text[1:]
    return json.loads(text, strict=False)


def shell_quote(s: str) -> str:
    return shlex.quote(s)


def retry(fn, max_attempts=3, delay=2):
    last_err = None
    for attempt in range(max_attempts):
        try:
            return fn()
        except Exception as e:
            last_err = e
            if attempt < max_attempts - 1:
                time.sleep(delay * (2 ** attempt))
    raise last_err

`

// socketHeader implements icebath_tools RPC over local TCP or Unix domain sockets.
const socketHeader = `import json, os, socket, shlex, threading, time

_sock = None
_call_lock = threading.Lock()
` + helpers + `
def _connect():
    global _sock
    if _sock is None:
        endpoint = os.environ["ICEBATH_RPC_SOCKET"]
        if endpoint.startswith("tcp://"):
            _host_port = endpoint[len("tcp://"):]
            _host, _, _port = _host_port.rpartition(":")
            _sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            _sock.connect((_host or "127.0.0.1", int(_port)))
        else:
            _sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            _sock.connect(endpoint)
        _sock.settimeout(300)
    return _sock

def _call(tool_name, args):
    request = json.dumps({
        "tool": tool_name,
        "args": args,
        "token": os.environ.get("ICEBATH_RPC_TOKEN", ""),
    }) + "\n"
    _attempts = 2 if os.environ.get("ICEBATH_RPC_PERSISTENT") == "1" else 1
    with _call_lock:
        for _attempt in range(_attempts):
            try:
                conn = _connect()
                conn.sendall(request.encode())
                buf = b""
                while True:
                    chunk = conn.recv(65536)
                    if not chunk:
                        raise RuntimeError("Agent process disconnected")
                    buf += chunk
                    if buf.endswith(b"\n"):
                        break
                break
            except (OSError, RuntimeError):
                global _sock
                try:
                    if _sock is not None:
                        _sock.close()
                except OSError:
                    pass
                _sock = None
                if _attempt + 1 >= _attempts:
                    raise
    raw = buf.decode().strip()
    result = json.loads(raw)
    if isinstance(result, str):
        try:
            return json.loads(result)
        except (json.JSONDecodeError, TypeError):
            return result
    return result

`

// fileHeader implements icebath_tools RPC over request/response files for remote sandboxes.
const fileHeader = `import json, os, shlex, tempfile, threading, time

_RPC_DIR = os.environ.get("ICEBATH_RPC_DIR") or os.path.join(tempfile.gettempdir(), "icebath_rpc")
_seq = 0
_seq_lock = threading.Lock()
` + helpers + `
def _call(tool_name, args):
    global _seq
    with _seq_lock:
        _seq += 1
        seq = _seq
    seq_str = f"{seq:06d}"
    req_file = os.path.join(_RPC_DIR, f"req_{seq_str}")
    res_file = os.path.join(_RPC_DIR, f"res_{seq_str}")

    tmp = req_file + ".tmp"
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump({
            "tool": tool_name,
            "args": args,
            "seq": seq,
            "token": os.environ.get("ICEBATH_RPC_TOKEN", ""),
        }, f)
    os.rename(tmp, req_file)

    deadline = time.monotonic() + 300
    poll_interval = 0.05
    while not os.path.exists(res_file):
        if time.monotonic() > deadline:
            raise RuntimeError(f"RPC timeout: no response for {tool_name} after 300s")
        time.sleep(poll_interval)
        poll_interval = min(poll_interval * 1.2, 0.25)

    with open(res_file, encoding="utf-8") as f:
        raw = f.read()

    try:
        os.unlink(res_file)
    except OSError:
        pass

    result = json.loads(raw)
    if isinstance(result, str):
        try:
            return json.loads(result)
        except (json.JSONDecodeError, TypeError):
            return result
    return result

`

// module generates the icebath_tools.py source for the requested tools and transport.
func module(tools []string, files bool) string {
	header := socketHeader
	if files {
		header = fileHeader
	}
	table := stubs()
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range table {
			if !yield(name) {
				return
			}
		}
	})
	var functions []string
	for _, name := range names {
		if slices.Contains(tools, name) {
			s := table[name]
			functions = append(functions, fmt.Sprintf("def %s(%s):\n    %s\n    return _call(%s, %s)\n", name, s.sig, s.doc, strconv.Quote(name), s.args))
		}
	}
	return header + strings.Join(functions, "\n")
}

// cellSource implements persistent-kernel cell execution shared by local and remote runners. Each cell also names the project modules
// edited on disk since the kernel imported them, since an imported module keeps the code it was loaded with, and reports the
// directory the cell started in, which an earlier cell's os.chdir may have moved.
const cellSource = `GLOBALS = {"__name__": "__main__", "__builtins__": __builtins__}


def _clip(text):
    return (text, False) if len(text) <= _CAPTURE_LIMIT else (text[:_CAPTURE_LIMIT], True)


_MODULE_RECORDS = {}
_STDLIB_PREFIX = os.path.dirname(os.__file__) + os.sep
_INSTALLED_MARKERS = (os.sep + "site-packages" + os.sep, os.sep + "dist-packages" + os.sep)


def _edited_modules(report):
    edited = []
    for name, module in list(sys.modules.items()):
        try:
            fields = object.__getattribute__(module, "__dict__")
            path, spec = fields.get("__file__"), fields.get("__spec__")
            if (not isinstance(name, str) or not isinstance(path, str) or not path.endswith(".py")
                    or path.startswith(_STDLIB_PREFIX) or any(marker in path for marker in _INSTALLED_MARKERS)):
                continue
            mtime = os.stat(path).st_mtime_ns
        except Exception:
            continue
        seen = _MODULE_RECORDS.get(name)
        if report and seen is not None and seen[0] != mtime and seen[1] is spec:
            edited.append(name)
        if report or seen is None or seen[1] is not spec:
            _MODULE_RECORDS[name] = (mtime, spec)
    return sorted(edited)


def _scan_edited_modules(report):
    try:
        return _edited_modules(report)
    except Exception:
        return []


def _starting_directory():
    try:
        return os.getcwd()
    except OSError:
        return ""


def run_cell(request, execution_count):
    started_in = _starting_directory()
    out, err = io.StringIO(), io.StringIO()
    status, trace = "ok", ""
    stale_modules = _scan_edited_modules(True)
    try:
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            exec(compile(request["code"], "<cell>", "exec"), GLOBALS)
    except SystemExit as exc:
        status, trace = "exit", "SystemExit: " + repr(exc.code)
    except BaseException:
        status, trace = "error", traceback.format_exc()
    _scan_edited_modules(False)
    stdout_text, stdout_clipped = _clip(out.getvalue())
    stderr_text, stderr_clipped = _clip(err.getvalue())
    return {
        "stale_modules": stale_modules,
        "id": request.get("id", ""), "status": status,
        "stdout": stdout_text, "stderr": stderr_text,
        "stdout_clipped": stdout_clipped, "stderr_clipped": stderr_clipped,
        "traceback": trace, "execution_count": execution_count, "cwd": started_in,
    }, out.getvalue()
`

// kernelSource implements the local Python kernel reading cell requests from stdin.
const kernelSource = `import contextlib
import io
import json
import os
import sys
import threading
import traceback

_SENTINEL = os.environ["ICEBATH_KERNEL_SENTINEL"]
_CAPTURE_LIMIT = 1000000
_SPILL_DIR = os.environ.get("ICEBATH_KERNEL_SPILL_DIR", "")
_SPILL_CAP = 5000000
_PARENT_PROCESS_HANDLE = os.environ.pop("ICEBATH_KERNEL_PARENT_PROCESS_HANDLE", "")


def _start_parent_process_watchdog():
    global _PARENT_PROCESS_HANDLE
    raw_handle = _PARENT_PROCESS_HANDLE
    _PARENT_PROCESS_HANDLE = ""
    if sys.platform != "win32" or not raw_handle:
        return
    try:
        import ctypes
        from ctypes import wintypes

        handle = int(raw_handle)
        if handle <= 0:
            return
        kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
        kernel32.WaitForSingleObject.argtypes = [wintypes.HANDLE, wintypes.DWORD]
        kernel32.WaitForSingleObject.restype = wintypes.DWORD
        kernel32.SetHandleInformation.argtypes = [
            wintypes.HANDLE,
            wintypes.DWORD,
            wintypes.DWORD,
        ]
        kernel32.SetHandleInformation.restype = wintypes.BOOL
        kernel32.CloseHandle.argtypes = [wintypes.HANDLE]
        kernel32.CloseHandle.restype = wintypes.BOOL
        if not kernel32.SetHandleInformation(handle, 0x00000001, 0):
            kernel32.CloseHandle(handle)
            return
    except (ImportError, OSError, TypeError, ValueError):
        return

    def _wait():
        try:
            result = kernel32.WaitForSingleObject(handle, 0xFFFFFFFF)
        finally:
            kernel32.CloseHandle(handle)
        if result == 0x00000000:
            os._exit(0)

    threading.Thread(target=_wait, name="icebath-parent-watchdog", daemon=True).start()


_start_parent_process_watchdog()

_real_stdout = sys.stdout

` + cellSource + `

def _spill(text, spill_name):
    if not _SPILL_DIR:
        return ""
    try:
        spill_path = os.path.join(_SPILL_DIR, spill_name)
        with open(spill_path, "w", encoding="utf-8", errors="replace") as f:
            f.write(text[:_SPILL_CAP])
            if len(text) > _SPILL_CAP:
                f.write("\n\n[... spill capped ...]")
        return spill_path
    except Exception:
        return ""


def _reply(payload):
    body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    _real_stdout.buffer.write(("\n" + _SENTINEL + " " + str(len(body)) + "\n").encode("utf-8"))
    _real_stdout.buffer.write(body)
    _real_stdout.buffer.flush()


def main():
    execution_count = 0
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            request = json.loads(line)
        except ValueError:
            continue
        execution_count += 1
        payload, full_stdout = run_cell(request, execution_count)
        payload["stdout_spill_path"] = (
            _spill(full_stdout, "cell_%06d_stdout.txt" % execution_count)
            if payload["stdout_clipped"] else ""
        )
        _reply(payload)
        if payload["status"] == "exit":
            break


if __name__ == "__main__":
    main()
`

// remoteKernelSource implements the sandbox Python kernel polling cell request files and exiting when idle.
const remoteKernelSource = `import contextlib
import io
import json
import os
import sys
import time
import traceback

KDIR = os.environ["ICEBATH_KERNEL_DIR"]
CELLS = os.path.join(KDIR, "cells")
_CAPTURE_LIMIT = {capture_limit}
IDLE_EXIT_SECONDS = {idle_exit}

{cell_source}

def main():
    execution_count = 0
    last_activity = time.time()
    while True:
        pending = sorted(
            f for f in os.listdir(CELLS)
            if f.startswith("cell_req_") and f.endswith(".json")
        )
        if not pending:
            if time.time() - last_activity > IDLE_EXIT_SECONDS:
                return
            time.sleep(0.2)
            continue
        for name in pending:
            req_path = os.path.join(CELLS, name)
            try:
                with open(req_path, "r", encoding="utf-8") as f:
                    request = json.load(f)
            except Exception:
                continue
            os.remove(req_path)
            last_activity = time.time()
            execution_count += 1
            payload, _ = run_cell(request, execution_count)
            res_name = name.replace("cell_req_", "cell_res_")
            tmp = os.path.join(CELLS, res_name + ".tmp")
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                json.dump(payload, f, ensure_ascii=False)
            os.replace(tmp, os.path.join(CELLS, res_name))
            if payload["status"] == "exit":
                return


if __name__ == "__main__":
    main()
`

// remoteRunner renders remoteKernelSource with capture and idle limits.
func remoteRunner(idle int) string {
	return strings.NewReplacer("{cell_source}", cellSource, "{capture_limit}", strconv.Itoa(maxStdout), "{idle_exit}", strconv.Itoa(idle)).
		Replace(remoteKernelSource)
}

// missingImport returns a helpful hint when a script fails to import a name from icebath_tools.
func missingImport(missing string, tools []string) string {
	if missing == "json_parse" || missing == "shell_quote" || missing == "retry" {
		return fmt.Sprintf("Import helpers with `from icebath_tools import %s`. If that import failed, the generated module may be stale or another "+
			"icebath_tools may be first on sys.path. Check icebath_tools.__file__ and retry with reset=true.", missing)
	}
	pool := tools
	if len(pool) == 0 {
		pool = sandboxTools
	}
	var available []string
	for _, name := range sandboxTools {
		if slices.Contains(pool, name) {
			available = append(available, name)
		}
	}
	slices.Sort(available)
	return fmt.Sprintf("'%s' is not available inside the execute_code sandbox. Importable tools here: %s. For anything else, use the normal "+
		"tool call instead of execute_code.", missing, strings.Join(available, ", "))
}

// exceptionHint pairs a Python exception pattern with the hint it calls for.
type exceptionHint struct {
	pattern *regexp.Regexp
	hint    func(group string, tools []string) string
}

// failures maps common Python exception patterns to actionable hints, compiled on first use.
var failures = sync.OnceValue(func() []exceptionHint {
	return []exceptionHint{
		{regexp.MustCompile(`cannot import name '(\w+)' from 'icebath_tools'`), missingImport},
		{regexp.MustCompile(`NameError: name '(json_parse|shell_quote|retry)' is not defined`), func(g string, _ []string) string {
			return fmt.Sprintf("Import %s before calling it: from icebath_tools import %s", g, g)
		}},
		{regexp.MustCompile(`ModuleNotFoundError: No module named '([\w.]+)'`), func(g string, _ []string) string {
			return fmt.Sprintf("'%s' is not installed in the sandbox interpreter. Use Python stdlib inside execute_code, or run the code via terminal() "+
				"with the project venv's python instead.", g)
		}},
		{regexp.MustCompile(`TypeError: string indices must be integers|AttributeError: 'str' object has no attribute 'get'`), func(string, []string) string {
			return "Tool functions in the sandbox return DICTS (already parsed), so do not json.loads() them or index them like strings. Example: " +
				"read_file(path)['content']."
		}},
	}
})

// failureHint returns an actionable hint for the first matching error pattern in trace.
func failureHint(trace string, tools []string) string {
	if trace == "" {
		return ""
	}
	window := strs.Head(trace, 4000)
	for _, f := range failures() {
		if m := f.pattern.FindStringSubmatch(window); m != nil {
			group := ""
			if len(m) > 1 {
				group = m[1]
			}
			return f.hint(group, tools)
		}
	}
	return ""
}
