#!/usr/bin/env bash
# Icebath Bot Desktop — one headless Xfce desktop per Icebath profile, served over RFB.
#
# Spawned by internal/botdesktop/runtime.go with ICEBATH_BD_* variables set. Runs TigerVNC's Xvnc
# (X server + RFB server in one process; damage-driven, resizable via SetDesktopSize) listening on a
# 0600 Unix socket only, then a minimal Xfce started component-wise under a private dbus session.
#
# Why not startxfce4 / xfce4-session: xfce4-session expects a logind session scope; outside one it
# spawns polkit agents that pop empty dialogs and light-locker/xfce4-screensaver lock the desktop for a
# user who has no password. Starting xfsettingsd -> xfwm4 -> xfdesktop -> xfce4-panel directly, with
# the screensaver/locker/power-manager autostarts masked, is the shape every headless-VNC recipe
# converges on (TigerVNC #1096/#581, OpenOnDemand's apptainer desktop, the Arch wiki).
#
# Why not the xfce4 metapackage: it drags in the screensaver, power manager and polkit agent this
# script exists to keep out.
set -euo pipefail

: "${ICEBATH_BD_PROFILE:?}"      # profile name (display name in the VNC title)
: "${ICEBATH_BD_DISPLAY_NUM:?}"  # allocated by runtime.go
: "${ICEBATH_BD_SOCKET:?}"       # RFB unix socket path
: "${ICEBATH_BD_XAUTH:?}"        # Xauthority path
: "${ICEBATH_BD_ENV_FILE:?}"     # where to publish DISPLAY/XAUTHORITY/DBUS_SESSION_BUS_ADDRESS
: "${ICEBATH_BD_CONFIG_HOME:?}"  # per-profile XDG_CONFIG_HOME (xfconf lives here)
GEOM="${ICEBATH_BD_GEOMETRY:-1440x900}"
DEPTH=24

export XDG_CONFIG_HOME="$ICEBATH_BD_CONFIG_HOME"
export XDG_CACHE_HOME="${ICEBATH_BD_CACHE_HOME:-$ICEBATH_BD_CONFIG_HOME/.cache}"
export XDG_DATA_HOME="${ICEBATH_BD_DATA_HOME:-$ICEBATH_BD_CONFIG_HOME/.local-share}"
export XDG_SESSION_TYPE=x11 XDG_CURRENT_DESKTOP=XFCE
export GDK_BACKEND=x11 QT_QPA_PLATFORM=xcb NO_AT_BRIDGE=1 GTK_A11Y=none
export LANG="${LANG:-C.UTF-8}"
# Inheriting a login session's bus/session manager yields "Another session manager is already
# running" / "Unable to contact settings server".
unset SESSION_MANAGER DBUS_SESSION_BUS_ADDRESS DISPLAY XAUTHORITY WAYLAND_DISPLAY

mkdir -p "$XDG_CONFIG_HOME/xfce4/xfconf/xfce-perchannel-xml" "$XDG_CONFIG_HOME/autostart" \
         "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$(dirname "$ICEBATH_BD_SOCKET")"

export DISPLAY=":$ICEBATH_BD_DISPLAY_NUM"
export XAUTHORITY="$ICEBATH_BD_XAUTH"

# Stale lock files from a crashed server block restart; a lock whose pid is alive belongs to a
# running server (another profile may have taken this number) and is never touched — Xvnc then
# fails to start on it and runtime.go reports that instead of us disrupting the other desktop.
rm -f "$ICEBATH_BD_SOCKET"
# no-tmp: ok — the X11 protocol fixes its lock and socket under /tmp; this is not our scratch dir
xlock="/tmp/.X${ICEBATH_BD_DISPLAY_NUM}-lock"
if [[ -e "$xlock" ]] && ! kill -0 "$(tr -d ' ' < "$xlock" 2>/dev/null)" 2>/dev/null; then
  rm -f "$xlock" "/tmp/.X11-unix/X${ICEBATH_BD_DISPLAY_NUM}"  # no-tmp: ok — X11 display socket, fixed by the protocol
fi
: > "$XAUTHORITY"; chmod 600 "$XAUTHORITY"
# The cookie goes in on stdin, not argv: a command line is readable by every local user via ps.
xauth -q -f "$XAUTHORITY" source - <<COOKIE
add $DISPLAY MIT-MAGIC-COOKIE-1 $(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
COOKIE

# ---- look: dark theme from whatever the host ships (first match wins), Icebath wallpaper ----
pick_theme() { local d t; for t in "$@"; do for d in /usr/share/themes "$HOME/.themes"; do [[ -d "$d/$t" ]] && { echo "$t"; return; }; done; done; echo "$1"; }
pick_icons() { local d t; for t in "$@"; do for d in /usr/share/icons "$HOME/.icons"; do [[ -d "$d/$t" ]] && { echo "$t"; return; }; done; done; echo "$1"; }
GTK_THEME_NAME=$(pick_theme Adwaita-dark Breeze-Dark Greybird-dark Arc-Dark Adwaita)
WM_THEME_NAME=$(pick_theme Default-hdpi Default)   # xfwm4 window themes ship with xfwm4 itself
ICON_THEME_NAME=$(pick_icons Papirus-Dark breeze-dark Adwaita hicolor)
: "${ICEBATH_BD_WALLPAPER:="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/wallpaper.png"}"

# ---- pre-seed xfconf BEFORE xfconfd starts (it caches; edits after start are overwritten) ----
X="$XDG_CONFIG_HOME/xfce4/xfconf/xfce-perchannel-xml"
[[ -e "$X/xfwm4.xml" ]] || cat > "$X/xfwm4.xml" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfwm4" version="1.0">
  <property name="general" type="empty">
    <property name="use_compositing" type="bool" value="false"/>
    <property name="workspace_count" type="int" value="1"/>
    <property name="focus_new" type="bool" value="true"/>
    <property name="theme" type="string" value="ICEBATH_BD_WM_THEME"/>
    <property name="title_font" type="string" value="DejaVu Sans Bold 9"/>
  </property>
</channel>
EOF
sed -i "s|ICEBATH_BD_WM_THEME|$WM_THEME_NAME|" "$X/xfwm4.xml"
[[ -e "$X/xfce4-screensaver.xml" ]] || cat > "$X/xfce4-screensaver.xml" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfce4-screensaver" version="1.0">
  <property name="saver" type="empty"><property name="enabled" type="bool" value="false"/></property>
  <property name="lock" type="empty"><property name="enabled" type="bool" value="false"/></property>
</channel>
EOF
[[ -e "$X/xsettings.xml" ]] || cat > "$X/xsettings.xml" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xsettings" version="1.0">
  <property name="Net" type="empty">
    <property name="EnableEventSounds" type="bool" value="false"/>
    <property name="ThemeName" type="string" value="ICEBATH_BD_GTK_THEME"/>
    <property name="IconThemeName" type="string" value="ICEBATH_BD_ICON_THEME"/>
  </property>
  <property name="Gtk" type="empty">
    <property name="FontName" type="string" value="DejaVu Sans 10"/>
    <property name="MonospaceFontName" type="string" value="DejaVu Sans Mono 10"/>
  </property>
  <property name="Xft" type="empty">
    <property name="DPI" type="int" value="96"/>
    <property name="Antialias" type="int" value="1"/>
    <property name="Hinting" type="int" value="1"/>
  </property>
</channel>
EOF
sed -i "s|ICEBATH_BD_GTK_THEME|$GTK_THEME_NAME|; s|ICEBATH_BD_ICON_THEME|$ICON_THEME_NAME|" "$X/xsettings.xml"
[[ -e "$X/xfce4-desktop.xml" ]] || cat > "$X/xfce4-desktop.xml" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfce4-desktop" version="1.0">
  <property name="backdrop" type="empty">
    <property name="screen0" type="empty">
      <property name="monitorVNC-0" type="empty">
        <property name="workspace0" type="empty">
          <property name="color-style" type="int" value="0"/>
          <property name="image-style" type="int" value="5"/>
          <property name="last-image" type="string" value="ICEBATH_BD_WALLPAPER_PLACEHOLDER"/>
          <property name="rgba1" type="array">
            <value type="double" value="0.11"/><value type="double" value="0.12"/>
            <value type="double" value="0.16"/><value type="double" value="1"/>
          </property>
        </property>
      </property>
    </property>
  </property>
  <property name="desktop-icons" type="empty">
    <property name="style" type="int" value="0"/>
  </property>
</channel>
EOF
sed -i "s|ICEBATH_BD_WALLPAPER_PLACEHOLDER|$ICEBATH_BD_WALLPAPER|" "$X/xfce4-desktop.xml"
# Own panel layout (a layout on disk also suppresses the first-run "Welcome to the panel" dialog):
# top bar = menu · tasks · tray · clock; bottom dock = only launchers whose program exists on this
# host, the browser pinned to the one the bot drives so a human lands in the bot's own browser profile.
if [[ ! -e "$X/xfce4-panel.xml" ]]; then
  L="$XDG_CONFIG_HOME/xfce4/panel"; mkdir -p "$L"
  dock_ids=(); n=20
  add_launcher() {  # name icon executable [Exec= line] — skipped when the executable is missing.
    # The Exec= line is passed ready-made (spec-quoted by Go) so paths with spaces survive; a bare
    # program name is its own Exec= value.
    command -v "$3" >/dev/null 2>&1 || return 0
    n=$((n+1)); mkdir -p "$L/launcher-$n"
    printf '[Desktop Entry]\nVersion=1.0\nType=Application\nName=%s\nIcon=%s\n%s\nTerminal=false\nStartupNotify=false\n' \
      "$1" "$2" "${4:-Exec=$3}" > "$L/launcher-$n/icebath.desktop"
    dock_ids+=("$n")
  }
  add_launcher "Terminal" utilities-terminal "xfce4-terminal"
  # The bot's browser: runtime.go resolves the executable the agent's browser runs plus the profile's
  # persistent user-data-dir, so a human taking over lands in the bot's own cookie jar.
  [[ -n "${ICEBATH_BD_BROWSER_EXEC:-}" ]] && \
    add_launcher "Browser" internet-web-browser "$ICEBATH_BD_BROWSER_EXEC" "${ICEBATH_BD_BROWSER_EXEC_LINE:-}" && \
    echo "$n" > "$L/.icebath-browser-launcher"
  add_launcher "Files" system-file-manager "thunar"
  add_launcher "Text Editor" accessories-text-editor "mousepad"
  dock_plugins=""; dock_items=""
  for id in "${dock_ids[@]}"; do
    dock_plugins+="<value type=\"int\" value=\"$id\"/>"
    dock_items+="<property name=\"plugin-$id\" type=\"string\" value=\"launcher\"><property name=\"items\" type=\"array\"><value type=\"string\" value=\"icebath.desktop\"/></property></property>"
  done
  cat > "$X/xfce4-panel.xml" <<PANEL
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfce4-panel" version="1.0">
  <property name="configver" type="int" value="2"/>
  <property name="panels" type="array">
    <value type="int" value="1"/>
    <value type="int" value="2"/>
    <property name="dark-mode" type="bool" value="true"/>
    <property name="panel-1" type="empty">
      <property name="position" type="string" value="p=6;x=0;y=0"/>
      <property name="length" type="uint" value="100"/>
      <property name="position-locked" type="bool" value="true"/>
      <property name="size" type="uint" value="28"/>
      <property name="icon-size" type="uint" value="16"/>
      <property name="background-style" type="uint" value="1"/>
      <property name="background-rgba" type="array">
        <value type="double" value="0.06"/><value type="double" value="0.07"/>
        <value type="double" value="0.09"/><value type="double" value="0.92"/>
      </property>
      <property name="plugin-ids" type="array">
        <value type="int" value="1"/><value type="int" value="2"/><value type="int" value="3"/>
        <value type="int" value="4"/><value type="int" value="5"/>
      </property>
    </property>
    <property name="panel-2" type="empty">
      <property name="position" type="string" value="p=10;x=0;y=0"/>
      <property name="length" type="uint" value="1"/>
      <property name="length-adjust" type="bool" value="true"/>
      <property name="position-locked" type="bool" value="true"/>
      <property name="size" type="uint" value="44"/>
      <property name="icon-size" type="uint" value="28"/>
      <property name="background-style" type="uint" value="1"/>
      <property name="background-rgba" type="array">
        <value type="double" value="0.06"/><value type="double" value="0.07"/>
        <value type="double" value="0.09"/><value type="double" value="0.80"/>
      </property>
      <property name="plugin-ids" type="array">${dock_plugins}</property>
    </property>
  </property>
  <property name="plugins" type="empty">
    <property name="plugin-1" type="string" value="applicationsmenu">
      <property name="show-button-title" type="bool" value="false"/>
    </property>
    <property name="plugin-2" type="string" value="tasklist">
      <property name="grouping" type="bool" value="true"/>
      <property name="show-labels" type="bool" value="true"/>
    </property>
    <property name="plugin-3" type="string" value="separator">
      <property name="expand" type="bool" value="true"/>
      <property name="style" type="uint" value="0"/>
    </property>
    <property name="plugin-4" type="string" value="systray"/>
    <property name="plugin-5" type="string" value="clock">
      <property name="digital-time-format" type="string" value="%a %H:%M"/>
    </property>
    ${dock_items}
  </property>
</channel>
PANEL
fi
# Mask system autostarts that want logind/polkit/keyring/at-spi.
for a in xfce4-screensaver light-locker xfce4-power-manager xfce-polkit \
         polkit-gnome-authentication-agent-1 lxpolkit xfce4-notifyd blueman at-spi-dbus-bus \
         gnome-keyring-pkcs11 gnome-keyring-secrets gnome-keyring-ssh xdg-user-dirs; do
  [[ -e "$XDG_CONFIG_HOME/autostart/$a.desktop" ]] || \
    printf '[Desktop Entry]\nType=Application\nName=%s\nHidden=true\n' "$a" > "$XDG_CONFIG_HOME/autostart/$a.desktop"
done
# The Browser launcher's Exec= line binds the bot's user-data-dir by absolute path. The panel layout is
# seeded once (the human may have rearranged it), but this one line is ours and must follow the profile:
# after `icebath profile rename` the old path would open a browser with an empty, unshared cookie jar.
L="$XDG_CONFIG_HOME/xfce4/panel"
# Profiles seeded before the marker existed have the launcher but no `.icebath-browser-launcher`; recover
# it from our own Browser entry (icebath.desktop is ours by name) so their Exec= follows a rename too.
if [[ -n "${ICEBATH_BD_BROWSER_EXEC:-}" && -n "${ICEBATH_BD_BROWSER_EXEC_LINE:-}" && ! -r "$L/.icebath-browser-launcher" ]]; then
  for d in "$L"/launcher-*/icebath.desktop; do
    [[ -f "$d" ]] || continue
    while IFS= read -r line; do
      if [[ "$line" == "Name=Browser" ]]; then
        bn="${d%/icebath.desktop}"; bn="${bn##*/launcher-}"
        printf '%s\n' "$bn" > "$L/.icebath-browser-launcher"; break 2
      fi
    done < "$d"
  done
fi
if [[ -n "${ICEBATH_BD_BROWSER_EXEC:-}" && -n "${ICEBATH_BD_BROWSER_EXEC_LINE:-}" && -r "$L/.icebath-browser-launcher" ]]; then
  bn="$(cat "$L/.icebath-browser-launcher")"
  d="$L/launcher-$bn/icebath.desktop"
  [[ -f "$d" ]] && sed -i "s|^Exec=.*|$(printf '%s' "$ICEBATH_BD_BROWSER_EXEC_LINE" | sed 's/[&|\\]/\\&/g')|" "$d"
fi

# Tests seed the config tree on a fake PATH and stop here (no X server needed).
[[ -n "${ICEBATH_BD_SEED_ONLY:-}" ]] && exit 0

# ---- X server + RFB (TigerVNC Xvnc), Unix socket only ----
# SecurityTypes None is safe ONLY because -rfbport -1 disables TCP and the 0600 socket is reachable
# only by processes running as this user (same-UID processes, the bot's own terminal tool included,
# are inside that boundary by design).
# -SendCutText=0: watchers must never receive the holder's clipboard; -AcceptCutText stays on so
# paste INTO the screen keeps working. -MaxCutText caps a client cut-text at 256 KiB.
Xvnc "$DISPLAY" -geometry "$GEOM" -depth "$DEPTH" -dpi 96 \
  -rfbport -1 -rfbunixpath "$ICEBATH_BD_SOCKET" -rfbunixmode 0600 \
  -SecurityTypes None -AlwaysShared -AcceptSetDesktopSize -FrameRate 30 -SendCutText=0 -MaxCutText 262144 \
  -desktop "icebath:$ICEBATH_BD_PROFILE" -auth "$XAUTHORITY" -nolisten tcp \
  -Log '*:stderr:30' 2> >(grep -v --line-buffered 'Could not resolve keysym' >&2) &
XVNC_PID=$!
trap 'kill "$XVNC_PID" 2>/dev/null || true' EXIT
for _ in $(seq 1 100); do
  xdpyinfo -display "$DISPLAY" >/dev/null 2>&1 && break
  kill -0 "$XVNC_PID" 2>/dev/null || { echo "Xvnc exited during startup" >&2; exit 1; }
  sleep 0.1
done
xdpyinfo -display "$DISPLAY" >/dev/null 2>&1 || { echo "Xvnc did not become ready" >&2; exit 1; }

setxkbmap -display "$DISPLAY" us 2>/dev/null || true   # RFB keysyms + xdotool assume a known layout
xsetroot -display "$DISPLAY" -solid '#1c1f29' 2>/dev/null || true
xset -display "$DISPLAY" s off -dpms s noblank 2>/dev/null || true

# ---- idle stop: the screen outlives the icebath that started it, so it stops itself once it has gone unused
# past its limit while no icebath watches it. icebath writes what that takes into the file idle beside the env
# file as the screen starts and keeps it current while it watches the screen (internal/botdesktop/idle.go), one
# name=value line each, read here as data and never run:
#   limit    seconds of disuse after which the screen stops, 0 while it never does
#   keep     seconds a person's hold keeps an idle screen before the hold counts as abandoned
#   held     epoch of a person's hold, absent while the agent holds the screen
#   watched  seconds after a write of the file during which a running icebath stops the screen itself
#   least    shortest wait between two checks, unless the limit is shorter
#   off      wait between two checks while the stop is off
#   unused   for a screen in a sandbox, the seconds it had gone unused as the file was written, empty when that
#            is not known; without it, the times of the activity and env files say when it was last used
# The rule is idleDue's in internal/botdesktop/runtime.go, and the stop goes as stopGroup and stopLocked go there.
STATE_DIR="$(dirname "$ICEBATH_BD_ENV_FILE")"
# A start is use: stamp it now, or an activity file left by an earlier screen could make the first check stop
# this one.
touch "$STATE_DIR/activity"
# The TERM trap ends this loop at once when the screen goes down (icebath's stop signals the whole group, the
# EXIT trap below signals the loop). The sleep runs in the background and is waited on, because `wait` is
# interruptible where a sleep in the foreground would hold the trap back until it ends.
(
  # Not under the launcher's `set -e`: a sleep killed from outside (a stray pkill, the OOM killer) makes `wait`
  # fail, and that must cost one early check, not the idle stop for the rest of the screen's life.
  set +e
  sleeper=
  trap 'kill $sleeper 2>/dev/null; exit 0' TERM
  # Start time of this launcher as /proc has it, which launcher.pid holds after the pid when icebath on this
  # machine started it; empty when it cannot be read.
  born=
  if { read -r line < "/proc/$$/stat"; } 2>/dev/null; then
    set -- ${line##*") "}
    born=${20:-}
  fi
  # Seconds since the epoch of the file's last change, into at; empty when the file is not there.
  modified() { at=$(stat -c %Y -- "$1" 2>/dev/null); [[ "$at" =~ ^[0-9]+$ ]] || at=; }
  # The file idle read into the values above and the time it was written, each value kept only when it is a
  # whole number; false when there is no file.
  values() {
    limit=0 keep=0 held= watched=0 least=30 off=1800 unused= told= written=
    [[ -r "$STATE_DIR/idle" ]] || return 1
    local name value
    while IFS='=' read -r name value || [[ -n "$name" ]]; do
      case "$name" in
        held) [[ "$value" =~ ^-?[0-9]{1,19}$ ]] && held=$value ;;
        unused) told=1; [[ "$value" =~ ^[0-9]{1,12}$ ]] && unused=$((10#$value)) ;;
        limit|keep|watched|least|off) [[ "$value" =~ ^[0-9]{1,12}$ ]] && printf -v "$name" '%d' "$((10#$value))" ;;
      esac
    done < "$STATE_DIR/idle"
    modified "$STATE_DIR/idle"
    written=$at
  }
  # The wait after a check that found the screen unused for $1 seconds, into delay: until it could next be due,
  # never less than least, or than the limit when that is shorter; off while the stop is off.
  pace() {
    local floor
    if (( limit > 0 )); then
      delay=$limit
      (( $1 < limit )) && delay=$(( limit - $1 ))
      floor=$(( least < limit ? least : limit ))
      (( delay < floor )) && delay=$floor
    else
      delay=$off
    fi
    (( delay > 0 )) || delay=1
  }
  # Whether the screen is due for the idle stop now, into due, how long it went unused, into idle, and the wait
  # until the next check, into delay. It is due once the stop is on, the screen has gone unused past the limit
  # and, under a person's hold, past keep as well, it published its display, and launcher.pid names this
  # launcher. While icebath wrote the file within watched seconds the stop is that icebath's own, and the check
  # comes again once its watch would have gone quiet.
  judge() {
    due=0 idle=0
    local now last= name value running= pid= recorded=
    printf -v now '%(%s)T' -1
    if ! values; then
      delay=$off
      return
    fi
    if [[ -n "$told" ]]; then
      [[ -n "$unused" && -n "$written" ]] && last=$(( written - unused ))
    else
      modified "$STATE_DIR/activity"
      last=$at
      if [[ -z "$last" ]]; then
        modified "$ICEBATH_BD_ENV_FILE"
        last=$at
      fi
    fi
    [[ -n "$last" ]] && (( now > last )) && idle=$(( now - last ))
    pace "$idle"
    (( limit > 0 )) && [[ -n "$last" ]] && (( idle >= limit )) || return
    [[ -z "$held" ]] || (( idle >= keep )) || return
    [[ -r "$ICEBATH_BD_ENV_FILE" ]] || return
    while IFS='=' read -r name value; do
      [[ "$name" == DISPLAY && -n "$value" ]] && running=1
    done 2>/dev/null < "$ICEBATH_BD_ENV_FILE"
    [[ -n "$running" ]] || return
    { read -r pid recorded < "$STATE_DIR/launcher.pid"; } 2>/dev/null
    [[ "$pid" == "$$" && ( -z "$recorded" || "$recorded" == "$born" ) ]] || return
    if [[ -n "$written" ]] && (( watched > 0 && now - written < watched )); then
      (( watched - (now - written) < delay )) && delay=$(( watched - (now - written) ))
      return
    fi
    due=1
  }
  # Pids of the launcher's group other than this loop that are still alive, into left.
  group() {
    left=
    local f line
    for f in /proc/[0-9]*/stat; do
      { read -r line < "$f"; } 2>/dev/null || continue
      set -- ${line##*") "}
      [[ "${3:-}" == "$$" && "${1:-}" != Z && "${line%% *}" != "$BASHPID" ]] && left="$left ${line%% *}"
    done
  }
  # Stops the screen as icebath's own stop does: TERM to the launcher's group, up to five seconds for the group
  # to go, the files of a running screen removed while launcher.pid still names this launcher, then KILL to what
  # is left. A person's hold judged abandoned is first recorded in handback, from which icebath hands it back.
  stop() {
    local i pid= recorded=
    trap '' TERM
    if [[ -n "$held" ]]; then
      printf '%s\n' "$held" > "$STATE_DIR/.handback.tmp" && mv -f "$STATE_DIR/.handback.tmp" "$STATE_DIR/handback"
    fi
    echo "idle stop: unused for ${idle}s, past the limit of ${limit}s; stopping" >&2
    kill -TERM -- "-$$" 2>/dev/null || kill -TERM "$$" 2>/dev/null
    for (( i = 0; i < 50; i++ )); do
      group
      [[ -n "$left" ]] || break
      sleep 0.1
    done
    { read -r pid recorded < "$STATE_DIR/launcher.pid"; } 2>/dev/null
    [[ "$pid" == "$$" ]] && rm -f "$STATE_DIR/launcher.pid" "$ICEBATH_BD_ENV_FILE" "$STATE_DIR/activity" "$STATE_DIR/idle"
    group
    [[ -z "$left" ]] || kill -KILL -- "-$$" 2>/dev/null
    exit 0
  }
  # Sleep first: a screen just started cannot be idle, so the first check is due a whole window from now, not
  # while Xfce is still coming up.
  values
  pace 0
  while :; do
    sleep "$delay" & sleeper=$!
    # Killed (status > 128): check now. A sleep that cannot sleep at all would spin the check: give up.
    wait "$sleeper" || (( $? > 128 )) || { echo "idle stop: sleep failed; off for this screen" >&2; exit 0; }
    sleeper=
    kill -0 "$$" 2>/dev/null || exit 0
    judge
    (( due )) && stop
  done
) &
WATCH_PID=$!
trap 'kill "$XVNC_PID" $WATCH_PID 2>/dev/null || true' EXIT

# ---- private session bus + Xfce components (no xfce4-session) ----
# dbus-run-session scopes the bus to this subshell: no leaked dbus-daemons on restart. The env file
# is written from INSIDE the bus so DBUS_SESSION_BUS_ADDRESS is the real one; runtime.go and every
# cua-driver / browser spawn for this profile source it.
# Not exec'd: this script stays the supervisor so the EXIT trap above still reaps Xvnc when the Xfce
# session dies on its own (exec would replace the trap's owner and orphan the X server).
dbus-run-session -- bash -c '
  set -e
  umask 077
  printf "DISPLAY=%s\nXAUTHORITY=%s\nDBUS_SESSION_BUS_ADDRESS=%s\nXDG_CONFIG_HOME=%s\nXDG_CACHE_HOME=%s\nXDG_DATA_HOME=%s\n" \
    "$DISPLAY" "$XAUTHORITY" "$DBUS_SESSION_BUS_ADDRESS" "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" \
    > "$ICEBATH_BD_ENV_FILE.tmp" && mv -f "$ICEBATH_BD_ENV_FILE.tmp" "$ICEBATH_BD_ENV_FILE"
  xfsettingsd --sm-client-disable --daemon 2>/dev/null || true
  xfwm4 --compositor=off --sm-client-disable &
  for _ in $(seq 1 50); do xprop -root _NET_SUPPORTING_WM_CHECK >/dev/null 2>&1 && break; sleep 0.1; done
  xfdesktop --sm-client-disable --disable-wm-check &
  exec xfce4-panel --sm-client-disable --disable-wm-check
' && rc=0 || rc=$?
kill "$XVNC_PID" 2>/dev/null || true
exit "$rc"
