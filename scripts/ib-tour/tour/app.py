import re
import time

from . import screen
from .session import Session

PROMPT = r"\[\w+@\w+ [^\]]*\][$#] $"
CHORD = r"(?:(?:ctrl|alt|shift|super)\+)*\S{1,9}(?: (?:(?:ctrl|alt|shift|super)\+)*\S{1,9})?"


class Lost(RuntimeError):
    pass


class App:
    def __init__(self, stage, machine, first=None):
        self.stage, self.machine = stage, machine
        self.session = None
        self._screen = first or stage.screens[0]

    def open(self, **env):
        self.machine.start()
        self.session = Session(self.stage, self._screen, self.machine)
        self.stage.clear(self._screen)
        self.session.start(**env)
        self.session.until(lambda: re.search(PROMPT, self.tail()), 15)

    def close(self):
        if self.session is not None:
            self.session.stop()
            self.session = None

    def tail(self):
        for line in reversed(self.session.text()):
            if line.strip():
                return line.rstrip() + " "
        return ""

    def run(self, line, wait=PROMPT, timeout=120):
        self.session.type(line)
        self.session.press("enter")
        time.sleep(0.15)
        if wait:
            self.session.until(lambda: re.search(wait, self.tail()), timeout)
        return self.look()

    def start(self, command="icebath"):
        self.session.type(command)
        self.session.press("enter")
        if not self.session.until(lambda: self.session.fullscreen, 30):
            raise Lost(command)
        self.session.until(lambda: self.look(False).front() is not None, 20)
        self.session.rest(quiet=0.9, timeout=20)
        return self.look()

    @property
    def running(self):
        return self.session is not None and self.session.fullscreen

    def quit(self):
        if self.running:
            self.session.press("ctrl+q")
            self.session.until(lambda: not self.session.fullscreen, 15)
            self.session.rest()

    def look(self, rest=True):
        rows = self.session.rest() if rest else self.session.text()
        return screen.Screen(rows, self.stage.cols)

    def press(self, *chords):
        self.session.press(*chords)
        return self.look()

    def calm(self, limit=9.0):
        deadline = time.monotonic() + limit
        seen = self.look()
        while seen.toasts(seen.front()) and time.monotonic() < deadline:
            time.sleep(0.25)
            seen = self.look(False)
        return seen

    def clear(self, limit=6):
        for _ in range(limit):
            seen = self.look()
            front = seen.front()
            if front is not None and not front.buttons and BACKLESS(front):
                return seen
            self.session.press("esc")
        return self.look()

    def palette(self):
        self.session.press("ctrl+g")
        self.session.until(lambda: self.look(False).front() is None or self.listed(self.look(False)), 5)
        return self.look()

    def listed(self, seen):
        box = None
        for top in range(1, min(4, len(seen.rows))):
            for left, cell in enumerate(seen.rows[top]):
                if cell not in screen.CORNERS:
                    continue
                _, low_left, low_right = screen.CORNERS[cell]
                for bottom in range(top + 1, len(seen.rows)):
                    if seen.rows[bottom][left] == low_left and low_right in seen.rows[bottom][left:]:
                        box = (top, left, left + seen.rows[bottom][left:].index(low_right))
                    if seen.rows[bottom][left] not in screen.SIDES:
                        break
                if box:
                    break
            if box:
                break
        rows, heading = [], ""
        if box is None:
            return rows
        top, left, right = box
        for index in range(top + 1, len(seen.rows)):
            row = seen.rows[index]
            if row[left] not in screen.SIDES:
                break
            text = "".join(cell or " " for cell in row[left + 1:right - 3])
            marked, words = text[2:3] == screen.NOTCH, text[3:]
            parts = [part for part in re.split(r"\s{2,}", words.strip()) if part]
            if not parts or not words[:1].strip():
                continue
            if len(parts) == 1 and not marked and parts[0] == parts[0].upper():
                heading = parts[0]
                continue
            key = ""
            if len(parts) > 1 and len(words.rstrip()) >= len(words) - 2 and re.fullmatch(CHORD, parts[-1]):
                key = parts.pop()
            rows.append((marked, heading, parts[0], " ".join(parts[1:]), key))
        return rows

    def marked(self):
        return [row for row in self.listed(self.look(False)) if row[0]]

    def commands(self):
        self.calm()
        opened = self.listed(self.palette())
        found, heading = [], ""
        for _ in range(1000):
            shown = self.listed(self.look(False))
            now = [row for row in shown if row[0]]
            if not now or (found and shown == opened):
                break
            entry = now[0][1:]
            entry = (entry[0] or heading, *entry[1:])
            heading = entry[0]
            if found and entry == found[-1]:
                break
            found.append(entry)
            self.session.press("down", pause=0)
            self.session.until(lambda: self.marked() not in ([], now), 1.0)
        self.session.press("esc")
        self.look()
        return found

    def slashes(self):
        self.calm()
        self.session.type("/")
        self.look()
        found, heading = [], ""

        def lit():
            seen = self.look(False)
            raw = self.stage.grab()
            rows = []
            for index, line in enumerate(seen.lines):
                named = re.match(r"^(\s*[%s]?\s+)(/[^\s]+|[A-Z][A-Z ]+?)[\s%s]*$" % (screen.SIDES, screen.SIDES), line)
                if named:
                    rows.append((index, len(named.group(1)), named.group(2)))
            shades = [self.stage.shade(raw, index, column - 1) for index, column, _ in rows]
            usual = max(set(shades), key=shades.count) if shades else None
            return [(rows[at], [name for _, _, name in rows[:at] if not name.startswith("/")]) for at, shade in enumerate(shades)
                    if shade != usual and rows[at][2].startswith("/")]

        for _ in range(2000):
            now = lit()
            if len(now) != 1:
                break
            (_, _, name), above = now[0]
            heading = above[-1] if above else heading
            if found and name == found[0][1]:
                break
            found.append((heading, name))
            self.session.press("down", pause=0)
            if not self.session.until(lambda: len(after := lit()) == 1 and after[0][0][2] != name, 0.8):
                break
        self.session.press("esc")
        self.session.press("ctrl+x", "A", "backspace")
        self.look()
        return found

    def slash(self, line):
        self.session.type(line)
        time.sleep(0.1)
        self.session.press("enter")
        return self.look()


def BACKLESS(front):
    return not front.buttons
