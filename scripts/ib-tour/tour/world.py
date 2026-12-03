"""What a part of the tour works on: a screen of its own, a machine of its own, and icebath on it, started over from a home kept earlier
whenever the part needs the app as it was. The tour keeps a few homes to start from: one with icebath just installed, one with its first
run done, and one that has been lived in."""

import hashlib
import io
import os
import platform
import shutil
import subprocess
import tarfile
import time
from pathlib import Path

from .app import App
from .machine import Machine
from .stage import Stage

# Where the machine finds the release it installs icebath from, and the install script of this checkout
MEDIA = "/media/icebath"

# Homes the tour keeps to start over from
INSTALLED, READY, LIVED = "installed", "ready", "lived"


def version(binary):
    """The version the program was built as, which its release archive is named by: what go says of the program, else a version that
    names the tour."""
    try:
        said = subprocess.run(["go", "version", "-m", str(binary)], capture_output=True, text=True, timeout=60).stdout
    except (OSError, subprocess.TimeoutExpired):
        said = ""
    for line in said.splitlines():
        words = line.split()
        if words[:1] == ["mod"] and len(words) >= 3 and words[2].startswith("v"):
            return words[2].split("+")[0]
    return "v0.0.0-tour"


def release(binary, script, folder):
    """Lays out the folder a release of icebath is installed from with no network: the archive of the program for this computer, its
    checksums, and the install script. The archive is made anew only when the program changed."""
    folder = Path(folder)
    folder.mkdir(parents=True, exist_ok=True)
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    name = f"icebath_{version(binary).lstrip('v')}_linux_{arch}.tar.gz"
    stat = os.stat(binary)
    stamp = f"{name} {stat.st_size} {stat.st_mtime_ns}\n"
    kept = folder / ".made"
    if not (kept.exists() and kept.read_text() == stamp and (folder / name).exists()):
        for old in folder.glob("icebath_*.tar.gz"):
            old.unlink()
        packed = io.BytesIO()
        with tarfile.open(fileobj=packed, mode="w:gz", compresslevel=1) as archive:
            member = archive.gettarinfo(str(binary), arcname="icebath")
            member.mode, member.uid, member.gid, member.uname, member.gname = 0o755, 0, 0, "root", "root"
            with open(binary, "rb") as program:
                archive.addfile(member, program)
        (folder / name).write_bytes(packed.getvalue())
        digest = hashlib.sha256(packed.getvalue()).hexdigest()
        (folder / "checksums.txt").write_text(f"{digest}  {name}\n")
        kept.write_text(stamp)
    shutil.copy(script, folder / "install.sh")
    return folder


class World:
    """One screen, one machine and the app on it."""

    def __init__(self, work, kept, media, name="w"):
        self.work = Path(work)
        self.name = name
        self.stage = Stage(self.work / "stage")
        self.machine = Machine(self.work / "machine", kept)
        self.machine.shown.append((media, MEDIA, False))
        self._others = {}
        self.app = None

    def open(self):
        """Starts the screen. The machine starts with the first home it is given."""
        first = self.stage.start()
        self.app = App(self.stage, self.machine, first)

    def close(self):
        if self.app is not None:
            self.app.close()
        for machine in (self.machine, *self._others.values()):
            machine.stop()
        self.stage.stop()

    def fresh(self, root=False):
        """A machine nobody has used: a new account with nothing of icebath on it, and a shell open in it. The account is the
        person's, or root for a tour of what icebath does for everyone of a computer."""
        self.app.close()
        self._account(root)
        self.machine.make()
        self.app.open()

    def _account(self, root):
        """Has the world run on the machine of the person, or on one whose account is root."""
        if root == self.machine.root:
            return
        self.machine.stop()
        other = self._others.get(root)
        if other is None:
            other = Machine(self.work / ("machine-root" if root else "machine"), self.machine.kept, root=root)
            other.shown = self.machine.shown
        self._others[self.machine.root] = self.machine
        self.machine = self.app.machine = other

    def keep(self, label):
        """Keeps the home as it stands under the label, with everything in it at rest."""
        self.app.close()
        self.machine.stop()
        self.machine.keep(label)

    def back(self, label, start=True):
        """Starts over from the home kept under the label: a shell in it, and the app started unless told not to."""
        self.app.close()
        self._account(False)
        self.machine.back(label)
        self.app.open()
        if start:
            self.app.start()
