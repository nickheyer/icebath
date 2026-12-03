from . import journey
from ..explore import row_name
from ..world import INSTALLED, READY

SETUP = "Set up icebath"


def step(trip):
    front = trip.app.look().front()
    chosen = front.selected() if front and front.trail == (SETUP,) else None
    return row_name(chosen[2]) if chosen else None


def back(trip):
    for _ in range(8):
        front = trip.app.look().front()
        if front is not None and front.trail == (SETUP,):
            return
        trip.session.press("esc")
    trip.log(f"{trip.journey.name} {SETUP}")


def model_step(trip):
    front = trip.app.look(False).front()
    return front is not None and bool(front.trail) and front.trail[-1].endswith("Model")


def each(trip, word):
    seen = []
    while True:
        name = step(trip)
        if name is None or name in seen:
            return seen
        seen.append(name)
        trip.press("enter")
        trip.shot(f"{word} {name}", f"The step {name} opened")
        back(trip)
        if step(trip) == name:
            trip.session.press("down")


@journey("first start", "first-run", base=INSTALLED, started=False, keeps=READY)
def first_start(trip):
    trip.start()
    trip.settled()
    trip.shot("opens", "The first start asks for the one step icebath needs, the model, alone")
    trip.press("esc")
    trip.shot("settled", "The step closed onto the window, and what the first start said by itself")
    trip.type("Hello, is anyone there?")
    trip.press("enter")
    trip.session.until(lambda: model_step(trip), 20)
    trip.shot("no model", "A message sent with no model opens the Model step again")
    trip.press("esc")
    trip.shot("kept", "The message waits in the box, and the bar names the new session by the start of its id")
    trip.wipe()
    trip.slash("/setup")
    trip.shot("steps", "The steps of the first run, opened with /setup", calm=True)
    each(trip, "step")
    trip.shot("gone through", "Every step of the quick way gone through")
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
