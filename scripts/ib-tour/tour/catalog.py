"""The catalog of the tour: every screenshot under a name that says where it was taken, beside the text the screen showed, with one list of
them all. A view that shows the form of one photographed before it, with other things in it, is kept as its text alone. A run writes the
catalog anew in place: a screenshot whose screen looks as the one in its file does keeps that file untouched, one that changed is written
over, and one no run takes any more is removed, so the folder always holds exactly one run, and the files a run touched are the screens
that changed."""

import json
import re
import threading
import unicodedata
import zlib
from dataclasses import dataclass, field
from pathlib import Path

from . import png, screen

MANIFEST = "manifest.json"
INDEX = "README.md"


def slug(text):
    """The text as a file name: lower case words joined by dashes."""
    plain = unicodedata.normalize("NFKD", text).encode("ascii", "ignore").decode()
    return re.sub(r"[^a-z0-9]+", "-", plain.lower()).strip("-")[:60] or "x"


@dataclass
class Shot:
    """One screen of the tour: where in the catalog it goes, what it shows, and how the tour got there."""
    path: tuple
    title: str
    steps: list
    lines: list
    file: str = ""
    # Other ways into the app that open this same view, each as its steps
    also: list = field(default_factory=list)
    # File of the screenshot whose form this screen shows with other things in it, for a screen kept as its text alone. While a
    # run is under way, the files it may be, the first of them the catalog holds as the run ends being the one
    like: object = ""


class Catalog:
    """The folder of screenshots. Shots are added from any thread while the tour runs; the files are settled when it closes."""

    def __init__(self, root):
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self._lock = threading.Lock()
        self.shots = {}
        try:
            self.before = {entry["file"]: entry for entry in json.loads((self.root / MANIFEST).read_text())["shots"]}
        except (OSError, ValueError, KeyError):
            self.before = {}

    def sizes(self, section):
        """How many screens the folder holds from the run before under each name of the section, and under each name one below."""
        counts = {}
        for path in (self.root / slug(section)).rglob("*.txt"):
            for name in path.relative_to(self.root).parts[1:3]:
                name = name[:-4] if name.endswith(".txt") else name
                counts[name] = counts.get(name, 0) + 1
        return counts

    def same(self, stage, pixels, lines, target):
        """Whether a screen looks as the screenshot in the file does: it says the same, the texts that differ from run to run read as
        marks of their kind, and its pixels are the same but in the cells of the fields those texts stand in."""
        try:
            was, width, height = png.decode(target.read_bytes())
            said = target.with_suffix(".txt").read_text().split("\n")
        except (OSError, ValueError, zlib.error):
            return False
        if (width, height) != (stage.width, stage.height):
            return False
        if was == pixels:
            return True
        if said_steady(said) != said_steady(lines):
            return False
        cell_wide, cell_high, stride = stage.width // stage.cols, stage.height // stage.rows, stage.width * 3
        left_out = {}
        for text in (said, lines):
            for row, line in enumerate(text):
                for start, end in screen.volatile(line):
                    left_out.setdefault(row, set()).update(range(start, end))
        for y in range(stage.height):
            old, new = was[y * stride:(y + 1) * stride], pixels[y * stride:(y + 1) * stride]
            if old == new:
                continue
            out = left_out.get(y // cell_high, ())
            for column in range(stage.cols):
                at = column * cell_wide * 3
                if column not in out and old[at:at + cell_wide * 3] != new[at:at + cell_wide * 3]:
                    return False
        return True

    def add(self, stage, raw, shot):
        """Adds a screenshot under its path. One whose screen looks as the one in its file does keeps that file and the text beside
        it; whether it was new to this run, false for a path taken already."""
        name = self.name(shot.path)
        shot.file = name + ".png"
        with self._lock:
            if shot.file in self.shots:
                return False
            self.shots[shot.file] = shot
            # A screen kept as its text alone gives way to its photograph
            self.shots.pop(name + ".txt", None)
        target = self.root / shot.file
        pixels = stage.pixels(raw)
        if not self.same(stage, pixels, shot.lines, target):
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(png.encode(pixels, stage.width, stage.height))
            self._write(target.with_suffix(".txt"), shot.lines)
        return True

    def text(self, shot):
        """Adds a screen as its text alone, under its path. Whether it was new to this run."""
        name = self.name(shot.path)
        shot.file = name + ".txt"
        with self._lock:
            if shot.file in self.shots or name + ".png" in self.shots:
                return False
            self.shots[shot.file] = shot
        # A text that says what its file says, the texts that differ from run to run read as marks of their kind, keeps the file
        target = self.root / shot.file
        try:
            kept = said_steady(target.read_text().split("\n")) == said_steady(shot.lines)
        except OSError:
            kept = False
        if not kept:
            self._write(target, shot.lines)
        return True

    @staticmethod
    def name(path):
        """File a screen at the path goes to, without its ending."""
        return "/".join(slug(part) for part in path)

    def _write(self, target, lines):
        text = "\n".join(line.rstrip() for line in lines).rstrip("\n") + "\n"
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)

    def close(self, sections):
        """Settles the folder after a run: removes the files no screen of the run owns, and writes the list and the index. Only the
        sections the run toured are cleaned, so a run of one section leaves the others as they were. How many screenshots and how
        many texts alone the catalog holds."""
        for entry in self.before.values():
            if entry["file"].split("/")[0] not in sections and (self.root / entry["file"]).exists():
                self.shots.setdefault(entry["file"], Shot(tuple(entry["path"]), entry["title"], entry["steps"], [], entry["file"],
                                                          entry.get("also", []), entry.get("like", "")))
        # Several parts of the tour reach the same view, and which of them is first differs from run to run: the way that is told
        # as the one to it is the shortest, so the list says the same after every run
        for shot in self.shots.values():
            ways = sorted({tuple(way) for way in [shot.steps, *shot.also]}, key=lambda way: (len(way), way))
            shot.steps, shot.also = list(ways[0]), [list(way) for way in ways[1:]]
            if not isinstance(shot.like, str):
                shot.like = next((file for file in shot.like if file in self.shots), "")
        kept = set(self.shots)
        for path in sorted(self.root.rglob("*"), reverse=True):
            relative = path.relative_to(self.root).as_posix()
            if path.is_dir():
                if not any(path.iterdir()):
                    path.rmdir()
            elif relative not in (MANIFEST, INDEX) and relative not in kept and str(Path(relative).with_suffix(".png")) not in kept:
                path.unlink()
        ordered = [self.shots[name] for name in sorted(self.shots)]
        listed = {"shots": [{"file": shot.file, "path": list(shot.path), "title": shot.title, "steps": shot.steps,
                             **({"also": shot.also} if shot.also else {}),
                             **({"like": shot.like} if shot.like else {})} for shot in ordered]}
        for name, text in ((MANIFEST, json.dumps(listed, indent=1, ensure_ascii=False) + "\n"), (INDEX, index(ordered))):
            target = self.root / name
            if not target.exists() or target.read_text() != text:
                target.write_text(text)
        pictures = sum(1 for shot in ordered if shot.file.endswith(".png"))
        return pictures, len(ordered) - pictures


def said_steady(lines):
    """What the rows of a screen say, the texts that differ from run to run read as marks of their kind and the blank ends left out."""
    return "\n".join(screen.steady(line.rstrip()) for line in lines).rstrip("\n")


def index(shots):
    """The index of the catalog: every screen under the section and the folder it lies in, with how the tour reached it."""
    pictures = [shot for shot in shots if shot.file.endswith(".png")]
    titles = {shot.file: shot.title for shot in pictures}
    out = ["# The tour of icebath", "",
           f"{len(pictures)} screenshots of icebath in a terminal of 1920 by 1080, taken by `scripts/ib-tour/ib-tour.sh`. "
           "Each one lies beside the text the screen showed. "
           f"{len(shots) - len(pictures)} more screens show the form of one photographed, with other things in it: those are kept as "
           "their text alone, each named with the screenshot of its form. Run the script again to take them anew.", ""]
    sections = {}
    for shot in shots:
        sections.setdefault(shot.path[0], []).append(shot)
    for name, held in sections.items():
        texts = sum(1 for shot in held if not shot.file.endswith(".png"))
        out.append(f"- [{name}](#{slug(name)}): {len(held) - texts} screenshots" + (f", {texts} texts" if texts else ""))
    for name, held in sections.items():
        out += ["", f"## {name}", ""]
        folder = None
        for shot in held:
            parent = " › ".join(shot.path[1:-1])
            if parent != folder:
                folder = parent
                if parent:
                    out += ["", f"### {parent}", ""]
            how = " → ".join(shot.steps)
            line = f"- [{shot.title}]({shot.file})" + (f": {how}" if how else "")
            if shot.also:
                line += ". Also opened by " + "; ".join(" → ".join(way) for way in shot.also)
            if not shot.file.endswith(".png"):
                line += ". Text alone" + (f", the form of [{titles[shot.like]}]({shot.like})" if shot.like in titles else "")
            out.append(line)
    return "\n".join(out) + "\n"
