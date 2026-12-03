"""The explorer: it opens every command of the app and walks what opens, row by row and button by button, into every view under it,
photographing each one once. It knows the app only as a person sees it: the trail a dialog names itself by, the buttons along its bottom
edge, and the marker on the row a key would act on. A view is known by its trail and its way out; what a key did is told by where the
app stands after it. Whatever a key changed is put back by starting the app over from the home the tour began with.

A view goes into the catalog under the names of its own trail, not under the steps that happened to lead to it: several explorers tour
at once and share what they have seen, so which of them reaches a view first differs from run to run, and its place must not."""

import re
import time
from dataclasses import dataclass

from . import screen
from .app import Lost
from .catalog import Shot

# The section of the catalog every view of the app goes under, whatever opened it; a command that opens no view goes under the section
# of its kind
VIEWS = "app"
# Views are toured no deeper than a trail of this many names, and no more of them than this under one command
DEEPEST = 8
MOST = 2000
# Rows of one list beyond which the tour stops opening rows once this many in a row showed the form of a row before
LONG = 150
ALIKE_RUN = 30
# A list of this many rows keeps only a few of the views with no rows of their own that its rows open, the rest counted as alike, and
# tries only a few of its choices once that many did nothing but take the choice
MANY = 25
PLAIN_KEPT = 5
# A view of no more lines than this that edits one setting shows the form of every other such view: a field to type one value into, a
# list of choices with one of them taken, or a list of values that are added one by one
SHORT = 10
# Marks a row of a list of choices opens with, the one taken and the others
RADIO = "◉○"
# What enter is called in a list of values that are added one by one
ADDS = {"add"}
# The mark of rows of a form that fold more rows away
FOLDED = "▸"
# Buttons that lead out of a view rather than do something in it
WAYS_OUT = {"back", "close", "cancel", "clear search", "done"}
# What enter is called on a row that is one of several choices: opening it takes the choice and closes the list, which shows nothing new
CHOICES = {"choose", "pick", "use", "select", "switch"}
# Buttons the tour leaves alone: what they do leaves this computer
OUTWARD = re.compile(r"\b(share|upload|publish)\b", re.I)
# The view the tour opens no row of, by the last names of its trail: its rows are the languages the app speaks, and the tour is of the
# app in English from its first screen to its last
LANGUAGE = ("general", "language")
# Marks of work under way, which the tour waits out before it reads what came of a key, for so many seconds: work that takes longer,
# a download for one, is photographed under way
WORK = 12
BUSY = re.compile(r"[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏⣾⣽⣻⢿⡿⣟⣯⣷◐◓◑◒◴◷◶◵]")


@dataclass
class Step:
    """One move of the tour: a command of the palette, a slash command, a row opened or a button pressed, and the view it led to."""
    kind: str
    # What the move names on the screen, and what the catalog calls it where that is not the same, as for the second row of a name
    name: str
    label: str = ""
    key: str = ""
    index: int = 0
    detail: str = ""
    lands: tuple = None
    # Row the marker stands on as a button is pressed, by its name and its place in the list
    row: tuple = None

    @property
    def called(self):
        return self.label or self.name

    def said(self):
        return {"command": f"palette: {self.called}", "slash": self.called, "row": f"open {self.called}",
                "button": f"press {self.called}"}[self.kind]


def ident(front):
    """What a view is known by: its trail, and the way out it shows, which tells a view apart from the same view taking typing. The
    other buttons are left out, as they come and go with the row the marker stands on. A name of the trail that says a time, such as
    how long ago something was, is read as any other time, so the view is the same view a minute later."""
    if front is None:
        return None
    out = front.buttons[-1].label.lower() if front.buttons else ""
    return (tuple(screen.named(name) for name in front.trail), out if out in WAYS_OUT else "")


def above(now, stack):
    """Whether the view the app stands in is one the tour came through, or one over them: a view of the stack, or one whose trail
    is the start of the trail of the view on top, as the areas of a menu are over each of its pages."""
    if now in stack:
        return True
    top = stack[-1]
    return bool(now and top and len(now[0]) < len(top[0]) and top[0][:len(now[0])] == now[0])


def inside(front):
    """Mark of what a view shows inside its frame."""
    return screen.mark(["".join(row) for row in front.body]) if front else ""


def row_name(text):
    """What a row is called: its first column that says something, the glyphs before it and the scrollbar after it left out. A name
    that says a time is read as any other time, so the row is the same row a minute later."""
    text = re.sub(r"\s[┃┊⇞⇟⌃⌄]\s*$", "", text)
    for part in re.split(r"\s{2,}", text.strip()):
        if re.search(r"\w", part):
            return screen.named(part.strip())
    return screen.named(text.strip())


def said(steps):
    return " → ".join(step.said() for step in steps)


class Explorer:
    """Tours commands on one app. Several explorers share what they have seen, so no view is toured twice."""

    def __init__(self, app, reset, catalog, claims, lock, log, marks=None, before=None, suffix=""):
        self.app, self.reset, self.catalog = app, reset, catalog
        self.claims, self.lock, self.log = claims, lock, log
        # What each screen showed, by its place in the catalog, kept for a later tour from another home; and what an earlier such
        # tour kept, which this one photographs only what differs from. The sections of this tour are named with the suffix
        self.marks, self.before, self.suffix = marks if marks is not None else {}, before, suffix
        self.section = ""
        # Something changed since the app was started over, so it is started over before the next view is toured
        self.dirty = True
        self.visits = 0
        self.home = None
        # Views whose list does not take the key that jumps to its first row, as forms do not, and how many rows each list has
        self.stepped = {}
        # Screens photographed, and screens kept as their text alone
        self.taken = 0
        self.noted = 0

    # Looking

    def look(self):
        """The screen once it rests, work under way in the view in front waited out for a while."""
        seen = self.app.look()
        deadline = time.monotonic() + WORK
        while time.monotonic() < deadline:
            front = seen.front()
            if not front or not BUSY.search("\n".join("".join(row) for row in front.body)):
                break
            time.sleep(0.4)
            seen = self.app.look(False)
        return seen

    def told(self, place, lines, front):
        """Notes what a screen shows under its place, and says whether the tour of the home before showed the same there. A window
        of the stage is told by all it shows, a dialog by what is inside it, whatever stands behind."""
        shown = inside(front) if front and front.buttons else screen.mark(lines)
        with self.lock:
            self.marks[place] = shown
        return self.before is not None and self.before.get(place) == shown

    def record(self, steps, place, word=None):
        """Photographs the screen at its place in the catalog: a section and the names under it, and a word for what the screen shows
        of that place when it is not the view itself. The steps say how the tour got there."""
        raw = self.app.session.settle()
        lines = self.app.session.text()
        front = screen.Screen(lines, self.app.stage.cols).front()
        names = (*place, word) if word else place
        title = f"{place[-1]}: {word}" if word else screen.named(front.name) if front and front.buttons else place[-1]
        shot = Shot((place[0] + self.suffix, *names[1:]), title, [step.said() for step in steps], lines)
        if not self.told(names, lines, front) and self.catalog.add(self.app.stage, raw, shot):
            self.taken += 1
        return shot

    def like(self, steps, place, first):
        """Keeps the text of the screen at its place in the catalog, in place of a photograph: it shows the form of the view at the
        place named first, which this tour photographed, or the tour of the home before where this one found it the same."""
        lines = self.app.session.text()
        front = screen.Screen(lines, self.app.stage.cols).front()
        title = screen.named(front.name) if front and front.buttons else place[-1]
        form = [self.catalog.name((first[0] + suffix, *first[1:])) + ".png" for suffix in dict.fromkeys((self.suffix, ""))]
        shot = Shot((place[0] + self.suffix, *place[1:]), title, [step.said() for step in steps], lines, like=form)
        if not self.told(place, lines, front) and self.catalog.text(shot):
            self.noted += 1

    def under(self, step, me, place):
        """Place in the catalog of the view a step opened from the view at the place given: the names of its own trail, or, for a view
        that keeps the trail of the one it was opened from, as that one taking a question or typing does, the step under that one."""
        if step.lands[0] == me[0]:
            return (*place, step.called)
        return (VIEWS, *step.lands[0])

    # Moving

    def do(self, step):
        """Makes one move and returns the screen it led to."""
        session = self.app.session
        if step.kind == "command":
            self.app.calm()
            self.app.palette()
            session.type(step.name)
            self.app.look()
            for _ in range(60):
                now = self.app.marked()
                if now and now[0][2] == step.name and (not step.detail or now[0][3] == step.detail):
                    break
                session.press("down", pause=0)
                session.until(lambda: self.app.marked() not in ([], now), 0.6)
            else:
                session.press("esc")
                raise Lost(f"The palette lists no {step.name}.")
            session.press("enter")
        elif step.kind == "slash":
            session.type(step.name)
            time.sleep(0.15)
            session.press("enter")
        elif step.kind == "row":
            self.select(step.name, step.index)
            session.press("enter")
        elif step.key:
            if step.row:
                self.select(*step.row)
            session.press(step.key)
        else:
            if step.row:
                self.select(*step.row)
            front = self.app.look().front()
            button = front.button(step.name) if front else None
            if button is None:
                raise Lost(f"The view shows no button {step.name}.")
            session.click(button.column + 2, front.bottom + 1)
        return self.look()

    def active(self, seen=None):
        """Name of the row the keys act on, None when the view marks none."""
        front = (seen or self.app.look(False)).front()
        chosen = front.selected() if front else None
        return row_name(chosen[2]) if chosen else None

    def top(self, me):
        """Puts the marker on the first row of the list: by the key that jumps there, and row by row where the list does not take it."""
        session = self.app.session
        session.press("home")
        self.app.look()
        if me is not None and me not in self.stepped:
            return
        seen = []
        for _ in range((self.stepped.get(me) or 400) + 2):
            now = self.active()
            if now is None or now in seen:
                break
            seen.append(now)
            session.press("up", pause=0)
            if not self.moved(now, 0.25):
                break

    def moved(self, now, wait):
        """Waits for the marker to stand on another row than the one named, and says whether it does. Between two frames it stands on
        none, which is not yet another row."""
        return bool(self.app.session.until(lambda: self.active() not in (None, now), wait))

    def rows(self, steps, place):
        """Rows of the list the keys are in, in order, each as its name and the buttons the view shows while the marker is on it: read
        by walking the marker down the list from its first row. Rows the photographs of the view do not show yet are photographed as
        the walk reaches them."""
        session = self.app.session
        seen = self.look()
        if self.active(seen) is None:
            return []
        me = ident(seen.front())
        self.top(None)
        seen = self.app.look()
        rows, shown, pages = [], screen.named("\n".join(seen.lines)), 1
        # The list scrolls a row at a time under the marker, so a photograph of the rows the last one did not show is taken once
        # the marker has gone down as many rows as the list shows at once, or reached the last
        visible, due = 0, None
        for _ in range(3000):
            seen = self.app.look(False)
            now = self.active(seen)
            if now is None or ident(seen.front()) != me:
                break
            rows.append((now, seen.front().buttons))
            if due is None and now not in shown:
                visible = visible or max(len(rows) - 1, 2)
                due = len(rows) + visible - 2
            if due is not None and len(rows) > due:
                pages += 1
                self.record(steps, place, f"page {pages}")
                shown += "\n" + screen.named("\n".join(self.app.session.text()))
                due = None
            session.press("down", pause=0)
            if not self.moved(now, 0.35):
                break
            # A list that turns round at its end is back at its first row
            if len(rows) > 1 and self.active() == rows[0][0] and self.first([name for name, _ in rows]):
                break
        if due is not None:
            self.record(steps, place, f"page {pages + 1}")
        # Whether the key that jumps to the first row does so here, which every later move to a row of the list goes by
        session.press("home")
        self.app.look()
        if len(rows) > 1 and self.active() != rows[0][0]:
            self.stepped[me] = len(rows)
            self.top(me)
        return rows

    def first(self, names):
        """Whether the marker is back on the first row of the list rather than on a later row of the same name."""
        self.app.session.press("down", pause=0)
        self.moved(names[0], 0.35)
        second = self.active()
        self.app.session.press("up", pause=0)
        self.app.session.until(lambda: self.active() == names[0], 0.35)
        return len(names) > 1 and second == names[1]

    def select(self, name, index):
        """Puts the marker on the row of the name, which the walk found at the index."""
        session = self.app.session
        me = ident(self.app.look().front())
        self.top(me)
        for _ in range(index):
            session.press("down", pause=0.012)
        self.app.look()
        if self.active() == name:
            return
        self.top(me)
        now = None
        for _ in range(index + 40):
            now = self.active()
            if now is None or now == name:
                break
            session.press("down", pause=0)
            if not self.moved(now, 0.35):
                break
        if self.active() != name:
            raise Lost(f"The list has no row {name} any more.")

    def at(self, steps, me):
        """Stands the app in the view the steps lead to, as it was when they were first taken: where it is already unless something
        changed since, else by starting over and taking the steps again, a second time when the first went astray. Whether it got
        there."""
        if not self.dirty and self.app.running and ident(self.app.look().front()) == me:
            return True
        astray = None
        for _ in range(2):
            try:
                self.restart()
                for step in steps:
                    if not self.landed(step, self.do(step)):
                        raise Lost(f"{step.said()} led to {ident(self.app.look().front())} this time.")
                if ident(self.app.look().front()) == me:
                    return True
                astray = Lost(f"the steps led to {ident(self.app.look().front())} this time.")
            except Lost as lost:
                astray = lost
            self.dirty = True
        self.log(f"lost on the way back to {said(steps)}: {astray}")
        return False

    def landed(self, step, seen):
        """Whether a move led where it led the first time, the app given a while to get there."""
        if step.lands is None or ident(seen.front()) == step.lands:
            return True
        self.app.session.until(lambda: ident(self.app.look(False).front()) == step.lands, 5)
        return ident(self.look().front()) == step.lands

    def restart(self):
        """Starts the app over from the home the tour began with, and takes in the window it opens on."""
        self.reset()
        seen = self.app.clear()
        self.home = (ident(seen.front()), inside(seen.front()))
        self.dirty = False

    # Touring

    def tour(self, step, section):
        """Tours one way into the app, a command of the palette or a slash command of the section given, and everything under it."""
        self.visits = 0
        self.section = section
        try:
            if self.dirty or not self.app.running:
                self.restart()
            seen = self.do(step)
        except Lost as lost:
            self.log(f"lost: {step.said()}: {lost}")
            self.dirty = True
            return
        base = self.home[0]
        if not self.app.running:
            self.left([step], (section, step.called))
            return
        front = seen.front()
        step.lands = ident(front)
        if step.lands == base or front is None or not front.buttons:
            # The command did its work on the windows themselves: what the screen shows of it is its photograph
            self.record([step], (section, step.called))
        else:
            self.visit([step], [base, step.lands], (VIEWS, *step.lands[0]))
        if not self.dirty:
            back = self.app.clear()
            if (ident(back.front()), inside(back.front())) != self.home:
                self.dirty = True

    def left(self, steps, place):
        """Photographs the shell the app left behind as it ended."""
        self.app.session.rest(quiet=0.4)
        self.record(steps, place, "ended")
        self.dirty = True

    def visit(self, steps, stack, place):
        """Tours the view the app stands in: photographs it at its place, opens each of its rows and presses each of its buttons, and
        leaves the app in the view, or says something changed. The photograph of the view, None for a view toured before."""
        me = stack[-1]
        claim = (place, me[1])
        with self.lock:
            ways = self.claims.get(claim)
            if ways is not None:
                # The view was toured from another way in, whose photograph names this way beside its own
                ways.append([step.said() for step in steps])
                return None
            ways = self.claims[claim] = []
        self.visits += 1
        shot = self.record(steps, place)
        shot.also = ways
        front = self.app.look().front()
        if front is None or not front.buttons or len(place) > DEEPEST or len(steps) > 2 * DEEPEST or self.visits > MOST:
            return shot
        # A view that is its parent taking a question or typing has the rows of the parent, which the parent's own tour opens
        rows = self.rows(steps, place) if len(stack) < 2 or stack[-2] is None or stack[-2][0] != me[0] else []
        if tuple(name.lower() for name in me[0][-2:]) == LANGUAGE:
            return shot
        if rows and me[1] == "cancel":
            # The rows of a form are its fields, which enter fills in rather than opens; the ones that fold more fields away are
            # unfolded, so every field is photographed
            for index, (name, _) in enumerate(rows):
                if name.startswith(FOLDED) and self.at(steps, me):
                    try:
                        self.select(name, index)
                        self.app.session.press("enter")
                        self.look()
                        unfolded = name.lstrip(FOLDED + " ")
                        self.record(steps, place, unfolded)
                        self.rows(steps + [Step("row", unfolded)], (*place, unfolded))
                    except Lost:
                        pass
                    self.dirty = True
        elif rows:
            self.open_rows(rows, steps, stack, place)
        # Every button the view showed on any of its rows is pressed once, on the first row that showed it; what enter does on a row
        # the rows showed already
        pressed = set()
        for index, (name, buttons) in enumerate(rows or [(None, front.buttons)]):
            for at, button in enumerate(buttons):
                word = button.label.lower()
                if word in WAYS_OUT or word in pressed or OUTWARD.search(word) or (rows and at == 0 and button.key == "enter"):
                    continue
                pressed.add(word)
                if not self.at(steps, me):
                    return shot
                self.act(Step("button", button.label, key=button.key, row=(name, index) if name is not None else None), steps, stack,
                         place)
        return shot

    def open_rows(self, rows, steps, stack, place):
        """Opens each row of the list in turn. A row whose enter takes it as a choice and shows nothing new is put back by starting
        over, and so are the rows after one that closed the view or changed what could not be put back with the same key."""
        me = stack[-1]
        counts, forms, plain, closed = {}, {}, [], {}
        run = took = 0
        flat = shut = False
        for index, (name, buttons) in enumerate(rows):
            counts[name] = counts.get(name, 0) + 1
            does = buttons[0].label.lower() if buttons and buttons[0].key == "enter" else ""
            # A row the view shows no button of enter for is one enter does nothing on
            if not does:
                continue
            choice = does in CHOICES
            # Rows that are not choices are opened until three of the list closed the view; the choices of a long list until a few of
            # them did nothing but take the choice
            if not choice and closed.get(does, 0) >= 3:
                continue
            if choice and len(rows) >= MANY and took >= PLAIN_KEPT:
                continue
            step = Step("row", name, label=name if counts[name] == 1 else f"{name} {counts[name]}", key="enter", index=index)
            if not self.at(steps, me):
                return
            try:
                self.select(name, index)
                before = self.look().front()
                self.app.session.press("enter")
                seen = self.look()
            except Lost as lost:
                self.log(f"lost: {said(steps + [step])}: {lost}")
                self.dirty = True
                continue
            if not self.app.running:
                self.left(steps + [step], (*place, step.called))
                closed[does] = closed.get(does, 0) + 1
                continue
            after = seen.front()
            step.lands = ident(after)
            if after is None:
                # Nothing is in front any more, as when the row opened the palette: what shows is photographed and the view left
                self.record(steps + [step], (*place, step.called), "result")
                self.dirty = True
                continue
            if step.lands == me:
                if inside(after) == inside(before):
                    continue
                if not flat:
                    flat = True
                    self.record(steps + [step], (*place, step.called), "changed")
                # Enter once more puts a switch back; anything else is put back by starting over
                self.app.session.press("enter")
                again = self.look().front()
                if ident(again) != me or inside(again) != inside(before):
                    self.dirty = True
                    closed[does] = closed.get(does, 0) + 1
                continue
            if above(step.lands, stack):
                # A menu hands the keys back to its areas for a row that had nothing to open: enter gives them to the page again
                if step.lands not in stack and not choice:
                    self.app.session.press("enter")
                    again = self.look().front()
                    if ident(again) == me and inside(again) == inside(before):
                        continue
                if choice:
                    took += 1
                elif not shut:
                    shut = True
                    self.record(steps + [step], (*place, step.called), "result")
                self.dirty = True
                closed[does] = closed.get(does, 0) + 1
                continue
            # A view opened. One that shows the form a row before it showed, with other things in it, is kept as its text. The row
            # before it stands for the form whether this tour photographed its view or another part of the tour had already
            below = self.under(step, me, place)
            form = self.form(after)
            first = forms.get(form) if form else (plain[-1] if len(rows) >= MANY and len(plain) >= PLAIN_KEPT else None)
            if first is not None:
                self.like(steps + [step], below, first)
                run += 1
            else:
                run = 0
                self.visit(steps + [step], stack + [step.lands], below)
                if form:
                    forms[form] = below
                else:
                    plain.append(below)
            self.leave(me, before)
            if len(rows) > LONG and run >= ALIKE_RUN:
                self.log(f"alike: the rows of {said(steps)} after {step.called} are taken to show the form of the rows before them")
                return

    def form(self, front):
        """What makes two views opened from one list the same form: the same buttons over rows of the same names, read in the page of
        a menu alone; or, for a short view that edits one setting, the same buttons over the same kind of editor, whatever the
        setting. None for a view of text with no rows, which has no form to tell."""
        first, last = front.panes()[-1]
        lines = ["".join(row[first:last]).strip() for row in front.body]
        lines = [line for line in lines if line]
        buttons = tuple(button.label for button in front.buttons)
        short = len(lines) <= SHORT
        rows = [line.lstrip(front.glyphs.cursor + " ") for line in lines]
        if short and sum(1 for row in rows if row[:1] in RADIO) >= 2:
            return (buttons, "choices")
        if short and buttons and buttons[0].lower() in ADDS:
            return (buttons, "values")
        fields = {row_name(row) for row in rows if len(re.split(r"\S\s{2,}\S", row)) > 1}
        if fields:
            return (buttons, tuple(sorted(fields)))
        if short and buttons and buttons[-1].lower() == "cancel":
            return (buttons, "value")
        if short and not any(found[0] == len(front.panes()) - 1 for found in front.marked()):
            return (buttons, "field")
        return None

    def act(self, step, steps, stack, place):
        """Presses a button of the view and takes in what it did, then puts the app back in the view."""
        me = stack[-1]
        try:
            before = self.look().front()
            seen = self.do(step)
        except Lost as lost:
            self.log(f"lost: {said(steps + [step])}: {lost}")
            self.dirty = True
            return
        if not self.app.running:
            self.left(steps + [step], (*place, step.called))
            return
        after = seen.front()
        step.lands = ident(after)
        if after is None:
            self.record(steps + [step], (*place, step.called), "result")
            self.dirty = True
            return
        if step.lands == me:
            if inside(after) != inside(before):
                self.record(steps + [step], (*place, step.called), "changed")
                self.dirty = True
            return
        if above(step.lands, stack):
            self.record(steps + [step], (*place, step.called), "result")
            self.dirty = True
            return
        self.visit(steps + [step], stack + [step.lands], self.under(step, me, place))
        self.leave(me, before)

    def leave(self, me, before):
        """Steps back out of a view to the one it was opened from, and says something changed when that one is not as it was."""
        if self.dirty:
            return
        for _ in range(4):
            if ident(self.app.look().front()) == me:
                break
            self.app.session.press("esc")
        seen = self.look()
        if ident(seen.front()) != me:
            self.dirty = True
            return
        # A note of what was just done stands under the view for a while, and goes by itself
        deadline = time.monotonic() + 7.5
        while inside(seen.front()) != inside(before):
            if time.monotonic() > deadline:
                self.dirty = True
                return
            time.sleep(0.5)
            seen = self.app.look(False)
