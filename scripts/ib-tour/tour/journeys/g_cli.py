"""The command line of icebath: the help of every command and of every command under it, and what each command says or asks when it is
run as it is."""

import re
import time

from . import journey
from ..app import PROMPT
from ..world import LIVED

# Commands run as they are, each once. One that asks something rather than tells is photographed asking and left again
BARE = ("profile", "profiles", "providers", "models custom", "config", "config check", "config path", "config env-path", "sessions",
        "sessions list", "sandbox", "tools", "usage", "skills", "skills list", "extensions", "hooks", "mcp", "web", "approvals",
        "checkpoints", "secrets", "vault", "pm", "lsp", "prompt-size", "worktree", "voice", "bundles", "curator", "browser", "egress",
        "auth", "computer-use", "camofox", "completion bash", "apluginexample", "verify")
# Lines of a help that open a list of the commands under it
LISTS = re.compile(r"^[A-Z][\w ]*:\s*$")
NOT_LISTS = re.compile(r"^(Usage|Flags|Examples|Global Flags)")


def commands(lines):
    """Names of the commands a help lists: the first word of every indented line under a heading that lists commands."""
    names, listing = [], False
    for line in lines:
        if LISTS.match(line):
            listing = not NOT_LISTS.match(line)
            continue
        found = re.match(r"^  ([a-z][\w-]*)\s{2,}\S", line)
        if listing and found:
            names.append(found.group(1))
        elif line.strip() and not line.startswith(" "):
            listing = False
    return names


def at_prompt(trip):
    return re.search(PROMPT, trip.app.tail()) is not None


def said(trip, line, name, title, wait=25):
    """Runs a command line and photographs what it says. Output longer than the terminal is photographed again a page at a time, from
    its top. A command that asks rather than tells is photographed asking, and left."""
    trip.clear()
    trip.did(f"$ {line}")
    trip.session.type(line)
    trip.session.press("enter")
    time.sleep(0.2)
    trip.session.until(lambda: at_prompt(trip), wait)
    trip.session.rest(quiet=0.5, timeout=20)
    if not at_prompt(trip):
        trip.shot(name, f"{title}, which asks")
        for key in ("ctrl+c", "esc", "q", "ctrl+c", "ctrl+d"):
            if trip.session.until(lambda: at_prompt(trip), 3):
                break
            trip.session.press(key)
        if not at_prompt(trip):
            # A program that would not leave is left behind with its terminal
            trip.app.close()
            trip.app.open()
        return []
    trip.shot(name, title)
    rows = [row.rstrip() for row in trip.session.text()]
    if any(line in row for row in rows[:3]):
        return rows
    # The top of the output scrolled away: the whole of it is read off the terminal, and shown through a pager
    whole = trip.world.machine.run(["/bin/bash", "-lc", line]).stdout.splitlines()
    trip.clear()
    trip.did(f"$ {line} 2>&1 | less")
    trip.session.type(f"{line} 2>&1 | less")
    trip.session.press("enter")
    trip.session.rest(quiet=0.6, timeout=30)
    for page in range(1, 40):
        trip.shot(f"{name} page {page}", f"{title}, page {page}")
        if re.search(r"\(END\)\s*$", trip.app.tail()) or at_prompt(trip):
            break
        trip.did("space")
        trip.session.press("space")
        trip.session.rest(quiet=0.3)
    trip.session.press("q")
    trip.session.until(lambda: at_prompt(trip), 5)
    return whole


def helped(trip, words, seen):
    """Photographs the help of a command and of every command under it."""
    if words in seen or len(words) > 4:
        return
    seen.add(words)
    line = " ".join(("icebath", *words, "--help"))
    for name in commands(said(trip, line, " ".join(words) or "icebath", line)):
        if name != "help":
            helped(trip, (*words, name), seen)


@journey("help", "command-line", base=LIVED, started=False)
def help_pages(trip):
    helped(trip, (), set())


@journey("commands", "command-line", base=LIVED, started=False)
def bare(trip):
    for words in BARE:
        said(trip, f"icebath {words}", words, f"icebath {words}")
    said(trip, 'icebath chat -q "Hello from the command line"', "chat", "One message from the command line", wait=90)
    said(trip, 'icebath -z "Hello again"', "oneshot", "Only the reply", wait=90)
    said(trip, "icebath nonesuch; icebath --nonesuch", "unknown", "A command and a flag icebath does not have")
    said(trip, "icebath -p nobody", "no profile", "A profile that is not there")
    trip.clear()
    trip.start("icebath -c")
    trip.shot("continue", "icebath -c opens the last session")
    trip.did("ctrl+q")
    trip.app.quit()
    trip.shot("parting", "What icebath says as it quits")
