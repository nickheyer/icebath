import re
import time

from . import journey
from ..world import LIVED

ADDRESS = "127.0.0.1:7477"


@journey("a server and a terminal", "server", base=LIVED, started=False)
def server(trip):
    trip.run("icebath server --help")
    trip.shot("help", "What icebath server does")
    trip.clear()
    trip.run(f"icebath config set server.address {ADDRESS}")
    trip.run("icebath server", wait=r"(?i)listen|serving|ready|started|%s" % re.escape(ADDRESS), timeout=60)
    time.sleep(2)
    trip.shot("running", "The server running in its terminal")
    serving = trip.app
    window = trip.terminal()
    trip.show(window)
    settings = trip.world.machine.run(["/bin/sh", "-c", "cat ~/.config/icebath/config.yaml"]).stdout
    found = re.search(r"^\s*token:\s*[\"']?([^\s\"']+)", settings, re.M)
    password = found.group(1) if found else ""
    if not password:
        trip.log(f"{trip.journey.name} server.token")
    trip.clear()
    trip.start()
    trip.app.clear()
    trip.slash("/server")
    trip.shot("server page", "The server page of a terminal on its own server")
    trip.app.clear()
    trip.did("ctrl+q")
    trip.app.quit()
    trip.clear()
    trip.run(f"icebath connect http://icebath:wrong@{ADDRESS}")
    trip.start()
    trip.app.clear()
    trip.shot("refused", "A terminal whose server refuses its password opens on its own")
    trip.did("ctrl+q")
    trip.app.quit()
    trip.clear()
    trip.run(f"icebath connect http://icebath:{password}@{ADDRESS}")
    trip.shot("connect", "The profile set to run on the server")
    trip.clear()
    trip.start()
    trip.app.clear()
    trip.shot("terminal", "A terminal that runs on the server")
    trip.slash("/server")
    trip.shot("connected page", "The server page of a terminal on the server")
    trip.app.clear()
    trip.ask("Hello from a terminal of the server")
    trip.shot("session", "A session that runs on the server")
    trip.show(serving)
    trip.did("look at the terminal of the server")
    trip.shot("serving", "The server while a terminal uses it")
    trip.did("ctrl+c")
    trip.session.press("ctrl+c")
    trip.session.rest(quiet=1.0, timeout=30)
    trip.shot("stopped", "The server stopped")
    trip.show(window)
    time.sleep(3)
    trip.did("look at the terminal again")
    trip.shot("orphaned", "The terminal once its server is gone", calm=False)
    trip.app.quit()
    trip.clear()
    trip.start()
    trip.shot("unreached", "A terminal whose server does not answer opens on its own")
    trip.app.clear()
    trip.app.quit()
    trip.clear()
    trip.run("icebath disconnect")
    trip.shot("disconnect", "The profile back on its own server")
