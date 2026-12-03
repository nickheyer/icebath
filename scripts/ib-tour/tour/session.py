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

SEAT = (Path(__file__).resolve().parent / "seat.py").read_text()

_BLINKS = re.compile(rb"\x1b\[([0135]?) q|\x1b\[\?12h")
_CUT = re.compile(rb"\x1b(?:\[[0-9;?]*(?: )?)?$")

ANSWER = 0.35

_MODES = re.compile(rb"\x1b\[(?:>(\d*)u|<(\d*)u|=(\d+);?(\d*)u|\?([\d;]+)([hl]))")


class Session:
    def __init__(self, stage, screen, machine):
        self.stage, self.screen, self.machine = stage, screen, machine
        self.master = -1
        self.child = None
        self._pump = None
        self._wake = os.pipe()
        self._lock = threading.Lock()
        self.wrote = time.monotonic()
        self.sent = 0.0
        self.written = 0
        self._kitty = []
        self.modes = set()
        self._tail = b""
        self._held = b""

    def start(self, argv=("/bin/bash",), **env):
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
            raise RuntimeError(" ".join(argv))
        self.master = fds[0]
        self._pump = threading.Thread(target=self._run, daemon=True)
        self._pump.start()

    def _run(self):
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
        scanned = self._tail + data
        for match in _MODES.finditer(scanned):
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

    @property
    def kitty(self):
        return bool(self._kitty and self._kitty[-1])

    @property
    def fullscreen(self):
        return 1049 in self.modes

    def resize(self, cols=None, rows=None):
        cols, rows = cols or self.stage.cols, rows or self.stage.rows
        self.stage.fit(cols, rows)
        wide, high = self.stage.width // self.stage.cols, self.stage.height // self.stage.rows
        fcntl.ioctl(self.master, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, cols * wide, rows * high))

    def send(self, data):
        with self._lock:
            self.sent = time.monotonic()
        _write(self.master, data)

    def _waiting(self, quiet):
        now = time.monotonic()
        with self._lock:
            return now - self.wrote < quiet or (self.wrote < self.sent and now - self.sent < ANSWER)

    def press(self, *chords, pause=0.03):
        for chord in chords:
            self.send(keys.encode(chord, self.kitty))
            time.sleep(pause)

    def type(self, text, pause=0.004):
        for character in text:
            self.send(character.encode())
            time.sleep(pause)

    def paste(self, text):
        if 2004 in self.modes:
            self.send(b"\x1b[200~" + text.encode() + b"\x1b[201~")
        else:
            self.send(text.encode())

    def click(self, column, row, button=0):
        self.send(keys.mouse(button, column, row))
        time.sleep(0.03)
        self.send(keys.mouse(button, column, row, pressed=False))

    def hover(self, column, row):
        self.send(keys.mouse(3, column, row, motion=True))

    def wheel(self, column, row, down=True, steps=1):
        for _ in range(steps):
            self.send(keys.mouse(65 if down else 64, column, row))
            time.sleep(0.02)

    def text(self):
        return self.stage.text(self.screen)

    def settle(self, quiet=0.12, timeout=8.0):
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
        seek = re.compile(pattern)
        deadline = time.monotonic() + timeout
        while True:
            found = seek.search("\n".join(self.text()))
            if found or time.monotonic() >= deadline:
                return found
            time.sleep(0.05)

    def until(self, test, timeout=10.0):
        deadline = time.monotonic() + timeout
        while True:
            said = test()
            if said or time.monotonic() >= deadline:
                return said
            time.sleep(0.03)


def _write(fd, data):
    view = memoryview(data)
    while view:
        try:
            view = view[os.write(fd, view):]
        except BlockingIOError:
            select.select([], [fd], [], 1)
