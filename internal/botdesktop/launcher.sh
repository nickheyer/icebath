#!/usr/bin/env bash
# Headless per-profile Xfce desktop over RFB (TigerVNC Xvnc on a 0600 Unix socket).
#
# Launched by internal/botdesktop/runtime.go using ICEBATH_BD_* env vars. Starts Xfce
# components directly under dbus-run-session instead of xfce4-session, which requires a logind
# scope and triggers empty polkit dialogs or password-locked screensavers.
set -euo pipefail

: "${ICEBATH_BD_PROFILE:?}"      # profile name (display name in the VNC title)
: "${ICEBATH_BD_DISPLAY_NUM:?}"  # allocated by runtime.go, or the first display to try when ICEBATH_BD_DISPLAY_MAX is set
: "${ICEBATH_BD_SOCKET:?}"       # RFB unix socket path
: "${ICEBATH_BD_XAUTH:?}"        # Xauthority path
: "${ICEBATH_BD_ENV_FILE:?}"     # output env file for DISPLAY, XAUTHORITY, and DBUS_SESSION_BUS_ADDRESS
: "${ICEBATH_BD_CONFIG_HOME:?}"  # per-profile XDG_CONFIG_HOME (xfconf store)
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

export XAUTHORITY="$ICEBATH_BD_XAUTH"
rm -f "$ICEBATH_BD_SOCKET"

# X11 lock and socket paths are fixed under /tmp by the X11 protocol and shared across all accounts on the machine.
# taken reports whether an X server already uses display $1 (either a live lock PID or a bound socket).
taken() {
  local pid=
  { read -r pid < "/tmp/.X$1-lock"; } 2>/dev/null || true  # no-tmp: ok - X11 lock path is fixed by the protocol.
  pid=${pid//[[:space:]]/}
  if [[ "$pid" =~ ^[0-9]+$ ]] && { kill -0 "$pid" 2>/dev/null || [[ -d "/proc/$pid" ]]; }; then
    return 0
  fi
  grep -qE "[ @]/tmp/\.X11-unix/X$1\$" /proc/net/unix 2>/dev/null  # no-tmp: ok - X11 display socket path is fixed by the protocol.
}

# claim prepares display $1 for Xvnc, removing stale lock and socket files left by dead servers without disturbing live ones.
# Passes the xauth cookie on stdin so it stays hidden from ps.
claim() {
  export DISPLAY=":$1"
  if ! taken "$1"; then
    rm -f "/tmp/.X$1-lock" "/tmp/.X11-unix/X$1" 2>/dev/null || true  # no-tmp: ok - X11 lock and socket paths are fixed by the protocol.
  fi
  : > "$XAUTHORITY"; chmod 600 "$XAUTHORITY"
  xauth -q -f "$XAUTHORITY" source - <<COOKIE
add $DISPLAY MIT-MAGIC-COOKIE-1 $(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
COOKIE
}

# When ICEBATH_BD_DISPLAY_MAX is set (shared sandboxes), pick the first unused display in the range and advance if another desktop claims it first.
DISPLAY_NUM=$ICEBATH_BD_DISPLAY_NUM
next_display() {
  while taken "$DISPLAY_NUM"; do
    if (( DISPLAY_NUM >= ICEBATH_BD_DISPLAY_MAX )); then
      echo "No free X display available for the agent desktop between :$ICEBATH_BD_DISPLAY_NUM and :$ICEBATH_BD_DISPLAY_MAX" >&2
      exit 1
    fi
    DISPLAY_NUM=$((DISPLAY_NUM + 1))
  done
}
[[ -z "${ICEBATH_BD_DISPLAY_MAX:-}" ]] || next_display

# Select first available dark theme and icon pack, plus wallpaper.
pick_theme() { local d t; for t in "$@"; do for d in /usr/share/themes "$HOME/.themes"; do [[ -d "$d/$t" ]] && { echo "$t"; return; }; done; done; echo "$1"; }
pick_icons() { local d t; for t in "$@"; do for d in /usr/share/icons "$HOME/.icons"; do [[ -d "$d/$t" ]] && { echo "$t"; return; }; done; done; echo "$1"; }
GTK_THEME_NAME=$(pick_theme Adwaita-dark Breeze-Dark Greybird-dark Arc-Dark Adwaita)
WM_THEME_NAME=$(pick_theme Default-hdpi Default)
ICON_THEME_NAME=$(pick_icons Papirus-Dark breeze-dark Adwaita hicolor)
: "${ICEBATH_BD_WALLPAPER:="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/wallpaper.png"}"

# Seed xfconf XML before xfconfd starts (xfconfd overwrites changes made while running).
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
# Seed panel layout (also suppresses the first-run welcome dialog):
# top bar (menu, tasks, tray, clock) and bottom dock with available apps plus the bot's browser profile.
if [[ ! -e "$X/xfce4-panel.xml" ]]; then
  L="$XDG_CONFIG_HOME/xfce4/panel"; mkdir -p "$L"
  dock_ids=(); n=20
  # add_launcher <name> <icon> <executable> [exec_line]; skips missing executables.
  # Optional exec_line carries a pre-quoted Exec= entry from Go so paths with spaces work.
  add_launcher() {
    command -v "$3" >/dev/null 2>&1 || return 0
    n=$((n+1)); mkdir -p "$L/launcher-$n"
    printf '[Desktop Entry]\nVersion=1.0\nType=Application\nName=%s\nIcon=%s\n%s\nTerminal=false\nStartupNotify=false\n' \
      "$1" "$2" "${4:-Exec=$3}" > "$L/launcher-$n/icebath.desktop"
    dock_ids+=("$n")
  }
  add_launcher "Terminal" utilities-terminal "xfce4-terminal"
  # Launch the same browser binary and user-data-dir used by the agent so manual takeover shares cookies and session state.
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
# Disable autostart entries that require logind, polkit, keyring, or AT-SPI.
for a in xfce4-screensaver light-locker xfce4-power-manager xfce-polkit \
         polkit-gnome-authentication-agent-1 lxpolkit xfce4-notifyd blueman at-spi-dbus-bus \
         gnome-keyring-pkcs11 gnome-keyring-secrets gnome-keyring-ssh xdg-user-dirs; do
  [[ -e "$XDG_CONFIG_HOME/autostart/$a.desktop" ]] || \
    printf '[Desktop Entry]\nType=Application\nName=%s\nHidden=true\n' "$a" > "$XDG_CONFIG_HOME/autostart/$a.desktop"
done
# Keep the Browser launcher's Exec= line synced with the current profile path after a profile rename (ProfileService.Rename)
# without overwriting user panel customizations.
L="$XDG_CONFIG_HOME/xfce4/panel"
# Backfill .icebath-browser-launcher for profiles created before the marker file existed.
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

claim "$DISPLAY_NUM"

# Test hook: stop after seeding config without starting Xvnc.
[[ -n "${ICEBATH_BD_SEED_ONLY:-}" ]] && exit 0

# Start Xvnc on a 0600 Unix socket only (-rfbport -1 disables TCP, so SecurityTypes None is restricted to same-UID processes).
# -SendCutText=0 prevents clipboard leaks to viewers while preserving client paste (-AcceptCutText default) up to 256 KiB.
XVNC_PID=
trap '[[ -z "$XVNC_PID" ]] || kill "$XVNC_PID" 2>/dev/null || true' EXIT
while :; do
  Xvnc "$DISPLAY" -geometry "$GEOM" -depth "$DEPTH" -dpi 96 \
    -rfbport -1 -rfbunixpath "$ICEBATH_BD_SOCKET" -rfbunixmode 0600 \
    -SecurityTypes None -AlwaysShared -AcceptSetDesktopSize -FrameRate 30 -SendCutText=0 -MaxCutText 262144 \
    -desktop "icebath:$ICEBATH_BD_PROFILE" -auth "$XAUTHORITY" -nolisten tcp \
    -Log '*:stderr:30' 2> >(grep -v --line-buffered 'Could not resolve keysym' >&2) &
  XVNC_PID=$!
  up=
  for _ in $(seq 1 100); do
    if xdpyinfo -display "$DISPLAY" >/dev/null 2>&1; then
      up=1
      break
    fi
    kill -0 "$XVNC_PID" 2>/dev/null || break
    sleep 0.1
  done
  [[ -z "$up" ]] || break
  if kill -0 "$XVNC_PID" 2>/dev/null; then
    echo "Xvnc startup timed out" >&2
    exit 1
  fi
  # Xvnc exited during startup. If another desktop claimed this display first, try the next free display in the range.
  if [[ -n "${ICEBATH_BD_DISPLAY_MAX:-}" ]] && taken "$DISPLAY_NUM"; then
    next_display
    claim "$DISPLAY_NUM"
    continue
  fi
  echo "Xvnc exited during startup" >&2
  exit 1
done

setxkbmap -display "$DISPLAY" us 2>/dev/null || true   # Enforce US keymap for RFB keysyms and xdotool.
xsetroot -display "$DISPLAY" -solid '#1c1f29' 2>/dev/null || true
xset -display "$DISPLAY" s off -dpms s noblank 2>/dev/null || true

# Idle shutdown monitor: exits the desktop when unused past limit and no icebath instance is watching.
# Parameters are read as data (never sourced) from $STATE_DIR/idle (written by internal/botdesktop/idle.go):
#   limit    inactivity timeout in seconds (0 disables idle shutdown)
#   keep     max seconds to preserve a user hold on an idle desktop before releasing it
#   held     lease epoch of an active user hold (unset while the agent has control), written to handback when the hold is abandoned
#   watched  grace window in seconds after idle file mtime during which icebath owns shutdown
#   least    minimum poll interval in seconds (clamped to limit when smaller)
#   off      poll interval in seconds when idle shutdown is disabled
#   unused   explicit idle duration in seconds at write time (sandbox mode); falls back to activity/env mtime
# Mirrors idleDue, stopGroup, and stopLocked in internal/botdesktop/runtime.go.
STATE_DIR="$(dirname "$ICEBATH_BD_ENV_FILE")"
# Reset activity timestamp on startup so stale state from a prior session does not trigger immediate shutdown.
touch "$STATE_DIR/activity"
# Background sleep + wait lets the TERM trap interrupt immediately on shutdown.
(
  # Disable errexit here so an externally killed sleep triggers an early check instead of aborting the monitor.
  set +e
  sleeper=
  trap 'kill $sleeper 2>/dev/null; exit 0' TERM
  # Launcher start ticks from /proc/$$/stat (recorded alongside PID in launcher.pid to guard against PID reuse).
  born=
  if { read -r line < "/proc/$$/stat"; } 2>/dev/null; then
    set -- ${line##*") "}
    born=${20:-}
  fi
  # Set `at` to the file's mtime in epoch seconds, or empty if unavailable.
  modified() { at=$(stat -c %Y -- "$1" 2>/dev/null); [[ "$at" =~ ^[0-9]+$ ]] || at=; }
  # Parse $STATE_DIR/idle key=value pairs and mtime; returns 1 if missing.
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
  # Compute next poll interval `delay` from current idle seconds ($1).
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
  # Evaluate idle state: sets `due` (1 if shutdown is due), `idle` (seconds), and `delay` (next poll wait).
  # Defers shutdown while an active icebath watcher updated $STATE_DIR/idle within `watched` seconds.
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
  # Collect live PIDs in this process group excluding the monitor subshell.
  group() {
    left=
    local f line
    for f in /proc/[0-9]*/stat; do
      { read -r line < "$f"; } 2>/dev/null || continue
      set -- ${line##*") "}
      [[ "${3:-}" == "$$" && "${1:-}" != Z && "${line%% *}" != "$BASHPID" ]] && left="$left ${line%% *}"
    done
  }
  # Shut down the desktop process group: send SIGTERM, wait up to 5s, clean state files if we still own
  # launcher.pid, then SIGKILL stragglers. Records abandoned user holds in handback before exiting.
  stop() {
    local i pid= recorded=
    trap '' TERM
    if [[ -n "$held" ]]; then
      printf '%s\n' "$held" > "$STATE_DIR/.handback.tmp" && mv -f "$STATE_DIR/.handback.tmp" "$STATE_DIR/handback"
    fi
    echo "idle stop: unused ${idle}s >= limit ${limit}s, stopping" >&2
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
  # Sleep before the first check so startup has a full window before idle evaluation.
  values
  pace 0
  while :; do
    sleep "$delay" & sleeper=$!
    # Re-check immediately if sleep was killed by signal (status > 128); abort monitor if sleep itself failed.
    wait "$sleeper" || (( $? > 128 )) || { echo "idle stop: sleep failed, disabling monitor" >&2; exit 0; }
    sleeper=
    kill -0 "$$" 2>/dev/null || exit 0
    judge
    (( due )) && stop
  done
) &
WATCH_PID=$!
trap 'kill "$XVNC_PID" $WATCH_PID 2>/dev/null || true' EXIT

# Run Xfce components inside a scoped dbus-run-session and publish env vars for runtime.go, cua-driver, and browser spawns.
# Kept non-exec so the parent EXIT trap still reaps Xvnc and the monitor if Xfce exits.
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
