"""A model provider for the tour: a server on this computer that answers as an OpenAI compatible endpoint does, with replies written in
advance. What it says depends on what it is asked, so a journey gets the reply it wants to photograph by sending the message that asks
for it: text with every kind of formatting, reasoning before an answer, a call of a tool, a long reply, a slow one."""

import json
import re
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MODELS = ("tour-large", "tour-small")

MARKDOWN = """# A reply with everything in it

Here is **bold**, *italic*, `code` and a [link](https://icebath.app).

## A list

1. First the install
2. Then the first run
   - with a nested point
   - and another
3. Then the tour

## Code

```go
func main() {
	fmt.Println("hello from the tour")
}
```

## A table

| Screen   | Opens with | What it shows            |
|----------|------------|--------------------------|
| Palette  | alt+space  | Every command            |
| Settings | /settings  | Every setting            |
| Sessions | alt+s      | The chats you had before |

> A quote, to close.
"""

LONG = "\n\n".join(f"## Part {part}\n\n" + " ".join(
    f"This is sentence {line} of part {part}, written so the reply runs past the bottom of the window and the chat has something to scroll."
    for line in range(1, 7)) for part in range(1, 13))

THOUGHT = ("The person wants to see reasoning. I should think in the open first: what is asked, what I know, and what the short answer "
           "is. Then I answer in one line.")


def said(messages):
    """Text of the last thing the person wrote in the conversation sent."""
    for message in reversed(messages):
        if message.get("role") != "user":
            continue
        content = message.get("content")
        if isinstance(content, list):
            content = " ".join(part.get("text", "") for part in content if isinstance(part, dict))
        return content or ""
    return ""


def tool(tools, *wanted):
    """The tool of the request named by one of the words: the one called exactly that, else the first whose name holds it."""
    offered = [each.get("function", {}) for each in tools or []]
    for word in wanted:
        for function in offered:
            if function.get("name") == word:
                return function
    for word in wanted:
        for function in offered:
            if word in function.get("name", ""):
                return function
    return None


def made(schema, hints, name=""):
    """A value a JSON schema takes: what the hints give for the name of the property, else something plain of its type."""
    kind = schema.get("type", "string")
    if isinstance(kind, list):
        kind = next((each for each in kind if each != "null"), "string")
    if kind == "object":
        return {key: made(schema.get("properties", {}).get(key, {}), hints, key) for key in schema.get("required", [])}
    if kind == "array":
        return [made(schema.get("items", {}), hints, name)]
    for word, value in hints.items():
        if word and word in name:
            return value
    if schema.get("enum"):
        return schema["enum"][0]
    return {"integer": 1, "number": 1, "boolean": True}.get(kind, "tour")


def arguments(function, hints):
    """Arguments for a call of the tool, as its schema requires them."""
    return made(function.get("parameters", {}), hints)


def titled(text):
    """A title of a few words for a session that opened with the text."""
    words = re.findall(r"[\w'-]+", text)[:6]
    return " ".join(words).capitalize() or "A tour of icebath"


# What the person may ask for: the words that ask it, the tools that do it, what the call is given, and what the model says first. A call
# is given hints its schema is filled from, or under WHOLE the arguments as they are, for a tool whose arguments are lists of things
WHOLE = "whole"
ASKS = [
    (r"\bsudo\b", ("terminal",), {"command": "sudo -k ls /root"}, "That needs sudo. I'll run it."),
    (r"\b(delete|remove) (the |a )?(build|folder)\b", ("terminal",), {"command": "rm -rf ./build"}, "I'll remove it."),
    (r"\breset the (checkout|repository)\b", ("terminal",), {"command": "git reset --hard"}, "I'll reset it."),
    (r"\bclean up\b", ("terminal",), {"command": "find . -name '*.tmp' -delete"}, "I'll clean up."),
    (r"\bpush\b", ("terminal",), {"command": "git push --force"}, "I'll push it."),
    (r"\b(run|command|shell|list the files)\b", ("terminal", "shell", "bash"), {"command": "ls -la"}, "I'll run that for you."),
    (r"\b(write|create) (a |the )?file\b", ("write_file",), {"path": "tour-notes.txt", "content": "Written by the agent during the tour.\n"},
     "I'll write that file."),
    (r"\bread (a |the )?file\b", ("read_file",), {"path": "tour-notes.txt"}, "Let me read it."),
    (r"\b(patch|edit) (a |the )?file\b", ("patch",), {"path": "tour-notes.txt", "old": "Written by", "new": "Changed by"},
     "I'll change that line."),
    (r"\bask me\b", ("clarify",), {WHOLE: {"questions": [{"question": "Which way should I take?",
                                                         "choices": ["The quick way", "Every step", "Neither"]}]}},
     "Let me ask you first."),
    (r"\b(plan|todo)\b", ("todo_list",), {WHOLE: {"todos": [{"id": "1", "content": "Tour every screen", "status": "in_progress"},
                                                         {"id": "2", "content": "Photograph each one", "status": "pending"},
                                                         {"id": "3", "content": "Catalog them", "status": "pending"}]}},
     "Here is the plan."),
    (r"\bdelegate\b", ("delegate_task",), {WHOLE: {"action": "spawn", "tasks": [{"goal": "Say hello and stop."}]}},
     "I'll hand that to a subagent."),
    (r"\bsearch the web\b", ("web_search",), {"query": "icebath terminal agent"}, "Let me search."),
    (r"\bremember\b", ("memory",), {WHOLE: {"target": "memory", "operations": [{"action": "add",
                                                                               "content": "The person likes the tour."}]}},
     "I'll remember that."),
]


def reply(body):
    """What the model answers a request with: (reasoning, text, call of a tool, seconds between two pieces)."""
    messages = body.get("messages", [])
    asked = said(messages).lower()
    pace = 0.35 if "slowly" in asked else 0.012
    # A feature that asks for JSON of a shape, such as the title of a session, is given that shape
    wanted = body.get("response_format") or {}
    shape = wanted.get("json_schema", {}).get("schema") if wanted.get("type") == "json_schema" else None
    schema = re.search(r"follows this JSON schema:\s*(\{.*\})\s*$", said(messages), re.S)
    if shape is None and schema:
        try:
            shape = json.loads(schema.group(1))
        except ValueError:
            shape = None
    if shape is not None or wanted.get("type") == "json_object":
        first = next((each for each in messages if each.get("role") == "user"), {})
        opened = first.get("content") if isinstance(first.get("content"), str) else said([first])
        return "", json.dumps(made(shape or {"type": "object", "required": ["title"]}, {"title": titled(opened or "")})), None, 0
    last = messages[-1] if messages else {}
    if last.get("role") == "tool":
        result = last.get("content")
        if isinstance(result, list):
            result = " ".join(part.get("text", "") for part in result if isinstance(part, dict))
        first = (str(result or "").strip().splitlines() or ["nothing"])[0][:120]
        return "", f"The tool is done. Its result begins: `{first}`", None, pace
    for pattern, names, hints, words in ASKS if body.get("tools") else []:
        function = tool(body["tools"], *names) if re.search(pattern, asked) else None
        if function:
            return "", words, (function["name"], hints[WHOLE] if WHOLE in hints else arguments(function, hints)), pace
    if "markdown" in asked or "formatting" in asked:
        return "", MARKDOWN, None, pace
    if "long" in asked:
        return "", LONG, None, pace
    if "think" in asked or "reason" in asked:
        return THOUGHT, "The short answer is yes.", None, pace
    if not asked:
        return "", "A tour of icebath", None, pace
    return "", "Hello from the model of the tour. Ask me for markdown, for a long reply, to think first, or to run a command.", None, pace


def pieces(text, size=24):
    return [text[at:at + size] for at in range(0, len(text), size)]


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def do_GET(self):
        if self.path.rstrip("/").endswith("/models"):
            self.answer({"object": "list", "data": [{"id": name, "object": "model", "owned_by": "tour", "context_length": 200000}
                                                    for name in MODELS]})
        else:
            self.answer({"error": {"message": "The tour serves no such thing."}}, 404)

    def do_POST(self):
        size = int(self.headers.get("Content-Length") or 0)
        try:
            body = json.loads(self.rfile.read(size) or b"{}")
        except ValueError:
            body = {}
        if not self.path.rstrip("/").endswith("/chat/completions"):
            self.answer({"error": {"message": "The tour serves no such thing."}}, 404)
            return
        self.server.seen.append(body)
        del self.server.seen[:-20]
        thought, text, call, pace = reply(body)
        model = body.get("model") or MODELS[0]
        usage = {"prompt_tokens": 1200 + 40 * len(body.get("messages", [])), "completion_tokens": max(len(text) // 4, 8)}
        usage["total_tokens"] = usage["prompt_tokens"] + usage["completion_tokens"]
        if not body.get("stream"):
            message = {"role": "assistant", "content": text}
            if thought:
                message["reasoning_content"] = thought
            if call:
                message["tool_calls"] = [{"id": "call_tour", "type": "function",
                                          "function": {"name": call[0], "arguments": json.dumps(call[1])}}]
            self.answer({"id": "chatcmpl-tour", "object": "chat.completion", "created": 0, "model": model, "usage": usage,
                         "choices": [{"index": 0, "message": message, "finish_reason": "tool_calls" if call else "stop"}]})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.end_headers()

        def chunk(delta, finish=None, extra=None):
            sent = {"id": "chatcmpl-tour", "object": "chat.completion.chunk", "created": 0, "model": model,
                    "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
            sent.update(extra or {})
            self.wfile.write(b"data: " + json.dumps(sent).encode() + b"\n\n")
            self.wfile.flush()

        try:
            chunk({"role": "assistant", "content": ""})
            for piece in pieces(thought):
                chunk({"reasoning_content": piece})
                time.sleep(pace)
            for piece in pieces(text):
                chunk({"content": piece})
                time.sleep(pace)
            if call:
                chunk({"tool_calls": [{"index": 0, "id": "call_tour", "type": "function", "function": {"name": call[0], "arguments": ""}}]})
                chunk({"tool_calls": [{"index": 0, "function": {"arguments": json.dumps(call[1])}}]})
            chunk({}, "tool_calls" if call else "stop")
            self.wfile.write(b"data: " + json.dumps({"id": "chatcmpl-tour", "object": "chat.completion.chunk", "created": 0,
                                                     "model": model, "choices": [], "usage": usage}).encode() + b"\n\n")
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass

    def answer(self, body, status=200):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


class Provider:
    """The server, on a port of this computer the system picks."""

    def __init__(self):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.daemon_threads = True
        # The last requests the app sent, for whoever writes a journey to read what a feature asks of a model
        self.server.seen = []
        self.address = f"http://127.0.0.1:{self.server.server_address[1]}/v1"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()
