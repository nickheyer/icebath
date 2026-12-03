import json
import os
import shutil
import subprocess
import time
from pathlib import Path

NEEDS = {"bwrap": "bubblewrap", "nsenter": "util-linux"}

HIDDEN = {"home", "root", "mnt", "media", "srv", "boot", "efi", "lost+found"}
FRESH = {"proc", "dev", "tmp", "run"}


class MachineError(RuntimeError):
    pass


def scrub(path):
    if not os.path.lexists(path):
        return
    for folder, inner, _ in os.walk(path):
        for name in inner:
            held = os.path.join(folder, name)
            if not os.path.islink(held):
                os.chmod(held, 0o700)
    shutil.rmtree(path)


class Machine:
    def __init__(self, work, kept, user="tour", host="icebath", root=False):
        self.work = Path(work)
        self.kept = Path(kept)
        self.user, self.host, self.root = ("root" if root else user), host, root
        self.uid = 0 if root else os.getuid()
        self.gid = 0 if root else os.getgid()
        self.home = "/root" if root else f"/home/{user}"
        self.under = self.work / "skel"
        self.over = self.work / "over"
        self.shown = []
        self._holder = None
        self._inside = 0

    def make(self):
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
        for part in ("over", "scratch"):
            scrub(self.work / part)
            (self.work / part).mkdir(parents=True)

    def _accounts(self):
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
        args = self._system()
        args += ["--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/run", "--tmpfs", "/home", "--tmpfs", "/root",
                 "--tmpfs", "/var/tmp", "--dir", f"/run/user/{self.uid}", "--chmod", "0700", f"/run/user/{self.uid}",
                 *self._home(self.home), "--chmod", "0700", self.home, "--bind", str(self.work / "local"), "/usr/local"]
        for name in ("passwd", "group", "hostname", "hosts"):
            args += ["--ro-bind", str(self.work / "etc" / name), "/etc/" + name]
        resolv = os.path.realpath("/etc/resolv.conf")
        if resolv != "/etc/resolv.conf" and os.path.exists(resolv):
            args += ["--ro-bind", resolv, resolv]
        for here, there, writes in self.shown:
            args += ["--bind" if writes else "--ro-bind", str(here), there]
        return args

    def _home(self, at):
        return ["--overlay-src", str(self.under), "--overlay", str(self.over), str(self.work / "scratch"), at]

    def start(self):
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
            raise MachineError(error)
        self._inside = json.loads(said)["child-pid"]
        (self.work / "holder.pid").write_text(str(self._holder.pid))
        deadline = time.monotonic() + 10
        while subprocess.run(self.command(["/usr/bin/true"]), env=self.env(), capture_output=True).returncode != 0:
            if time.monotonic() > deadline:
                raise MachineError(self._inside)
            time.sleep(0.02)

    def stop(self):
        if self._holder is None:
            return
        self._holder.terminate()
        try:
            self._holder.wait(5)
        except subprocess.TimeoutExpired:
            self._holder.kill()
            self._holder.wait()
        deadline = time.monotonic() + 10
        while os.path.exists(f"/proc/{self._inside}") and time.monotonic() < deadline:
            time.sleep(0.01)
        self._holder, self._inside = None, 0

    def command(self, argv, cwd=None):
        return ["nsenter", "--target", str(self._inside), "--user", "--preserve-credentials", "--mount", "--pid", "--ipc", "--uts",
                "--", "/usr/bin/env", f"--chdir={cwd or self.home}", *argv]

    def env(self, **more):
        env = {
            "HOME": self.home, "USER": self.user, "LOGNAME": self.user, "SHELL": "/bin/bash", "LANG": "en_US.UTF-8",
            "PATH": "/usr/local/sbin:/usr/local/bin:/usr/bin", "XDG_RUNTIME_DIR": f"/run/user/{self.uid}",
        }
        env.update(more)
        return env

    def run(self, argv, **more):
        return subprocess.run(self.command(argv), env=self.env(**more), capture_output=True, text=True, stdin=subprocess.DEVNULL)

    def keep(self, label):
        self.stop()
        target = self.kept / label
        scrub(target)
        target.mkdir(parents=True)
        done = subprocess.run(["bwrap", "--die-with-parent", "--unshare-user", "--uid", str(self.uid), "--gid", str(self.gid),
                               *self._system(), "--proc", "/proc", "--dev", "/dev", *self._home("/from"),
                               "--bind", str(target), "/to", "--", "/usr/bin/cp", "-a", "/from/.", "/to/"],
                              capture_output=True, text=True)
        if done.returncode != 0:
            raise MachineError(label, done.stderr.strip())

    def back(self, label):
        if not (self.kept / label).is_dir():
            raise MachineError(label)
        self.stop()
        self.under = self.kept / label
        (self.work / "etc").mkdir(parents=True, exist_ok=True)
        (self.work / "local").mkdir(exist_ok=True)
        self._layer()
