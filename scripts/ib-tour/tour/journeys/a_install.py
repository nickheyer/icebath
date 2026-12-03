"""Installing icebath on a machine that never had it, the way its site says to, from the release the tour made of this checkout."""

from . import journey
from ..world import INSTALLED, MEDIA

SCRIPT = f"sh {MEDIA}/install.sh"
FROM = f"{SCRIPT} --from {MEDIA} --insecure-skip-signature"


@journey("from a release", "install", keeps=INSTALLED)
def install(trip):
    trip.run("icebath")
    trip.shot("before", "A machine without icebath")
    trip.clear()
    trip.run(f"{SCRIPT} --help")
    trip.shot("help", "What the install script takes")
    trip.clear()
    trip.run(FROM, timeout=300)
    trip.shot("installed", "The install script at work")
    trip.clear()
    trip.run("cat ~/.local/share/icebath/.icebath-install; ls -l ~/.local/bin; tail -n 2 ~/.bashrc")
    trip.shot("placed", "What the install left on the machine")


@journey("again", "install", base=INSTALLED, started=False)
def again(trip):
    trip.run(FROM, timeout=300)
    trip.shot("over itself", "The install script run over an install")
    trip.clear()
    trip.run(f"{FROM} --quiet", timeout=300)
    trip.shot("quiet", "The install script told to be quiet")


@journey("other places", "install")
def other_places(trip):
    trip.run(f"{FROM} --dir ~/apps/icebath --bin ~/bin --no-modify-path --without chromium --skip-computer-use", timeout=300)
    trip.shot("placed", "icebath put in other folders, with no shell file changed and two programs left out")
    trip.clear()
    trip.run("cat ~/apps/icebath/.icebath-install; ls -l ~/bin; icebath")
    trip.shot("left", "What that install left, and a shell that does not find it")


@journey("refused", "install")
def refused(trip):
    trip.run(f"{SCRIPT} --nonesuch")
    trip.run(f"{SCRIPT} --from /nowhere")
    trip.run(f"{SCRIPT} --from {MEDIA}")
    trip.run(f"{SCRIPT} --from {MEDIA} --version 0.0.1 --insecure-skip-signature")
    trip.run(f"{SCRIPT} --dir relative --from {MEDIA} --insecure-skip-signature")
    trip.shot("refusals", "What the install script refuses, and why")


@journey("a checkout", "install")
def checkout(trip):
    trip.run(f"mkdir -p ~/src/icebath && tar -xzf {MEDIA}/icebath_*.tar.gz -C ~/src/icebath && ls -l ~/src/icebath", timeout=120)
    trip.run(f"{SCRIPT} --checkout ~/src/icebath", timeout=300)
    trip.shot("published", "The program of a source checkout published as the icebath command")
    trip.clear()
    trip.run("cat ~/src/icebath/.icebath-install; ls -l ~/.local/bin")
    trip.shot("placed", "What publishing a checkout left")


@journey("from the site", "install")
def from_the_site(trip):
    trip.run("curl -fsSL https://icebath.app | sh", timeout=900)
    trip.shot("installed", "The newest release installed from the site, as its front page says to")
    trip.clear()
    trip.run(". ~/.bashrc; command -v icebath; cat ~/.local/share/icebath/.icebath-install")
    trip.shot("placed", "What the install from the site left")


@journey("for everyone", "install", root=True)
def for_everyone(trip):
    trip.run(FROM, timeout=300)
    trip.shot("installed", "The install script run as root installs icebath for everyone of the computer")
    trip.clear()
    trip.run("cat /usr/local/lib/icebath/.icebath-install; ls -l /usr/local/bin /usr/local/lib/icebath")
    trip.shot("placed", "What the install for everyone left")
    trip.clear()
    trip.start()
    trip.shot("first start", "icebath started by root")
    trip.did("ctrl+q")
    trip.app.quit()
