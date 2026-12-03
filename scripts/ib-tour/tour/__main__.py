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

PALETTE = "palette"
SLASHED = "slash"
LIVED_IN = " lived in"


def say(text):
    print(text, file=sys.stderr, flush=True)


def needs():
    missing = [f"{tool} ({package})" for tool, package in {**stage.NEEDS, **machine.NEEDS}.items() if not shutil.which(tool)]
    if missing:
        sys.exit(", ".join(missing))


def program():
    named = os.environ.get("ICEBATH_TOUR_BINARY")
    if named:
        if not os.access(named, os.X_OK):
            sys.exit(named)
        return Path(named).resolve()
    say("make build")
    if subprocess.run(["make", "build"], cwd=REPO).returncode != 0:
        sys.exit("make build")
    return REPO / "dist" / "icebath"


def cache():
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
        def ended(*_):
            raise KeyboardInterrupt
        for sent in (signal.SIGTERM, signal.SIGHUP):
            signal.signal(sent, ended)
        try:
            self.each(lambda w: w.open())
            found = journeys.load()
            first = self.worlds[0]
            for journey in [each for each in found if each.keeps]:
                self.trip(first, journey)
            work = queue.Queue()
            for journey in [each for each in found if not each.keeps and self.wanted(each.section)]:
                work.put(("journey", journey))
            self.each(lambda w: self.labor(w, work, None, None))
            marks = {}
            for base, suffix in ((world.READY, ""), (world.LIVED, LIVED_IN)):
                kinds = [kind for kind in (PALETTE, SLASHED) if self.wanted(kind + suffix) or self.wanted(VIEWS + suffix)]
                if not kinds or self.stopping:
                    continue
                commands, slashes = self.commands(first, base)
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
            say("130")
            return 130
        finally:
            self.stopping = True
            self.provider.close()
            self.each(lambda w: w.close(), quiet=True)
            machine.scrub(self.work)
        pictures, texts = self.catalog.close(self.sections)
        took = int(time.monotonic() - self.started)
        say(f"{pictures} png {texts} txt {HERE / 'catalog'} {took // 60}m{took % 60:02d}s")
        if self.notes:
            say(f"{len(self.notes)} !")
            for note in self.notes:
                say(f"  {note}")
            return 1
        return 0

    def each(self, work, quiet=False):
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
            raise RuntimeError("\n".join(failed))

    def trip(self, w, journey):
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
            self.log(f"{journey.section} › {journey.name}: {failure!r}\n{traceback.format_exc()}")
            if journey.keeps and not self.stopping:
                raise

    def commands(self, w, base):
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
        slashes = [name for heading, name in w.app.slashes() if heading != "SKILLS"]
        say(f"{base} {PALETTE} {len(named)} {SLASHED} {len(slashes)}")
        return named, slashes

    def labor(self, w, work, base, suffix, marks=None):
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
                explorer = Explorer(w.app, lambda: w.back(base), self.catalog, self.claims, self.lock, self.log,
                                    marks if not suffix else {}, marks if suffix else None, suffix)
            before, noted, began = explorer.taken, explorer.noted, time.monotonic()
            try:
                explorer.tour(step, section)
            except Exception as failure:
                self.log(f"{section}{suffix} › {name}: {failure!r}\n{traceback.format_exc()}")
                explorer.dirty = True
            say(f"[{w.name}] {section}{suffix} › {name}: {explorer.taken - before} png {explorer.noted - noted} txt "
                f"{int(time.monotonic() - began)}s {work.qsize()}")

    claims = {}


def main():
    sys.exit(Tour().run())


if __name__ == "__main__":
    main()
