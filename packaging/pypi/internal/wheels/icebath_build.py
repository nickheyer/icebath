# PEP 517 build backend for icebath-server sdist (stdlib only).

import base64
import hashlib
import json
import os
import shutil
import subprocess
import sysconfig
import tarfile
import tempfile
import zipfile

HERE = os.path.dirname(os.path.abspath(__file__))
NAME = "icebath_server"
BUILT = "github.com/lotekrelay/icebath/v2/internal/install.built"
EPOCH = (1980, 1, 1, 0, 0, 0)
MISSING_GO = (
    "Building icebath-server from source requires Go 1.27+ on PATH (https://go.dev/dl, or `pkg install golang` on Termux). "
    "Prebuilt binaries: curl -fsSL https://icebath.app | sh"
)


def _facts():
    with open(os.path.join(HERE, "icebath_build.json"), encoding="utf-8") as f:
        return json.load(f)


def _read(name):
    with open(os.path.join(HERE, name), "rb") as f:
        return f.read()


def _platform():
    return sysconfig.get_platform().replace("-", "_").replace(".", "_")


def _digest(data):
    return "sha256=" + base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode("ascii")


def _wheel_file(tag):
    return f"Wheel-Version: 1.0\nGenerator: icebath\nRoot-Is-Purelib: false\nTag: {tag}\n".encode("utf-8")


def _info(version):
    return f"{NAME}-{version}.dist-info"


def get_requires_for_build_wheel(config_settings=None):
    return []


def get_requires_for_build_sdist(config_settings=None):
    return []


def prepare_metadata_for_build_wheel(metadata_directory, config_settings=None):
    info = _info(_facts()["version"])
    folder = os.path.join(metadata_directory, info)
    os.makedirs(os.path.join(folder, "licenses"), exist_ok=True)
    for name, data in (
        ("METADATA", _read("PKG-INFO")),
        ("WHEEL", _wheel_file(f"py3-none-{_platform()}")),
        (os.path.join("licenses", "LICENSE"), _read("LICENSE")),
        (os.path.join("licenses", "THIRD_PARTY_NOTICES"), _read("THIRD_PARTY_NOTICES")),
    ):
        with open(os.path.join(folder, name), "wb") as f:
            f.write(data)
    return info


def _build_program(facts, path):
    go = shutil.which("go")
    if go is None:
        raise RuntimeError(MISSING_GO)
    # Format: source,tag,commit,timestamp, (trailing comma required by internal/install.built).
    flags = f"-s -w -X {BUILT}=icebath-build,v{facts['version']},{facts['commit']},{facts['committed']},"
    try:
        subprocess.run(
            [go, "build", "-trimpath", "-tags", "goolm", "-ldflags", flags, "-o", path, "./cmd/icebath"],
            cwd=HERE,
            check=True,
        )
    except subprocess.CalledProcessError as failed:
        raise RuntimeError(f"go build failed with exit code {failed.returncode}. {MISSING_GO}") from failed
    with open(path, "rb") as f:
        return f.read()


def build_wheel(wheel_directory, config_settings=None, metadata_directory=None):
    facts = _facts()
    version = facts["version"]
    script = "icebath.exe" if os.name == "nt" else "icebath"
    with tempfile.TemporaryDirectory() as work:
        program = _build_program(facts, os.path.join(work, script))
    tag = f"py3-none-{_platform()}"
    info = _info(version)
    members = [
        (f"{NAME}-{version}.data/scripts/{script}", program, 0o755),
        (f"{info}/METADATA", _read("PKG-INFO"), 0o644),
        (f"{info}/WHEEL", _wheel_file(tag), 0o644),
        (f"{info}/licenses/LICENSE", _read("LICENSE"), 0o644),
        (f"{info}/licenses/THIRD_PARTY_NOTICES", _read("THIRD_PARTY_NOTICES"), 0o644),
    ]
    record = "".join(f"{name},{_digest(data)},{len(data)}\n" for name, data, _ in members) + f"{info}/RECORD,,\n"
    members.append((f"{info}/RECORD", record.encode("utf-8"), 0o644))
    name = f"{NAME}-{version}-{tag}.whl"
    with zipfile.ZipFile(os.path.join(wheel_directory, name), "w", zipfile.ZIP_DEFLATED) as wheel:
        for path, data, mode in members:
            entry = zipfile.ZipInfo(path, date_time=EPOCH)
            entry.external_attr = (0o100000 | mode) << 16
            entry.compress_type = zipfile.ZIP_DEFLATED
            wheel.writestr(entry, data)
    return name


def build_sdist(sdist_directory, config_settings=None):
    version = _facts()["version"]
    name = f"{NAME}-{version}.tar.gz"
    with tarfile.open(os.path.join(sdist_directory, name), "w:gz", format=tarfile.PAX_FORMAT) as sdist:
        sdist.add(HERE, arcname=f"{NAME}-{version}", filter=lambda entry: None if "__pycache__" in entry.name else entry)
    return name
