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

MEDIA = "/media/icebath"

INSTALLED, READY, LIVED = "installed", "ready", "lived"


def version(binary):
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
    def __init__(self, work, kept, media, name="w"):
        self.work = Path(work)
        self.name = name
        self.stage = Stage(self.work / "stage")
        self.machine = Machine(self.work / "machine", kept)
        self.machine.shown.append((media, MEDIA, False))
        self._others = {}
        self.app = None

    def open(self):
        first = self.stage.start()
        self.app = App(self.stage, self.machine, first)

    def close(self):
        if self.app is not None:
            self.app.close()
        for machine in (self.machine, *self._others.values()):
            machine.stop()
        self.stage.stop()

    def fresh(self, root=False):
        self.app.close()
        self._account(root)
        self.machine.make()
        self.app.open()

    def _account(self, root):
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
        self.app.close()
        self.machine.stop()
        self.machine.keep(label)

    def back(self, label, start=True):
        self.app.close()
        self._account(False)
        self.machine.back(label)
        self.app.open()
        if start:
            self.app.start()
