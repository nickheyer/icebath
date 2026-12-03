import importlib
import pkgutil
import re
from dataclasses import dataclass

from .. import screen
from ..catalog import Shot

JOURNEYS = []
REPLIED = re.compile(r"⋯ \d+(?:\.\d+|m\d+)s\b.*tokens")
LEADER = "ctrl+x"


@dataclass
class Journey:
    name: str
    run: object
    section: str
    base: str = None
    started: bool = True
    keeps: str = None
    root: bool = False


def journey(name, section, base=None, started=True, keeps=None, root=False):
    def register(run):
        JOURNEYS.append(Journey(name, run, section, base, started, keeps, root))
        return run
    return register


def load():
    for module in sorted(pkgutil.iter_modules(__path__), key=lambda found: found.name):
        importlib.import_module(f"{__name__}.{module.name}")
    return JOURNEYS


class Trip:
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

    def run(self, line, wait=None, timeout=180):
        self.did(f"$ {line}")
        if wait:
            self.session.type(line)
            self.session.press("enter")
            self.session.wait(wait, timeout)
            return self.app.look()
        return self.app.run(line, timeout=timeout)

    def clear(self):
        self.app.run("clear")

    def start(self, command="icebath"):
        self.did(f"$ {command}")
        return self.app.start(command)

    def settled(self, limit=60):
        self.session.until(lambda: self.app.look(False).front() is not None, limit)
        self.session.rest(quiet=1.5, timeout=20)
        self.did("wait for the first start to open its window")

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
        self.log(f"{self.journey.name} {title}")
        return False

    def wipe(self):
        self.session.press(LEADER, "A", "backspace")
        self.app.look()

    def row(self, name):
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
        self.log(f"{self.journey.name} {name}")
        return False

    def chosen(self):
        front = self.app.look(False).front()
        return front.selected() if front else None

    def wait(self, pattern, timeout=30):
        return self.session.wait(pattern, timeout)

    def ask(self, message, until=None, timeout=60):
        self.did(f"send: {message}")
        self.session.type(message)
        self.session.press("enter")
        if until:
            self.session.wait(until, timeout)
        else:
            self.session.until(lambda: self.replied(message), timeout)
        return self.app.look()

    def replied(self, message):
        text = "\n".join(self.session.text())
        at = text.rfind(message[:60])
        return at >= 0 and REPLIED.search(text[at:]) is not None

    def terminal(self):
        from ..app import App
        other = App(self.world.stage, self.world.machine, self.world.stage.open())
        other.open()
        self.others.append(other)
        return other

    def show(self, app):
        self.world.stage.show(app._screen)
        self.app = app

    def end(self):
        self.show(self.world.app)
        for other in self.others:
            other.close()
            self.world.stage.shut(other._screen)
        self.others = []

    def front(self):
        return self.app.look().front()

    def has(self, pattern):
        return bool(re.search(pattern, "\n".join(self.session.text())))
