"""icebath as a server: started in one terminal, and a window in another terminal set to run on it."""

import re
import time

from . import journey
from ..world import LIVED

ADDRESS = "127.0.0.1:7477"


@journey("a server and a window", "server", base=LIVED, started=False)
def server(trip):
    trip.run("icebath server --help")
    trip.shot("help", "What icebath server does")
    trip.clear()
    # The server of the tour listens beside whatever this computer already runs on the usual port
    trip.run(f"icebath config set server.address {ADDRESS}")
    trip.run("icebath server", wait=r"(?i)listen|serving|ready|started|%s" % re.escape(ADDRESS), timeout=60)
    time.sleep(2)
    trip.shot("running", "The server running in its terminal")
    serving = trip.app
    window = trip.terminal()
    trip.show(window)
    # The password the server made for itself as it first started, which a person reads off its page in a window
    settings = trip.world.machine.run(["/bin/sh", "-c", "cat ~/.config/icebath/config.yaml"]).stdout
    found = re.search(r"^\s*token:\s*[\"']?([^\s\"']+)", settings, re.M)
    password = found.group(1) if found else ""
    if not password:
        trip.log("server: the server kept no password in its settings")
    trip.clear()
    trip.start()
    trip.app.clear()
    trip.slash("/server")
    trip.shot("server page", "The server page of a window on its own server")
    trip.app.clear()
    trip.did("ctrl+q")
    trip.app.quit()
    trip.clear()
    trip.run(f"icebath connect http://icebath:wrong@{ADDRESS}")
    trip.start()
    trip.app.clear()
    trip.shot("refused", "A window whose server refuses its password opens on its own")
    trip.did("ctrl+q")
    trip.app.quit()
    trip.clear()
    trip.run(f"icebath connect http://icebath:{password}@{ADDRESS}")
    trip.shot("connect", "The profile set to run on the server")
    trip.clear()
    trip.start()
    trip.app.clear()
    trip.shot("window", "A window that runs on the server")
    trip.slash("/server")
    trip.shot("connected page", "The server page of a window on the server")
    trip.app.clear()
    trip.ask("Hello from a window of the server")
    trip.shot("chat", "A chat that runs on the server")
    trip.show(serving)
    trip.did("look at the terminal of the server")
    trip.shot("serving", "The server while a window uses it")
    trip.did("ctrl+c")
    trip.session.press("ctrl+c")
    trip.session.rest(quiet=1.0, timeout=30)
    trip.shot("stopped", "The server stopped")
    trip.show(window)
    time.sleep(3)
    trip.did("look at the window again")
    trip.shot("orphaned", "The window once its server is gone", calm=False)
    trip.app.quit()
    trip.clear()
    trip.start()
    trip.shot("unreached", "A window whose server does not answer opens on its own")
    trip.app.clear()
    trip.app.quit()
    trip.clear()
    trip.run("icebath disconnect")
    trip.shot("disconnect", "The profile back on its own server")
