"""The computer the tour happens on: a made-up account with a home of its own, on this computer's system files, which it can read and never
change. Nothing of the person's own home, their icebath, their session or its message buses is there, so installing icebath, running its
server and removing it again touch nothing but the folder the machine keeps.

The home is laid over a home kept earlier: what the machine writes goes into a layer of its own, and starting over from the kept home is
dropping that layer, however large the home is."""

import json
import os
import shutil
import subprocess
import time
from pathlib import Path

# Programs the machine is made with, each with the package that brings it
NEEDS = {"bwrap": "bubblewrap", "nsenter": "util-linux"}

# Folders at the root of this computer the machine has none of, and those it has fresh ones of
HIDDEN = {"home", "root", "mnt", "media", "srv", "boot", "efi", "lost+found"}
FRESH = {"proc", "dev", "tmp", "run"}


class MachineError(RuntimeError):
    pass


def scrub(path):
    """Removes the folder with everything in it, the folders a mount of the machine left closed to their owner opened first."""
    if not os.path.lexists(path):
        return
    for folder, inner, _ in os.walk(path):
        for name in inner:
            held = os.path.join(folder, name)
            if not os.path.islink(held):
                os.chmod(held, 0o700)
    shutil.rmtree(path)


class Machine:
    """A made-up account on this computer's system files. It runs from start to stop, every program started in it sharing its processes,
    its /tmp and its home; the home stays in the machine's folder between runs."""

    def __init__(self, work, kept, user="tour", host="icebath", root=False):
        self.work = Path(work)
        # Folder of the homes kept, each under its label, which several machines may start from at once
        self.kept = Path(kept)
        self.user, self.host, self.root = ("root" if root else user), host, root
        self.uid = 0 if root else os.getuid()
        self.gid = 0 if root else os.getgid()
        self.home = "/root" if root else f"/home/{user}"
        # The home the machine starts from, which it only reads, and the layer over it that takes what the machine writes
        self.under = self.work / "skel"
        self.over = self.work / "over"
        # Files and folders of this computer the machine is shown beside its own, each as (path here, path there, whether it may write)
        self.shown = []
        self._holder = None
        self._inside = 0

    def make(self):
        """Makes the machine anew: an account as the system hands a new one out, with the files every new home starts with."""
        self.stop()
        scrub(self.work)
        (self.work / "etc").mkdir(parents=True)
        (self.work / "local").mkdir()
        self.under = self.work / "skel"
        if os.path.isdir("/etc/skel"):
            shutil.copytree("/etc/skel", self.under, symlinks=True)
        else:
            self.under.mkdir()
        self._layer()

    def _layer(self):
        """Gives the home an empty layer to write into."""
        for part in ("over", "scratch"):
            scrub(self.work / part)
            (self.work / part).mkdir(parents=True)

    def _accounts(self):
        """Writes the account files of the machine: this computer's system accounts with the made-up person in place of the real ones."""
        passwd, group = [], []
        for line in Path("/etc/passwd").read_text().splitlines():
            fields = line.split(":")
            if len(fields) > 2 and fields[2].isdigit() and (int(fields[2]) < 1000 or fields[0] == "nobody") and fields[0] != "root":
                passwd.append(line)
        for line in Path("/etc/group").read_text().splitlines():
            fields = line.split(":")
            if len(fields) > 3 and fields[2].isdigit() and (int(fields[2]) < 1000 or fields[0] == "nobody") and fields[0] != "root":
                group.append(":".join(fields[:3]) + ":")
        passwd.insert(0, "root:x:0:0::/root:/bin/bash")
        group.insert(0, "root:x:0:")
        if not self.root:
            passwd.append(f"{self.user}:x:{self.uid}:{self.gid}::{self.home}:/bin/bash")
            group.append(f"{self.user}:x:{self.gid}:")
        (self.work / "etc/passwd").write_text("\n".join(passwd) + "\n")
        (self.work / "etc/group").write_text("\n".join(group) + "\n")
        (self.work / "etc/hostname").write_text(self.host + "\n")
        (self.work / "etc/hosts").write_text(f"127.0.0.1 localhost {self.host}\n::1 localhost {self.host}\n")

    def _system(self):
        """The system files of this computer as the machine sees them: every folder at its root as it is, read only, but the ones a
        machine has none of or has fresh ones of."""
        args = []
        for name in sorted(os.listdir("/")):
            path = "/" + name
            if name in HIDDEN or name in FRESH:
                continue
            if os.path.islink(path):
                args += ["--symlink", os.readlink(path), path]
            elif os.path.isdir(path):
                args += ["--ro-bind", path, path]
        return args

    def _mounts(self):
        """What the machine sees of this computer: its system files, with a home, a /tmp and a /run of its own."""
        args = self._system()
        args += ["--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/run", "--tmpfs", "/home", "--tmpfs", "/root",
                 "--tmpfs", "/var/tmp", "--dir", f"/run/user/{self.uid}", "--chmod", "0700", f"/run/user/{self.uid}",
                 *self._home(self.home), "--chmod", "0700", self.home, "--bind", str(self.work / "local"), "/usr/local"]
        for name in ("passwd", "group", "hostname", "hosts"):
            args += ["--ro-bind", str(self.work / "etc" / name), "/etc/" + name]
        # A resolv.conf that is a link into /run, as systemd-resolved keeps it, leads to the file it names on this computer
        resolv = os.path.realpath("/etc/resolv.conf")
        if resolv != "/etc/resolv.conf" and os.path.exists(resolv):
            args += ["--ro-bind", resolv, resolv]
        for here, there, writes in self.shown:
            args += ["--bind" if writes else "--ro-bind", str(here), there]
        return args

    def _home(self, at):
        """The home as the machine mounts it: the kept home it starts from under the layer it writes into."""
        return ["--overlay-src", str(self.under), "--overlay", str(self.over), str(self.work / "scratch"), at]

    def start(self):
        """Starts the machine: one process that holds it open, which every program started in it joins."""
        if self._holder is not None:
            return
        self._accounts()
        read, write = os.pipe()
        self._holder = subprocess.Popen(
            ["bwrap", "--die-with-parent", "--unshare-user", "--uid", str(self.uid), "--gid", str(self.gid), "--unshare-pid",
             "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try", "--hostname", self.host, *self._mounts(), "--info-fd", str(write),
             "--", "/usr/bin/sleep", "infinity"],
            pass_fds=[write], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        os.close(write)
        with os.fdopen(read) as told:
            said = told.read()
        if not said.strip():
            error = self._holder.stderr.read().decode(errors="replace").strip()
            self._holder.wait()
            self._holder = None
            raise MachineError(f"The machine did not start: {error}")
        self._inside = json.loads(said)["child-pid"]
        (self.work / "holder.pid").write_text(str(self._holder.pid))
        # The sandbox tells its child's id before the child's own namespaces are all there, which the first program to join waits on
        deadline = time.monotonic() + 10
        while subprocess.run(self.command(["/usr/bin/true"]), env=self.env(), capture_output=True).returncode != 0:
            if time.monotonic() > deadline:
                raise MachineError("The machine started and nothing could join it.")
            time.sleep(0.02)

    def stop(self):
        """Ends the machine and every program in it. Its home stays."""
        if self._holder is None:
            return
        self._holder.terminate()
        try:
            self._holder.wait(5)
        except subprocess.TimeoutExpired:
            self._holder.kill()
            self._holder.wait()
        # The home is free for another mount once the last process of the machine is gone, a moment after the one that held it
        deadline = time.monotonic() + 10
        while os.path.exists(f"/proc/{self._inside}") and time.monotonic() < deadline:
            time.sleep(0.01)
        self._holder, self._inside = None, 0

    def command(self, argv, cwd=None):
        """The command line that runs a program inside the machine, in the folder or else the home."""
        return ["nsenter", "--target", str(self._inside), "--user", "--preserve-credentials", "--mount", "--pid", "--ipc", "--uts",
                "--", "/usr/bin/env", f"--chdir={cwd or self.home}", *argv]

    def env(self, **more):
        """The environment a program of the account starts with on a terminal, before any of its startup files ran."""
        env = {
            "HOME": self.home, "USER": self.user, "LOGNAME": self.user, "SHELL": "/bin/bash", "LANG": "en_US.UTF-8",
            "PATH": "/usr/local/sbin:/usr/local/bin:/usr/bin", "XDG_RUNTIME_DIR": f"/run/user/{self.uid}",
        }
        env.update(more)
        return env

    def run(self, argv, **more):
        """Runs a program inside the machine to its end, off any terminal, and returns how it ended with what it printed."""
        return subprocess.run(self.command(argv), env=self.env(**more), capture_output=True, text=True, stdin=subprocess.DEVNULL)

    def keep(self, label):
        """Keeps the home as it is now under the label, for this machine and others to start over from. Nothing runs in it meanwhile."""
        self.stop()
        target = self.kept / label
        scrub(target)
        target.mkdir(parents=True)
        # The home is read as the machine sees it, the layer over the home it started from, and copied out whole
        done = subprocess.run(["bwrap", "--die-with-parent", "--unshare-user", "--uid", str(self.uid), "--gid", str(self.gid),
                               *self._system(), "--proc", "/proc", "--dev", "/dev", *self._home("/from"),
                               "--bind", str(target), "/to", "--", "/usr/bin/cp", "-a", "/from/.", "/to/"],
                              capture_output=True, text=True)
        if done.returncode != 0:
            raise MachineError(f"The home could not be kept as {label}: {done.stderr.strip()}")

    def back(self, label):
        """Starts the home over from the one kept under the label, with nothing running in it."""
        if not (self.kept / label).is_dir():
            raise MachineError(f"No home is kept as {label}.")
        self.stop()
        self.under = self.kept / label
        (self.work / "etc").mkdir(parents=True, exist_ok=True)
        (self.work / "local").mkdir(exist_ok=True)
        self._layer()
