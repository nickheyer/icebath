import os
import pathlib
import re
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parents[2]
PROTOS = ROOT / "proto" / "icebath"
BEGIN = "<!-- catalog:begin -->"
END = "<!-- catalog:end -->"
METHOD_OPTIONS = "google.protobuf.MethodOptions"
CALL = "icebath.options.v1.call"
RESTARTABLE = "icebath.options.v1.restartable"
LEVELS = ("IDEMPOTENCY_UNKNOWN", "NO_SIDE_EFFECTS", "IDEMPOTENT")
WELL_KNOWN = (
    "Any", "BoolValue", "BytesValue", "DoubleValue", "Duration", "Empty", "FieldMask", "FloatValue", "Int32Value",
    "Int64Value", "ListValue", "NullValue", "StringValue", "Struct", "Timestamp", "UInt32Value", "UInt64Value", "Value",
)
SCALARS = {
    "double", "float", "int32", "int64", "uint32", "uint64", "sint32", "sint64", "fixed32", "fixed64", "sfixed32",
    "sfixed64", "bool", "string", "bytes",
}
ABBREVIATIONS = ("e.g", "i.e", "etc", "vs", "cf")
TOKEN = re.compile(
    r"(?P<space>[ \t\r\f\v]+)"
    r"|(?P<newline>\n)"
    r"|(?P<comment>//[^\n]*)"
    r"|(?P<block>/\*)"
    r"|(?P<string>\"(?:[^\"\\\n]|\\.)*\"|'(?:[^'\\\n]|\\.)*')"
    r"|(?P<number>(?:0[xX][0-9a-fA-F]+|[0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?)(?![A-Za-z0-9_]))"
    r"|(?P<ident>[A-Za-z_][A-Za-z0-9_]*)"
    r"|(?P<symbol>[{}()\[\]<>;,=.:+-])"
)


class Fault(Exception):
    pass


class Token:
    def __init__(self, kind, text, line, lead):
        self.kind = kind
        self.text = text
        self.line = line
        self.lead = lead


class Rpc:
    def __init__(self, name, line, lead):
        self.name = name
        self.line = line
        self.lead = lead
        self.request = ""
        self.response = ""
        self.client_stream = False
        self.server_stream = False
        self.options = {}


class Service:
    def __init__(self, name, path, package, line, lead):
        self.name = name
        self.path = path
        self.package = package
        self.line = line
        self.lead = lead
        self.rpcs = []

    @property
    def full(self):
        return self.package + "." + self.name


class Tree:
    def __init__(self):
        self.messages = {}
        self.enums = {}
        self.names = set()
        self.services = []
        self.extensions = {}
        for name in WELL_KNOWN:
            self.messages["google.protobuf." + name] = "google.protobuf"
        self.names.update(("google", "google.protobuf"))
        self.names.update(self.messages)

    def define(self, path, line, full, kind, package, values=None):
        if full in self.names and kind != "package":
            raise Fault(f"{path}:{line}: {full} defined twice")
        self.names.add(full)
        if kind == "message":
            self.messages[full] = package
        elif kind == "enum":
            self.enums[full] = values

    def resolve(self, path, line, written, scope):
        if written.startswith("."):
            full = written[1:]
            if full not in self.names:
                raise Fault(f"{path}:{line}: type {written} unresolved")
            return full
        first = written.split(".")[0]
        at = scope
        while True:
            candidate = f"{at}.{first}" if at else first
            if candidate in self.names:
                full = f"{at}.{written}" if at else written
                if full not in self.names:
                    raise Fault(f"{path}:{line}: type {written} unresolved in {scope}")
                return full
            if not at:
                raise Fault(f"{path}:{line}: type {written} unresolved in {scope}")
            at = at.rpartition(".")[0]


def comment_text(lines):
    parts = []
    for raw in lines:
        text = raw[1:] if raw.startswith(" ") else raw
        parts.append(text.rstrip())
    paragraphs = []
    current = []
    for text in parts:
        if text.strip():
            current.append(text.strip())
        elif current:
            paragraphs.append(" ".join(current))
            current = []
    if current:
        paragraphs.append(" ".join(current))
    return paragraphs


def tokenize(path, text):
    out = []
    pending = []
    line = 1
    at = 0
    while at < len(text):
        found = TOKEN.match(text, at)
        if not found:
            raise Fault(f"{path}:{line}: unreadable character {text[at]!r}")
        kind = found.lastgroup
        value = found.group()
        at = found.end()
        if kind == "newline":
            line += 1
        elif kind == "space":
            continue
        elif kind == "block":
            raise Fault(f"{path}:{line}: block comment, write // lines")
        elif kind == "comment":
            if out and out[-1].line == line:
                raise Fault(f"{path}:{line}: trailing comment")
            pending.append((line, value[2:]))
        else:
            lead = []
            expect = line - 1
            for number, body in reversed(pending):
                if number != expect:
                    break
                lead.insert(0, body)
                expect -= 1
            out.append(Token(kind, value, line, comment_text(lead)))
            pending = []
    return out


class Parser:
    def __init__(self, tree, path, tokens):
        self.tree = tree
        self.path = path
        self.tokens = tokens
        self.at = 0
        self.package = None
        self.syntax = None

    def fault(self, token, why):
        return Fault(f"{self.path}:{token.line}: {why}")

    def peek(self, ahead=0):
        if self.at + ahead < len(self.tokens):
            return self.tokens[self.at + ahead]
        return None

    def take(self):
        token = self.peek()
        if token is None:
            last = self.tokens[-1].line if self.tokens else 1
            raise Fault(f"{self.path}:{last}: file ends inside a statement")
        self.at += 1
        return token

    def expect(self, text):
        token = self.take()
        if token.text != text:
            raise self.fault(token, f"want {text!r}, read {token.text!r}")
        return token

    def ident(self):
        token = self.take()
        if token.kind != "ident":
            raise self.fault(token, f"want a name, read {token.text!r}")
        return token

    def string(self):
        token = self.take()
        if token.kind != "string":
            raise self.fault(token, f"want a quoted string, read {token.text!r}")
        return token.text[1:-1]

    def dotted(self, first=None):
        name = (first or self.ident()).text
        while self.peek() is not None and self.peek().text == ".":
            self.take()
            name += "." + self.ident().text
        return name

    def type_name(self, first=None):
        token = first or self.take()
        if token.text == ".":
            return "." + self.dotted()
        if token.kind != "ident":
            raise self.fault(token, f"want a type, read {token.text!r}")
        return self.dotted(token)

    def scope_of(self, token):
        if self.package is None:
            raise self.fault(token, "package statement missing above")
        return self.package

    def parse(self):
        while self.peek() is not None:
            token = self.take()
            word = token.text
            if word == ";":
                continue
            if word == "syntax":
                self.expect("=")
                self.syntax = self.string()
                if self.syntax not in ("proto2", "proto3"):
                    raise self.fault(token, f"syntax {self.syntax!r} unknown")
                self.expect(";")
            elif word == "package":
                if self.package is not None:
                    raise self.fault(token, "second package statement")
                self.package = self.dotted()
                self.expect(";")
                parts = self.package.split(".")
                for end in range(1, len(parts) + 1):
                    self.tree.define(self.path, token.line, ".".join(parts[:end]), "package", None)
            elif word == "import":
                if self.peek() is not None and self.peek().text in ("public", "weak"):
                    self.take()
                self.string()
                self.expect(";")
            elif word == "option":
                self.option_statement()
            elif word == "message":
                self.message(self.scope_of(token))
            elif word == "enum":
                self.enum(self.scope_of(token))
            elif word == "extend":
                self.extend(self.scope_of(token))
            elif word == "service":
                self.service(token)
            else:
                raise self.fault(token, f"statement {word!r} unknown")
        if self.syntax is None:
            raise Fault(f"{self.path}:1: syntax statement missing")
        if self.package is None:
            raise Fault(f"{self.path}:1: package statement missing")

    def option_name(self):
        token = self.take()
        if token.text == "(":
            name = self.type_name()
            self.expect(")")
            name = "(" + name.lstrip(".") + ")"
        elif token.kind == "ident":
            name = token.text
        else:
            raise self.fault(token, f"want an option name, read {token.text!r}")
        while self.peek() is not None and self.peek().text == ".":
            self.take()
            name += "." + self.ident().text
        return name

    def constant(self):
        token = self.take()
        if token.text in ("-", "+"):
            number = self.take()
            if number.kind not in ("number", "ident"):
                raise self.fault(number, f"want a number, read {number.text!r}")
            return token.text + number.text
        if token.text == "{":
            depth = 1
            while depth:
                inner = self.take()
                if inner.text == "{":
                    depth += 1
                elif inner.text == "}":
                    depth -= 1
            return "{...}"
        if token.kind in ("ident", "number", "string"):
            return token.text
        raise self.fault(token, f"want a value, read {token.text!r}")

    def option_statement(self):
        name = self.option_name()
        self.expect("=")
        value = self.constant()
        self.expect(";")
        return name, value

    def field_options(self):
        if self.peek() is None or self.peek().text != "[":
            return
        self.take()
        while True:
            self.option_name()
            self.expect("=")
            self.constant()
            token = self.take()
            if token.text == "]":
                return
            if token.text != ",":
                raise self.fault(token, f"want ',' or ']', read {token.text!r}")

    def field(self, scope, first, extendee=None):
        written = self.type_name(first)
        name = self.ident()
        self.expect("=")
        number = self.take()
        if number.kind != "number":
            raise self.fault(number, f"want a field number, read {number.text!r}")
        self.field_options()
        self.expect(";")
        if extendee is not None:
            full = f"{scope}.{name.text}"
            self.tree.define(self.path, name.line, full, "extension", self.package)
            pending = self.tree.extensions.setdefault(extendee, [])
            pending.append((full, written, scope, self.path, name.line))

    def map_field(self):
        self.expect("<")
        key = self.take()
        if key.text not in SCALARS:
            raise self.fault(key, f"map key {key.text!r} unknown")
        self.expect(",")
        self.type_name()
        self.expect(">")
        self.ident()
        self.expect("=")
        number = self.take()
        if number.kind != "number":
            raise self.fault(number, f"want a field number, read {number.text!r}")
        self.field_options()
        self.expect(";")

    def reserved(self):
        while True:
            token = self.take()
            if token.kind == "string":
                pass
            elif token.kind == "number":
                if self.peek() is not None and self.peek().text == "to":
                    self.take()
                    end = self.take()
                    if end.kind != "number" and end.text != "max":
                        raise self.fault(end, f"want a range end, read {end.text!r}")
            else:
                raise self.fault(token, f"reserved {token.text!r} unknown")
            token = self.take()
            if token.text == ";":
                return
            if token.text != ",":
                raise self.fault(token, f"want ',' or ';', read {token.text!r}")

    def message(self, scope):
        name = self.ident()
        full = f"{scope}.{name.text}"
        self.tree.define(self.path, name.line, full, "message", self.package)
        self.expect("{")
        while True:
            token = self.take()
            word = token.text
            if word == "}":
                return
            if word == ";":
                continue
            if word == "message":
                self.message(full)
            elif word == "enum":
                self.enum(full)
            elif word == "extend":
                self.extend(full)
            elif word == "option":
                self.option_statement()
            elif word in ("reserved", "extensions"):
                self.reserved()
            elif word == "oneof":
                self.oneof(full)
            elif word == "map" and self.peek() is not None and self.peek().text == "<":
                self.map_field()
            elif word == "group":
                raise self.fault(token, "group fields unknown")
            elif word in ("optional", "repeated", "required"):
                self.field(full, None)
            elif token.kind == "ident" or word == ".":
                self.field(full, token)
            else:
                raise self.fault(token, f"message member {word!r} unknown")

    def oneof(self, scope):
        self.ident()
        self.expect("{")
        while True:
            token = self.take()
            if token.text == "}":
                return
            if token.text == ";":
                continue
            if token.text == "option":
                self.option_statement()
            elif token.text in ("optional", "repeated", "required", "group", "map"):
                raise self.fault(token, f"{token.text!r} inside a oneof")
            elif token.kind == "ident" or token.text == ".":
                self.field(scope, token)
            else:
                raise self.fault(token, f"oneof member {token.text!r} unknown")

    def enum(self, scope):
        name = self.ident()
        full = f"{scope}.{name.text}"
        values = []
        self.expect("{")
        while True:
            token = self.take()
            if token.text == "}":
                break
            if token.text == ";":
                continue
            if token.text == "option":
                self.option_statement()
            elif token.text == "reserved":
                self.reserved()
            elif token.kind == "ident":
                self.expect("=")
                number = self.take()
                if number.text == "-":
                    number = self.take()
                if number.kind != "number":
                    raise self.fault(number, f"want an enum number, read {number.text!r}")
                self.field_options()
                self.expect(";")
                values.append(token.text)
            else:
                raise self.fault(token, f"enum member {token.text!r} unknown")
        self.tree.define(self.path, name.line, full, "enum", self.package, values)

    def extend(self, scope):
        extendee = self.type_name().lstrip(".")
        self.expect("{")
        while True:
            token = self.take()
            if token.text == "}":
                return
            if token.text == ";":
                continue
            if token.text in ("optional", "repeated", "required"):
                self.field(scope, None, extendee)
            elif token.kind == "ident" or token.text == ".":
                self.field(scope, token, extendee)
            else:
                raise self.fault(token, f"extension member {token.text!r} unknown")

    def stream_mark(self):
        token = self.peek()
        after = self.peek(1)
        if token is not None and token.text == "stream" and after is not None and after.text not in (")", "."):
            self.take()
            return True
        return False

    def service(self, start):
        name = self.ident()
        service = Service(name.text, self.path, self.scope_of(start), start.line, start.lead)
        self.tree.define(self.path, name.line, service.full, "service", self.package)
        self.expect("{")
        while True:
            token = self.take()
            if token.text == "}":
                break
            if token.text == ";":
                continue
            if token.text == "option":
                raise self.fault(token, "service option unsupported")
            if token.text != "rpc":
                raise self.fault(token, f"service member {token.text!r} unknown")
            rpc = Rpc(self.ident().text, token.line, token.lead)
            self.expect("(")
            rpc.client_stream = self.stream_mark()
            rpc.request = self.type_name()
            self.expect(")")
            self.expect("returns")
            self.expect("(")
            rpc.server_stream = self.stream_mark()
            rpc.response = self.type_name()
            self.expect(")")
            ending = self.take()
            if ending.text == "{":
                while True:
                    inner = self.take()
                    if inner.text == "}":
                        break
                    if inner.text == ";":
                        continue
                    if inner.text != "option":
                        raise self.fault(inner, f"rpc member {inner.text!r} unknown")
                    option, value = self.option_statement()
                    if option in rpc.options:
                        raise self.fault(inner, f"option {option} set twice on {rpc.name}")
                    rpc.options[option] = (value, inner.line)
            elif ending.text != ";":
                raise self.fault(ending, f"want ';' or '{{' after rpc {rpc.name}, read {ending.text!r}")
            if self.peek() is not None and self.peek().text == ";":
                self.take()
            service.rpcs.append(rpc)
        self.tree.services.append(service)


def sentences(text):
    out = []
    start = 0
    code = False
    at = 0
    while at < len(text):
        char = text[at]
        if char == "`":
            code = not code
        elif not code and char in ".!?":
            end = at + 1
            while end < len(text) and text[end] in ")\"'":
                end += 1
            if end == len(text) or text[end] == " ":
                word = text[start:at].split(" ")[-1].lstrip("(\"'").lower()
                if char != "." or word not in ABBREVIATIONS:
                    out.append(text[start:end].strip())
                    start = end
                    at = end
                    continue
        at += 1
    rest = text[start:].strip()
    if rest:
        out.append(rest)
    return out


def inline(text):
    parts = text.split("`")
    for at in range(0, len(parts), 2):
        parts[at] = parts[at].replace("\\", "\\\\").replace("<", "\\<").replace("|", "\\|")
    for at in range(1, len(parts), 2):
        parts[at] = parts[at].replace("|", "\\|")
    return "`".join(parts)


def anchor(heading):
    slug = heading.lower()
    slug = re.sub(r"[^a-z0-9 _-]", "", slug)
    return slug.replace(" ", "-")


def read_tree():
    if not PROTOS.is_dir():
        raise Fault(f"{PROTOS}: folder missing")
    tree = Tree()
    files = sorted(PROTOS.rglob("*.proto"))
    if not files:
        raise Fault(f"{PROTOS}: no proto files")
    for path in files:
        relative = path.relative_to(ROOT).as_posix()
        text = path.read_text(encoding="utf-8")
        Parser(tree, relative, tokenize(relative, text)).parse()
    return tree, len(files)


def method_options(tree):
    known = {}
    for full, written, scope, path, line in tree.extensions.get(METHOD_OPTIONS, []):
        kind = written.lstrip(".") if written in SCALARS else tree.resolve(path, line, written, scope)
        known[full] = (kind, path, line)
    for name in (CALL, RESTARTABLE):
        if name not in known:
            raise Fault(f"{name}: MethodOptions extension missing")
    for name, (kind, path, line) in known.items():
        if name not in (CALL, RESTARTABLE):
            raise Fault(f"{path}:{line}: method option {name}: catalog column missing")
    if known[RESTARTABLE][0] != "bool":
        raise Fault(f"{known[RESTARTABLE][1]}:{known[RESTARTABLE][2]}: {RESTARTABLE}: type wanted: bool")
    classes = tree.enums.get(known[CALL][0])
    if classes is None:
        raise Fault(f"{known[CALL][1]}:{known[CALL][2]}: {CALL}: type wanted: enum")
    return classes


def shown(tree, service, path, line, written):
    full = tree.resolve(path, line, written, service.package)
    if full not in tree.messages:
        raise Fault(f"{path}:{line}: {written}: message wanted")
    if tree.messages[full] == service.package:
        return full[len(service.package) + 1:]
    return full


def row(tree, classes, service, rpc):
    path = service.path
    if not rpc.lead:
        raise Fault(f"{path}:{rpc.line}: rpc {rpc.name}: comment missing")
    level = "IDEMPOTENCY_UNKNOWN"
    call = None
    restart = "no"
    for option, (value, line) in rpc.options.items():
        if option == "idempotency_level":
            if value not in LEVELS:
                raise Fault(f"{path}:{line}: idempotency_level {value} unknown")
            level = value
        elif option == f"({CALL})":
            if value not in classes:
                raise Fault(f"{path}:{line}: call class {value} unknown")
            call = value
        elif option == f"({RESTARTABLE})":
            if value not in ("true", "false"):
                raise Fault(f"{path}:{line}: restartable {value} unknown")
            restart = "yes" if value == "true" else "no"
        else:
            raise Fault(f"{path}:{line}: method option {option}: catalog column missing")
    streams = rpc.client_stream or rpc.server_stream
    if call == "CALL_CLASS_LONG":
        wait = "long"
    elif call == "CALL_CLASS_PROMPT":
        wait = "prompt"
    elif call in (None, "CALL_CLASS_UNSPECIFIED"):
        wait = "stream" if streams else "prompt"
    else:
        raise Fault(f"{path}:{rpc.line}: call class {call}: catalog value missing")
    request = "`" + shown(tree, service, path, rpc.line, rpc.request) + "`"
    response = "`" + shown(tree, service, path, rpc.line, rpc.response) + "`"
    if rpc.client_stream:
        request = "stream " + request
    if rpc.server_stream:
        response = "stream " + response
    first = sentences(rpc.lead[0])[0]
    route = f"/{service.full}/{rpc.name}"
    return f"| `{route}` | {request} | {response} | `{level}` | {wait} | {restart} | {inline(first)} |"


def catalog():
    tree, count = read_tree()
    classes = method_options(tree)
    services = sorted(tree.services, key=lambda service: service.full)
    seen = set()
    for service in services:
        if service.full in seen:
            raise Fault(f"{service.path}:{service.line}: service {service.full} defined twice")
        seen.add(service.full)
        names = [rpc.name for rpc in service.rpcs]
        if len(set(names)) != len(names):
            raise Fault(f"{service.path}:{service.line}: rpc name repeated in {service.full}")
        if not service.rpcs:
            raise Fault(f"{service.path}:{service.line}: service {service.full}: rpcs missing")
    shapes = {"unary": 0, "server stream": 0, "client stream": 0, "bidirectional stream": 0}
    for service in services:
        for rpc in service.rpcs:
            if rpc.client_stream and rpc.server_stream:
                shapes["bidirectional stream"] += 1
            elif rpc.client_stream:
                shapes["client stream"] += 1
            elif rpc.server_stream:
                shapes["server stream"] += 1
            else:
                shapes["unary"] += 1
    total = sum(shapes.values())
    lines = [BEGIN, ""]
    lines += ["| Count | Number |", "| --- | ---: |"]
    lines.append(f"| proto files | {count:,} |")
    lines.append(f"| services | {len(services):,} |")
    for shape, number in shapes.items():
        lines.append(f"| {shape} RPCs | {number:,} |")
    lines.append(f"| RPCs | {total:,} |")
    lines += ["", "| Service | File | RPCs |", "| --- | --- | ---: |"]
    for service in services:
        heading = f"`{service.full}`"
        lines.append(f"| [{heading}](#{anchor(heading)}) | `{service.path}` | {len(service.rpcs)} |")
    for service in services:
        lines += ["", f"### `{service.full}`", "", f"`{service.path}`"]
        for paragraph in service.lead:
            lines += ["", inline(paragraph)]
        lines += [
            "",
            "| Route | Request | Response | Repeat | Wait | Restart | Comment |",
            "| --- | --- | --- | --- | --- | --- | --- |",
        ]
        for rpc in service.rpcs:
            lines.append(row(tree, classes, service, rpc))
    lines += ["", END]
    return "\n".join(lines) + "\n"


def place(document, text):
    path = pathlib.Path(document)
    if not path.is_absolute():
        path = pathlib.Path.cwd() / path
    old = path.read_text(encoding="utf-8").split("\n")
    begins = [at for at, line in enumerate(old) if line == BEGIN]
    ends = [at for at, line in enumerate(old) if line == END]
    if len(begins) != 1 or len(ends) != 1 or begins[0] > ends[0]:
        raise Fault(f"{path}: want one {BEGIN} line before one {END} line")
    new = old[: begins[0]] + text.rstrip("\n").split("\n") + old[ends[0] + 1 :]
    handle, temporary = tempfile.mkstemp(prefix=".catalog-", dir=path.parent)
    try:
        with os.fdopen(handle, "w", encoding="utf-8", newline="\n") as out:
            out.write("\n".join(new))
        os.replace(temporary, path)
    except BaseException:
        if os.path.exists(temporary):
            os.unlink(temporary)
        raise


def main(arguments):
    if len(arguments) > 1:
        sys.stderr.write("usage: catalog.py [document]\n")
        return 2
    try:
        text = catalog()
        if arguments:
            place(arguments[0], text)
        else:
            sys.stdout.write(text)
    except Fault as fault:
        sys.stderr.write(f"catalog: {fault}\n")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
