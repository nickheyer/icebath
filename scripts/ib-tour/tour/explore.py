import re
import time
from dataclasses import dataclass

from . import screen
from .app import Lost
from .catalog import Shot

VIEWS = "app"
DEEPEST = 8
MOST = 2000
LONG = 150
ALIKE_RUN = 30
MANY = 25
PLAIN_KEPT = 5
SHORT = 10
RADIO = "◉○"
ADDS = {"add"}
FOLDED = "▸"
WAYS_OUT = {"back", "close", "cancel", "clear search", "done"}
CHOICES = {"choose", "pick", "use", "select", "switch"}
OUTWARD = re.compile(r"\b(share|upload|publish)\b", re.I)
LANGUAGE = ("general", "language")
WORK = 12
BUSY = re.compile(r"[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏⣾⣽⣻⢿⡿⣟⣯⣷◐◓◑◒◴◷◶◵]")


@dataclass
class Step:
    kind: str
    name: str
    label: str = ""
    key: str = ""
    index: int = 0
    detail: str = ""
    lands: tuple = None
    row: tuple = None

    @property
    def called(self):
        return self.label or self.name

    def said(self):
        return {"command": f"palette: {self.called}", "slash": self.called, "row": f"open {self.called}",
                "button": f"press {self.called}"}[self.kind]


def ident(front):
    if front is None:
        return None
    out = front.buttons[-1].label.lower() if front.buttons else ""
    return (tuple(screen.named(name) for name in front.trail), out if out in WAYS_OUT else "")


def above(now, stack):
    if now in stack:
        return True
    top = stack[-1]
    return bool(now and top and len(now[0]) < len(top[0]) and top[0][:len(now[0])] == now[0])


def inside(front):
    return screen.mark(["".join(row) for row in front.body]) if front else ""


def row_name(text):
    text = re.sub(r"\s[┃┊⇞⇟⌃⌄]\s*$", "", text)
    for part in re.split(r"\s{2,}", text.strip()):
        if re.search(r"\w", part):
            return screen.named(part.strip())
    return screen.named(text.strip())


def said(steps):
    return " → ".join(step.said() for step in steps)


class Explorer:
    def __init__(self, app, reset, catalog, claims, lock, log, marks=None, before=None, suffix=""):
        self.app, self.reset, self.catalog = app, reset, catalog
        self.claims, self.lock, self.log = claims, lock, log
        self.marks, self.before, self.suffix = marks if marks is not None else {}, before, suffix
        self.section = ""
        self.dirty = True
        self.visits = 0
        self.home = None
        self.stepped = {}
        self.taken = 0
        self.noted = 0

    def look(self):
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
        shown = inside(front) if front and front.buttons else screen.mark(lines)
        with self.lock:
            self.marks[place] = shown
        return self.before is not None and self.before.get(place) == shown

    def record(self, steps, place, word=None):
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
        lines = self.app.session.text()
        front = screen.Screen(lines, self.app.stage.cols).front()
        title = screen.named(front.name) if front and front.buttons else place[-1]
        form = [self.catalog.name((first[0] + suffix, *first[1:])) + ".png" for suffix in dict.fromkeys((self.suffix, ""))]
        shot = Shot((place[0] + self.suffix, *place[1:]), title, [step.said() for step in steps], lines, like=form)
        if not self.told(place, lines, front) and self.catalog.text(shot):
            self.noted += 1

    def under(self, step, me, place):
        if step.lands[0] == me[0]:
            return (*place, step.called)
        return (VIEWS, *step.lands[0])

    def do(self, step):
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
                raise Lost(step.name)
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
            session.press(*step.key.split(" "))
        else:
            if step.row:
                self.select(*step.row)
            front = self.app.look().front()
            button = front.button(step.name) if front else None
            if button is None:
                raise Lost(step.name)
            session.click(button.column + 2, front.bottom + 1)
        return self.look()

    def active(self, seen=None):
        front = (seen or self.app.look(False)).front()
        chosen = front.selected() if front else None
        return row_name(chosen[2]) if chosen else None

    def top(self, me):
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
        return bool(self.app.session.until(lambda: self.active() not in (None, now), wait))

    def rows(self, steps, place):
        session = self.app.session
        seen = self.look()
        if self.active(seen) is None:
            return []
        me = ident(seen.front())
        self.top(None)
        seen = self.app.look()
        rows, shown, pages = [], screen.named("\n".join(seen.lines)), 1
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
            if len(rows) > 1 and self.active() == rows[0][0] and self.first([name for name, _ in rows]):
                break
        if due is not None:
            self.record(steps, place, f"page {pages + 1}")
        session.press("home")
        self.app.look()
        if len(rows) > 1 and self.active() != rows[0][0]:
            self.stepped[me] = len(rows)
            self.top(me)
        return rows

    def first(self, names):
        self.app.session.press("down", pause=0)
        self.moved(names[0], 0.35)
        second = self.active()
        self.app.session.press("up", pause=0)
        self.app.session.until(lambda: self.active() == names[0], 0.35)
        return len(names) > 1 and second == names[1]

    def select(self, name, index):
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
            raise Lost(name)

    def at(self, steps, me):
        if not self.dirty and self.app.running and ident(self.app.look().front()) == me:
            return True
        astray = None
        for _ in range(2):
            try:
                self.restart()
                for step in steps:
                    if not self.landed(step, self.do(step)):
                        raise Lost(step.said(), ident(self.app.look().front()))
                if ident(self.app.look().front()) == me:
                    return True
                astray = Lost(ident(self.app.look().front()))
            except Lost as lost:
                astray = lost
            self.dirty = True
        self.log(f"{said(steps)}: {astray}")
        return False

    def landed(self, step, seen):
        if step.lands is None or ident(seen.front()) == step.lands:
            return True
        self.app.session.until(lambda: ident(self.app.look(False).front()) == step.lands, 5)
        return ident(self.look().front()) == step.lands

    def restart(self):
        self.reset()
        seen = self.app.clear()
        self.home = (ident(seen.front()), inside(seen.front()))
        self.dirty = False

    def tour(self, step, section):
        self.visits = 0
        self.section = section
        try:
            if self.dirty or not self.app.running:
                self.restart()
            seen = self.do(step)
        except Lost as lost:
            self.log(f"{step.said()}: {lost}")
            self.dirty = True
            return
        base = self.home[0]
        if not self.app.running:
            self.left([step], (section, step.called))
            return
        front = seen.front()
        step.lands = ident(front)
        if step.lands == base or front is None or not front.buttons:
            self.record([step], (section, step.called))
        else:
            self.visit([step], [base, step.lands], (VIEWS, *step.lands[0]))
        if not self.dirty:
            back = self.app.clear()
            if (ident(back.front()), inside(back.front())) != self.home:
                self.dirty = True

    def left(self, steps, place):
        self.app.session.rest(quiet=0.4)
        self.record(steps, place, "ended")
        self.dirty = True

    def visit(self, steps, stack, place):
        me = stack[-1]
        claim = (place, me[1])
        with self.lock:
            ways = self.claims.get(claim)
            if ways is not None:
                ways.append([step.said() for step in steps])
                return None
            ways = self.claims[claim] = []
        self.visits += 1
        shot = self.record(steps, place)
        shot.also = ways
        front = self.app.look().front()
        if front is None or not front.buttons or len(place) > DEEPEST or len(steps) > 2 * DEEPEST or self.visits > MOST:
            return shot
        rows = self.rows(steps, place) if len(stack) < 2 or stack[-2] is None or stack[-2][0] != me[0] else []
        if tuple(name.lower() for name in me[0][-2:]) == LANGUAGE:
            return shot
        if rows and me[1] == "cancel":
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
        me = stack[-1]
        counts, forms, plain, closed = {}, {}, [], {}
        run = took = 0
        flat = shut = False
        for index, (name, buttons) in enumerate(rows):
            counts[name] = counts.get(name, 0) + 1
            does = buttons[0].label.lower() if buttons and buttons[0].key == "enter" else ""
            if not does:
                continue
            choice = does in CHOICES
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
                self.log(f"{said(steps + [step])}: {lost}")
                self.dirty = True
                continue
            if not self.app.running:
                self.left(steps + [step], (*place, step.called))
                closed[does] = closed.get(does, 0) + 1
                continue
            after = seen.front()
            step.lands = ident(after)
            if after is None:
                self.record(steps + [step], (*place, step.called), "result")
                self.dirty = True
                continue
            if step.lands == me:
                if inside(after) == inside(before):
                    continue
                if not flat:
                    flat = True
                    self.record(steps + [step], (*place, step.called), "changed")
                self.app.session.press("enter")
                again = self.look().front()
                if ident(again) != me or inside(again) != inside(before):
                    self.dirty = True
                    closed[does] = closed.get(does, 0) + 1
                continue
            if above(step.lands, stack):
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
                self.log(f"{said(steps)} {step.called} {ALIKE_RUN}")
                return

    def form(self, front):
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
        me = stack[-1]
        try:
            before = self.look().front()
            seen = self.do(step)
        except Lost as lost:
            self.log(f"{said(steps + [step])}: {lost}")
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
        deadline = time.monotonic() + 7.5
        while inside(seen.front()) != inside(before):
            if time.monotonic() > deadline:
                self.dirty = True
                return
            time.sleep(0.5)
            seen = self.app.look(False)
