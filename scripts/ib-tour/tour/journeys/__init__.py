"""The journeys of the tour: what a person does with icebath from start to end, each written out as the keys they press and the screens
worth a photograph on the way. Where the explorer finds every view by walking, a journey shows what takes intent: installing icebath,
its first run, a chat with an agent that answers, the server, removing it again.

A journey is a function that takes the trip it is on. It says where it starts from: a machine nobody has used, or one of the homes the
tour keeps. One that leaves a home for the others to start from says which."""

import importlib
import pkgutil
import re
from dataclasses import dataclass

from .. import screen
from ..catalog import Shot

JOURNEYS = []


@dataclass
class Journey:
    name: str
    run: object
    # Section of the catalog its photographs go under
    section: str
    # Home it starts from, None for a machine nobody has used, and whether the app is started for it
    base: str = None
    started: bool = True
    # Home it leaves for the journeys and the explorer that start from that one
    keeps: str = None
    # The account of the machine it starts on is root rather than a person's, for a journey that starts on a machine nobody has used
    root: bool = False


def journey(name, section, base=None, started=True, keeps=None, root=False):
    def register(run):
        JOURNEYS.append(Journey(name, run, section, base, started, keeps, root))
        return run
    return register


def load():
    """Reads every journey of this folder, in the order of their files."""
    for module in sorted(pkgutil.iter_modules(__path__), key=lambda found: found.name):
        importlib.import_module(f"{__name__}.{module.name}")
    return JOURNEYS


class Trip:
    """One journey under way: the world it happens in, and the photographs it takes, each under the steps taken so far."""

    def __init__(self, world, catalog, journey, log, mock=None):
        self.world, self.catalog, self.journey, self.log, self.mock = world, catalog, journey, log, mock
        self.app = world.app
        self.steps = []
        self.taken = 0
        self.others = []

    @property
    def session(self):
        return self.app.session

    def shot(self, name, title=None, calm=False):
        """Photographs the screen as it rests, under the name."""
        if calm:
            self.app.calm()
        raw = self.session.settle()
        lines = self.session.text()
        self.taken += 1
        path = (self.journey.section, self.journey.name, f"{self.taken:03d} {name}")
        self.catalog.add(self.world.stage, raw, Shot(path, title or name, list(self.steps), lines))
        self.steps = []

    def did(self, said):
        self.steps.append(said)

    # At the shell

    def run(self, line, wait=None, timeout=180):
        """Types a command line at the shell and waits for the prompt after it, or for the text given."""
        self.did(f"$ {line}")
        if wait:
            self.session.type(line)
            self.session.press("enter")
            self.session.wait(wait, timeout)
            return self.app.look()
        return self.app.run(line, timeout=timeout)

    def clear(self):
        """Clears the terminal, as a person does between two things."""
        self.app.run("clear")

    # In the app

    def start(self, command="icebath"):
        self.did(f"$ {command}")
        return self.app.start(command)

    def settled(self, limit=1500):
        """Waits for a first start to say in the chat all it says by itself, some seconds and some minutes after it began: what its
        security audit found, and that the programs the features use are there. The photographs after it show the chat the same in
        every run, whenever those came; one taken as the app opens shows it before either."""
        self.session.wait(r"The security audit found", 60)
        self.session.wait(r"installed the programs its features use|could not be installed", limit)
        self.session.rest(quiet=0.8)
        self.did("wait for the first start to say what it did by itself")

    def press(self, *chords):
        self.did(" ".join(chords))
        return self.app.press(*chords)

    def type(self, text):
        self.did(f"type {text}")
        self.session.type(text)
        return self.app.look()

    def slash(self, line):
        self.did(line)
        return self.app.slash(line)

    def command(self, title, detail=None):
        """Runs a command of the palette by its title, and by what it says of itself where two share a title; whether the palette
        listed it."""
        self.app.calm()
        self.app.palette()
        self.session.type(title)
        self.app.look()
        for _ in range(40):
            now = self.app.marked()
            if now and now[0][2] == title and (detail is None or now[0][3].startswith(detail)):
                self.did(f"palette: {title}")
                self.app.press("enter")
                return True
            self.session.press("down", pause=0)
            if not self.session.until(lambda: self.app.marked() not in ([], now), 0.6):
                break
        self.session.press("esc")
        self.app.look()
        self.log(f"{self.journey.name}: the palette lists no {title}")
        return False

    def wipe(self):
        """Empties the prompt of the chat in front."""
        self.session.press("ctrl+shift+a", "backspace")
        self.app.look()

    def row(self, name):
        """Moves the marker of the list in front onto the row whose name starts with the words, and returns whether it got there."""
        self.session.press("home")
        self.app.look()
        for _ in range(400):
            front = self.app.look(False).front()
            chosen = front.selected() if front else None
            if chosen and re.sub(r"^\W+", "", chosen[2]).startswith(name):
                self.did(f"select {name}")
                return True
            self.session.press("down", pause=0)
            if not self.session.until(lambda: self.chosen() not in (None, chosen), 0.4):
                break
        self.log(f"{self.journey.name}: no row {name}")
        return False

    def chosen(self):
        """The row the keys act on in the view in front, None when it marks none, as between two frames."""
        front = self.app.look(False).front()
        return front.selected() if front else None

    def wait(self, pattern, timeout=30):
        return self.session.wait(pattern, timeout)

    def ask(self, message, until=None, timeout=60):
        """Sends the agent a message and waits for its reply to end, or for the text given to show."""
        self.did(f"send: {message}")
        self.session.type(message)
        self.session.press("enter")
        if until:
            self.session.wait(until, timeout)
        else:
            # A reply that ended leaves a line that says how long it took and what it cost under it
            self.session.until(lambda: self.replied(message), timeout)
        return self.app.look()

    def replied(self, message):
        text = "\n".join(self.session.text())
        at = text.rfind(message[:60])
        return at >= 0 and re.search(r"⋯ [\d.]+ ?(?:ms|s|m)\b.*tokens", text[at:]) is not None

    def terminal(self):
        """Opens another terminal on the same machine, as a second tab of the terminal window, and returns the shell in it."""
        from ..app import App
        other = App(self.world.stage, self.world.machine, self.world.stage.open())
        other.open()
        self.others.append(other)
        return other

    def show(self, app):
        """Brings the terminal of the shell to the front, the one photographs are taken of from then on."""
        self.world.stage.show(app._screen)
        self.app = app

    def end(self):
        """Closes the terminals the journey opened beside its first."""
        self.show(self.world.app)
        for other in self.others:
            other.close()
            self.world.stage.shut(other._screen)
        self.others = []

    def front(self):
        return self.app.look().front()

    def has(self, pattern):
        return bool(re.search(pattern, "\n".join(self.session.text())))
