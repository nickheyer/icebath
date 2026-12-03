"""The tour of icebath: installs it on a machine of its own, goes through everything a person can do with it there, and photographs every
screen into the catalog beside this folder. It takes no arguments; a few variables say what a run does differently:

  ICEBATH_TOUR_BINARY   the icebath to tour, in place of the one make build makes of this checkout
  ICEBATH_TOUR_WORKERS  how many screens tour at once
  ICEBATH_TOUR_ONLY     a pattern: only the sections of the catalog it matches are toured, and the others are left as they are
"""

import os
import queue
import re
import shutil
import signal
import subprocess
import sys
import threading
import time
import traceback
from pathlib import Path

from . import journeys, machine, mock, stage, world
from .catalog import Catalog, slug
from .explore import VIEWS, Explorer, Step

HERE = Path(__file__).resolve().parent.parent
REPO = HERE.parent.parent

# Sections of the catalog the explorer fills beside the one of the views, which every view of the app goes under: what the commands of
# the palette and the slash commands of a chat do that opens no view. It tours a home whose first run is just done, and then a home
# that has been lived in, where only what shows differently is kept, under sections of the same names with this after them
PALETTE = "palette"
SLASHED = "slash"
LIVED_IN = " lived in"


def say(text):
    print(text, file=sys.stderr, flush=True)


def needs():
    """Stops with what to install when a program the tour runs on is missing."""
    missing = [f"{tool} (of {package})" for tool, package in {**stage.NEEDS, **machine.NEEDS}.items() if not shutil.which(tool)]
    if missing:
        sys.exit("The tour needs these programs, which this computer lacks: " + ", ".join(missing) + ".")


def program():
    """The icebath the tour installs: the one the variable names, else the one make build makes of this checkout now."""
    named = os.environ.get("ICEBATH_TOUR_BINARY")
    if named:
        if not os.access(named, os.X_OK):
            sys.exit(f"ICEBATH_TOUR_BINARY names {named}, which is no program.")
        return Path(named).resolve()
    say("Building icebath with make build")
    if subprocess.run(["make", "build"], cwd=REPO).returncode != 0:
        sys.exit("make build failed, so there is no icebath to tour.")
    return REPO / "dist" / "icebath"


def cache():
    """The folder the tour works in. What a run that was killed left there is ended and removed: the programs it started, by the ids
    it wrote down, when they still are the ones it started."""
    root = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache") / "icebath" / "ib-tour"
    root.mkdir(parents=True, exist_ok=True)
    for old in root.glob("run-*"):
        try:
            os.kill(int(old.name.split("-")[1]), 0)
            continue
        except (ValueError, ProcessLookupError):
            pass
        except PermissionError:
            continue
        for noted in old.rglob("*.pid"):
            try:
                pid = int(noted.read_text())
                if str(old) in Path(f"/proc/{pid}/cmdline").read_text():
                    os.kill(pid, signal.SIGKILL)
            except (OSError, ValueError):
                pass
        time.sleep(0.2)
        machine.scrub(old)
    return root


class Tour:
    def __init__(self):
        needs()
        self.only = re.compile(os.environ.get("ICEBATH_TOUR_ONLY") or "")
        self.root = cache()
        self.work = self.root / f"run-{os.getpid()}"
        self.media = world.release(program(), REPO / "scripts" / "install.sh", self.root / "release")
        self.catalog = Catalog(HERE / "catalog")
        count = int(os.environ.get("ICEBATH_TOUR_WORKERS") or max(1, min(12, (os.cpu_count() or 2) // 2)))
        self.worlds = [world.World(self.work / f"w{index}", self.work / "kept", self.media, f"w{index}") for index in range(count)]
        self.provider = mock.Provider()
        self.notes = []
        self.lock = threading.Lock()
        self.sections = set()
        self.started = time.monotonic()
        self.stopping = False

    def log(self, text):
        if self.stopping:
            return
        with self.lock:
            self.notes.append(text)
        say(f"  ! {text}")

    def wanted(self, section):
        return bool(self.only.search(section))

    def run(self):
        # A signal that ends the tour ends it as ctrl+c does, so the screens and machines it started end with it
        def ended(*_):
            raise KeyboardInterrupt
        for sent in (signal.SIGTERM, signal.SIGHUP):
            signal.signal(sent, ended)
        try:
            self.each(lambda w: w.open())
            found = journeys.load()
            first = self.worlds[0]
            # The homes the rest of the tour starts from are made first, one journey after another
            for journey in [each for each in found if each.keeps]:
                self.trip(first, journey)
            work = queue.Queue()
            for journey in [each for each in found if not each.keeps and self.wanted(each.section)]:
                work.put(("journey", journey))
            self.each(lambda w: self.labor(w, work, None, None))
            marks = {}
            for base, suffix in ((world.READY, ""), (world.LIVED, LIVED_IN)):
                # Every view goes under one section whatever opened it, so a tour of the views is a tour of both kinds of command
                kinds = [kind for kind in (PALETTE, SLASHED) if self.wanted(kind + suffix) or self.wanted(VIEWS + suffix)]
                if not kinds or self.stopping:
                    continue
                commands, slashes = self.commands(first, base)
                # The ways in that took the most screens in the catalog of the run before go first, so the longest does not start last
                took = self.catalog.sizes(VIEWS)
                commands.sort(key=lambda command: -took.get(slug(command[1]), 0))
                slashes.sort(key=lambda name: -took.get(slug(name), 0))
                for command in commands if PALETTE in kinds else []:
                    work.put(("command", command))
                for name in slashes if SLASHED in kinds else []:
                    work.put(("slash", name))
                self.sections.update(kind + suffix for kind in kinds)
                if len(kinds) == 2:
                    self.sections.add(VIEWS + suffix)
                self.claims = {}
                self.each(lambda w: self.labor(w, work, base, suffix, marks))
        except KeyboardInterrupt:
            say("Stopping the tour")
            return 130
        finally:
            self.stopping = True
            self.provider.close()
            self.each(lambda w: w.close(), quiet=True)
            machine.scrub(self.work)
        pictures, texts = self.catalog.close(self.sections)
        took = int(time.monotonic() - self.started)
        say(f"{pictures} screenshots and {texts} texts in {HERE / 'catalog'}, {took // 60} min {took % 60} s")
        if self.notes:
            say(f"{len(self.notes)} things did not go as the tour expected:")
            for note in self.notes:
                say(f"  {note}")
            return 1
        return 0

    def each(self, work, quiet=False):
        """Does the work on every world at once and waits for all of them."""
        failed = []

        def one(w):
            try:
                work(w)
            except Exception:
                if not quiet:
                    failed.append(traceback.format_exc())

        threads = [threading.Thread(target=one, args=(w,)) for w in self.worlds]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        if failed:
            raise RuntimeError("A screen of the tour failed:\n" + "\n".join(failed))

    def trip(self, w, journey):
        """Takes one journey on a world, from the home it starts from."""
        toured = self.wanted(journey.section) or journey.keeps
        if not toured:
            return
        say(f"[{w.name}] {journey.section} › {journey.name}")
        self.sections.add(journey.section)
        try:
            if journey.base is None:
                w.fresh(journey.root)
            else:
                w.back(journey.base, start=journey.started)
            trip = journeys.Trip(w, self.catalog, journey, self.log, self.provider)
            try:
                journey.run(trip)
            finally:
                trip.end()
            if journey.keeps:
                w.keep(journey.keeps)
        except Exception as failure:
            self.log(f"{journey.section} › {journey.name} stopped: {failure!r}\n{traceback.format_exc()}")
            if journey.keeps and not self.stopping:
                raise

    def commands(self, w, base):
        """Every command of the palette, each under a name of its own, and every slash command of a chat, as a home lists them."""
        w.back(base)
        w.app.clear()
        listed = w.app.commands()
        titles = {}
        for _, title, _, _ in listed:
            titles[title] = titles.get(title, 0) + 1
        seen, named = {}, []
        for heading, title, detail, key in listed:
            seen[title] = seen.get(title, 0) + 1
            name = title if titles[title] == 1 else f"{title} {seen[title]}"
            named.append((heading, title, detail, name))
        # The skills a chat lists as slash commands are messages to the agent, not commands of the app
        slashes = [name for heading, name in w.app.slashes() if heading != "SKILLS"]
        say(f"The palette of the {base} home lists {len(named)} commands, and its chat {len(slashes)} slash commands")
        return named, slashes

    def labor(self, w, work, base, suffix, marks=None):
        """Takes work off the queue until none is left: journeys, and commands for the explorer of this world, which starts over from
        the home named."""
        explorer = None
        while not self.stopping:
            try:
                kind, item = work.get_nowait()
            except queue.Empty:
                return
            if kind == "journey":
                self.trip(w, item)
                continue
            if kind == "slash":
                section, name, step = SLASHED, item, Step("slash", item)
            else:
                heading, title, detail, name = item
                section, step = PALETTE, Step("command", title, label=name, detail=detail)
            if explorer is None:
                # The tour of a home lived in keeps only what shows differently from the tour of the home before it
                explorer = Explorer(w.app, lambda: w.back(base), self.catalog, self.claims, self.lock, self.log,
                                    marks if not suffix else {}, marks if suffix else None, suffix)
            before, noted, began = explorer.taken, explorer.noted, time.monotonic()
            try:
                explorer.tour(step, section)
            except Exception as failure:
                self.log(f"{section}{suffix} › {name} stopped: {failure!r}\n{traceback.format_exc()}")
                explorer.dirty = True
            say(f"[{w.name}] {section}{suffix} › {name}: {explorer.taken - before} screenshots, {explorer.noted - noted} texts, "
                f"{int(time.monotonic() - began)} s, {work.qsize()} left")

    claims = {}


def main():
    sys.exit(Tour().run())


if __name__ == "__main__":
    main()
