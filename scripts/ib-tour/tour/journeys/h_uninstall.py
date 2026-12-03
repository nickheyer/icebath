"""Removing icebath from the machine with its own uninstall, every way it offers, and what each leaves behind."""

import time

from . import journey
from .a_install import FROM
from ..explore import row_name
from ..world import LIVED


def opened(trip):
    """Opens the uninstall and waits until it looked at what icebath left on the machine."""
    trip.app.clear()
    trip.slash("/uninstall")
    trip.wait(r"REMOVES|STAYS|Nothing of icebath", 60)
    trip.session.rest(quiet=0.6)


def ways(trip):
    """Names of the ways to uninstall the screen offers, in order, the list of them left open."""
    trip.press("enter")
    names = []
    for _ in range(12):
        chosen = trip.chosen()
        if chosen is None or row_name(chosen[2]) in names:
            break
        names.append(row_name(chosen[2]))
        trip.session.press("down")
        trip.app.look()
    return names


LEFT = "hash -r; command -v icebath; ls -A ~ ~/.config ~/.config/icebath ~/.local/share ~/.local/bin; tail -n 3 ~/.bashrc; cat /tmp/icebath-uninstall-*.log"
LEFT_FOR_EVERYONE = "hash -r; command -v icebath; ls -A /usr/local/bin /usr/local/lib ~ ~/.config; cat /tmp/icebath-uninstall-*.log"


def removed(trip, index, name, left=LEFT):
    """Uninstalls the way at the index of the ways the uninstall offers, from the app as it stands, through to the shell after it."""
    opened(trip)
    trip.session.press("enter")
    trip.app.look()
    trip.session.press("home")
    for _ in range(index):
        trip.session.press("down")
    trip.app.press("enter")
    trip.wait(r"REMOVES|STAYS", 60)
    trip.session.rest(quiet=0.6)
    trip.shot(f"{name}", f"{name}: what goes and what stays")
    trip.press("end")
    trip.shot(f"{name} rest", f"{name}: the rest of the list")
    trip.press("ctrl+d")
    trip.type(trip.world.machine.host)
    trip.shot(f"{name} named", f"{name}: the name typed")
    trip.press("enter")
    trip.wait(r"The uninstall ended|could not|stopped", 180)
    trip.session.rest(quiet=0.8)
    trip.shot(f"{name} ended", f"{name}: what the uninstall did")
    if trip.front() and trip.front().button("Copy"):
        trip.press("c")
        trip.shot(f"{name} copied", f"{name}: the report copied")
    trip.press("enter")
    trip.session.until(lambda: not trip.session.fullscreen, 30)
    time.sleep(2)
    trip.session.rest(quiet=0.8)
    trip.shot(f"{name} closed", f"{name}: icebath closed")
    trip.clear()
    trip.run(left)
    trip.shot(f"{name} left", f"{name}: what is left on the machine")
    # An uninstall that left the program leaves an icebath that starts as it did the first time
    if trip.world.machine.run(["/bin/sh", "-c", "test -x ~/.local/bin/icebath || test -x /usr/local/bin/icebath"]).returncode == 0:
        trip.clear()
        trip.start()
        trip.shot(f"{name} starts", f"{name}: icebath started after it")
        trip.app.clear()
        trip.did("ctrl+q")
        trip.app.quit()


@journey("every way", "uninstall", base=LIVED)
def every_way(trip):
    opened(trip)
    trip.shot("opens", "The uninstall: what goes and what stays")
    names = ways(trip)
    trip.shot("ways", "The ways to uninstall")
    trip.press("esc")
    trip.press("ctrl+d")
    trip.shot("asks", "Nothing goes until the name of the computer is typed")
    trip.type("another")
    trip.press("enter")
    trip.shot("wrong name", "Another name is refused")
    trip.press("esc")
    for index, name in enumerate(names):
        trip.world.back(LIVED)
        trip.did(f"start over, /uninstall, choose {name}")
        removed(trip, index, name)


@journey("for everyone", "uninstall", root=True)
def for_everyone(trip):
    trip.run(FROM, timeout=300)
    trip.clear()
    trip.start()
    trip.settled()
    trip.app.clear()
    opened(trip)
    trip.shot("opens", "The uninstall of an icebath installed for everyone of the computer")
    names = ways(trip)
    trip.press("esc")
    trip.app.clear()
    removed(trip, names.index("Everything") if "Everything" in names else len(names) - 1, "Everything", LEFT_FOR_EVERYONE)
