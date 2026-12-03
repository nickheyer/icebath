import hashlib
import re
import unicodedata
from dataclasses import dataclass, field

NOTCH, BACK, FORWARD, CLOSE, ELLIPSIS = "▍", "❮", "❯", "✕", "⋯"
CORNERS = {"┌": ("┐", "└", "┘"), "╭": ("╮", "╰", "╯"), "┏": ("┓", "┗", "┛"), "╔": ("╗", "╚", "╝")}
RULES = "─━═"
SIDES = "│┃║"
TOAST = "◈✓◬✘"


@dataclass(frozen=True)
class Glyphs:
    notch: str
    cursor: str
    back: str
    forward: str
    rules: str
    sides: str
    toast: str


DRAWN = Glyphs(NOTCH, NOTCH, BACK, FORWARD, RULES, SIDES, TOAST)
PLAIN = Glyphs("|", ">", "<", ">", "-", "|", "*+!x")
FRAMES = {**{corner: (right, low, DRAWN) for corner, (right, low, _) in CORNERS.items()}, "+": ("+", "+", PLAIN)}

_KEY = re.compile(r"^(?:(?:ctrl|alt|shift|super)\+)*(?:[A-Za-z0-9]|f\d{1,2}|enter|esc|tab|space|backspace|delete|insert|home|end|pgup|pgdown|"
                  r"up|down|left|right|[^\w\s])$")
_LEAD = re.compile(r"^(?:(?:ctrl|alt|shift|super)\+)+\S+$")


def _split(words):
    parts = words.split(" ")
    if len(parts) >= 3 and _KEY.match(parts[-1]) and _LEAD.match(parts[-2]):
        return " ".join(parts[:-2]), " ".join(parts[-2:])
    if len(parts) >= 2 and _KEY.match(parts[-1]):
        return " ".join(parts[:-1]), parts[-1]
    return words, ""


def _keyed(words):
    return _split(words)[1] != ""


def cells(line, cols):
    if len(line) == cols:
        return list(line)
    out = []
    for character in line:
        if out and (unicodedata.combining(character) or unicodedata.category(character) in ("Mn", "Me", "Cf")):
            out[-1 if out[-1] else -2] += character
            continue
        out.append(character)
        if unicodedata.east_asian_width(character) in ("W", "F"):
            out.append("")
    out += [" "] * (cols - len(out))
    return out[:cols]


@dataclass
class Button:
    label: str
    key: str
    column: int


@dataclass
class Front:
    top: int
    left: int
    bottom: int
    right: int
    title: str
    trail: tuple
    buttons: list = field(default_factory=list)
    body: list = field(default_factory=list)
    glyphs: Glyphs = DRAWN

    @property
    def name(self):
        return " › ".join(self.trail)

    def button(self, label):
        for button in self.buttons:
            if button.label.lower() == label.lower():
                return button
        return None

    def panes(self):
        if not self.body:
            return []
        width = len(self.body[0])
        for column in range(4, width - 4):
            lined = sum(1 for row in self.body if row[column] in self.glyphs.sides)
            if lined >= max(len(self.body) * 0.6, 3):
                return [(0, column), (column + 1, width)]
        return [(0, width)]

    def marked(self):
        found = []
        for pane, (first, last) in enumerate(self.panes()):
            for index, row in enumerate(self.body):
                for column in range(first, last):
                    if row[column] == self.glyphs.cursor:
                        found.append((pane, index, "".join(row[column + 1:last]).strip()))
                    if row[column] not in (" ", ""):
                        break
        return found

    def selected(self):
        marked = self.marked()
        if len(marked) == 1:
            return marked[0]
        panes = self.panes()
        wanted = len(panes) - 1 if len(self.trail) > 1 else 0
        for found in marked:
            if found[0] == wanted:
                return found
        return None


class Screen:
    def __init__(self, lines, cols):
        self.cols = cols
        self.rows = [cells(line, cols) for line in lines]
        self.lines = ["".join(row) for row in self.rows]

    def front(self):
        for top, row in enumerate(self.rows):
            for left, cell in enumerate(row):
                if cell not in FRAMES:
                    continue
                found = self._framed(top, left)
                if found:
                    return found
        return None

    def _framed(self, top, left):
        right_corner, bottom_left, glyphs = FRAMES[self.rows[top][left]]
        text = "".join(cell or " " for cell in self.rows[top][left:])
        rules = re.escape(glyphs.rules)
        named = re.match(r"^.[%s]* %s (.*?) [%s]{2}" % (rules, re.escape(glyphs.notch), rules), text)
        if not named:
            return None
        try:
            right = left + text.index(right_corner, 1)
        except ValueError:
            right = self.cols - 1
        bottom = None
        for below in range(top + 1, len(self.rows)):
            cell = self.rows[below][left]
            if cell == bottom_left:
                bottom = below
                break
            if cell not in glyphs.sides:
                break
        if bottom is None:
            return None
        title = named.group(1).strip()
        names = re.sub(r"^%s\s+" % re.escape(glyphs.back), "", title) if len(title) > 1 else title
        trail = tuple(part.strip() for part in names.split(f" {glyphs.forward} "))
        buttons = self._buttons(self.rows[bottom][left + 1:right], left + 1, glyphs)
        body = [self.rows[index][left + 1:right] for index in range(top + 1, bottom)]
        return Front(top, left, bottom, right, title, trail, buttons, body, glyphs)

    def _buttons(self, cells, start, glyphs):
        edge = "".join(cell or " " for cell in cells)
        buttons = []
        for found in re.finditer(r"(?<=  )(\S(?:.*?\S)?)(?=  )", edge):
            words = found.group(1)
            if all(character in glyphs.rules for character in words):
                continue
            buttons.append(Button(words, "", start + found.start()))
        if buttons and _keyed(buttons[-1].label):
            for button in buttons:
                if _keyed(button.label):
                    button.label, button.key = _split(button.label)
        return buttons

    def toasts(self, front=None):
        found = []
        for index, line in enumerate(self.lines[:12]):
            if front and front.top <= index <= front.bottom:
                line = line[:front.left] + " " * (front.right - front.left + 1) + line[front.right + 1:]
            marks = re.escape((front.glyphs if front else DRAWN).toast)
            marked = re.search(r"(?:^|\s{2})([%s]) \S" % marks, line[self.cols // 3:])
            if marked:
                found.append(index)
        return found

    def has(self, pattern):
        return re.search(pattern, "\n".join(self.lines))


_VOLATILE = [
    (re.compile(r"[─━═]* (?:[^─━═│┌┐]*? )?(?:@|⋯)[^─━═│┌┐]*?\bsession \d+(?:\.\d+)?(?:ms|s|m|h|d)\b[^─━═│┌┐]*"), "<status>"),
    (re.compile(r"■ ?(?=\s*[│┃]?\s*$)"), "<working>"),
    (re.compile(r"\b\d{8}_\d{6}_[0-9a-f]{6}\b"), "<session>"),
    (re.compile(r"\b\d{8}[-_T]\d{6}(?:[-_][0-9a-z]{4,}\b)?"), "<stamp>"),
    (re.compile(r"\b\d{4}-\d{2}-\d{2}([T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?)?\b"), "<date>"),
    (re.compile(r"\b(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*,? (?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]* +\d{1,2}\b"), "<day>"),
    (re.compile(r"\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]* +\d{1,2}(?:,? \d{4})?\b"), "<day>"),
    (re.compile(r"\b\d{1,2}:\d{2}(:\d{2})?( ?[AaPp][Mm])?\b"), "<time>"),
    (re.compile(r"\b(?:\d+(?:\.\d+)? ?(?:ms|s|sec|seconds?|m|min|minutes?|h|hours?|d|days?|weeks?|months?) ago|just now|a moment ago|"
                r"yesterday|today)\b", re.I), "<ago>"),
    (re.compile(r"\b\d+ (?:seconds?|minutes?|hours?)(?: and \d+ (?:seconds?|minutes?))?\b"), "<took>"),
    (re.compile(r"\b\d+(?:\.\d+)?(?:ms|µs|ns|s|m|h)(?: ?\d+(?:\.\d+)?(?:ms|s|m))*\b(?! of)"), "<took>"),
    (re.compile(r"\b\d[\d.,]*k? tokens a second\b"), "<rate>"),
    (re.compile(r"\b\d+(?:\.\d+)? ?(?:KB|MB|GB|TB|KiB|MiB|GiB|kB)\b|\b\d+ (?:B|bytes)\b"), "<size>"),
    (re.compile(r"\b[0-9a-f]{7,64}\b"), "<id>"),
    (re.compile(r"\b[0-9A-HJKMNP-TV-Z]{26}\b"), "<id>"),
    (re.compile(r"\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b"), "<id>"),
    (re.compile(r"\bpid \d+\b|\bPID \d+\b"), "<pid>"),
    (re.compile(r"\b\d[\d.,]* (?:goroutines?|threads?|cycles?|events?|open files?|files?|connections?|requests?|spans?|samples?)\b"),
     "<count>"),
    (re.compile(r"127\.0\.0\.1:\d+|localhost:\d+"), "<address>"),
    (re.compile(r"/tmp/[\w./-]+"), "<temp>"),
    (re.compile(r"[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏⣾⣽⣻⢿⡿⣟⣯⣷◐◓◑◒◴◷◶◵🌑🌒🌓🌔🌕🌖🌗🌘]"), "<spin>"),
]

_MOMENTS = ("<session>", "<stamp>", "<date>", "<day>", "<time>", "<ago>", "<temp>", "<address>", "<pid>")


def named(text):
    for pattern, mark in _VOLATILE:
        if mark in _MOMENTS:
            text = pattern.sub(mark, text)
    return text


def steady(text):
    for pattern, mark in _VOLATILE:
        text = pattern.sub(mark, text)
    return text


_PARTED = re.compile(r"\s{2,}|[─-╿]")


def volatile(line):
    edges = [0]
    for parted in _PARTED.finditer(line):
        edges += [parted.start(), parted.end()]
    edges.append(len(line))
    spans = []
    for pattern, _ in _VOLATILE:
        for found in pattern.finditer(line):
            start, end = found.span()
            if end > start:
                spans.append((max((edge for edge in edges if edge <= start), default=start),
                              min((edge for edge in edges if edge >= end), default=end)))
    return spans


def mark(lines):
    said = "\n".join(steady(line.rstrip()) for line in lines)
    return hashlib.blake2b(said.encode(), digest_size=12).hexdigest()
