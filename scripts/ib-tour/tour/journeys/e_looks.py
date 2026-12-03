"""How the app looks: every style it can wear, on a chat, on a dialog and on the palette."""

from . import journey
from ..explore import row_name
from ..world import LIVED


def choices(trip, slash):
    """Names of the rows the picker a slash command opens lists, in order."""
    trip.app.clear()
    trip.app.slash(slash)
    names = []
    trip.session.press("home")
    trip.app.look()
    for _ in range(200):
        front = trip.app.look(False).front()
        chosen = front.selected() if front else None
        if chosen is None:
            break
        name = row_name(chosen[2])
        if name in names:
            break
        names.append(name)
        trip.session.press("down", pause=0)
        if not trip.session.until(lambda: trip.chosen() not in (None, chosen), 0.4):
            break
    trip.app.clear()
    return names


def choose(trip, slash, index):
    """Takes the row at the index of the picker a slash command opens."""
    trip.app.clear()
    trip.app.slash(slash)
    trip.session.press("home")
    for _ in range(index):
        trip.session.press("down", pause=0.02)
    trip.app.look()
    trip.app.press("enter")
    trip.app.clear()


@journey("styles", "looks", base=LIVED)
def styles(trip):
    trip.app.clear()
    trip.ask("Show me markdown formatting")
    for index, name in enumerate(choices(trip, "/style")):
        choose(trip, "/style", index)
        trip.did(f"/style, choose {name}")
        trip.shot(f"{name} chat", f"A chat in the style {name}", calm=True)
        trip.slash("/settings")
        trip.shot(f"{name} dialog", f"A dialog in the style {name}")
        trip.app.clear()
        trip.session.press("alt+space")
        trip.app.look()
        trip.did("alt+space")
        trip.shot(f"{name} palette", f"The palette in the style {name}")
        trip.app.clear()
