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
    plain = unicodedata.normalize("NFKD", text).encode("ascii", "ignore").decode()
    return re.sub(r"[^a-z0-9]+", "-", plain.lower()).strip("-")[:60] or "x"


@dataclass
class Shot:
    path: tuple
    title: str
    steps: list
    lines: list
    file: str = ""
    also: list = field(default_factory=list)
    like: object = ""


class Catalog:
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
        counts = {}
        for path in (self.root / slug(section)).rglob("*.txt"):
            for name in path.relative_to(self.root).parts[1:3]:
                name = name[:-4] if name.endswith(".txt") else name
                counts[name] = counts.get(name, 0) + 1
        return counts

    def same(self, stage, pixels, lines, target):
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
        name = self.name(shot.path)
        shot.file = name + ".png"
        with self._lock:
            if shot.file in self.shots:
                return False
            self.shots[shot.file] = shot
            self.shots.pop(name + ".txt", None)
        target = self.root / shot.file
        pixels = stage.pixels(raw)
        if not self.same(stage, pixels, shot.lines, target):
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(png.encode(pixels, stage.width, stage.height))
            self._write(target.with_suffix(".txt"), shot.lines)
        return True

    def text(self, shot):
        name = self.name(shot.path)
        shot.file = name + ".txt"
        with self._lock:
            if shot.file in self.shots or name + ".png" in self.shots:
                return False
            self.shots[shot.file] = shot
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
        return "/".join(slug(part) for part in path)

    def _write(self, target, lines):
        text = "\n".join(line.rstrip() for line in lines).rstrip("\n") + "\n"
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)

    def close(self, sections):
        for entry in self.before.values():
            if entry["file"].split("/")[0] not in sections and (self.root / entry["file"]).exists():
                self.shots.setdefault(entry["file"], Shot(tuple(entry["path"]), entry["title"], entry["steps"], [], entry["file"],
                                                          entry.get("also", []), entry.get("like", "")))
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
    return "\n".join(screen.steady(line.rstrip()) for line in lines).rstrip("\n")


def index(shots):
    pictures = [shot for shot in shots if shot.file.endswith(".png")]
    titles = {shot.file: shot.title for shot in pictures}
    out = ["# ib-tour", "", f"{len(pictures)} png, {len(shots) - len(pictures)} txt, 1920x1080, `scripts/ib-tour/ib-tour.sh`", ""]
    sections = {}
    for shot in shots:
        sections.setdefault(shot.path[0], []).append(shot)
    for name, held in sections.items():
        texts = sum(1 for shot in held if not shot.file.endswith(".png"))
        out.append(f"- [{name}](#{slug(name)}): {len(held) - texts} png" + (f", {texts} txt" if texts else ""))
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
                line += "; " + "; ".join(" → ".join(way) for way in shot.also)
            if not shot.file.endswith(".png"):
                line += " txt" + (f" [{titles[shot.like]}]({shot.like})" if shot.like in titles else "")
            out.append(line)
    return "\n".join(out) + "\n"
