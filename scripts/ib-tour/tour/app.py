"""icebath as the tour drives it: a shell of a machine on a screen of the stage, the app started in it, and the few moves every part of
the tour makes: looking at the screen, pressing keys and waiting for what they do, opening the command palette, typing a slash command,
and starting over from a home kept earlier."""

import re
import time

from . import screen
from .session import Session

PROMPT = r"\[\w+@\w+ [^\]]*\][$#] $"


class Lost(RuntimeError):
    """The app is not where the tour expected it."""


class App:
    """One window of icebath in one shell."""

    def __init__(self, stage, machine, first=None):
        self.stage, self.machine = stage, machine
        self.session = None
        self._screen = first or stage.screens[0]

    # The shell

    def open(self, **env):
        """Opens the shell the app is started from, as a terminal window opens one."""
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
        """The last line of the screen that says something."""
        for line in reversed(self.session.text()):
            if line.strip():
                return line.rstrip() + " "
        return ""

    def run(self, line, wait=PROMPT, timeout=120):
        """Types a command line into the shell and waits for the prompt after it, or for what the caller waits on instead."""
        self.session.type(line)
        self.session.press("enter")
        time.sleep(0.15)
        if wait:
            self.session.until(lambda: re.search(wait, self.tail()), timeout)
        return self.look()

    # The app

    def start(self, command="icebath"):
        """Starts the app from the shell and waits until it drew its window and what it opens by itself as it starts, such as the first
        run, had the time to show."""
        self.session.type(command)
        self.session.press("enter")
        if not self.session.until(lambda: self.session.fullscreen, 30):
            raise Lost(f"{command} did not open the app.")
        self.session.until(lambda: self.look(False).front() is not None, 20)
        self.session.rest(quiet=0.9, timeout=20)
        return self.look()

    @property
    def running(self):
        return self.session is not None and self.session.fullscreen

    def quit(self):
        """Quits the app with its key and waits for the shell."""
        if self.running:
            self.session.press("ctrl+q")
            self.session.until(lambda: not self.session.fullscreen, 15)
            self.session.rest()

    def look(self, rest=True):
        """The screen as it stands, waited on until it rests unless told not to."""
        rows = self.session.rest() if rest else self.session.text()
        return screen.Screen(rows, self.stage.cols)

    def press(self, *chords):
        """Presses the chords and returns the screen once it rests."""
        self.session.press(*chords)
        return self.look()

    def calm(self, limit=9.0):
        """Waits for the toasts on the screen to go, so what is done next is not read or photographed through one of an earlier step."""
        deadline = time.monotonic() + limit
        seen = self.look()
        while seen.toasts(seen.front()) and time.monotonic() < deadline:
            time.sleep(0.25)
            seen = self.look(False)
        return seen

    def clear(self, limit=6):
        """Closes whatever stands over the windows, a dialog or the palette, until a window is in front again."""
        for _ in range(limit):
            seen = self.look()
            front = seen.front()
            if front is not None and not front.buttons and BACKLESS(front):
                return seen
            self.session.press("esc")
        return self.look()

    # The command palette

    def palette(self):
        """Opens the command palette and returns its screen."""
        self.session.press("alt+space")
        self.session.until(lambda: self.look(False).front() is None or self.listed(self.look(False)), 5)
        return self.look()

    def listed(self, seen):
        """Rows of the open palette, in the order shown: (whether the marker is on it, heading it stands under, title, detail, key)."""
        box = None
        for top in range(1, min(4, len(seen.rows))):
            for left, cell in enumerate(seen.rows[top]):
                if cell not in screen.CORNERS:
                    continue
                # The box is read by its bottom edge, which no toast lies over as one may over its top right corner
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
            # The last columns inside the box are its scrollbar
            text = "".join(cell or " " for cell in row[left + 1:right - 3])
            marked, words = text[2:3] == screen.NOTCH, text[3:]
            parts = [part for part in re.split(r"\s{2,}", words.strip()) if part]
            if not parts or not words[:1].strip():
                continue
            if len(parts) == 1 and not marked and parts[0] == parts[0].upper():
                heading = parts[0]
                continue
            key = ""
            if len(parts) > 1 and len(words.rstrip()) >= len(words) - 2 and re.fullmatch(r"(?:(?:ctrl|alt|shift|super)\+)*\S{1,9}", parts[-1]):
                key = parts.pop()
            rows.append((marked, heading, parts[0], " ".join(parts[1:]), key))
        return rows

    def marked(self):
        """The row of the open palette the marker is on, as a list of that one row; empty between two frames, when it is on none."""
        return [row for row in self.listed(self.look(False)) if row[0]]

    def commands(self):
        """Every command the palette lists, in its order, as (heading, title, detail, key): read by walking the palette to its end."""
        self.calm()
        opened = self.listed(self.palette())
        found, heading = [], ""
        for _ in range(1000):
            shown = self.listed(self.look(False))
            now = [row for row in shown if row[0]]
            # A list that turns round at its end shows again what it opened with
            if not now or (found and shown == opened):
                break
            entry = now[0][1:]
            # The heading of a row scrolled to the top of the list is off the screen, and is the one of the row before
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
        """Every slash command the prompt of the chat in front completes, in the order listed, as (heading, name): read by typing a
        slash and walking the list it opens. The list marks its row by color alone, which is read off the display."""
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
        self.session.press("ctrl+shift+a", "backspace")
        self.look()
        return found

    def slash(self, line):
        """Types a slash command into the chat in front and sends it."""
        self.session.type(line)
        time.sleep(0.1)
        self.session.press("enter")
        return self.look()


def BACKLESS(front):
    """Whether the frame in front is a window of the stage rather than a dialog over it: a dialog shows a way out among its buttons."""
    return not front.buttons
