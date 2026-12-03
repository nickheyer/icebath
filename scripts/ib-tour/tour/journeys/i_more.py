"""What is left of a day with icebath: profiles, leaving the app and coming back to it, and a provider that does not answer."""

import time

from . import journey
from ..world import LIVED


@journey("profiles", "profiles", base=LIVED, started=False)
def profiles(trip):
    trip.run("icebath profile create work --clone")
    trip.run("icebath profile describe work 'What I do at work'")
    trip.run("icebath profiles")
    trip.shot("created", "A second profile made at the shell")
    trip.clear()
    trip.start("icebath -p work")
    trip.app.clear()
    trip.shot("on work", "icebath opened on the other profile")
    trip.slash("/profiles")
    trip.shot("profiles", "The profiles of this computer")
    trip.app.clear()
    trip.press("alt+n")
    trip.shot("new chat", "A new chat asks which profile it is on")
    trip.app.clear()
    trip.did("ctrl+q")
    trip.app.quit()
    trip.clear()
    trip.run("icebath profile use work; icebath profile; icebath profile delete work --yes; icebath profiles")
    trip.shot("used and deleted", "The profile made the one icebath opens with, then deleted")


@journey("leaving", "leaving", base=LIVED)
def leaving(trip):
    trip.app.clear()
    trip.press("ctrl+c")
    trip.shot("once", "ctrl+c once asks for it again")
    trip.press("ctrl+c")
    trip.session.until(lambda: not trip.session.fullscreen, 15)
    trip.session.rest(quiet=0.5)
    trip.shot("twice", "ctrl+c twice quits")
    trip.clear()
    trip.start("icebath -c")
    trip.app.clear()
    trip.shot("continued", "icebath -c comes back to the session")
    if trip.command("Suspend"):
        trip.session.until(lambda: not trip.session.fullscreen, 15)
        trip.session.rest(quiet=0.5)
        trip.shot("suspended", "icebath suspended to the shell")
        trip.did("$ fg")
        trip.session.type("fg")
        trip.session.press("enter")
        trip.session.until(lambda: trip.session.fullscreen, 15)
        trip.app.look()
        trip.shot("resumed", "fg brings icebath back")
    trip.slash("/quit")
    trip.session.until(lambda: not trip.session.fullscreen, 15)
    trip.session.rest(quiet=0.5)
    trip.shot("quit", "/quit leaves icebath")


@journey("a provider that does not answer", "chat", base=LIVED, started=False)
def unreachable(trip):
    trip.run("icebath config set providers.custom.base_url http://127.0.0.1:9/v1")
    trip.clear()
    trip.start()
    trip.app.clear()
    trip.ask("Hello, are you there?", until=r"try 1 of|could not|can't reach", timeout=60)
    time.sleep(1)
    trip.shot("retrying", "The provider does not answer, and icebath tries again")
    trip.wait(r"could not get a reply|unreachable|did not answer", 90)
    trip.shot("gave up", "What icebath says once the provider stays silent")
    trip.press("esc")
    time.sleep(1)
    trip.shot("stopped", "The reply stopped by hand")
