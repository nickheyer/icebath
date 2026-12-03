from . import journey
from ..explore import row_name
from ..world import LIVED


def choices(trip, slash):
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
        trip.shot(f"{name} session", f"A session in the style {name}", calm=True)
        trip.slash("/settings")
        trip.shot(f"{name} dialog", f"A dialog in the style {name}")
        trip.app.clear()
        trip.session.press("ctrl+g")
        trip.app.look()
        trip.did("ctrl+g")
        trip.shot(f"{name} palette", f"The palette in the style {name}")
        trip.app.clear()


@journey("setting inputs", "settings", base=LIVED)
def inputs(trip):
    trip.app.clear()
    trip.slash("/settings Start at")
    trip.shot("found", "Settings found by their words")
    if trip.row("Start at"):
        trip.press("enter")
        trip.shot("share", "A share opens in percent, its value selected")
        trip.type("60")
        trip.shot("share typed", "A key typed replaces the value selected")
        trip.press("esc")
    trip.app.clear()
    trip.slash("/settings Fallback models")
    if trip.row("Fallback models"):
        trip.press("enter")
        trip.shot("list", "A list setting opens the list control")
        trip.press("enter")
        trip.shot("list add", "Adding an item picks it with the picker of its kind")
    trip.app.clear()
