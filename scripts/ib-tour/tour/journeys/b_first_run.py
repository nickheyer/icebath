"""The first time icebath is started after an install: the steps of setting it up, each opened once, and what the first start finishes by
itself, the completions of the shell and the programs the features use."""

from . import journey
from ..explore import row_name
from ..world import INSTALLED, READY

SETUP = "Set up icebath"


def step(trip):
    """Name of the step the marker stands on in the list of the steps, None when the list is not in front."""
    front = trip.app.look().front()
    chosen = front.selected() if front and front.trail == (SETUP,) else None
    return row_name(chosen[2]) if chosen else None


def back(trip):
    """Steps back to the list of the steps from whatever a step opened."""
    for _ in range(8):
        front = trip.app.look().front()
        if front is not None and front.trail == (SETUP,):
            return
        trip.session.press("esc")
    trip.log("first run: a step did not lead back to the list of steps")


def each(trip, word):
    """Opens every step from the one the marker stands on to the last, photographing what each opens."""
    seen = []
    while True:
        name = step(trip)
        if name is None or name in seen:
            return seen
        seen.append(name)
        trip.press("enter")
        trip.shot(f"{word} {name}", f"The step {name} opened")
        back(trip)
        # The list moves on to the next step by itself once one was gone through, but for the last
        if step(trip) == name:
            trip.session.press("down")


@journey("first start", "first-run", base=INSTALLED, started=False, keeps=READY)
def first_start(trip):
    trip.start()
    trip.shot("opens", "icebath opens on its first run")
    trip.settled()
    trip.shot("settled", "What the first start did by itself, said in the chat behind")
    each(trip, "step")
    trip.shot("gone through", "Every step of the quick way gone through")
    # The first row chooses how much the first run goes through
    for _ in range(12):
        if step(trip) == "Way":
            break
        trip.session.press("up")
    trip.press("enter")
    trip.shot("way", "Choosing the quick way or every step")
    trip.press("down", "enter")
    trip.shot("every step", "The first run with every step")
    if trip.row("Voice"):
        trip.press("s")
        trip.shot("skipped", "A step skipped")
    trip.press("n")
    trip.shot("next", "On to the next step that is left")
    if trip.row("Model") and trip.front().button("Try"):
        trip.press("t")
        trip.shot("tried", "A step that proves itself, tried")
        back(trip)
    if trip.row("Blank slate"):
        trip.press("enter")
        trip.shot("blank slate", "The blank slate")
        back(trip)
    trip.press("esc")
    trip.shot("closed", "The first run closed before its end")
    trip.slash("/setup")
    trip.shot("again", "The first run opened again where it was left", calm=True)
    trip.press("f")
    trip.shot("finished", "The first run finished", calm=True)
    trip.did("ctrl+q")
    trip.app.quit()
    trip.shot("quit", "Back at the shell")
