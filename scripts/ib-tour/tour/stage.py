"""The screen of the tour: a display of its own with one terminal window filling it. The window holds one terminal for every shell the tour
runs, one of them in front, as a person keeps tabs; the tour writes to each as the program in it, reads its text, and photographs the
display."""

import fcntl
import json
import mmap
import os
import secrets
import shlex
import shutil
import socket
import struct
import subprocess
import sys
import termios
import time
from dataclasses import dataclass
from pathlib import Path

from . import png, x11

HERE = Path(__file__).resolve().parent
ASSETS = HERE.parent / "terminal"

# Fonts the terminal is set in, the first one this computer has: each draws the borders, blocks and symbols the app is made of
FONTS = ("JetBrainsMono Nerd Font Mono", "JetBrainsMono Nerd Font", "JetBrains Mono", "Hack Nerd Font Mono", "Hack", "DejaVu Sans Mono")
# The size at which a cell of the first font is 8 by 18 pixels, so 240 columns and 60 rows fill 1920 by 1080 with nothing left over
FONT_SIZE = 10.5

# Programs the stage starts, each with the package that brings it
NEEDS = {"Xvfb": "xorg-server-xvfb", "konsole": "konsole", "dbus-run-session": "dbus", "busctl": "systemd", "fc-list": "fontconfig"}


class StageError(RuntimeError):
    pass


def font():
    """The first of the tour's fonts this computer has, else whatever it calls monospace."""
    listed = subprocess.run(["fc-list", ":", "family"], capture_output=True, text=True).stdout
    families = {name.strip() for line in listed.splitlines() for name in line.split(",")}
    for family in FONTS:
        if family in families:
            return family
    return "monospace"


@dataclass
class Screen:
    """One terminal of the window: the file the tour writes what it shows to and reads what it answers from, and what the window calls it."""
    tty: int
    path: str
    number: int


class Stage:
    """A display with one terminal window over all of it."""

    def __init__(self, work, width=1920, height=1080):
        self.work = Path(work)
        self.width, self.height = width, height
        self.screens = []
        # Columns and rows of the terminal once the window fills the display
        self.cols = self.rows = 0
        self._xvfb = self._konsole = self._listener = self._frame = None
        self._links = []
        self._bus = self._service = self._window = self._version = ""
        self._display = None
        self._offset = 0

    # Starting and stopping

    def start(self):
        """Starts the display and the window, and returns the first terminal of the window."""
        if self.work.exists():
            shutil.rmtree(self.work)
        for part in ("fb", "config", "data/konsole", "cache", "state", "run", "home"):
            (self.work / part).mkdir(parents=True)
        (self.work / "run").chmod(0o700)
        cookie = secrets.token_bytes(16)
        authority = self.work / "xauthority"
        x11.write_authority(authority, cookie)
        number = self._serve(authority)
        self._display = (number, cookie)
        self._frame_open()
        first = self._open_window(number, authority)
        self._fill(first, number, cookie)
        return first

    def _serve(self, authority):
        """Starts the display and returns the number it took."""
        read, write = os.pipe()
        log = open(self.work / "xvfb.log", "wb")
        self._xvfb = subprocess.Popen(
            ["Xvfb", "-displayfd", str(write), "-screen", "0", f"{self.width}x{self.height}x24", "-fbdir", str(self.work / "fb"),
             "-auth", str(authority), "-nolisten", "tcp", "-nocursor", "-noreset", "-dpi", "96"],
            pass_fds=[write], stdin=subprocess.DEVNULL, stdout=log, stderr=log, start_new_session=True)
        os.close(write)
        (self.work / "xvfb.pid").write_text(str(self._xvfb.pid))
        said = b""
        deadline = time.monotonic() + 20
        os.set_blocking(read, False)
        while not said.endswith(b"\n"):
            if self._xvfb.poll() is not None or time.monotonic() > deadline:
                os.close(read)
                raise StageError(f"The display did not start. Its log is {self.work / 'xvfb.log'}.")
            try:
                said += os.read(read, 64)
            except BlockingIOError:
                time.sleep(0.02)
        os.close(read)
        return int(said)

    def _frame_open(self):
        """Opens the picture the display keeps of its screen in a file, which a photograph is a copy of."""
        path = self.work / "fb" / "Xvfb_screen0"
        deadline = time.monotonic() + 10
        while not path.exists() or path.stat().st_size < 100:
            if time.monotonic() > deadline:
                raise StageError("The display keeps no picture of its screen.")
            time.sleep(0.02)
        with open(path, "rb") as held:
            self._frame = mmap.mmap(held.fileno(), 0, access=mmap.ACCESS_READ)
        head = struct.unpack(">25I", self._frame[:100])
        # The header of the dump, then its color table, then the rows, four bytes a pixel: blue, green, red and one unused
        self._offset = head[0] + head[19] * 12
        if (head[4], head[5], head[11], head[12]) != (self.width, self.height, 32, self.width * 4) or head[7] != 0:
            raise StageError("The display keeps its screen in a form the tour does not read.")

    def _open_window(self, number, authority):
        """Starts the terminal window on the display, on a message bus and settings of its own. Every terminal it opens runs the bridge,
        which hands that terminal to the tour; the first one is returned."""
        path = str(self.work / "bridge.sock")
        bridge = shlex.join([sys.executable, str(HERE / "bridge.py"), path])
        profile = (ASSETS / "Tour.profile").read_text()
        for mark, value in (("@FONT@", font()), ("@SIZE@", str(FONT_SIZE)), ("@COMMAND@", bridge)):
            profile = profile.replace(mark, value)
        (self.work / "data/konsole/Tour.profile").write_text(profile)
        shutil.copy(ASSETS / "Tour.colorscheme", self.work / "data/konsole/Tour.colorscheme")
        shutil.copy(ASSETS / "konsolerc", self.work / "config/konsolerc")
        self._listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self._listener.bind(path)
        self._listener.listen(8)
        self._listener.settimeout(30)
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(self.work / "home"), "LANG": "C.UTF-8",
            "DISPLAY": f":{number}", "XAUTHORITY": str(authority), "QT_QPA_PLATFORM": "xcb", "QT_SCALE_FACTOR": "1",
            "QT_AUTO_SCREEN_SCALE_FACTOR": "0", "QT_FONT_DPI": "96", "QT_STYLE_OVERRIDE": "Fusion",
            "XDG_CONFIG_HOME": str(self.work / "config"), "XDG_DATA_HOME": str(self.work / "data"),
            "XDG_CACHE_HOME": str(self.work / "cache"), "XDG_STATE_HOME": str(self.work / "state"),
            "XDG_RUNTIME_DIR": str(self.work / "run"),
        }
        log = open(self.work / "konsole.log", "wb")
        self._konsole = subprocess.Popen(
            ["dbus-run-session", "--", "konsole", "--separate", "--nofork", "--hide-menubar", "--hide-tabbar", "--notransparency",
             "--geometry", f"{self.width}x{self.height}+0+0"],
            env=env, cwd=self.work / "home", stdin=subprocess.DEVNULL, stdout=log, stderr=log, start_new_session=True)
        (self.work / "konsole.pid").write_text(str(self._konsole.pid))
        return self._accept()

    def _accept(self):
        """Takes the terminal the window just opened from its bridge."""
        try:
            link, _ = self._listener.accept()
        except TimeoutError:
            raise StageError(f"The terminal window opened no terminal. Its log is {self.work / 'konsole.log'}.") from None
        link.settimeout(10)
        hello, fds, _, _ = socket.recv_fds(link, 65536, 1)
        if not fds:
            raise StageError("The terminal window handed no terminal over.")
        said = json.loads(hello)
        self._bus = said["DBUS_SESSION_BUS_ADDRESS"].split(",")[0]
        self._service, self._window, self._version = said["KONSOLE_DBUS_SERVICE"], said["KONSOLE_DBUS_WINDOW"], said["KONSOLE_VERSION"]
        path = said["KONSOLE_DBUS_SESSION"]
        screen = Screen(tty=fds[0], path=path, number=int(path.rsplit("/", 1)[1]))
        self.screens.append(screen)
        self._links.append(link)
        return screen

    def _fill(self, screen, number, cookie):
        """Has the terminal fill the display: its toolbars taken away, the keyboard given to it, and its size waited on until it rests."""
        main = "/konsole/MainWindow_1"
        bars = self._call(main, "org.freedesktop.DBus.Properties", "Get", "ss", "org.kde.konsole.KXmlGuiWindow", "toolBars")
        for bar in bars[0]["data"]:
            self._call(main, "org.kde.konsole.KXmlGuiWindow", "setToolBarVisible", "sb", bar, "false")
        deadline = time.monotonic() + 15
        while not x11.focus_largest(number, cookie):
            if time.monotonic() > deadline:
                raise StageError("The terminal window never showed on the display.")
            time.sleep(0.05)
        last, since = None, time.monotonic()
        while time.monotonic() - since < 0.4:
            size = self.size(screen)
            if size != last:
                last, since = size, time.monotonic()
            if time.monotonic() > deadline:
                raise StageError("The terminal window did not come to rest.")
            time.sleep(0.03)
        rows, cols, wide, high = last
        if not rows or not cols or wide < self.width - 2 * (wide // cols) or high < self.height - 2 * (high // rows):
            raise StageError(f"The terminal fills {wide}x{high} of the {self.width}x{self.height} display.")
        self.rows, self.cols = rows, cols

    def stop(self):
        for close in ([link.close for link in self._links] + [lambda fd=screen.tty: os.close(fd) for screen in self.screens]
                      + [lambda: self._listener.close(), lambda: self._frame.close()]):
            try:
                close()
            except (AttributeError, OSError, ValueError):
                pass
        self.screens, self._links = [], []
        for process in (self._konsole, self._xvfb):
            if process is None:
                continue
            # Each was started as the leader of a group of its own, so what it started ends with it
            try:
                os.killpg(process.pid, 15)
                process.wait(5)
            except (ProcessLookupError, PermissionError):
                pass
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, 9)
                process.wait()
        self._konsole = self._xvfb = None

    # The terminals of the window

    def open(self):
        """Opens another terminal in the window, as a new tab, and returns it. It is in front from then on."""
        self._call(self._window, "org.kde.konsole.Window", "newSession")
        screen = self._accept()
        self._rest(screen)
        return screen

    def shut(self, screen):
        """Closes a terminal of the window that was opened beside the first."""
        index = self.screens.index(screen)
        self._links.pop(index).close()
        os.close(self.screens.pop(index).tty)
        self.show(self.screens[0])

    def show(self, screen):
        """Brings the terminal to the front of the window."""
        self._call(self._window, "org.kde.konsole.Window", "setCurrentSession", "i", str(screen.number))
        self._rest(screen)

    def _rest(self, screen):
        """Waits until the terminal has the size of the window."""
        deadline = time.monotonic() + 10
        while self.size(screen)[:2] != self.size(self.screens[0])[:2] and time.monotonic() < deadline:
            time.sleep(0.02)

    def fit(self, cols=None, rows=None):
        """Gives the window the size of a terminal of that many columns and rows, at the top left of the display, as a person who
        drags it smaller does; the whole display again when told no size. The display keeps its size, so a screenshot shows the
        smaller window on it."""
        cols, rows = cols or self.cols, rows or self.rows
        x11.resize_largest(*self._display, cols * (self.width // self.cols), rows * (self.height // self.rows))
        deadline = time.monotonic() + 10
        while self.size(self.screens[0])[:2] != (rows, cols):
            if time.monotonic() > deadline:
                raise StageError(f"The terminal did not take the size of {cols} columns by {rows} rows.")
            time.sleep(0.02)

    def clear(self, screen):
        """Wipes the terminal, as a window just opened is."""
        os.write(screen.tty, b"\x1bc")

    def identity(self):
        """What the window tells the programs it runs of itself in their environment, which a program names its terminal by."""
        return {"TERM": "xterm-256color", "COLORTERM": "truecolor", "KONSOLE_VERSION": self._version}

    def size(self, screen):
        """Rows and columns of the terminal, and its width and height in pixels."""
        return struct.unpack("HHHH", fcntl.ioctl(screen.tty, termios.TIOCGWINSZ, b"\0" * 8))

    def text(self, screen):
        """The rows of text the terminal shows."""
        rows = self._call(screen.path, "org.kde.konsole.Session", "getAllDisplayedTextList", "b", "false")
        return rows[0]

    # The display

    def grab(self):
        """The display as it is drawn now: its rows of pixels, four bytes each."""
        return self._frame[self._offset : self._offset + self.width * self.height * 4]

    def shade(self, raw, row, column):
        """Color the cell is filled with in a display grabbed, as (red, green, blue): its corner, which no letter reaches."""
        at = ((row * (self.height // self.rows)) * self.width + column * (self.width // self.cols)) * 4
        return raw[at + 2], raw[at + 1], raw[at]

    def pixels(self, raw):
        """A display grabbed as its rows of red, green and blue bytes."""
        rgb = bytearray(self.width * self.height * 3)
        rgb[0::3], rgb[1::3], rgb[2::3] = raw[2::4], raw[1::4], raw[0::4]
        return bytes(rgb)

    def encode(self, raw):
        """The PNG of a display grabbed."""
        return png.encode(self.pixels(raw), self.width, self.height)

    def _call(self, path, interface, method, signature="", *arguments):
        """Calls a method of the terminal window over its message bus and returns what it answered."""
        words = [signature, *arguments] if signature else []
        done = subprocess.run(["busctl", f"--address={self._bus}", "--json=short", "call", self._service, path, interface, method, *words],
                              capture_output=True, text=True)
        if done.returncode != 0:
            raise StageError(f"The terminal window did not take {method}: {done.stderr.strip()}")
        return json.loads(done.stdout)["data"] if done.stdout.strip() else []
