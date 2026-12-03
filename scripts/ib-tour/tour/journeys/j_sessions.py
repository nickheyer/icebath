import re

from . import LEADER, journey
from .. import screen
from ..world import LIVED

FACTS = re.compile(r" [%s]+ (\S)" % re.escape(screen.RULES))
MORE = " ..."
FORMS = (("one entry", re.compile(r"\b\d+ sessions?\b")), ("folded", re.compile(r"(?<![\w+])\+\d+\b")))
FOLDINGS = {"folded": "A narrower terminal: the subagents of a session folded into +N on the bar",
            "one entry": "A narrower terminal still: every session of the bar in one entry"}
KEY = re.compile(r"(?:(?:ctrl|alt|shift|super)\+)*\w+")
OTHER = r"[Aa]nother terminal"


def cells(seen, row):
    return "".join(cell or " " for cell in seen.rows[row])


def facts_at(trip):
    seen = trip.app.look()
    front = seen.front()
    if front is None:
        return None, None, ""
    edge = cells(seen, front.top)
    named = edge.find(front.title, front.left) if front.title else -1
    after = front.left + 1 if named < 0 else named + len(front.title)
    found = FACTS.search(edge, after, front.right)
    if found is None or found.group(1) == screen.CLOSE:
        return front, None, edge[after:front.right]
    return front, found.start(1) + 1, edge[after:front.right]


def bar_form(trip):
    top = cells(trip.app.look(), 0)
    for name, pattern in FORMS:
        found = pattern.search(top)
        if found:
            return name, found
    return None, None


def narrowed(trip, cols):
    trip.session.resize(cols, trip.world.stage.rows)
    return bar_form(trip)


def clone(trip):
    front = trip.front()
    if front is None:
        trip.log(f"{trip.journey.name} Clone")
        return False
    seen = trip.app.look()
    edge = cells(seen, front.bottom)[front.left:front.right]
    found = re.search(r"Clone(?: (\S+))?", edge)
    if found is None:
        trip.log(f"{trip.journey.name} Clone")
        return False
    key = found.group(1) or ""
    if KEY.fullmatch(key):
        trip.press(key)
        return True
    trip.did("click Clone")
    trip.session.click(front.left + found.start() + 1, front.bottom + 1)
    trip.app.look()
    return True


@journey("facts", "sessions", base=LIVED)
def facts(trip):
    trip.app.clear()
    trip.ask("Hello, who are you?")
    trip.shot("frame line", "The facts of the session on the top edge of its window")
    try:
        cols = trip.world.stage.cols
        while cols > 60:
            cols -= 10
            trip.session.resize(cols, trip.world.stage.rows)
            front, column, line = facts_at(trip)
            if column is not None and MORE in line:
                trip.did(f"a terminal of {cols} columns")
                trip.shot("folded", "A narrower window leaves facts out, ... in their place")
                break
        front, column, line = facts_at(trip)
        if column is None:
            trip.log(f"{trip.journey.name} {cols} {line.strip()}")
            return
        trip.did("click the facts on the top edge")
        trip.session.click(column, front.top + 1)
        trip.app.look()
        trip.shot("panel", "Every fact of the session in a panel")
        trip.did("click the facts again")
        trip.session.click(column, front.top + 1)
        trip.app.look()
        trip.shot("panel closed", "The panel closed again")
    finally:
        trip.session.resize()
        trip.app.look()


@journey("the bar", "sessions", base=LIVED)
def bar(trip):
    trip.app.clear()
    trip.ask("Hello, who are you?")
    trip.shot("one session", "The session of this terminal on the bar")
    for message in ("Make a plan", "Show me markdown formatting"):
        trip.press(LEADER, "n")
        trip.app.clear()
        trip.ask(message)
    trip.shot("several sessions", "Every session of this terminal on the bar, each by its title")
    trip.ask("Please delegate six tasks", timeout=150)
    trip.shot("subagents", "A session with the marks of its subagents after it")
    try:
        coarse = trip.world.stage.cols
        while coarse > 24:
            coarse -= 6
            if narrowed(trip, coarse)[0] == "one entry":
                break
        taken = []
        for cols in range(coarse + 14, coarse - 1, -1):
            name, found = narrowed(trip, cols)
            if name is None or name in taken:
                continue
            taken.append(name)
            trip.did(f"a terminal of {cols} columns")
            trip.shot(name, FOLDINGS[name])
            if name == "one entry":
                break
        name, found = bar_form(trip)
        if found is None:
            trip.log(f"{trip.journey.name} {coarse} {taken}")
            return
        trip.did(f"click {found.group(0)} on the bar")
        trip.session.click(found.start() + 1, 1)
        trip.app.look()
        trip.shot("list", "The sessions of this terminal, each with the subagents under it")
        trip.app.clear()
    finally:
        trip.session.resize()
        trip.app.look()


@journey("another terminal", "sessions", base=LIVED)
def elsewhere(trip):
    trip.app.clear()
    trip.ask("Hello from the first terminal")
    trip.slash("/busy queue")
    trip.app.clear()
    trip.command("Agent", "Choose the model")
    trip.shot("this session", "The Agent page: This session, what was chosen for it tagged session")
    trip.app.clear()
    first = trip.app
    other = trip.terminal()
    trip.show(other)
    trip.start()
    trip.app.clear()
    trip.wait(OTHER, 20)
    trip.shot("read only", "A second terminal shows the session the first runs read-only, with who runs it and Clone")
    if clone(trip):
        trip.session.until(lambda: not trip.has(OTHER + r".* runs this session"), 30)
        trip.app.clear()
        trip.shot("clone", "The clone, a session of this terminal")
        trip.ask("Hello from the clone")
        trip.shot("clone written", "The clone answers here while the first terminal keeps its session")
    trip.press(LEADER, "s")
    trip.shot("who runs", "The sessions list says which sessions another terminal runs")
    trip.app.clear()
    trip.show(first)
    trip.app.look()
    trip.press(LEADER, "s")
    trip.shot("who runs here", "The list of the first terminal says the clone runs in another terminal")
    trip.app.clear()
    trip.ask("Hello again from the first terminal")
    trip.shot("first terminal", "The first terminal goes on with its session")


@journey("a profile renamed", "profiles", base=LIVED, started=False)
def renamed(trip):
    trip.run("icebath profile create work --clone")
    trip.clear()
    trip.start("icebath -p work")
    trip.app.clear()
    trip.ask("Hello from the work profile")
    trip.shot("before", "A session of the work profile")
    first = trip.app
    other = trip.terminal()
    trip.show(other)
    trip.run("icebath profile rename work office", wait=r"Rename it anyway", timeout=120)
    trip.shot("asks", "Renaming a profile a terminal works on asks first")
    trip.did("y")
    trip.app.run("y", timeout=120)
    trip.shot("renamed", "The profile renamed while a session of it runs in another terminal")
    trip.show(first)
    trip.wait(r"@office", 30)
    trip.app.look()
    trip.shot("after", "The terminal follows the profile to its new name")
    trip.ask("Hello after the rename")
    trip.shot("written", "The session written to under the new name")
    trip.did("ctrl+q")
    trip.app.quit()
