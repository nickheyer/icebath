"""A terminal session of the tour: a shell inside the machine on a terminal of its own, with everything it writes shown on a screen of the
stage and everything that screen answers handed back, the tour typing in between as a person at the keyboard would."""

import fcntl
import hashlib
import os
import re
import select
import socket
import struct
import subprocess
import sys
import termios
import threading
import time
from pathlib import Path

from . import keys

# The program that opens the terminal of a session inside the machine, handed to the machine's Python as text: nothing of the tour is on
# the machine's disk
SEAT = (Path(__file__).resolve().parent / "seat.py").read_text()

# What a program writes to have the cursor of the terminal blink: the shape it asks for, where the blinking ones are odd or none, and
# the mode that blinks it. The screen is shown these as their steady counterparts, so a photograph does not depend on the moment of it
_BLINKS = re.compile(rb"\x1b\[([0135]?) q|\x1b\[\?12h")
# An escape sequence the bytes end in the middle of, which is held back until the rest of it is read
_CUT = re.compile(rb"\x1b(?:\[[0-9;?]*(?: )?)?$")

# How long a program is given to begin answering what it was sent, before the screen is taken to stay as it is
ANSWER = 0.35

# What a program writes to turn the kitty keyboard protocol on or off, to take or leave the other screen, and to follow or leave the mouse
_MODES = re.compile(rb"\x1b\[(?:>(\d*)u|<(\d*)u|=(\d+);?(\d*)u|\?([\d;]+)([hl]))")


class Session:
    """One shell of the machine shown on one screen of the stage."""

    def __init__(self, stage, screen, machine):
        self.stage, self.screen, self.machine = stage, screen, machine
        self.master = -1
        self.child = None
        self._pump = None
        self._wake = os.pipe()
        self._lock = threading.Lock()
        # When the program last wrote, how much it has written, and the modes it has the terminal in
        self.wrote = time.monotonic()
        self.sent = 0.0
        self.written = 0
        self._kitty = []
        self.modes = set()
        self._tail = b""
        self._held = b""

    def start(self, argv=("/bin/bash",), **env):
        """Starts the program on a terminal of the machine the size of the screen, as a terminal window starts a shell: the terminal is
        opened inside the machine, by the seat, which hands its other end out."""
        ours, theirs = socket.socketpair()
        size = [str(part) for part in self.stage.size(self.screen)]
        seat = [sys.executable, "-c", SEAT, str(theirs.fileno()), *size, *argv]
        self.child = subprocess.Popen(self.machine.command(seat), env=self.machine.env(**self.stage.identity(), **env),
                                      stdin=subprocess.DEVNULL, pass_fds=[theirs.fileno()])
        theirs.close()
        ours.settimeout(15)
        _, fds, _, _ = socket.recv_fds(ours, 16, 1)
        ours.close()
        if not fds:
            raise RuntimeError("The machine opened no terminal for the session.")
        self.master = fds[0]
        self._pump = threading.Thread(target=self._run, daemon=True)
        self._pump.start()

    def _run(self):
        """Carries what the program writes to the screen and what the screen answers back to the program, until either is gone."""
        screen = self.screen.tty
        while True:
            try:
                ready, _, _ = select.select([self.master, screen, self._wake[0]], [], [])
            except (OSError, ValueError):
                return
            if self._wake[0] in ready:
                return
            try:
                if self.master in ready:
                    data = os.read(self.master, 1 << 16)
                    if not data:
                        return
                    self._note(data)
                    _write(screen, self._steady(data))
                if screen in ready:
                    data = os.read(screen, 1 << 16)
                    if not data:
                        return
                    _write(self.master, data)
            except OSError:
                return

    def _steady(self, data):
        """What the program wrote as the screen is shown it: a cursor asked to blink stands still."""
        data = self._held + data
        cut = _CUT.search(data)
        self._held = data[cut.start():] if cut else b""
        if cut:
            data = data[:cut.start()]

        def still(found):
            if found.group(0).endswith(b"h"):
                return b"\x1b[?12l"
            return b"\x1b[%d q" % {b"": 2, b"0": 2, b"1": 2, b"3": 4, b"5": 6}[found.group(1)]
        return _BLINKS.sub(still, data)

    def _note(self, data):
        """Keeps what the program just wrote says of the modes it has the terminal in, and when it wrote."""
        scanned = self._tail + data
        for match in _MODES.finditer(scanned):
            # What ended within the bytes kept from the last time was read then
            if match.end() <= len(self._tail):
                continue
            push, pop, flags, _, private, switch = match.groups()
            if push is not None:
                self._kitty.append(int(push or 0))
            elif pop is not None:
                del self._kitty[-int(pop or 1):]
            elif flags is not None:
                self._kitty[-1:] = [int(flags)]
            else:
                for number in private.split(b";"):
                    (self.modes.add if switch == b"h" else self.modes.discard)(int(number or 0))
        self._tail = scanned[-24:]
        with self._lock:
            self.wrote = time.monotonic()
            self.written += len(data)

    def stop(self):
        """Ends the session: its terminal hangs up, which ends the shell and what it runs in front."""
        os.write(self._wake[1], b"x")
        if self._pump is not None:
            self._pump.join(3)
        for fd in (self.master, *self._wake):
            try:
                os.close(fd)
            except OSError:
                pass
        self.master = -1
        if self.child is not None:
            try:
                self.child.wait(5)
            except subprocess.TimeoutExpired:
                self.child.kill()
                self.child.wait()

    # Typing

    @property
    def kitty(self):
        """Whether the program in front asked for the kitty keyboard protocol."""
        return bool(self._kitty and self._kitty[-1])

    @property
    def fullscreen(self):
        """Whether the program in front took the other screen of the terminal, as an app that draws the whole window does."""
        return 1049 in self.modes

    def resize(self, cols=None, rows=None):
        """Has the window of the stage take the size of a terminal of that many columns and rows, and tells the program of it as a
        terminal tells the program it runs; the whole display again when told no size."""
        cols, rows = cols or self.stage.cols, rows or self.stage.rows
        self.stage.fit(cols, rows)
        wide, high = self.stage.width // self.stage.cols, self.stage.height // self.stage.rows
        fcntl.ioctl(self.master, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, cols * wide, rows * high))

    def send(self, data):
        with self._lock:
            self.sent = time.monotonic()
        _write(self.master, data)

    def _waiting(self, quiet):
        """Whether the screen may still change: the program wrote a moment ago, or has not written since it was last sent something
        and may yet answer it."""
        now = time.monotonic()
        with self._lock:
            return now - self.wrote < quiet or (self.wrote < self.sent and now - self.sent < ANSWER)

    def press(self, *chords, pause=0.03):
        """Presses each chord, such as enter, ctrl+x or alt+shift+o, one after another."""
        for chord in chords:
            self.send(keys.encode(chord, self.kitty))
            time.sleep(pause)

    def type(self, text, pause=0.004):
        """Types the text a character at a time."""
        for character in text:
            self.send(character.encode())
            time.sleep(pause)

    def paste(self, text):
        """Pastes the text, as a terminal hands a paste to a program that asked to be told of them."""
        if 2004 in self.modes:
            self.send(b"\x1b[200~" + text.encode() + b"\x1b[201~")
        else:
            self.send(text.encode())

    def click(self, column, row, button=0):
        """Clicks a cell, both counted from one."""
        self.send(keys.mouse(button, column, row))
        time.sleep(0.03)
        self.send(keys.mouse(button, column, row, pressed=False))

    def hover(self, column, row):
        """Moves the pointer onto a cell with no button held."""
        self.send(keys.mouse(3, column, row, motion=True))

    def wheel(self, column, row, down=True, steps=1):
        """Turns the wheel over a cell."""
        for _ in range(steps):
            self.send(keys.mouse(65 if down else 64, column, row))
            time.sleep(0.02)

    # Looking

    def text(self):
        """Rows of text the screen shows."""
        return self.stage.text(self.screen)

    def settle(self, quiet=0.12, timeout=8.0):
        """Waits until the program stopped writing and the screen stopped changing, and returns the screen as it rests: its pixels. A screen
        that never rests, such as one with a spinner turning, is returned as it is once the time is up."""
        deadline = time.monotonic() + timeout
        before = None
        while True:
            if self._waiting(quiet) and time.monotonic() < deadline:
                time.sleep(0.02)
                before = None
                continue
            raw = self.stage.grab()
            mark = hashlib.blake2b(raw, digest_size=16).digest()
            if mark == before or time.monotonic() >= deadline:
                return raw
            before = mark
            time.sleep(0.06)

    def rest(self, quiet=0.1, timeout=6.0):
        """Waits until the program stopped writing and the text of the screen stopped changing, and returns that text. Quicker than
        settle, which waits on the pixels too: what a step of the tour reads the screen with, where settle is what it photographs with."""
        deadline = time.monotonic() + timeout
        before = None
        while True:
            if self._waiting(quiet) and time.monotonic() < deadline:
                time.sleep(0.02)
                before = None
                continue
            rows = self.text()
            if rows == before or time.monotonic() >= deadline:
                return rows
            before = rows
            time.sleep(0.03)

    def wait(self, pattern, timeout=30.0):
        """Waits until the screen shows text matching the pattern, and returns the match; None once the time is up."""
        seek = re.compile(pattern)
        deadline = time.monotonic() + timeout
        while True:
            found = seek.search("\n".join(self.text()))
            if found or time.monotonic() >= deadline:
                return found
            time.sleep(0.05)

    def until(self, test, timeout=10.0):
        """Waits until the test of the session says yes, and returns what it said; what it said last once the time is up."""
        deadline = time.monotonic() + timeout
        while True:
            said = test()
            if said or time.monotonic() >= deadline:
                return said
            time.sleep(0.03)


def _write(fd, data):
    """Writes all of the data, waiting where the reader has not caught up."""
    view = memoryview(data)
    while view:
        try:
            view = view[os.write(fd, view):]
        except BlockingIOError:
            select.select([], [fd], [], 1)
