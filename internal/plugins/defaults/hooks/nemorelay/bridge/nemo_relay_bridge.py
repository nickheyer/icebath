"""Bridge between icebath and a profile's NeMo Relay runtime.

icebath launches the provisioned Python interpreter with ``-I -B`` on this script and communicates using line-delimited JSON-RPC 2.0
over stdin and stdout, which this script claims before loading anything else. All Relay runtime state stays in this process: icebath
identifies sessions, turns, model requests, and managed calls by ID, while this bridge maintains each session's scope stack, scope
handles, and plugin activation state. Standard error is used for runtime logs.
"""

import asyncio
import collections
import datetime
import hashlib
import importlib.metadata
import json
import os
import platform
import sys
import threading
import traceback

PROTOCOL = 1
SCHEMA_KEY = "icebath.relay.schema_version"
INSTANCE_KEY = "icebath.relay.runtime_instance"
SESSION_SCOPE = "icebath.session"
TURN_SCOPE = "icebath.turn"
CALL_SCOPE = "icebath.logical_llm_call"
DRAIN_LIMIT = 32
RECENT_EVENTS = 64
INTERNAL_HEADERS = {"x-dynamo-parent-session-id", "x-dynamo-session-id"}
EXTENSION_KEYS = ("reasoning_content", "reasoning_details")


def take_streams():
    """Duplicate stdin and stdout for JSON-RPC framing, then redirect stdin to /dev/null and stdout to stderr."""
    reader = os.fdopen(os.dup(0), "rb")
    writer = os.fdopen(os.dup(1), "wb")
    null = os.open(os.devnull, os.O_RDONLY)
    os.dup2(null, 0)
    os.close(null)
    os.dup2(2, 1)
    sys.stdout = sys.stderr
    return reader, writer


def log(text):
    try:
        sys.stderr.write("nemo-relay bridge: " + text.rstrip() + "\n")
        sys.stderr.flush()
    except Exception:
        pass


def said(error):
    """Format an exception as a single line containing its class name and message."""
    text = str(error).strip()
    name = type(error).__name__
    return name + ": " + text if text else name


def when(seconds):
    """Convert epoch seconds to a UTC datetime, or return None if falsy."""
    if not seconds:
        return None
    return datetime.datetime.fromtimestamp(float(seconds), tz=datetime.timezone.utc)


def canonical(value):
    try:
        return json.dumps(value, sort_keys=True, ensure_ascii=True, separators=(",", ":"), default=str)
    except (TypeError, ValueError):
        return None


def same(left, right):
    a, b = canonical(left), canonical(right)
    return a is not None and a == b


def plain(value):
    """Convert a plugin return value into a JSON-serializable structure using to_dict or model_dump when available."""
    if value is None or isinstance(value, (str, bool, int, float)):
        return value
    if isinstance(value, dict):
        return {str(k): plain(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [plain(v) for v in value]
    for name in ("to_dict", "model_dump"):
        dump = getattr(value, name, None)
        if callable(dump):
            try:
                return plain(dump())
            except Exception:
                break
    return str(value)


class CallbackError(Exception):
    """Error raised when an icebath callback fails, storing the message and error data."""

    def __init__(self, message, data):
        super().__init__(message)
        self.data = data or {}


class Answered(Exception):
    """Error returned directly as a JSON-RPC error response with structured data."""

    def __init__(self, message, data):
        super().__init__(message)
        self.data = data


class Peer:
    """Bidirectional JSON-RPC 2.0 endpoint supporting requests, notifications, and cancellation."""

    def __init__(self, loop, writer, handler):
        self.loop = loop
        self.writer = writer
        self.handler = handler
        self.lock = threading.Lock()
        self.next = 0
        self.waiting = {}
        self.serving = {}

    def write(self, message):
        message["jsonrpc"] = "2.0"
        try:
            line = json.dumps(message, ensure_ascii=False, separators=(",", ":"), allow_nan=False)
        except (TypeError, ValueError) as error:
            if "id" not in message or "method" in message:
                raise
            line = json.dumps({"jsonrpc": "2.0", "id": message["id"], "error": {"code": -32603, "message": "Internal error",
                               "data": {"details": "Response cannot be serialized as JSON: " + said(error)}}})
        with self.lock:
            self.writer.write(line.encode("utf-8") + b"\n")
            self.writer.flush()

    async def call(self, method, params):
        self.next += 1
        key = self.next
        future = self.loop.create_future()
        self.waiting[key] = future
        self.write({"id": key, "method": method, "params": params})
        try:
            return await future
        except asyncio.CancelledError:
            if self.waiting.pop(key, None) is not None:
                self.write({"method": "$/cancel_request", "params": {"requestId": key}})
            raise

    def take(self, line):
        line = line.strip()
        if not line:
            return
        try:
            message = json.loads(line)
        except ValueError as error:
            self.write({"id": None, "error": {"code": -32700, "message": "Parse error", "data": {"details": said(error)}}})
            return
        method = message.get("method")
        named = message.get("id") is not None
        if method and named:
            key = json.dumps(message["id"])
            task = self.loop.create_task(self.answer(message))
            self.serving[key] = task
            task.add_done_callback(lambda _t, key=key: self.serving.pop(key, None))
        elif method == "$/cancel_request":
            task = self.serving.get(json.dumps((message.get("params") or {}).get("requestId")))
            if task is not None:
                task.cancel()
        elif method:
            self.loop.create_task(self.answer(message))
        elif named:
            future = self.waiting.pop(message["id"], None)
            if future is None or future.done():
                return
            failure = message.get("error")
            if failure:
                data = failure.get("data") if isinstance(failure.get("data"), dict) else {}
                future.set_exception(CallbackError(str(failure.get("message") or "icebath rejected the request"), data))
            else:
                future.set_result(message.get("result"))

    async def answer(self, message):
        named = message.get("id") is not None
        try:
            result = await self.handler(message["method"], message.get("params") or {})
        except asyncio.CancelledError:
            if named:
                self.write({"id": message["id"], "error": {"code": -32800, "message": "Request cancelled"}})
            return
        except Answered as answered:
            if named:
                self.write({"id": message["id"], "error": {"code": -32603, "message": str(answered), "data": answered.data}})
            return
        except BaseException as error:
            log("".join(traceback.format_exception(error)))
            if named:
                self.write({"id": message["id"], "error": {"code": -32603, "message": said(error), "data": {"class": type(error).__name__}}})
            return
        if named:
            self.write({"id": message["id"], "result": {} if result is None else result})

    def closed(self):
        for future in self.waiting.values():
            if not future.done():
                future.set_exception(CallbackError("icebath closed the connection", {"closed": True}))
        self.waiting.clear()


class Session:
    """Relay scope stack and active scope handles for a single icebath session."""

    def __init__(self, ident, stack):
        self.id = ident
        self.stack = stack
        self.handle = None
        self.parent = None
        self.segment = 0
        self.turns = {}
        self.calls = {}
        self.deferred = {}


class Managed:
    """State for a managed tool or model call, tracking callback execution, raw output, and failures."""

    def __init__(self):
        self.called = False
        self.failed = None
        self.raw = None
        self.args = None


class Accumulator:
    """Reassemble a complete provider response from streamed chunks for the end-of-call record."""

    def __init__(self, wire):
        self.wire = wire
        self.chunks = []
        self.lock = threading.Lock()

    def collect(self, chunk):
        with self.lock:
            self.chunks.append(plain(chunk))

    def final(self):
        with self.lock:
            chunks = list(self.chunks)
        builder = {"openai_chat": chat_response, "openai_responses": responses_response, "anthropic_messages": anthropic_response,
                   "gemini": gemini_response, "converse": converse_response}.get(self.wire)
        if builder is None:
            return {"chunks": chunks}
        try:
            return builder(chunks)
        except Exception as error:
            log("Failed to assemble complete response from stream: " + said(error))
            return {"chunks": chunks}


def chat_response(chunks):
    out = {"object": "chat.completion", "choices": []}
    choices = {}
    for chunk in chunks:
        if not isinstance(chunk, dict):
            continue
        for key in ("id", "model", "created", "system_fingerprint"):
            if chunk.get(key) is not None:
                out[key] = chunk[key]
        if chunk.get("usage"):
            out["usage"] = chunk["usage"]
        for choice in chunk.get("choices") or []:
            index = choice.get("index", 0)
            held = choices.setdefault(index, {"index": index, "message": {"role": "assistant", "content": ""}, "finish_reason": None})
            delta = choice.get("delta") or {}
            message = held["message"]
            if delta.get("role"):
                message["role"] = delta["role"]
            if isinstance(delta.get("content"), str):
                message["content"] += delta["content"]
            for key in EXTENSION_KEYS:
                value = delta.get(key)
                if isinstance(value, str):
                    message[key] = message.get(key, "") + value
                elif isinstance(value, list):
                    message[key] = message.get(key, []) + value
            for call in delta.get("tool_calls") or []:
                calls = message.setdefault("tool_calls", [])
                at = call.get("index", len(calls))
                while len(calls) <= at:
                    calls.append({"id": "", "type": "function", "function": {"name": "", "arguments": ""}})
                kept = calls[at]
                if call.get("id"):
                    kept["id"] = call["id"]
                function = call.get("function") or {}
                if function.get("name"):
                    kept["function"]["name"] += function["name"]
                if function.get("arguments"):
                    kept["function"]["arguments"] += function["arguments"]
            if choice.get("finish_reason"):
                held["finish_reason"] = choice["finish_reason"]
    out["choices"] = [choices[i] for i in sorted(choices)]
    return out


def responses_response(chunks):
    text = []
    for chunk in chunks:
        if not isinstance(chunk, dict):
            continue
        if chunk.get("type") in ("response.completed", "response.incomplete", "response.failed") and isinstance(chunk.get("response"), dict):
            return chunk["response"]
        if chunk.get("type") == "response.output_text.delta" and isinstance(chunk.get("delta"), str):
            text.append(chunk["delta"])
    return {"object": "response", "output": [{"type": "message", "role": "assistant",
                                                 "content": [{"type": "output_text", "text": "".join(text)}]}]}


def anthropic_response(chunks):
    message, blocks = {}, {}
    for chunk in chunks:
        if not isinstance(chunk, dict):
            continue
        kind = chunk.get("type")
        if kind == "message_start" and isinstance(chunk.get("message"), dict):
            for key in ("id", "type", "role", "model", "usage"):
                if key in chunk["message"]:
                    message[key] = chunk["message"][key]
        elif kind == "content_block_start" and isinstance(chunk.get("index"), int) and isinstance(chunk.get("content_block"), dict):
            blocks[chunk["index"]] = dict(chunk["content_block"])
        elif kind == "content_block_delta" and isinstance(chunk.get("index"), int) and isinstance(chunk.get("delta"), dict):
            block = blocks.setdefault(chunk["index"], {})
            delta = chunk["delta"]
            field = {"text_delta": "text", "thinking_delta": "thinking", "signature_delta": "signature"}.get(delta.get("type"))
            if field:
                block[field] = (block.get(field) or "") + (delta.get(field) or "")
            elif delta.get("type") == "input_json_delta":
                block["_partial_json"] = (block.get("_partial_json") or "") + (delta.get("partial_json") or "")
            elif delta.get("type") == "citations_delta" and "citation" in delta:
                block.setdefault("citations", []).append(delta["citation"])
        elif kind == "message_delta":
            for key in ("stop_reason", "stop_sequence", "stop_details"):
                if key in (chunk.get("delta") or {}):
                    message[key] = chunk["delta"][key]
            if "usage" in chunk:
                usage = chunk["usage"]
                if isinstance(message.get("usage"), dict) and isinstance(usage, dict):
                    usage = {**message["usage"], **{k: v for k, v in usage.items() if v is not None}}
                message["usage"] = usage
    content = []
    for index in sorted(blocks):
        block = dict(blocks[index])
        if "_partial_json" in block:
            partial = block.pop("_partial_json")
            try:
                block["input"] = json.loads(partial) if partial else {}
            except ValueError:
                block["input"] = partial
        content.append(block)
    message["content"] = content
    return message


def gemini_response(chunks):
    parts, out = [], {}
    for chunk in chunks:
        if not isinstance(chunk, dict):
            continue
        for key in ("usageMetadata", "modelVersion", "responseId", "promptFeedback"):
            if key in chunk:
                out[key] = chunk[key]
        for candidate in chunk.get("candidates") or []:
            for part in (candidate.get("content") or {}).get("parts") or []:
                if parts and isinstance(part.get("text"), str) and isinstance(parts[-1].get("text"), str) and \
                        bool(part.get("thought")) == bool(parts[-1].get("thought")):
                    parts[-1] = {**parts[-1], "text": parts[-1]["text"] + part["text"]}
                else:
                    parts.append(dict(part))
            if candidate.get("finishReason"):
                out["finishReason"] = candidate["finishReason"]
    finish = out.pop("finishReason", None)
    candidate = {"content": {"role": "model", "parts": parts}, "index": 0}
    if finish:
        candidate["finishReason"] = finish
    out["candidates"] = [candidate]
    return out


def converse_response(chunks):
    blocks, out = {}, {"stopReason": None}
    for chunk in chunks:
        if not isinstance(chunk, dict):
            continue
        if "contentBlockStart" in chunk:
            start = chunk["contentBlockStart"]
            use = (start.get("start") or {}).get("toolUse")
            if use:
                blocks[start.get("contentBlockIndex", 0)] = {"toolUse": {**use, "input": ""}}
        if "contentBlockDelta" in chunk:
            delta = chunk["contentBlockDelta"]
            block = blocks.setdefault(delta.get("contentBlockIndex", 0), {})
            got = delta.get("delta") or {}
            if "text" in got:
                block["text"] = block.get("text", "") + got["text"]
            if "toolUse" in got:
                use = block.setdefault("toolUse", {"input": ""})
                use["input"] = use.get("input", "") + (got["toolUse"].get("input") or "")
            if "reasoningContent" in got:
                reasoning = block.setdefault("reasoningContent", {"reasoningText": {"text": ""}})
                text = (got["reasoningContent"] or {}).get("text")
                if text:
                    reasoning["reasoningText"]["text"] += text
                signature = (got["reasoningContent"] or {}).get("signature")
                if signature:
                    reasoning["reasoningText"]["signature"] = signature
        if "messageStop" in chunk:
            out["stopReason"] = chunk["messageStop"].get("stopReason")
        if "metadata" in chunk:
            out["usage"] = (chunk["metadata"] or {}).get("usage")
            out["metrics"] = (chunk["metadata"] or {}).get("metrics")
    content = []
    for index in sorted(blocks):
        block = blocks[index]
        if "toolUse" in block and isinstance(block["toolUse"].get("input"), str):
            text = block["toolUse"]["input"]
            try:
                block["toolUse"]["input"] = json.loads(text) if text else {}
            except ValueError:
                pass
        content.append(block)
    out["output"] = {"message": {"role": "assistant", "content": content}}
    return out


def rewrite_tools(body, match, rewrite):
    tools = body.get("tools")
    if isinstance(tools, list):
        body["tools"] = [rewrite(t) if isinstance(t, dict) and match(t) else t for t in tools]


def codec_body(content, wire):
    """Normalize a request body into the format expected by the wire codec."""
    body = dict(content)
    body.pop("timeout", None)
    if wire == "openai_responses":
        if body.get("tools") is None:
            body.pop("tools", None)
        rewrite_tools(body, lambda t: t.get("type") == "function" and "function" not in t,
                      lambda t: {"type": "function", "function": {k: v for k, v in t.items() if k != "type"}})
    elif wire == "openai_chat":
        rewrite_tools(body, lambda t: "function" in t and "type" not in t, lambda t: {"type": "function", **t})
    return body


def provider_body(content, wire):
    """Convert a codec-normalized request body back to the provider's wire format."""
    body = dict(content)
    if wire == "openai_responses":
        rewrite_tools(body, lambda t: t.get("type") == "function" and isinstance(t.get("function"), dict),
                      lambda t: {"type": "function", **t["function"]})
    return body


def restore_extensions(original, final, baseline, intercepted):
    """Restore provider-specific message fields dropped by a codec unless modified by the codec or a plugin."""
    lists = [body.get("messages") for body in (original, final, baseline, intercepted)]
    if not all(isinstance(each, list) for each in lists) or len({len(each) for each in lists}) != 1:
        return
    final_messages = [dict(m) if isinstance(m, dict) else m for m in lists[1]]
    for i, message in enumerate(lists[0]):
        others = [lists[2][i], lists[3][i], final_messages[i]]
        if not isinstance(message, dict) or not all(isinstance(o, dict) for o in others):
            continue
        for key in EXTENSION_KEYS:
            if key in message and not any(key in o for o in others):
                final_messages[i][key] = message[key]
    final["messages"] = final_messages


class Bridge:
    def __init__(self):
        self.relay = None
        self.peer = None
        self.sessions = {}
        self.activation = None
        self.managed = False
        self.state = "none"
        self.runtime = ""
        self.schema = ""
        self.counts = collections.Counter()
        self.recent = collections.deque(maxlen=RECENT_EVENTS)
        self.events_lock = threading.Lock()
        # Whether icebath was told of events it has not read through status yet.
        self.told = False
        self.ending = None

    # Count runtime events seen by the subscriber and retain the most recent ones for icebath status. The first event after icebath
    # last read the status tells icebath with one status/changed notification, so a burst of events costs one notification.
    def heard(self, event):
        try:
            kind = str(getattr(event, "kind", "") or "")
            category = str(getattr(event, "category", "") or getattr(event, "scope_category", "") or "")
            with self.events_lock:
                self.counts[kind + (":" + category if category else "")] += 1
                self.recent.append({"kind": kind, "name": str(getattr(event, "name", "") or ""), "category": category,
                                    "at": str(getattr(event, "timestamp", "") or "")})
                told, self.told = self.told, True
            if not told and self.peer is not None:
                self.peer.write({"method": "status/changed", "params": {}})
        except Exception:
            pass

    def metadata(self, extra=None):
        out = {SCHEMA_KEY: self.schema, INSTANCE_KEY: self.runtime}
        out.update(extra or {})
        return out

    def session(self, params):
        found = self.sessions.get(params.get("session") or "")
        if found is None:
            raise Answered("Session scope not found in runtime.", {"missing": "session"})
        return found

    def stack(self, session):
        return self.relay.use_scope_stack(session.stack)

    def top(self):
        try:
            return self.relay.scope.get_handle()
        except Exception:
            return None

    def pop(self, handle, output, metadata=None, timestamp=None):
        self.relay.scope.pop(handle, output=output, metadata=metadata or self.metadata(), timestamp=timestamp)

    def drain_pop(self, session, handle, output, timestamp=None):
        """Pop the target handle after closing any nested scopes remaining above it."""
        try:
            self.pop(handle, output, timestamp=timestamp)
            return
        except Exception:
            pass
        drained = 0
        for _ in range(DRAIN_LIMIT):
            top = self.top()
            if top is None or getattr(top, "uuid", None) == getattr(handle, "uuid", None):
                break
            if session.handle is not None and getattr(top, "uuid", None) == getattr(session.handle, "uuid", None) and handle is not session.handle:
                break
            kept = session.deferred.pop(getattr(top, "uuid", None), None) or {"outcome": "cancelled", "icebath.orphan_drain": True}
            try:
                self.pop(top, kept)
            except Exception as error:
                log("Failed to close open scope: " + said(error))
                break
            drained += 1
        if drained:
            log("Closed %d nested scope(s) left open above target scope." % drained)
        self.pop(handle, output, timestamp=timestamp)

    def parent(self, session, turn):
        handle = session.turns.get(turn or "")
        return handle if handle is not None else session.handle

    def call_parent(self, session, params):
        held = session.calls.get(params.get("request") or "")
        if held is not None:
            return held[0]
        return self.parent(session, params.get("turn"))

    async def handle(self, method, params):
        action = self.methods.get(method)
        if action is None:
            raise Answered("Unknown runtime method: " + method + ".", {"method": method})
        return await action(self, params)

    async def initialize(self, params):
        if params.get("protocol") != PROTOCOL:
            raise Answered("Protocol mismatch: icebath requested %r, bridge supports %d." % (params.get("protocol"), PROTOCOL),
                           {"protocol": PROTOCOL})
        self.schema, self.runtime = params.get("schema") or "", params.get("runtime") or ""
        import nemo_relay
        self.relay = nemo_relay
        try:
            nemo_relay.subscribers.register("icebath.bridge", self.heard)
        except Exception as error:
            log("Failed to register runtime event subscriber: " + said(error))
        with open(__file__, "rb") as own:
            digest = hashlib.sha256(own.read()).hexdigest()
        codecs = [name for name in ("OpenAIChatCodec", "OpenAIResponsesCodec", "AnthropicMessagesCodec", "GeminiGenerateContentCodec")
                  if hasattr(nemo_relay.codecs, name)]
        return {"protocol": PROTOCOL, "bridge": digest, "relay": importlib.metadata.version("nemo-relay"),
                "python": platform.python_version(), "codecs": codecs}

    def layered(self, params):
        """Build an override config from the resolved file config with disabled component kinds turned off."""
        off = set(params.get("off") or [])
        report = self.relay.plugin.validate({}, params.get("file") or None)
        if not off:
            return {}, report
        resolved = report.get("resolved_config") or {}
        components = []
        for component in resolved.get("components") or []:
            if isinstance(component, dict):
                component = dict(component)
                if component.get("kind") in off:
                    component["enabled"] = False
                components.append(component)
        config = {"version": resolved.get("version", 1), "components": components}
        if isinstance(resolved.get("policy"), dict):
            config["policy"] = resolved["policy"]
        return config, report

    async def validate(self, params):
        config, report = self.layered(params)
        if config:
            report = self.relay.plugin.validate(config, params.get("file") or None)
        report = plain(report)
        return {"report": report, "managed": wants(report), "plugins": standings(report, params.get("off"), reading=True)}

    async def activate(self, params):
        if self.activation is not None:
            await self.close_activation()
        try:
            config, _ = self.layered(params)
            self.activation = await self.relay.plugin.initialize(config, params.get("file") or None)
        except Exception as error:
            text = said(error)
            foreign = "already active" in text or "owned by an active dynamic plugin host" in text
            self.state, self.managed = ("foreign" if foreign else "failed"), False
            return {"state": self.state, "managed": False, "failure": text}
        report = plain(self.activation.report)
        held = standings(report, params.get("off"))
        refused = [plugin["name"] for plugin in held if plugin["state"] == "refused"]
        if refused:
            await self.close_activation()
            self.state = "refused"
            return {"state": "refused", "managed": False, "report": report, "plugins": held,
                    "failure": "runtime loaded disabled plugin(s): " + ", ".join(refused)}
        self.managed = wants(report)
        self.state = "active" if self.managed else "disabled"
        return {"state": self.state, "managed": self.managed, "report": report, "plugins": held}

    async def close_activation(self):
        activation, self.activation = self.activation, None
        self.managed, self.state = False, "none"
        if activation is None:
            return
        try:
            await self.relay.subscribers.flush_async()
        except Exception as error:
            log("Failed to flush queued events: " + said(error))
        await activation.close()

    async def plugins_close(self, params):
        await self.close_activation()
        return {}

    async def session_open(self, params):
        ident = params.get("session") or ""
        if not ident:
            raise Answered("Session id is required.", {"missing": "session"})
        if ident in self.sessions:
            return {"scope": getattr(self.sessions[ident].handle, "uuid", None)}
        session = Session(ident, self.relay.create_scope_stack())
        parent = self.sessions.get(params.get("parent") or "")
        metadata = self.metadata(params.get("metadata"))
        if parent is not None:
            session.parent = self.parent(parent, params.get("parent_turn"))
            metadata["nemo_relay_scope_role"] = "subagent"
        with self.stack(session):
            session.handle = self.relay.scope.push(SESSION_SCOPE, self.relay.ScopeType.Agent, handle=session.parent, metadata=metadata,
                                                   input=params.get("input") or {}, timestamp=when(params.get("at")))
        self.sessions[ident] = session
        return {"scope": getattr(session.handle, "uuid", None)}

    async def session_rotate(self, params):
        session = self.session(params)
        reason = params.get("reason") or "max_turns"
        with self.stack(session):
            try:
                self.drain_pop(session, session.handle, {"icebath.session.segment_reason": reason}, when(params.get("at")))
            except Exception as error:
                log("Failed to close session segment %d; leaving span open: %s" % (session.segment, said(error)))
            session.segment += 1
            session.turns.clear()
            session.calls.clear()
            session.handle = self.relay.scope.push(SESSION_SCOPE, self.relay.ScopeType.Agent, handle=session.parent,
                                                   metadata=self.metadata({"icebath.session.segment": session.segment,
                                                                           "icebath.session.segment_reason": reason}),
                                                   input=params.get("input") or {}, timestamp=when(params.get("at")))
        return {"segment": session.segment, "scope": getattr(session.handle, "uuid", None)}

    async def session_close(self, params):
        session = self.sessions.pop(params.get("session") or "", None)
        if session is None:
            return {}
        with self.stack(session):
            for request, (handle, _) in reversed(list(session.calls.items())):
                try:
                    self.drain_pop(session, handle, session.deferred.pop(getattr(handle, "uuid", None), None) or {"outcome": "cancelled"})
                except Exception as error:
                    log("Failed to close model call scope during session close: " + said(error))
            for turn, handle in reversed(list(session.turns.items())):
                try:
                    self.drain_pop(session, handle, {"outcome": "cancelled"})
                except Exception as error:
                    log("Failed to close turn scope during session close: " + said(error))
            self.drain_pop(session, session.handle, params.get("output") or {}, when(params.get("at")))
        return {}

    async def turn_begin(self, params):
        session = self.session(params)
        metadata = self.metadata(params.get("metadata"))
        with self.stack(session):
            handle = self.relay.scope.push(TURN_SCOPE, self.relay.ScopeType.Function, handle=session.handle, metadata=metadata,
                                           input=params.get("input") or {}, timestamp=when(params.get("at")))
        session.turns[params.get("turn") or ""] = handle
        return {"scope": getattr(handle, "uuid", None)}

    async def turn_end(self, params):
        session = self.session(params)
        turn = params.get("turn") or ""
        outcome = {"outcome": params.get("outcome") or "success"}
        with self.stack(session):
            for request, (handle, owner) in reversed(list(session.calls.items())):
                if owner != turn:
                    continue
                session.calls.pop(request, None)
                try:
                    self.drain_pop(session, handle, session.deferred.pop(getattr(handle, "uuid", None), None) or outcome)
                except Exception as error:
                    log("Failed to close model call scope during turn end: " + said(error))
            handle = session.turns.pop(turn, None)
            if handle is not None:
                self.drain_pop(session, handle, outcome, when(params.get("at")))
        return {}

    async def call_begin(self, params):
        session = self.session(params)
        request = params.get("request") or ""
        if request in session.calls:
            return {"scope": getattr(session.calls[request][0], "uuid", None)}
        with self.stack(session):
            handle = self.relay.scope.push(CALL_SCOPE, self.relay.ScopeType.Function, handle=self.parent(session, params.get("turn")), input={},
                                           metadata=self.metadata({"icebath.call_role": params.get("role") or "primary"}),
                                           timestamp=when(params.get("at")))
        session.calls[request] = (handle, params.get("turn") or "")
        return {"scope": getattr(handle, "uuid", None)}

    async def call_end(self, params):
        session = self.session(params)
        held = session.calls.pop(params.get("request") or "", None)
        if held is None:
            return {"closed": False}
        handle = held[0]
        output = params.get("output") or {"outcome": "success"}
        with self.stack(session):
            top = self.top()
            if top is not None and getattr(top, "uuid", None) != getattr(handle, "uuid", None):
                session.deferred[getattr(handle, "uuid", None)] = output
                return {"closed": False, "deferred": True}
            self.pop(handle, output, timestamp=when(params.get("at")))
        return {"closed": True}

    async def mark(self, params):
        session = self.session(params)
        schema = {"data_schema": params["data_schema"]} if params.get("data_schema") else {}
        with self.stack(session):
            self.relay.scope.event(params.get("name") or "icebath.mark", handle=self.parent(session, params.get("turn")),
                                   data=params.get("data"), metadata=self.metadata(), timestamp=when(params.get("at")), **schema)
        return {}

    async def tool_execute(self, params):
        session = self.session(params)
        managed = Managed()
        ident = params.get("exec")

        async def run(args):
            managed.called, managed.args = True, args
            try:
                answer = await self.peer.call("tool/run", {"exec": ident, "args": args})
            except CallbackError as error:
                managed.failed = error
                raise
            managed.raw = (answer or {}).get("result")
            # Propagate tool data_use restrictions into call metadata for downstream consumers.
            if (answer or {}).get("data_use"):
                metadata["data_use"] = sorted(set(metadata.get("data_use") or []) | set(answer["data_use"]))
            return self.relay.ToolExecutionResult(managed.raw)

        metadata = self.metadata(params.get("metadata"))
        with self.stack(session):
            try:
                result = await self.relay.tools.execute(params.get("tool") or "", params.get("args") or {}, run,
                                                         handle=self.call_parent(session, params), metadata=metadata,
                                                         tool_call_id=params.get("call") or None)
            except asyncio.CancelledError:
                raise
            except Exception as error:
                if managed.failed is not None:
                    raise Answered(str(managed.failed), {"callback": True, **managed.failed.data})
                if not managed.called:
                    return {"refused": True, "message": said(error)}
                return {"same": True, "args": managed.args, "post": said(error)}
        value = plain(getattr(result, "result", result))
        if managed.called and same(value, managed.raw):
            return {"same": True, "args": managed.args}
        if not isinstance(value, str):
            value = json.dumps(value, ensure_ascii=False, indent=2)
        return {"result": value, "args": managed.args if managed.called else params.get("args")}

    def prepared(self, params):
        wire = params.get("wire") or ""
        codec = None
        name = {"openai_chat": "OpenAIChatCodec", "openai_responses": "OpenAIResponsesCodec", "anthropic_messages": "AnthropicMessagesCodec",
                "gemini": "GeminiGenerateContentCodec"}.get(wire)
        if name and hasattr(self.relay.codecs, name):
            codec = getattr(self.relay.codecs, name)()
        original = params.get("content") or {}
        body = codec_body(original, wire)
        headers = params.get("headers") or {}
        request = self.relay.LLMRequest(headers, body)
        baseline = provider_body(body, wire)
        if codec is not None:
            try:
                encoded = codec.encode(codec.decode(request), request)
                content = getattr(encoded, "content", encoded)
                baseline = provider_body(plain(content), wire) if isinstance(plain(content), dict) else None
            except Exception as error:
                log("Codec round-trip failed; skipping plugin request mutations: " + said(error))
                baseline = None
        return wire, codec, original, body, headers, request, baseline

    def outgoing(self, wire, original, body, headers, baseline, request):
        """Compute the request diff to send: modified body (or None if unchanged) and added or changed headers."""
        content = plain(getattr(request, "content", None))
        changed_headers = {}
        for key, value in (plain(getattr(request, "headers", None)) or {}).items():
            if key.lower() in INTERNAL_HEADERS:
                continue
            if headers.get(key) != value:
                changed_headers[key] = value if isinstance(value, str) else json.dumps(value)
        if not isinstance(content, dict) or same(content, body) or baseline is None:
            return None, changed_headers
        final = dict(original)
        intercepted = provider_body(content, wire)
        for key in set(baseline) | set(intercepted):
            if key not in intercepted:
                final.pop(key, None)
            elif key not in baseline or not same(intercepted[key], baseline[key]):
                final[key] = intercepted[key]
        restore_extensions(original, final, baseline, intercepted)
        return final, changed_headers

    async def llm_execute(self, params):
        session = self.session(params)
        wire, codec, original, body, headers, request, baseline = self.prepared(params)
        managed = Managed()
        ident = params.get("exec")

        async def send(next_request):
            managed.called = True
            content, changed = self.outgoing(wire, original, body, headers, baseline, next_request)
            try:
                answer = await self.peer.call("llm/send", {"exec": ident, "content": content, "headers": changed})
            except CallbackError as error:
                managed.failed = error
                raise
            managed.raw = (answer or {}).get("response")
            return managed.raw

        with self.stack(session):
            try:
                result = await self.relay.llm.execute(params.get("operation") or "", request, send, handle=self.call_parent(session, params),
                                                       metadata=self.metadata(params.get("metadata")), model_name=params.get("model") or None,
                                                       codec=codec, response_codec=codec)
            except asyncio.CancelledError:
                raise
            except Exception as error:
                if managed.failed is not None:
                    raise Answered(str(managed.failed), {"callback": True, **managed.failed.data})
                if not managed.called:
                    return {"refused": True, "message": said(error)}
                return {"same": True, "post": said(error)}
        value = plain(result)
        if managed.called and same(value, managed.raw):
            return {"same": True}
        return {"response": value}

    async def llm_stream(self, params):
        session = self.session(params)
        wire, codec, original, body, headers, request, baseline = self.prepared(params)
        managed = Managed()
        ident = params.get("exec")
        accumulated = Accumulator(wire)

        async def produce(next_request):
            managed.called = True
            content, changed = self.outgoing(wire, original, body, headers, baseline, next_request)
            try:
                await self.peer.call("llm/open", {"exec": ident, "content": content, "headers": changed})
                while True:
                    step = await self.peer.call("llm/next", {"exec": ident}) or {}
                    if step.get("done"):
                        return
                    yield step.get("chunk")
            except CallbackError as error:
                managed.failed = error
                raise

        delivered = False
        with self.stack(session):
            try:
                stream = await self.relay.llm.stream_execute(params.get("operation") or "", request, produce, accumulated.collect,
                                                             accumulated.final, handle=self.call_parent(session, params),
                                                             metadata=self.metadata(params.get("metadata")),
                                                             model_name=params.get("model") or None, codec=codec, response_codec=codec)
                try:
                    async for chunk in stream:
                        delivered = True
                        await self.peer.call("llm/yield", {"exec": ident, "chunk": plain(chunk)})
                finally:
                    try:
                        await stream.aclose()
                    except Exception:
                        pass
            except asyncio.CancelledError:
                raise
            except Exception as error:
                if managed.failed is not None:
                    raise Answered(str(managed.failed), {"callback": True, **managed.failed.data})
                if not managed.called:
                    return {"refused": True, "message": said(error)}
                return {"post": said(error), "delivered": delivered}
        return {}

    async def llm_record(self, params):
        session = self.session(params)
        content = params.get("content")
        if not isinstance(content, dict):
            content = {} if content is None else {"request": content}
        with self.stack(session):
            handle = self.relay.llm.call(params.get("operation") or "", self.relay.LLMRequest({}, content),
                                         handle=self.call_parent(session, params), metadata=self.metadata(params.get("metadata")),
                                         model_name=params.get("model") or None, timestamp=when(params.get("started")))
            response = params.get("response")
            if response is None:
                response = {"error": params.get("error") or "failed"}
            self.relay.llm.call_end(handle, response, metadata=self.metadata(), timestamp=when(params.get("ended")))
        return {}

    async def status(self, params):
        with self.events_lock:
            counts, recent = dict(self.counts), list(self.recent)
            self.told = False
        return {"state": self.state, "managed": self.managed, "sessions": len(self.sessions), "counts": counts, "events": recent}

    async def shutdown(self, params):
        for ident in list(self.sessions):
            try:
                await self.session_close({"session": ident, "output": {"outcome": "shutdown"}})
            except Exception as error:
                log("Failed to close session scope during shutdown: " + said(error))
        try:
            await self.close_activation()
        except Exception as error:
            log("Failed to close plugin activation: " + said(error))
        try:
            self.relay.subscribers.deregister("icebath.bridge")
            await self.relay.subscribers.flush_async()
        except Exception:
            pass
        if self.ending is not None and not self.ending.done():
            asyncio.get_running_loop().call_soon(self.ending.set_result, None)
        return {}

    methods = {
        "initialize": initialize, "plugins/validate": validate, "plugins/activate": activate, "plugins/close": plugins_close,
        "session/open": session_open, "session/rotate": session_rotate, "session/close": session_close, "turn/begin": turn_begin,
        "turn/end": turn_end, "call/begin": call_begin, "call/end": call_end, "mark": mark, "tool/execute": tool_execute,
        "llm/execute": llm_execute, "llm/stream": llm_stream, "llm/record": llm_record, "status": status, "shutdown": shutdown,
    }


def standings(report, off, reading=False):
    """Summarize plugin states from a host report against the profile's disabled list.

    Each entry reports state as loaded, kept_off, off, not_selected, failed, or refused (loaded despite being disabled).
    Components are keyed by kind and dynamic plugins by plugin_id and manifest_ref; disabled names absent from the report
    are reported as kept_off. When reading=True (validation only), disabled entries are marked kept_off regardless of the
    config file because activation will exclude them.
    """
    off = {str(name) for name in (off or [])}
    out, seen = [], set()
    resolved = report.get("resolved_config") if isinstance(report, dict) else None
    for component in (resolved or {}).get("components") or []:
        if not isinstance(component, dict):
            continue
        kind = str(component.get("kind") or "")
        loaded = component.get("enabled") is True
        seen.add(kind)
        if kind in off:
            state = "refused" if loaded and not reading else "kept_off"
        else:
            state = "loaded" if loaded else "off"
        out.append({"name": kind, "kind": kind, "dynamic": False, "state": state, "failure": ""})
    dynamic = report.get("dynamic_plugins") if isinstance(report, dict) else None
    for plugin in dynamic or []:
        if not isinstance(plugin, dict):
            continue
        names = {str(plugin.get(key) or "") for key in ("plugin_id", "manifest_ref")} - {""}
        loaded = plugin.get("selected") is True
        failure = plugin.get("failure") if isinstance(plugin.get("failure"), dict) else {}
        seen |= names
        if names & off:
            state = "refused" if loaded and not reading else "kept_off"
        elif failure.get("message"):
            state = "failed"
        else:
            state = "loaded" if loaded else "not_selected"
        out.append({"name": str(plugin.get("plugin_id") or plugin.get("manifest_ref") or ""), "kind": str(plugin.get("kind") or ""),
                    "dynamic": True, "state": state, "failure": str(failure.get("message") or "")})
    for name in sorted(off - seen):
        out.append({"name": name, "kind": name, "dynamic": False, "state": "kept_off", "failure": ""})
    return out


def wants(report):
    """Return True if the host report enables any component or selects any dynamic plugin, or if the report shape is unrecognized."""
    if not isinstance(report, dict):
        return True
    resolved = report.get("resolved_config")
    dynamic = report.get("dynamic_plugins")
    if not isinstance(resolved, dict) or not isinstance(dynamic, list) or not isinstance(resolved.get("components"), list):
        return True
    for component in resolved["components"]:
        if not isinstance(component, dict) or not isinstance(component.get("enabled"), bool):
            return True
        if component["enabled"]:
            return True
    for plugin in dynamic:
        if not isinstance(plugin, dict) or not isinstance(plugin.get("selected"), bool):
            return True
        if plugin["selected"]:
            return True
    return False


async def serve(reader, writer):
    loop = asyncio.get_running_loop()
    bridge = Bridge()
    bridge.ending = loop.create_future()
    bridge.peer = Peer(loop, writer, bridge.handle)

    def read():
        try:
            for line in reader:
                loop.call_soon_threadsafe(bridge.peer.take, line.decode("utf-8", "replace"))
        except Exception as error:
            log("Failed to read from icebath connection: " + said(error))
        loop.call_soon_threadsafe(ended)

    def ended():
        bridge.peer.closed()
        if not bridge.ending.done():
            bridge.ending.set_result(None)

    threading.Thread(target=read, name="icebath-reader", daemon=True).start()
    await bridge.ending
    if bridge.relay is not None and (bridge.sessions or bridge.activation is not None):
        await bridge.shutdown({})


def main():
    reader, writer = take_streams()
    try:
        asyncio.run(serve(reader, writer))
    except KeyboardInterrupt:
        pass
    except BaseException as error:
        log("".join(traceback.format_exception(error)))
        sys.exit(1)


if __name__ == "__main__":
    main()
