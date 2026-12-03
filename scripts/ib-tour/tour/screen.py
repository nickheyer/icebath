"""Reading a screen of the app from the text of the terminal: the window or dialog in front with its trail of names, the buttons along its
bottom edge, the row its marker stands on, and the text inside it. The app draws every window the same way, which is what is read here:
a frame whose top edge names it after a notch when it is the one in front, a trail of the views opened inside it, and its buttons with
their keys on its bottom edge."""

import hashlib
import re
import unicodedata
from dataclasses import dataclass, field

# Glyphs of the style the app wears unless told otherwise, as pkg/ui/theme names them
NOTCH, BACK, FORWARD, CLOSE, ELLIPSIS = "▍", "❮", "❯", "✕", "⋯"
CORNERS = {"┌": ("┐", "└", "┘"), "╭": ("╮", "╰", "╯"), "┏": ("┓", "┗", "┛"), "╔": ("╗", "╚", "╝")}
RULES = "─━═"
SIDES = "│┃║"
# Marks a toast opens with, by how serious it is
TOAST = "◈✓◬✘"


@dataclass(frozen=True)
class Glyphs:
    """What a style of the app draws its frames and markers with."""
    notch: str
    cursor: str
    back: str
    forward: str
    rules: str
    sides: str
    toast: str


DRAWN = Glyphs(NOTCH, NOTCH, BACK, FORWARD, RULES, SIDES, TOAST)
# The style for terminals without box drawing, which draws everything in ASCII
PLAIN = Glyphs("|", ">", "<", ">", "-", "|", "*+!x")
# The top left corner of a frame of every style, with its top right and bottom left ones and the glyphs of its style
FRAMES = {**{corner: (right, low, DRAWN) for corner, (right, low, _) in CORNERS.items()}, "+": ("+", "+", PLAIN)}

# Words a button shows after its label that are the key that presses it
_KEY = re.compile(r"^(?:(?:ctrl|alt|shift|super)\+)*(?:[a-z0-9]|f\d{1,2}|enter|esc|tab|space|backspace|delete|insert|home|end|pgup|pgdown|up|"
                  r"down|left|right|[^\w\s])$")


def _keyed(words):
    """Whether the words of a button end in the key that presses it."""
    return " " in words and bool(_KEY.match(words.rsplit(" ", 1)[1]))


def cells(line, cols):
    """The line as the cells of the terminal: one text per column, empty for the second column of a wide character, so a position in the
    list is a column of the screen."""
    # A line of as many characters as the screen has columns has one in each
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
    """The window or dialog in front."""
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
        """Columns of the body each list of the view lies between, as (first, past the last): one pair for a plain view, two for a menu,
        whose areas stand at the left, a line down the body between them and its page. The areas come first."""
        if not self.body:
            return []
        width = len(self.body[0])
        for column in range(4, width - 4):
            lined = sum(1 for row in self.body if row[column] in self.glyphs.sides)
            if lined >= max(len(self.body) * 0.6, 3):
                return [(0, column), (column + 1, width)]
        return [(0, width)]

    def marked(self):
        """Rows the marker of a selection stands on, as (pane, row of the body, text of the row after the marker): the mark of the
        style with nothing before it in its pane."""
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
        """The row the keys act on: the marked row of the page of a menu once the keys are in the page, as the trail says, else the
        marked row of the first list. As (pane, row of the body, text), None when no row is marked there."""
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
    """One screen of the terminal as text, laid out in cells."""

    def __init__(self, lines, cols):
        self.cols = cols
        self.rows = [cells(line, cols) for line in lines]
        self.lines = ["".join(row) for row in self.rows]

    def front(self):
        """The window or dialog in front: the frame whose top edge carries the notch before its name. None when no frame does, as on a
        shell, on an empty stage or under the command palette."""
        for top, row in enumerate(self.rows):
            for left, cell in enumerate(row):
                if cell not in FRAMES:
                    continue
                found = self._framed(top, left)
                if found:
                    return found
        return None

    def _framed(self, top, left):
        """The frame whose top left corner is at the place, when its top edge names it in front."""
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
        # The trail opens with the mark that leads back
        names = re.sub(r"^%s\s+" % re.escape(glyphs.back), "", title) if len(title) > 1 else title
        trail = tuple(part.strip() for part in names.split(f" {glyphs.forward} "))
        buttons = self._buttons(self.rows[bottom][left + 1:right], left + 1, glyphs)
        body = [self.rows[index][left + 1:right] for index in range(top + 1, bottom)]
        return Front(top, left, bottom, right, title, trail, buttons, body, glyphs)

    def _buttons(self, cells, start, glyphs):
        """Buttons on the bottom edge of a frame, each with the key shown after its label and the column it starts at on the screen."""
        edge = "".join(cell or " " for cell in cells)
        buttons = []
        for found in re.finditer(r"(?<=  )(\S(?:.*?\S)?)(?=  )", edge):
            words = found.group(1)
            if all(character in glyphs.rules for character in words):
                continue
            buttons.append(Button(words, "", start + found.start()))
        # The way out stands last and always has a key, so a bar whose last button shows none shows no keys at all
        if buttons and _keyed(buttons[-1].label):
            for button in buttons:
                if _keyed(button.label):
                    button.label, button.key = button.label.rsplit(" ", 1)
        return buttons

    def toasts(self, front=None):
        """Rows a toast shows on: a line near the top right that opens with the mark of a notice, outside the frame in front."""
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


# Text that differs from one run to the next with nothing of the interface changed: times, dates, how long ago, sizes, ids and spinners.
# Each is read as the same mark, so two screens that differ only there are the same screen
_VOLATILE = [
    # What a window says of itself at the right of its top edge, which says how long its session has run and so starts at another column
    # from one moment to the next, with the line that leads up to it
    (re.compile(r"[─━═]* (?:@|⋯)[^─━═│┌┐]*?\bsession \d+(?:\.\d+)?(?:ms|s|m|h|d)\b[^─━═│┌┐]*"), "<status>"),
    # The mark at the end of the prompt that beats while the agent works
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
    # What a running program counts of itself, which is another number every time it is looked at
    (re.compile(r"\b\d[\d.,]* (?:goroutines?|threads?|cycles?|events?|open files?|files?|connections?|requests?|spans?|samples?)\b"),
     "<count>"),
    (re.compile(r"127\.0\.0\.1:\d+|localhost:\d+"), "<address>"),
    (re.compile(r"/tmp/[\w./-]+"), "<temp>"),
    (re.compile(r"[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏⣾⣽⣻⢿⡿⣟⣯⣷◐◓◑◒◴◷◶◵🌑🌒🌓🌔🌕🌖🌗🌘]"), "<spin>"),
]


# The marks a name is read with: a row or a view named by a moment, such as a session by its number or a snapshot by how long ago it was
# taken, is the same row a minute later, while one named by a length of time or a size is named by just that
_MOMENTS = ("<session>", "<stamp>", "<date>", "<day>", "<time>", "<ago>", "<temp>", "<address>", "<pid>")


def named(text):
    """The name with the moments in it read as marks of their kind."""
    for pattern, mark in _VOLATILE:
        if mark in _MOMENTS:
            text = pattern.sub(mark, text)
    return text


def steady(text):
    """The text with everything that differs from run to run read as a mark of its kind."""
    for pattern, mark in _VOLATILE:
        text = pattern.sub(mark, text)
    return text


# What parts the fields of a row from one another: two blank cells or more, and the lines of frames
_PARTED = re.compile(r"\s{2,}|[\u2500-\u257f]")


def volatile(line):
    """Spans of a line, as (start, end) in characters, that differ from run to run: every text that does, with the rest of the field
    it stands in, as a time of another length moves the words beside it."""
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
    """A short mark of what the lines say, the same for two screens that differ only in what differs from run to run."""
    said = "\n".join(steady(line.rstrip()) for line in lines)
    return hashlib.blake2b(said.encode(), digest_size=12).hexdigest()
