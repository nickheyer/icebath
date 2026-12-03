import time

from . import LEADER, journey
from ..world import LIVED

ARRANGING = (
    ("o", "next window", "The next window in front", None),
    (",", "previous window", "The window before in front", None),
    ("h", "focus left", "The window to the left in front", None),
    ("l", "focus right", "The window to the right in front", None),
    ("j", "focus down", "The window below in front", None),
    ("k", "focus up", "The window above in front", None),
    ("H", "move left", "The window swapped with the one to its left", None),
    ("L", "move right", "The window swapped with the one to its right", None),
    ("J", "move down", "The window swapped with the one below", None),
    ("K", "move up", "The window swapped with the one above", None),
    ("enter", "to main", "The window swapped with the main one", None),
    ("=", "grow", "The main windows given more room", None),
    ("-", "shrink", "The main windows given less room", None),
    ("r", "reset sizes", "The sizes put back", None),
    ("S", "flip split", "The split of the window turned the other way", "S"),
    ("z", "fullscreen", "One window over the whole space", "z"),
    ("f", "float", "A window floating over the others", "f"),
    ("w", "main column", "The main column layout", None),
    (">", "more main", "One more window in the main column", None),
    ("<", "fewer main", "One window less in the main column", None),
    ("w", "spiral", "The spiral layout again", None),
    ("I", "tab in", "The window put into the one beside it as a tab", None),
    ("tab", "next tab", "The next tab of the window", None),
    ("shift+tab", "previous tab", "The tab before", None),
    ("O", "tab out", "The tab taken out into a window of its own", None),
    ("g", "needs you", "Asked for the window that waits, when none does", None),
)


def three(trip):
    trip.app.clear()
    trip.press(LEADER, "n")
    trip.app.clear()
    trip.command("New terminal")
    trip.session.type("ls -la /media/icebath")
    trip.press("enter")
    time.sleep(0.8)
    trip.app.look()


def lead(trip, key):
    trip.did(f"{LEADER} {key}")
    trip.session.press(LEADER)
    time.sleep(0.15)
    trip.session.press(key)
    return trip.app.look()


@journey("side by side", "windows", base=LIVED)
def side_by_side(trip):
    trip.app.clear()
    trip.shot("one", "One session")
    trip.press(LEADER, "n")
    trip.app.clear()
    trip.shot("two", "Two sessions side by side")
    trip.command("New terminal")
    trip.session.type("ls -la /media/icebath")
    trip.press("enter")
    time.sleep(0.8)
    trip.shot("three", "A terminal beside the sessions")
    trip.press(LEADER)
    trip.shot("leader", "The keys after the leader key")
    trip.press("esc")
    for key, name, title, back in ARRANGING:
        lead(trip, key)
        trip.shot(name, title, calm=name == "needs you")
        if back:
            lead(trip, back)
            trip.steps = []
    lead(trip, "q")
    trip.shot("close window", "A window closed")
    lead(trip, "q")
    trip.shot("closed again", "Another window closed")


@journey("spaces", "windows", base=LIVED)
def spaces(trip):
    trip.app.clear()
    lead(trip, "c")
    trip.shot("new space", "A second space, empty")
    trip.press(LEADER, "n")
    trip.app.clear()
    trip.shot("space two", "A session in the second space")
    lead(trip, "[")
    trip.shot("previous space", "The space before")
    lead(trip, "]")
    trip.shot("next space", "The next space")
    lead(trip, "1")
    trip.shot("space one", "The first space by its number after the leader")
    lead(trip, "2")
    trip.shot("space two again", "The second space by its number after the leader")
    lead(trip, "Q")
    trip.shot("space closed", "The space closed")
    lead(trip, "space")
    trip.shot("palette", "The palette opened after the leader")
    trip.press("esc")
    lead(trip, LEADER)
    trip.shot("passed on", "The leader pressed twice goes to the window")
    lead(trip, "ctrl+z")
    trip.session.until(lambda: not trip.session.fullscreen, 15)
    trip.session.rest(quiet=0.5)
    trip.shot("suspended", "icebath suspended to the shell after the leader")
    trip.did("$ fg")
    trip.session.type("fg")
    trip.session.press("enter")
    trip.session.until(lambda: trip.session.fullscreen, 15)
    trip.app.look()
    trip.shot("resumed", "fg brings icebath back")


@journey("reading a session", "windows", base=LIVED)
def reading(trip):
    trip.app.clear()
    trip.ask("Give me a long reply")
    lead(trip, "v")
    trip.shot("read mode", "The session in read mode")
    for key, name, title in (("g", "top", "The start of the text"), ("]", "next prompt", "The next message of the person"),
                             ("ctrl+d", "half page", "Half a page down"), ("pgdown", "page", "A page down"),
                             ("G", "end", "The end of the text"), ("[", "previous prompt", "The message before")):
        trip.press(key)
        trip.shot(name, title)
    trip.press("/")
    trip.type("Part 3")
    trip.shot("search", "Searching the text")
    trip.press("enter")
    trip.shot("found", "The first match")
    trip.press("n")
    trip.shot("next match", "The next match")
    trip.press("N")
    trip.press("v")
    trip.press("j", "j", "j")
    trip.shot("selection", "A selection made with the keys")
    trip.press("y")
    trip.shot("copied", "The selection copied", calm=False)
    trip.press("esc")
    trip.shot("left", "Back to typing")
    lead(trip, "/")
    trip.shot("find", "Find, straight from the keys after the leader")
    trip.press("esc")


@journey("a terminal", "windows", base=LIVED)
def terminal(trip):
    trip.app.clear()
    trip.command("New terminal")
    trip.shot("opens", "A terminal window")
    trip.session.type("for i in $(seq 1 120); do echo line $i of the terminal; done")
    trip.press("enter")
    time.sleep(1)
    trip.shot("output", "A command run in the terminal")
    for keys, name, title, back in (
            (("shift+pgup",), "page up", "Scrolled up a page", None), (("shift+home",), "oldest", "The oldest line", None),
            (("shift+end",), "live", "Back at the live screen", None),
            ((LEADER, "/"), "search", "Searching the screen and what scrolled away", ("esc",)),
            ((LEADER, "v"), "read mode", "The terminal in read mode", ("esc",)),
            ((LEADER, "A"), "select all", "Everything selected, and the button offers ctrl+c to copy it", None),
            (("ctrl+c",), "copy", "ctrl+c copies the selection, and goes to the shell when nothing is selected", ("esc",)),
            ((LEADER, "ctrl+k"), "lock keys", "Every key goes to the shell, the leader too", (LEADER, "ctrl+k")),
            ((LEADER, "ctrl+l"), "clear", "What scrolled away cleared", None),
            ((LEADER, "Z"), "restart", "An idle shell restarts at once", None)):
        trip.press(*keys)
        if name == "search":
            trip.type("line 7")
        time.sleep(0.4)
        trip.shot(name, title)
        if back:
            trip.press(*back)
            trip.steps = []
    # cat -v shows each control key it gets, so the shots show where the leader went
    trip.session.type("cat -v")
    trip.press("enter")
    trip.press(LEADER)
    trip.shot("leader", "The leader's keys over a terminal")
    time.sleep(1.5)
    trip.app.look()
    trip.shot("leader passed", "Nothing followed the leader, so the program got it after the wait")
    trip.press(LEADER, "ctrl+k")
    trip.press(LEADER)
    time.sleep(0.4)
    trip.shot("locked leader", "Locked, the leader goes straight to the program")
    trip.press("ctrl+k")
    time.sleep(0.4)
    trip.shot("unlocked", "The lock's key right after the leader gives the keys back")
    trip.press(LEADER, "Z")
    trip.shot("restart asks", "A program runs in the shell, so restart asks first")
    trip.press("y")
    time.sleep(1)
    trip.shot("restarted", "The shell restarted after the question")
    trip.session.type("exit")
    trip.press("enter")
    time.sleep(1)
    trip.shot("exited", "The shell ended")


@journey("the mouse", "windows", base=LIVED)
def mouse(trip):
    trip.app.clear()
    trip.press(LEADER, "n")
    trip.app.clear()
    cols, rows = trip.world.stage.cols, trip.world.stage.rows

    def point(what, column, row, name, title, click=None):
        trip.session.hover(column, row)
        if click is not None:
            trip.session.click(column, row, click)
        trip.did(what)
        trip.app.look()
        trip.shot(name, title)

    point("move the pointer over the left window", cols // 4, rows // 2, "hover", "The pointer over a window")
    point("click the left window", cols // 4, rows // 2, "click", "A click brings a window to the front", 0)
    point("move the pointer over the edge between the windows", cols // 2, rows // 2, "edge", "The pointer over the edge between two windows")
    trip.session.send(b"\x1b[<0;%d;%dM" % (cols // 2, rows // 2))
    for column in range(cols // 2, cols // 2 + 24, 4):
        trip.session.send(b"\x1b[<32;%d;%dM" % (column, rows // 2))
        time.sleep(0.03)
    trip.session.send(b"\x1b[<0;%d;%dm" % (cols // 2 + 24, rows // 2))
    trip.did("drag the edge to the right")
    trip.app.look()
    trip.shot("resize", "The edge dragged")
    point("move the pointer over the search field of the bar", cols // 2, 1, "bar hover", "The pointer over the bar")
    point("click the search field", cols // 2, 1, "bar click", "A click on the search field opens the palette", 0)
    trip.press("esc")
    point("click with the right button", cols // 4, rows // 2, "right click", "A click with the right button", 2)
    trip.press("esc")
    point("click the close mark of the right window", cols - 6, 3, "close mark", "A click on the close mark of a window", 0)
    trip.app.clear()
    point("click the + of the bar", 7, 1, "plus", "A click on the + opens a space", 0)
    point("click the first space of the bar", 4, 1, "space", "A click on a space shows it", 0)
    trip.ask("Give me a long reply")
    trip.session.wheel(cols // 2, rows // 2, down=False, steps=10)
    trip.did("turn the wheel up")
    trip.app.look()
    trip.shot("wheel", "The wheel scrolls the session")
    trip.session.send(b"\x1b[<0;%d;%dM" % (10, 12))
    for column in range(10, 60, 5):
        trip.session.send(b"\x1b[<32;%d;%dM" % (column, 14))
        time.sleep(0.03)
    trip.session.send(b"\x1b[<0;%d;%dm" % (60, 14))
    trip.did("sweep over the text with the left button held")
    trip.app.look()
    trip.shot("sweep", "A sweep with the mouse selects text")


@journey("many windows", "windows", base=LIVED)
def many(trip):
    trip.app.clear()
    for count in range(2, 13):
        trip.did(f"{LEADER} n")
        trip.session.press(LEADER, "n")
        trip.app.clear()
        if count in (4, 6, 9, 12):
            trip.shot(f"{count} windows", f"{count} sessions in one space")
    lead(trip, "w")
    trip.shot("main column", "Twelve sessions in the main column layout")
    lead(trip, ">")
    lead(trip, ">")
    trip.shot("three main", "Three of them in the main column")
    for _ in range(11):
        lead(trip, "I")
    trip.shot("tabs", "All of them tabs of one window")


@journey("a small terminal", "windows", base=LIVED, started=False)
def small(trip):
    try:
        for cols, rows in ((120, 36), (80, 24), (48, 14)):
            trip.session.resize(cols, rows)
            trip.clear()
            trip.did(f"a terminal of {cols} columns by {rows} rows")
            trip.start()
            trip.app.clear()
            trip.shot(f"{cols} by {rows} session", f"A session in a terminal of {cols} by {rows}", calm=True)
            trip.slash("/settings")
            trip.shot(f"{cols} by {rows} settings", f"The settings in a terminal of {cols} by {rows}")
            trip.press("enter")
            trip.shot(f"{cols} by {rows} page", f"A page of the settings in a terminal of {cols} by {rows}")
            trip.app.clear()
            trip.session.press("ctrl+g")
            trip.app.look()
            trip.did("ctrl+g")
            trip.shot(f"{cols} by {rows} palette", f"The palette in a terminal of {cols} by {rows}")
            trip.session.press("esc")
            trip.app.clear()
            trip.press(LEADER, "n")
            trip.app.clear()
            trip.press(LEADER, "n")
            trip.app.clear()
            trip.shot(f"{cols} by {rows} windows", f"Three sessions in a terminal of {cols} by {rows}")
            trip.did("ctrl+q")
            trip.app.quit()
        trip.start()
        trip.app.clear()
        trip.session.resize(100, 30)
        trip.did("drag the window to 100 columns by 30 rows")
        trip.app.look()
        trip.shot("made smaller", "The window made smaller while icebath runs")
        trip.session.resize()
        trip.did("drag the window over the whole display again")
        trip.app.look()
        trip.shot("made larger", "And made larger again")
        trip.app.quit()
    finally:
        trip.session.resize()
        trip.clear()
