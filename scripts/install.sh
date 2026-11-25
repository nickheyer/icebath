#!/bin/sh
# Installs icebath on Linux, macOS, WSL and Termux: the release of the channel asked for, checked by the signature of its checksums and by
# its checksum, its program put in a folder of its own with the icebath command on the PATH of every shell the person uses, and the stamp
# the program, its updates and its uninstall read. Run it as: curl -fsSL https://icebath.app | sh
# What it writes is defined once in internal/install of icebath (layout.go, shells.go, shell.go, install.go, release.go, keys.go): a
# change there is made here too. Everything below is functions until the last line, so a download cut short runs nothing.

set -eu

# Repository of the releases, the channel archive, the site the script is served from, and the comment above every line icebath adds to
# a shell startup file
DEFAULT_REPOSITORY='https://github.com/nickheyer/icebath'
CHANNEL_ARCHIVE='https://raw.githubusercontent.com/nickheyer/icebath/main/releases'
SITE='https://icebath.app'
MARKER='# added by icebath'
STAMP_NAME='.icebath-install'
# Most bytes the program in a release archive may have, as internal/install/release.go allows
PROGRAM_LIMIT=1073741824

# Keys the releases of icebath are signed with, the same list as internal/install/keys.go: each key is a line "key ADDED RETIRED", the
# days as YYYY-MM-DD and RETIRED - while it is in use, then its PKIX PEM as cosign public-key prints it
TRUSTED_KEYS=''

# Reads a JSON document and prints each of its values as its path, a tab and the value: names and indexes joined by dots, a string as it
# is written between its quotes. It splits the text at quotes, so a string is never looked into and nothing of it is run
JSON_AWK='
BEGIN { RS = "\""; depth = 0; instring = 0; piece = "" }
function emit(value,   i, path) {
	path = ""
	for (i = 1; i <= depth; i++) {
		if (i > 1) path = path "."
		if (kind[i] == "o") path = path key[i]; else path = path index_[i]
	}
	printf "%s\t%s\n", path, value
}
function outside(text,   i, n, c, token) {
	token = ""
	n = length(text)
	for (i = 1; i <= n; i++) {
		c = substr(text, i, 1)
		if (c == "{" || c == "}" || c == "[" || c == "]" || c == ":" || c == "," || c == " " || c == "\t" || c == "\n" || c == "\r") {
			if (token != "") { emit(token); token = "" }
			if (c == "{") { depth++; kind[depth] = "o"; want[depth] = "key"; key[depth] = "" }
			else if (c == "[") { depth++; kind[depth] = "a"; index_[depth] = 0 }
			else if (c == "}" || c == "]") depth--
			else if (c == ":") want[depth] = "value"
			else if (c == ",") { if (kind[depth] == "o") want[depth] = "key"; else index_[depth]++ }
		} else token = token c
	}
	if (token != "") emit(token)
}
{
	if (instring) {
		piece = piece $0
		if (match($0, /\\+$/) && RLENGTH % 2 == 1) { piece = piece "\""; next }
		instring = 0
		if (depth > 0 && kind[depth] == "o" && want[depth] == "key") key[depth] = piece
		else emit(piece)
		piece = ""
		next
	}
	outside($0)
	instring = 1
}
'

# Order of two versions by the precedence of semantic versioning, a leading v optional, as Compare of internal/install reads it: prints
# -1, 0 or 1
SEMVER_AWK='
function parse(text, out,   core, pre, at, parts, n) {
	sub(/^v/, "", text); sub(/\+.*$/, "", text)
	at = index(text, "-")
	if (at > 0) { core = substr(text, 1, at - 1); pre = substr(text, at + 1) } else { core = text; pre = "" }
	n = split(core, parts, ".")
	out["major"] = parts[1] + 0; out["minor"] = parts[2] + 0; out["patch"] = parts[3] + 0; out["pre"] = pre
}
function ident(a, b,   na, nb) {
	na = (a ~ /^[0-9]+$/); nb = (b ~ /^[0-9]+$/)
	if (na && nb) return (a + 0 < b + 0) ? -1 : (a + 0 > b + 0)
	if (na) return -1
	if (nb) return 1
	return (a < b) ? -1 : (a > b)
}
BEGIN {
	parse(a, x); parse(b, y)
	split("major minor patch", names, " ")
	for (i = 1; i <= 3; i++) {
		if (x[names[i]] < y[names[i]]) { print -1; exit }
		if (x[names[i]] > y[names[i]]) { print 1; exit }
	}
	if (x["pre"] == "" && y["pre"] == "") { print 0; exit }
	if (x["pre"] == "") { print 1; exit }
	if (y["pre"] == "") { print -1; exit }
	n = split(x["pre"], p, "."); m = split(y["pre"], q, ".")
	for (i = 1; i <= n && i <= m; i++) { c = ident(p[i], q[i]); if (c != 0) { print c; exit } }
	c = 0
	if (n < m) c = -1
	if (n > m) c = 1
	print c
}
'

tab=$(printf '\t')
work=''

# Removes the folder of the downloads, whatever ends the script
cleanup() {
	if [ -n "$work" ] && [ -d "$work" ]; then
		rm -rf "$work"
	fi
}

# Colours and marks of the lines the script says, plain when the error stream is no terminal or NO_COLOR is set
setup_output() {
	c_step='' c_good='' c_warn='' c_bad='' c_off=''
	if [ -t 2 ] && [ -z "${NO_COLOR:-}" ] && [ "${TERM:-dumb}" != dumb ]; then
		c_step=$(printf '\033[36m') c_good=$(printf '\033[32m') c_warn=$(printf '\033[33m') c_bad=$(printf '\033[31m')
		c_off=$(printf '\033[0m')
	fi
	m_step='->' m_good='ok' m_warn='!' m_bad='x'
	case "${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" in
	*[Uu][Tt][Ff]-8* | *[Uu][Tt][Ff]8*) m_step='→' m_good='✓' m_warn='!' m_bad='✗' ;;
	esac
}

step() {
	if [ "$quiet" = 0 ]; then
		printf '%s%s%s %s\n' "$c_step" "$m_step" "$c_off" "$1" >&2
	fi
}

good() {
	if [ "$quiet" = 0 ]; then
		printf '%s%s%s %s\n' "$c_good" "$m_good" "$c_off" "$1" >&2
	fi
}

note() {
	if [ "$quiet" = 0 ]; then
		printf '  %s\n' "$1" >&2
	fi
}

warn() {
	printf '%s%s%s %s\n' "$c_warn" "$m_warn" "$c_off" "$1" >&2
}

fail() {
	printf '%s%s%s %s\n' "$c_bad" "$m_bad" "$c_off" "$1" >&2
	exit 1
}

usage() {
	cat <<EOF
Installs icebath. Run it as:  curl -fsSL $SITE | sh
Options go after sh -s --, such as:  curl -fsSL $SITE | sh -s -- --channel main

  --channel NAME        Install the newest build of a channel and follow it: stable (the
                        default), main, or a channel of the archive such as canary
  --version VERSION     Install this release, such as 1.4.2
  --tier TIER           full (the default), noextras or core
  --dir DIR             Folder of the program: ~/.local/share/icebath, or
                        /usr/local/lib/icebath when run as root (for everyone)
  --bin DIR             Folder of the icebath command: ~/.local/bin, or /usr/local/bin
  --repository URL      GitHub repository of the releases ($DEFAULT_REPOSITORY)
  --from DIR            Install from the release files of a folder, with no network:
                        the archive, checksums.txt and checksums.txt.sig
  --checkout DIR        Publish the program built in a source checkout of icebath, as
                        setup-icebath.sh there does
  --without NAME        Leave a program out of those icebath installs the first time it
                        starts, such as chromium; give it again for more
  --skip-browser        The same as --without chromium
  --skip-computer-use   The same as --without cua-driver
  --no-modify-path      Change no shell startup file
  --insecure-skip-signature
                        Install a release whose signature can't be checked here, by its
                        checksum alone
  -q, --quiet           Say only what went wrong and how it ended
  -h, --help            Show this help

Variables: ICEBATH_INSTALL_CHANNEL, ICEBATH_VERSION, ICEBATH_INSTALL_TIER, ICEBATH_INSTALL_DIR,
ICEBATH_INSTALL_BIN, ICEBATH_REPO_URL, ICEBATH_INSTALL_FROM, ICEBATH_NO_MODIFY_PATH=1 and
ICEBATH_INSTALL_UNSIGNED=1 stand for the options. GITHUB_TOKEN or ICEBATH_GITHUB_TOKEN lifts
GitHub's limit of requests; https_proxy and no_proxy name a proxy. ICEBATH_HOME, set where
icebath runs, names another folder for its settings.
EOF
}

# Whether the text holds only what the shape of grep -E allows
shaped() {
	printf '%s\n' "$1" | grep -Eq "$2"
}

# Whether the first text sorts after the second, as text, or as numbers when both are digits alone
later() {
	awk -v a="$1" -v b="$2" 'BEGIN { exit !(a > b) }'
}

# Whether the path is whole, starting at the root
absolute() {
	case $1 in
	/*) return 0 ;;
	esac
	return 1
}

# Whether anything is at the path, a link that leads nowhere included
present() {
	[ -e "$1" ] || [ -h "$1" ]
}

# Whether any of the paths is there
any() {
	for path in "$@"; do
		if present "$path"; then
			return 0
		fi
	done
	return 1
}

# Words of how to install the packages with this system's package manager, root's sudo left out
packages_hint() {
	sudo='sudo '
	if [ "$(id -u)" = 0 ]; then
		sudo=''
	fi
	if [ "${termux:-0}" = 1 ]; then
		# Termux names the package of the openssl command openssl-tool
		if [ "$1" = openssl ]; then
			printf 'Install it with: pkg install -y openssl-tool'
		else
			printf 'Install it with: pkg install -y %s' "$1"
		fi
	elif command -v apt-get >/dev/null 2>&1; then
		printf 'Install it with: %sapt-get install -y %s' "$sudo" "$1"
	elif command -v dnf >/dev/null 2>&1; then
		printf 'Install it with: %sdnf install -y %s' "$sudo" "$1"
	elif command -v yum >/dev/null 2>&1; then
		printf 'Install it with: %syum install -y %s' "$sudo" "$1"
	elif command -v zypper >/dev/null 2>&1; then
		printf 'Install it with: %szypper install -y %s' "$sudo" "$1"
	elif command -v pacman >/dev/null 2>&1; then
		printf 'Install it with: %spacman -S --noconfirm %s' "$sudo" "$1"
	elif command -v apk >/dev/null 2>&1; then
		printf 'Install it with: %sapk add %s' "$sudo" "$1"
	elif command -v xbps-install >/dev/null 2>&1; then
		printf 'Install it with: %sxbps-install -y %s' "$sudo" "$1"
	elif command -v brew >/dev/null 2>&1; then
		printf 'Install it with: brew install %s' "$1"
	else
		printf 'Install %s with the package manager of this system.' "$1"
	fi
}

# Stops with words of what to install when a command the script needs is missing
need() {
	if ! command -v "$1" >/dev/null 2>&1; then
		fail "This script needs $1, which this system lacks. $(packages_hint "$2")"
	fi
}

# Reads the options and the variables that stand for them
parse() {
	channel=${ICEBATH_INSTALL_CHANNEL:-}
	channel_given=0
	if [ -n "$channel" ]; then
		channel_given=1
	fi
	version=${ICEBATH_VERSION:-}
	tier=${ICEBATH_INSTALL_TIER:-full}
	tree=${ICEBATH_INSTALL_DIR:-}
	bin=${ICEBATH_INSTALL_BIN:-}
	repository=${ICEBATH_REPO_URL:-}
	from=${ICEBATH_INSTALL_FROM:-}
	checkout=''
	without=''
	modify_path=1
	case ${ICEBATH_NO_MODIFY_PATH:-} in
	1 | true | yes) modify_path=0 ;;
	esac
	unsigned=0
	case ${ICEBATH_INSTALL_UNSIGNED:-} in
	1 | true | yes) unsigned=1 ;;
	esac
	quiet=0
	while [ $# -gt 0 ]; do
		option=$1
		value=''
		given=0
		shift
		case $option in
		--*=*)
			value=${option#*=}
			option=${option%%=*}
			given=1
			;;
		esac
		case $option in
		--channel | --version | --tier | --dir | --bin | --repository | --from | --checkout | --without)
			if [ "$given" = 0 ]; then
				if [ $# -eq 0 ]; then
					fail "$option needs a value after it. Run the script with --help to see its options."
				fi
				value=$1
				shift
			fi
			if [ -z "$value" ]; then
				fail "$option needs a value after it. Run the script with --help to see its options."
			fi
			;;
		*)
			if [ "$given" = 1 ]; then
				fail "$option takes no value. Run the script with --help to see its options."
			fi
			;;
		esac
		case $option in
		--channel)
			channel=$value
			channel_given=1
			;;
		--version) version=$value ;;
		--tier) tier=$value ;;
		--dir) tree=$value ;;
		--bin) bin=$value ;;
		--repository) repository=$value ;;
		--from) from=$value ;;
		--checkout) checkout=$value ;;
		--without) add_without "$value" ;;
		--skip-browser) add_without chromium ;;
		--skip-computer-use) add_without cua-driver ;;
		--no-modify-path) modify_path=0 ;;
		--insecure-skip-signature) unsigned=1 ;;
		-q | --quiet) quiet=1 ;;
		-h | --help)
			usage
			exit 0
			;;
		*) fail "There is no option $option. Run the script with --help to see its options." ;;
		esac
	done
	check_options
}

# Adds a program to those the first start leaves out, once
add_without() {
	if ! shaped "$1" '^[a-z0-9][a-z0-9._-]{0,63}$'; then
		fail "$1 is no name of a program. Programs are named in lower case, such as chromium or cua-driver."
	fi
	case "
$without
" in
	*"
$1
"*) return 0 ;;
	esac
	if [ -z "$without" ]; then
		without=$1
	else
		without="$without
$1"
	fi
}

# Refuses options that can't go together or hold no value of their kind
check_options() {
	if [ -n "$channel" ]; then
		if ! shaped "$channel" '^[a-z0-9]+(-[a-z0-9]+)*$' || [ "${#channel}" -gt 32 ]; then
			fail "$channel is no channel name: a channel is named with lower case letters and digits joined by dashes, such as stable, main or canary."
		fi
	fi
	if [ -n "$version" ]; then
		version=${version#v}
		if ! shaped "$version" '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'; then
			fail "$version is no version of icebath, such as 1.4.2 or 1.5.0-main.4."
		fi
	fi
	case $tier in
	full | noextras | core) ;;
	*) fail "$tier is no tier of icebath: give full, noextras or core." ;;
	esac
	if [ -n "$checkout" ] && [ -n "$from" ]; then
		fail "--checkout publishes a program built in a checkout and --from installs a release, so give one of them."
	fi
	if [ -n "$checkout" ] && { [ -n "$version" ] || [ "$channel_given" = 1 ]; }; then
		fail "--checkout publishes the program built in the checkout, which has no release to choose, so leave out --version and --channel."
	fi
	if [ -n "$version" ] && [ "$channel_given" = 1 ] && [ -z "$from" ]; then
		note "The channel $channel is kept for updates, and this install takes the release $version."
	fi
	for folder in "$tree" "$bin" "$from" "$checkout"; do
		if [ -n "$folder" ] && ! absolute "$folder"; then
			fail "$folder is no whole path. Give folders starting at /, such as \$HOME/apps/icebath."
		fi
	done
	if [ -z "$repository" ]; then
		repository=$DEFAULT_REPOSITORY
	fi
	parse_repository "$repository"
	token=${ICEBATH_GITHUB_TOKEN:-${GITHUB_TOKEN:-}}
	if [ -n "$token" ] && ! shaped "$token" '^[A-Za-z0-9_.-]+$'; then
		warn "GITHUB_TOKEN holds characters no GitHub token has, so it is not sent."
		token=''
	fi
}

# The web page, API and name of the repository an address names, in https form or as ssh gives it, as internal/update reads them
parse_repository() {
	raw=$1
	case $raw in
	ssh://git@* | git@*)
		rest=${raw#ssh://}
		rest=${rest#git@}
		host=${rest%%[:/]*}
		repo_path=${rest#"$host"}
		repo_path=${repo_path#[:/]}
		scheme=https
		;;
	http://* | https://*)
		scheme=${raw%%://*}
		rest=${raw#*://}
		host=${rest%%/*}
		repo_path=${rest#"$host"}
		repo_path=${repo_path#/}
		;;
	*)
		fail "$raw names no repository: give the address of one, such as $DEFAULT_REPOSITORY."
		;;
	esac
	repo_path=${repo_path%/}
	repo_path=${repo_path%.git}
	case $repo_path in
	*/*) ;;
	*) fail "$raw names no repository: give the address of one, such as $DEFAULT_REPOSITORY." ;;
	esac
	repo_owner=${repo_path%%/*}
	repo_name=${repo_path#*/}
	if [ -z "$host" ] || ! shaped "$repo_owner" '^[A-Za-z0-9._-]+$' || ! shaped "$repo_name" '^[A-Za-z0-9._-]+$' ||
		! shaped "$host" '^[A-Za-z0-9.:-]+$'; then
		fail "$raw names no repository: give the address of one, such as $DEFAULT_REPOSITORY."
	fi
	repo_web="$scheme://$host/$repo_owner/$repo_name"
	if [ "$(printf '%s' "$host" | tr 'A-Z' 'a-z')" = github.com ]; then
		repo_api="https://api.github.com/repos/$repo_owner/$repo_name"
	else
		repo_api="$scheme://$host/api/v3/repos/$repo_owner/$repo_name"
	fi
	if [ "$scheme" = http ]; then
		warn "$repo_web is reached over plain http, where anyone on the way can change what is downloaded."
	fi
}

# The system, the processor and what kind of place this is: Termux, WSL, a container
detect_platform() {
	kernel=$(uname -s)
	machine=$(uname -m)
	termux=0
	if [ -n "${TERMUX_VERSION:-}" ]; then
		termux=1
	fi
	case ${PREFIX:-} in
	*com.termux/files/usr*) termux=1 ;;
	esac
	case $kernel in
	Linux)
		os=linux
		# Termux runs the builds for Android, which run on its own C library
		if [ "$termux" = 1 ]; then
			os=android
		fi
		;;
	Darwin) os=darwin ;;
	MINGW* | MSYS* | CYGWIN* | Windows_NT)
		fail "This shell runs on Windows, where icebath installs with PowerShell. Open PowerShell and run: irm $SITE | iex"
		;;
	*)
		fail "icebath has no build for $kernel. It runs on Linux, macOS and Windows; on Windows open PowerShell and run: irm $SITE | iex"
		;;
	esac
	case $os:$machine in
	*:x86_64 | *:amd64) arch=amd64 ;;
	android:aarch64 | android:arm64) arch=arm64 ;;
	android:armv7l | android:armv8l | android:arm*) arch=arm ;;
	android:i686 | android:i386) arch=386 ;;
	*:aarch64 | *:arm64 | *:armv8*) arch=arm64 ;;
	*)
		fail "icebath has no build for the $machine processor of this computer. Its builds are for x86_64 (amd64) and arm64 processors, and in Termux for 32 bit ARM and x86 too."
		;;
	esac
	if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi
	wsl=0
	if [ "$os" = linux ] && { [ -e /proc/sys/fs/binfmt_misc/WSLInterop ] || grep -qi microsoft /proc/version 2>/dev/null; }; then
		wsl=1
	fi
	container=0
	if [ -e /.dockerenv ] || [ -e /run/.containerenv ]; then
		container=1
	fi
}

# Whether this Linux has the loader of glibc that the program of icebath starts with; as root on Alpine gcompat is installed, which gives
# it, and otherwise the words say what to do
check_loader() {
	if [ "$os" != linux ]; then
		return 0
	fi
	case $arch in
	amd64) loader=/lib64/ld-linux-x86-64.so.2 ;;
	arm64) loader=/lib/ld-linux-aarch64.so.1 ;;
	esac
	if [ -e "$loader" ]; then
		return 0
	fi
	musl=0
	for candidate in /lib/ld-musl-*.so.1; do
		if [ -e "$candidate" ]; then
			musl=1
		fi
	done
	if [ "$musl" = 1 ] && command -v apk >/dev/null 2>&1; then
		if [ "$(id -u)" = 0 ]; then
			step "Installing gcompat, which runs programs built for glibc on this musl system"
			apk add --no-cache gcompat >&2 || fail "gcompat could not be installed. Install it with apk add gcompat, then run this script again."
			if [ -e "$loader" ]; then
				return 0
			fi
			fail "gcompat is installed and $loader is still missing, so icebath can't start here."
		fi
		fail "This system runs on musl, and icebath is built for glibc. Install gcompat, which runs it here, then run this script again: sudo apk add gcompat"
	fi
	if [ "$musl" = 1 ]; then
		fail "This system runs on musl, and icebath is built for glibc, whose loader $loader is missing. Install a glibc compatibility layer such as gcompat, then run this script again."
	fi
	if [ -e /etc/NIXOS ]; then
		fail "NixOS has no $loader for programs it did not build. Turn on programs.nix-ld in your configuration, which gives it, then run this script again."
	fi
	if [ "$(getconf LONG_BIT 2>/dev/null || echo 64)" = 32 ]; then
		fail "This system runs 32 bit programs on a 64 bit processor, and icebath is built for 64 bit systems only. Install the 64 bit system of this computer to run it."
	fi
	fail "icebath needs $loader, the loader of glibc, which this system lacks."
}

# Commands the script runs, checked before anything is written
check_tools() {
	for tool in uname id mkdir rm mv cp chmod ln cat sed awk grep tr cut head tail od wc dirname basename date sleep; do
		need "$tool" coreutils
	done
	if [ -z "$checkout" ]; then
		need tar tar
		need gzip gzip
		if command -v curl >/dev/null 2>&1; then
			fetcher=curl
		elif command -v wget >/dev/null 2>&1; then
			fetcher=wget
			busybox_wget=0
			if wget --help 2>&1 | grep -q BusyBox; then
				busybox_wget=1
			fi
		elif [ -z "$from" ]; then
			fail "This script downloads with curl or wget, and this system has neither. $(packages_hint curl)"
		else
			fetcher=none
		fi
		if command -v sha256sum >/dev/null 2>&1; then
			hasher=sha256sum
		elif command -v shasum >/dev/null 2>&1; then
			hasher=shasum
		elif command -v openssl >/dev/null 2>&1; then
			hasher=openssl
		else
			fail "This script checks the download with sha256sum, shasum or openssl, and this system has none of them. $(packages_hint coreutils)"
		fi
	fi
	# wget reads the proxy only from the variables in lower case
	if [ -n "${HTTPS_PROXY:-}" ] && [ -z "${https_proxy:-}" ]; then
		https_proxy=$HTTPS_PROXY
		export https_proxy
	fi
	if [ -n "${HTTP_PROXY:-}" ] && [ -z "${http_proxy:-}" ]; then
		http_proxy=$HTTP_PROXY
		export http_proxy
	fi
	if [ -n "${NO_PROXY:-}" ] && [ -z "${no_proxy:-}" ]; then
		no_proxy=$NO_PROXY
		export no_proxy
	fi
}

# Follows the links of a path to the file it leads to, the path as it is when a link leads nowhere
resolve() {
	resolved=$1
	hops=0
	while [ -h "$resolved" ] && [ "$hops" -lt 40 ]; do
		target=$(readlink "$resolved" 2>/dev/null || true)
		if [ -z "$target" ]; then
			break
		fi
		case $target in
		/*) resolved=$target ;;
		*) resolved=$(dirname "$resolved")/$target ;;
		esac
		hops=$((hops + 1))
	done
	printf '%s' "$resolved"
}

# A value of a stamp, the first line of the name; empty when the stamp has none
stamp_value() {
	sed -n "s/^[[:space:]]*$2[[:space:]]*=[[:space:]]*//p" "$1" 2>/dev/null | head -n 1 | tr -d '\r'
}

# The folder a program sits in that holds a stamp, as install.Of looks for it: the program's folder, else the one above; empty for none
stamped_tree() {
	folder=$(dirname "$1")
	for candidate in "$folder" "$(dirname "$folder")"; do
		if [ -f "$candidate/$STAMP_NAME" ]; then
			printf '%s' "$candidate"
			return 0
		fi
	done
	return 0
}

# Who keeps a program when a package manager or an image does, as internal/install/steward.go tells them: the words of it, empty for none
steward_of() {
	case $1 in
	/nix/store/*) printf 'Nix' ;;
	*/Cellar/* | */Caskroom/* | /opt/homebrew/* | /home/linuxbrew/.linuxbrew/*) printf 'Homebrew' ;;
	*/pipx/venvs/* | */site-packages/*) printf 'pipx' ;;
	*)
		if [ -f /etc/icebath/image-provenance.json ]; then
			printf 'the container image of icebath'
		elif command -v dpkg-query >/dev/null 2>&1 && dpkg-query -S "$1" >/dev/null 2>&1; then
			if [ "${termux:-0}" = 1 ]; then
				printf 'a Termux package'
			else
				printf 'a Debian package'
			fi
		elif command -v rpm >/dev/null 2>&1 && rpm -qf "$1" >/dev/null 2>&1; then
			printf 'an RPM package'
		elif command -v pacman >/dev/null 2>&1 && pacman -Qqo "$1" >/dev/null 2>&1; then
			printf 'an Arch package'
		elif command -v apk >/dev/null 2>&1 && apk info --who-owns "$1" 2>/dev/null | grep -q 'is owned by'; then
			printf 'an Alpine package'
		fi
		;;
	esac
}

# Where the program and its command go: for everyone of the computer when the script runs as root, else for the person; an earlier install
# of the script found on the PATH is installed over in its place unless --dir names another
decide_places() {
	system=0
	if [ "$(id -u)" = 0 ]; then
		system=1
	fi
	if [ -z "${HOME:-}" ] || ! absolute "$HOME"; then
		fail "HOME names no folder, so the script can't tell where your files go. Set HOME and run it again."
	fi
	existing=''
	existing_tree=''
	existing_method=''
	found=$(command -v icebath 2>/dev/null || true)
	if [ -n "$found" ] && absolute "$found"; then
		existing=$(resolve "$found")
		existing_tree=$(stamped_tree "$existing")
		if [ -n "$existing_tree" ]; then
			existing_method=$(stamp_value "$existing_tree/$STAMP_NAME" method)
		fi
	fi
	if [ -n "$checkout" ]; then
		tree=$checkout
	elif [ -z "$tree" ] && [ "$existing_method" = script ] && [ "$existing" = "$existing_tree/icebath" ]; then
		tree=$existing_tree
		if [ "$tree" = /usr/local/lib/icebath ] && [ "$system" = 0 ]; then
			fail "icebath is installed for everyone of this computer in $tree. Run the script with sudo to install over it, or pass --dir to install one for you alone."
		fi
	fi
	if [ -z "$tree" ]; then
		if [ "$system" = 1 ]; then
			tree=/usr/local/lib/icebath
		elif [ -n "${XDG_DATA_HOME:-}" ] && absolute "$XDG_DATA_HOME"; then
			tree=$XDG_DATA_HOME/icebath
		else
			tree=$HOME/.local/share/icebath
		fi
	fi
	tree=${tree%/}
	if [ -z "$bin" ]; then
		if [ "$termux" = 1 ]; then
			# Termux puts its bin folder, the person's own, on the PATH of every shell it starts
			bin=${PREFIX:-/data/data/com.termux/files/usr}/bin
		elif [ "$system" = 1 ] && [ "$tree" = /usr/local/lib/icebath ]; then
			bin=/usr/local/bin
		else
			bin=$HOME/.local/bin
		fi
	fi
	bin=${bin%/}
	if [ "$system" = 1 ] && [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
		note "The script runs with sudo, so icebath is installed for everyone of this computer, and its updates need sudo too. Run it without sudo to install it for $SUDO_USER alone."
	fi
	if [ -e "$tree" ] && [ ! -d "$tree" ]; then
		fail "$tree is a file, not a folder. Pass --dir to put icebath in another folder."
	fi
	if [ -d "$bin/icebath" ]; then
		fail "$bin/icebath is a folder, so no command of that name can go there. Pass --bin to put the command in another folder."
	fi
	check_launcher
}

# Whether the command icebath of the folder of commands may be replaced: missing, a link that leads nowhere or to an icebath an installer
# of icebath placed, or a program of icebath copied there by hand; another program's command is never touched
check_launcher() {
	launcher=$bin/icebath
	if ! present "$launcher"; then
		return 0
	fi
	if [ -h "$launcher" ]; then
		leads=$(resolve "$launcher")
		if [ "$leads" = "$tree/icebath" ] || ! present "$leads"; then
			return 0
		fi
		leads_tree=$(stamped_tree "$leads")
		if [ -n "$leads_tree" ]; then
			note "The command $launcher ran the icebath at $leads, which this install takes over."
			return 0
		fi
		owner=$(steward_of "$leads")
		if [ -n "$owner" ]; then
			fail "The command $launcher is the icebath $owner installed. Remove that one first, or pass --bin to put this install's command in another folder."
		fi
		if grep -q -F 'github.com/nickheyer/icebath' "$leads" 2>/dev/null; then
			note "The command $launcher ran the icebath at $leads, which this install takes over."
			return 0
		fi
		fail "The command $launcher leads to $leads, which is no icebath. Pass --bin to put the command icebath in another folder."
	fi
	if grep -q -F 'github.com/nickheyer/icebath' "$launcher" 2>/dev/null || grep -q -F "$tree" "$launcher" 2>/dev/null; then
		note "$launcher is an icebath put there by hand, which this install replaces with its command."
		return 0
	fi
	fail "$launcher is a program that is no icebath. Pass --bin to put the command icebath in another folder."
}

# Says what of an earlier install this one changes, and which icebath a shell runs when another stays
tell_existing() {
	if [ -z "$existing" ] || [ "$existing" = "$tree/icebath" ]; then
		if [ -f "$tree/icebath" ]; then
			note "icebath is installed in $tree already, so this install replaces it there."
		fi
		return 0
	fi
	if [ "$existing_method" = checkout ]; then
		note "The command icebath ran the source checkout at $existing_tree. New shells run this install; setup-icebath.sh there publishes the checkout again."
		return 0
	fi
	if [ -n "$existing_tree" ] && [ "$existing_method" = script ]; then
		note "Another install of icebath is at $existing_tree. Open it and type /uninstall to remove it; new shells run this one."
		return 0
	fi
	owner=$(steward_of "$existing")
	if [ -n "$owner" ]; then
		note "$owner installed icebath too, at $existing. New shells run this install, as $bin comes first on their PATH; remove the other with $owner's own command if you no longer want it."
		return 0
	fi
	if [ "$(dirname "$existing")" != "$bin" ]; then
		note "Another icebath is at $existing. New shells run this install, as $bin comes first on their PATH."
	fi
}

# Makes the private folder of the downloads, removed on every exit
make_work() {
	parent=${TMPDIR:-/tmp}
	parent=${parent%/}
	work=$(mktemp -d "$parent/icebath-install.XXXXXX" 2>/dev/null || true)
	if [ -z "$work" ]; then
		work=$parent/icebath-install.$$
		(umask 077 && mkdir "$work") || fail "No folder for the download could be made in $parent. Set TMPDIR to a folder you can write."
	fi
	chmod 700 "$work"
	work=$(cd "$work" && pwd -P)
}

# One request with curl or wget into the file: the HTTP status in status, 000 when nothing answered, the exit code of the program in
# code, and what it said of an error kept for the words
request() {
	req_url=$1 req_out=$2 req_api=$3 req_resume=$4
	status=000
	code=0
	rm -f "$work/headers" "$work/error"
	if [ "$fetcher" = curl ]; then
		set -- --location --silent --show-error --connect-timeout 20 -D "$work/headers" -o "$req_out" -w '%{http_code}'
		if [ "$req_resume" = 1 ]; then
			set -- "$@" -C -
		fi
		if [ "$stay" = 1 ]; then
			set -- "$@" --max-redirs 0
		fi
		if [ "$req_api" = 1 ]; then
			set -- "$@" -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28'
			if [ -n "$token" ]; then
				printf 'header = "Authorization: Bearer %s"\n' "$token" >"$work/curl.config"
				set -- "$@" -K "$work/curl.config"
			fi
		fi
		if [ "$bar" = 1 ]; then
			set -- "$@" --progress-bar
			status=$(curl "$@" "$req_url") || code=$?
		else
			status=$(curl "$@" "$req_url" 2>"$work/error") || code=$?
		fi
		rm -f "$work/curl.config"
	else
		set -- -S -O "$req_out" -T 60
		if [ "$req_resume" = 1 ]; then
			set -- "$@" -c
		fi
		if [ "$stay" = 1 ] && [ "$busybox_wget" = 0 ]; then
			set -- "$@" --max-redirect=0
		fi
		if [ "$req_api" = 1 ]; then
			set -- "$@" --header='Accept: application/vnd.github+json'
			if [ -n "$token" ]; then
				if [ "$busybox_wget" = 1 ]; then
					set -- "$@" --header="Authorization: Bearer $token"
				else
					printf 'header = Authorization: Bearer %s\n' "$token" >"$work/wgetrc"
				fi
			fi
		fi
		if [ -f "$work/wgetrc" ]; then
			WGETRC=$work/wgetrc wget "$@" "$req_url" 2>"$work/headers" || code=$?
		else
			wget "$@" "$req_url" 2>"$work/headers" || code=$?
		fi
		rm -f "$work/wgetrc"
		status=$(awk '{ for (i = 1; i < NF; i++) if ($i ~ /^HTTP\/[0-9.]+$/ && $(i + 1) ~ /^[0-9][0-9][0-9]$/) found = $(i + 1) } END { print found }' "$work/headers" 2>/dev/null || true)
		if [ "$code" != 0 ]; then
			cp "$work/headers" "$work/error" 2>/dev/null || true
		fi
	fi
	case $status in
	[1-5][0-9][0-9]) ;;
	*) status=000 ;;
	esac
}

# Words of why nothing answered, from the error the download said
unreached() {
	said=''
	if [ -f "$work/error" ]; then
		said=$(tr '\n' ' ' <"$work/error" | sed 's/  */ /g; s/ $//' | cut -c 1-300)
	fi
	if [ -n "$said" ]; then
		printf '%s can'"'"'t be reached (%s). Check the network of this computer, or set https_proxy to the proxy it goes through.' "$1" "$said"
	else
		printf '%s can'"'"'t be reached. Check the network of this computer, or set https_proxy to the proxy it goes through.' "$1"
	fi
}

# Fetches a file whole, five tries with a growing pause, a partial file resumed on the next try: whether it came, the status of the last
# answer left in status
download() {
	dl_url=$1 dl_out=$2
	rm -f "$dl_out"
	dl_attempt=0
	while [ "$dl_attempt" -lt 5 ]; do
		dl_attempt=$((dl_attempt + 1))
		dl_resume=0
		if [ "$dl_attempt" -gt 1 ] && [ -s "$dl_out" ]; then
			dl_resume=1
		fi
		request "$dl_url" "$dl_out" 0 "$dl_resume"
		case $status in
		2??)
			if [ "$code" = 0 ]; then
				return 0
			fi
			;;
		416)
			# Asked to resume a file that is whole already
			if [ "$dl_resume" = 1 ]; then
				return 0
			fi
			;;
		404 | 410) return 1 ;;
		esac
		# A server that sent the file whole where the rest was asked for can't resume it: the next try starts over
		if [ "$dl_resume" = 1 ] && { [ "$status" = 200 ] || [ "$code" = 33 ]; }; then
			rm -f "$dl_out"
		fi
		if [ "$dl_attempt" -lt 5 ]; then
			sleep "$dl_attempt"
		fi
	done
	return 1
}

# Fetches a file of a release whole, or stops with the words of why it did not come
release_file() {
	if ! download "$1" "$2"; then
		case $status in
		404 | 410) fail "The release ${tag#v} lists $3, and $repo_web has nothing at its address, so nothing was installed." ;;
		000) fail "$3 could not be downloaded. $(unreached "$repo_web")" ;;
		esac
		fail "$3 could not be downloaded: the answer was $status. Run the script again in a while."
	fi
}

# Reads GitHub's API into the file, a refused token left out from then on, five tries for a network that fails: stops with the words of
# what went wrong, or returns 1 for nothing at the address with missing, and for any failure with soft
api() {
	api_url=$1 api_out=$2 api_mode=${3:-}
	api_attempt=0
	while :; do
		api_attempt=$((api_attempt + 1))
		request "$api_url" "$api_out" 1 0
		case $status in
		2??)
			if [ "$code" = 0 ]; then
				return 0
			fi
			;;
		401)
			if [ -n "$token" ]; then
				warn "GitHub refused the token of GITHUB_TOKEN, so the script asks without it."
				token=''
				continue
			fi
			;;
		403 | 429)
			remaining=$(sed -n 's/^[Xx]-[Rr]ate[Ll]imit-[Rr]emaining:[[:space:]]*\([0-9]*\).*/\1/p' "$work/headers" 2>/dev/null | tail -n 1)
			if [ "$status" = 429 ] || [ "$remaining" = 0 ]; then
				if [ "$api_mode" = soft ]; then
					return 1
				fi
				reset=$(sed -n 's/^[Xx]-[Rr]ate[Ll]imit-[Rr]eset:[[:space:]]*\([0-9]*\).*/\1/p' "$work/headers" 2>/dev/null | tail -n 1)
				until=''
				if [ -n "$reset" ]; then
					until=$(date -d "@$reset" +%H:%M 2>/dev/null || date -r "$reset" +%H:%M 2>/dev/null || true)
				fi
				if [ -n "$until" ]; then
					until=" until $until"
				fi
				fail "GitHub refuses more requests from this computer$until. Set GITHUB_TOKEN to a token of your GitHub account, which GitHub allows far more, and run the script again."
			fi
			;;
		404)
			if [ -n "$api_mode" ]; then
				return 1
			fi
			fail "GitHub has nothing at $api_url."
			;;
		000 | 5??)
			if [ "$api_attempt" -lt 5 ]; then
				sleep "$api_attempt"
				continue
			fi
			if [ "$api_mode" = soft ]; then
				return 1
			fi
			if [ "$status" = 000 ]; then
				fail "$(unreached GitHub)"
			fi
			;;
		esac
		if [ "$api_mode" = soft ]; then
			return 1
		fi
		fail "GitHub answered $status for $api_url, so the release could not be read. Run the script again in a while."
	done
}

# Every value of a JSON file as path, tab, value
flatten() {
	awk "$JSON_AWK" "$1" >"$1.flat" || fail "$2 does not read as JSON."
}

# The value at the path of a flattened JSON file, empty when it has none
value() {
	awk -F "$tab" -v want="$2" '$1 == want { print $2; exit }' "$1.flat"
}

# A field of the asset of the name in a flattened release, empty when it lists none
asset() {
	awk -F "$tab" -v name="$2" -v field="$3" '
		$1 ~ /^assets\.[0-9]+\.name$/ && $2 == name { split($1, parts, "."); want = "assets." parts[2] "." field }
		{ seen[$1] = $2 }
		END { if (want != "" && (want in seen)) print seen[want] }' "$1.flat"
}

# Whether a version comes before another by semantic versioning
older() {
	[ "$(awk -v a="$1" -v b="$2" "$SEMVER_AWK")" = -1 ]
}

# Name of the release archive of a version for the tier, as Archive of internal/install names it
archive_name() {
	name=icebath
	if [ "$tier" != full ]; then
		name=icebath-$tier
	fi
	printf '%s_%s_%s_%s.tar.gz' "$name" "${1#v}" "$os" "$arch"
}

# Reads the release of the tag, a draft refused
read_tagged() {
	api "$repo_api/releases/tags/$1" "$work/release.json" missing ||
		fail "$repo_web has published no release $1. Its releases are listed at $repo_web/releases."
	flatten "$work/release.json" "The release $1"
	if [ "$(value "$work/release.json" draft)" = true ]; then
		fail "The release $1 of $repo_web is a draft, which nobody may install yet."
	fi
}

# The newest published release built from the branch, prereleases among them, as internal/update reads them: its tag
newest_of_branch() {
	best='' best_at=''
	page=1
	while [ "$page" -le 10 ]; do
		api "$repo_api/releases?per_page=100&page=$page" "$work/page.json"
		flatten "$work/page.json" "The list of releases of $repo_web"
		count=$(awk -F "$tab" '{ split($1, parts, "."); if (parts[1] ~ /^[0-9]+$/ && parts[1] + 1 > n) n = parts[1] + 1 } END { print n + 0 }' "$work/page.json.flat")
		found=$(awk -F "$tab" -v branch="$1" '
			{ at = index($1, "."); if (at == 0) next; i = substr($1, 1, at - 1); field = substr($1, at + 1); values[i, field] = $2; ids[i] = 1 }
			END {
				for (i in ids) {
					if (values[i, "target_commitish"] != branch || values[i, "draft"] == "true") continue
					if (best == "" || values[i, "published_at"] > when) { best = values[i, "tag_name"]; when = values[i, "published_at"] }
				}
				if (best != "") print best "\t" when
			}' "$work/page.json.flat")
		if [ -n "$found" ]; then
			found_tag=${found%%"$tab"*}
			found_at=${found#*"$tab"}
			if [ -z "$best" ] || later "$found_at" "$best_at"; then
				best=$found_tag best_at=$found_at
			fi
		fi
		if [ "$count" -lt 100 ]; then
			break
		fi
		page=$((page + 1))
	done
	if [ -z "$best" ]; then
		fail "$repo_web has published no release built from the branch $1."
	fi
	printf '%s' "$best"
}

# Reads a file of the channel archive into the work folder, checked against the digest its channel pins and against its signature: 1 when
# the archive has no such file
archive_file() {
	af_key=$1 af_out=$2 af_digest=$3
	if ! shaped "$af_key" '^[A-Za-z0-9._/-]+$' || [ "${af_key#*..}" != "$af_key" ]; then
		fail "$af_key is no file of the channel archive."
	fi
	if [ "$fetcher" = none ]; then
		fail "Channels other than stable and main are read from the channel archive, which needs curl or wget. $(packages_hint curl)"
	fi
	# The archive may not send the script elsewhere, as internal/update/archive.go refuses it
	stay=1
	if ! download "$CHANNEL_ARCHIVE/$af_key" "$af_out"; then
		stay=0
		case $status in
		404 | 410) return 1 ;;
		000) fail "$(unreached 'The channel archive')" ;;
		esac
		fail "The channel archive answered $status for $af_key."
	fi
	stay=0
	if [ -n "$af_digest" ] && [ "$(sha256 "$af_out")" != "$af_digest" ]; then
		fail "The file $af_key of the channel archive is not the one its channel names, so it was not trusted."
	fi
	if [ -n "$TRUSTED_KEYS" ] && [ "$unsigned" = 0 ]; then
		stay=1
		if ! download "$CHANNEL_ARCHIVE/$af_key.sig" "$af_out.sig"; then
			stay=0
			fail "The file $af_key of the channel archive carries no signature, so it was not trusted."
		fi
		stay=0
		check_signature "$af_out" "$af_out.sig" '' "the file $af_key of the channel archive"
	fi
	return 0
}

# Reads and checks the record of a channel of the archive, as internal/update/archive.go does
channel_record() {
	cr_name=$1 cr_out=$work/channel-$1.json
	archive_file "channels/$cr_name.json" "$cr_out" '' ||
		fail "There is no channel $cr_name. The channels are stable, main and those of $CHANNEL_ARCHIVE/channels."
	flatten "$cr_out" "The record of the channel $cr_name"
	slug=$(printf '%s/%s' "$repo_owner" "$repo_name" | tr 'A-Z' 'a-z')
	if [ "$(value "$cr_out" schema)" != 1 ]; then
		fail "The record of the channel $cr_name is of a kind this script can't read. Install the stable channel first."
	fi
	if [ "$(value "$cr_out" name)" != "$cr_name" ]; then
		fail "The record of the channel $cr_name names another channel, so it was not trusted."
	fi
	if [ "$(value "$cr_out" repository | tr 'A-Z' 'a-z')" != "$slug" ]; then
		fail "The channel $cr_name is of another repository than $repo_web."
	fi
	case $(value "$cr_out" state) in
	active | retired) ;;
	*) fail "The record of the channel $cr_name says it is in no state a channel can be." ;;
	esac
	case $(value "$cr_out" policy) in
	release) ;;
	branch)
		branch=$(value "$cr_out" branch)
		if [ -z "$branch" ] || [ "${branch#*..}" != "$branch" ] || [ "${branch#-}" != "$branch" ] || ! shaped "$branch" '^[A-Za-z0-9._/-]+$'; then
			fail "The channel $cr_name follows no branch a release can be built from."
		fi
		;;
	*) fail "The record of the channel $cr_name says it delivers something this script can't follow." ;;
	esac
	for part in head retired.head; do
		if [ -n "$(value "$cr_out" "$part.manifest")" ] && ! valid_head "$cr_out" "$part"; then
			fail "The head of the channel $cr_name does not read."
		fi
	done
}

# Whether a head of a record names a manifest of the archive by its digest
valid_head() {
	sequence=$(value "$1" "$2.sequence")
	shaped "$sequence" '^[1-9][0-9]*$' &&
		shaped "$(value "$1" "$2.manifest")" '^channel-builds/[0-9a-f]{32}/build\.json$' &&
		shaped "$(value "$1" "$2.sha256")" '^[0-9a-f]{64}$'
}

# The tag a channel of the archive comes to, a retired one followed to where it sends its followers; commit set from its manifest
resolve_channel() {
	asked=$1
	channel_record "$asked"
	record=$work/channel-$asked.json
	terminal=$record
	head=head
	minimum=''
	target=$asked
	if [ "$(value "$record" state)" = retired ]; then
		destination=$(value "$record" retired.destination)
		minimum=$(value "$record" retired.minimum)
		if [ -z "$destination" ] || ! shaped "$destination" '^[a-z0-9]+(-[a-z0-9]+)*$' || [ -z "$minimum" ] || ! valid_head "$record" retired.head; then
			fail "The channel $asked is retired without saying where its followers go."
		fi
		if [ "$destination" = "$asked" ]; then
			fail "The channel $asked is retired into itself."
		fi
		note "The channel $asked is retired; its followers go to $destination."
		if [ "$destination" = stable ] || [ "$destination" = main ]; then
			channel=$destination
			resolve_tag
			return 0
		fi
		channel_record "$destination"
		terminal=$work/channel-$destination.json
		if [ "$(value "$terminal" state)" != active ] || [ "$(value "$terminal" policy)" != release ] || ! valid_head "$terminal" head; then
			fail "The channel $asked is retired into $destination, which delivers no release."
		fi
		if [ "$(value "$record" retired.head.sequence)" -gt "$(value "$terminal" head.sequence)" ]; then
			fail "The channel $asked is retired into a build $destination never published."
		fi
		head=retired.head
		target=$destination
		channel=$destination
	fi
	if [ "$(value "$terminal" policy)" = branch ]; then
		tag=$(newest_of_branch "$(value "$terminal" branch)")
		return 0
	fi
	if ! valid_head "$record" "$head"; then
		fail "The channel $target has published no build yet."
	fi
	sequence=$(value "$record" "$head.sequence")
	manifest=$work/manifest.json
	archive_file "$(value "$record" "$head.manifest")" "$manifest" "$(value "$record" "$head.sha256")" ||
		fail "The build the channel $target names is not in the channel archive."
	flatten "$manifest" "The build of the channel $target"
	built_version=$(value "$manifest" version)
	tag=$(value "$manifest" tag)
	commit=$(value "$manifest" commit)
	if [ "$(value "$manifest" schema)" != 1 ] || [ "$(value "$manifest" channel)" != "$target" ] ||
		[ "$(value "$manifest" sequence)" != "$sequence" ] ||
		[ "$(value "$manifest" repository | tr 'A-Z' 'a-z')" != "$(printf '%s/%s' "$repo_owner" "$repo_name" | tr 'A-Z' 'a-z')" ]; then
		fail "The build the channel $target names is not of that channel, so it was not trusted."
	fi
	if ! shaped "$commit" '^[0-9a-f]{40}$' || [ -z "$tag" ] || ! shaped "${built_version#v}" '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' ||
		[ "${tag#v}" != "${built_version#v}" ]; then
		fail "The build of the channel $target names no commit, tag and version that agree."
	fi
	if [ -n "$minimum" ] && older "$built_version" "$minimum"; then
		fail "The channel $asked is retired into $target $built_version, older than the $minimum it asks for."
	fi
}

# The tag the channel or the version asked for comes to
resolve_tag() {
	commit=''
	if [ -n "$version" ]; then
		tag=v$version
		return 0
	fi
	case ${channel:-stable} in
	stable)
		api "$repo_api/releases/latest" "$work/latest.json" missing || fail "$repo_web has published no stable release yet. Pass --channel main for its newest build."
		flatten "$work/latest.json" "The latest release of $repo_web"
		tag=$(value "$work/latest.json" tag_name)
		if [ "$(value "$work/latest.json" draft)" = true ] || [ "$(value "$work/latest.json" prerelease)" = true ] ||
			! shaped "$tag" '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
			fail "The latest release of $repo_web, $tag, is no stable release."
		fi
		;;
	main) tag=$(newest_of_branch main) ;;
	*) resolve_channel "$channel" ;;
	esac
}

# Chooses the release, reads where its files are, and fetches them: the archive, the checksums and their signature
fetch_release() {
	resolve_tag
	if ! shaped "$tag" '^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
		fail "The release $tag is named as no version of icebath is."
	fi
	read_tagged "$tag"
	published=$(value "$work/release.json" published_at)
	archive=$(archive_name "$tag")
	archive_url=$(asset "$work/release.json" "$archive" browser_download_url)
	archive_digest=$(asset "$work/release.json" "$archive" digest)
	sums_url=$(asset "$work/release.json" checksums.txt browser_download_url)
	signature_url=$(asset "$work/release.json" checksums.txt.sig browser_download_url)
	if [ -z "$archive_url" ]; then
		fail "The release $tag has no build for $os/$arch of the $tier tier ($archive). Its files are listed at $repo_web/releases/tag/$tag."
	fi
	if [ -z "$sums_url" ]; then
		fail "The release $tag lists no checksums.txt, so its files can't be checked, and nothing was installed."
	fi
	for address in "$archive_url" "$sums_url" "$signature_url"; do
		case $address in
		'' | https://*) ;;
		http://*) if [ "$scheme" != http ]; then fail "The release $tag names a file over plain http, so it was not trusted."; fi ;;
		*) fail "The release $tag names a file at no address the script can fetch." ;;
		esac
	done
	if [ -z "$commit" ]; then
		# The commit the tag names, which the stamp records; the install goes on without it when GitHub does not say
		if api "$repo_api/commits/$tag" "$work/commit.json" soft; then
			flatten "$work/commit.json" "The commit of $tag"
			commit=$(value "$work/commit.json" sha)
		fi
		if ! shaped "$commit" '^[0-9a-f]{40}$'; then
			commit=''
		fi
	fi
	step "Downloading icebath ${tag#v} for $os/$arch ($tier)"
	release_file "$sums_url" "$work/checksums.txt" checksums.txt
	if [ -n "$signature_url" ]; then
		release_file "$signature_url" "$work/checksums.txt.sig" checksums.txt.sig
	fi
	if [ "$quiet" = 0 ] && [ -t 2 ] && [ "$fetcher" = curl ]; then
		bar=1
	fi
	release_file "$archive_url" "$work/$archive" "$archive"
	bar=0
}

# Takes the release files from the folder --from names, with no network
folder_release() {
	if [ ! -d "$from" ]; then
		fail "$from is no folder. --from names the folder holding the archive of a release, checksums.txt and checksums.txt.sig."
	fi
	if [ -n "$version" ]; then
		archive=$(archive_name "v$version")
		tag=v$version
	else
		prefix=icebath
		if [ "$tier" != full ]; then
			prefix=icebath-$tier
		fi
		archive=''
		for candidate in "$from/${prefix}"_*_"${os}_${arch}".tar.gz; do
			if [ -f "$candidate" ]; then
				if [ -n "$archive" ]; then
					fail "$from holds the archives of more than one release. Pass --version to say which one to install."
				fi
				archive=$(basename "$candidate")
			fi
		done
		if [ -z "$archive" ]; then
			fail "$from holds no archive of the $tier tier for $os/$arch, such as $(archive_name v1.0.0)."
		fi
		tag=${archive#"$prefix"_}
		tag=v${tag%%_*}
	fi
	for file in "$archive" checksums.txt; do
		if [ ! -f "$from/$file" ]; then
			fail "$from holds no $file of the release ${tag#v}."
		fi
		cp "$from/$file" "$work/$file"
	done
	if [ -f "$from/checksums.txt.sig" ]; then
		cp "$from/checksums.txt.sig" "$work/checksums.txt.sig"
	fi
	published=''
	commit=''
	step "Installing icebath ${tag#v} for $os/$arch ($tier) from $from"
}

# sha256 of a file in lower case hex
sha256() {
	case $hasher in
	sha256sum) sha256sum "$1" | awk '{ print $1 }' ;;
	shasum) shasum -a 256 "$1" | awk '{ print $1 }' ;;
	openssl) openssl dgst -sha256 "$1" | sed 's/^.*= *//' ;;
	esac | tr 'A-F' 'a-f'
}

# Checks the signature of a file against the keys the script trusts, a key retired before the file was published refused: stops with the
# words of why a signature does not hold
check_signature() {
	file=$1 signature=$2 when=$3 what=$4
	if ! command -v openssl >/dev/null 2>&1; then
		fail "This system has no openssl to check the signature of $what with. $(packages_hint openssl) Or run the script with --insecure-skip-signature to install by the checksum alone."
	fi
	tr -d ' \t\r\n' <"$signature" >"$work/signature.b64"
	if [ ! -s "$work/signature.b64" ] || ! openssl base64 -d -A -in "$work/signature.b64" -out "$work/signature.der" 2>/dev/null ||
		[ ! -s "$work/signature.der" ]; then
		fail "The signature of $what is not base64, so it was not trusted, and nothing was installed."
	fi
	rm -rf "$work/keys"
	mkdir "$work/keys"
	printf '%s\n' "$TRUSTED_KEYS" | awk -v dir="$work/keys" '
		$1 == "key" { n++; file = dir "/" n ".pem"; print $2 > (dir "/" n ".added"); print $3 > (dir "/" n ".retired"); next }
		n > 0 && NF > 0 { print > file }'
	retired_only=0
	for pem in "$work/keys"/*.pem; do
		[ -f "$pem" ] || continue
		number=${pem%.pem}
		retired=$(cat "$number.retired")
		if [ "$retired" != - ] && [ -n "$when" ]; then
			# A release published after the day its key was retired is not trusted by that key
			if later "$(printf '%s' "$when" | tr -d ':TZ-' | cut -c 1-14)" "$(printf '%s000000' "$retired" | tr -d ':-')"; then
				if openssl_verifies "$pem" "$file"; then
					retired_only=1
				fi
				continue
			fi
		fi
		if openssl_verifies "$pem" "$file"; then
			return 0
		fi
	done
	if [ "$retired_only" = 1 ]; then
		fail "The signature of $what was made with a key retired before it was published, so it was not trusted, and nothing was installed."
	fi
	fail "The signature of $what was not made by a key this script trusts, so it was not trusted, and nothing was installed."
}

# Whether the key made the signature of the file: ECDSA P-256 over the SHA-256 of the file, or Ed25519 over the file
openssl_verifies() {
	if openssl pkey -pubin -in "$1" -noout -text 2>/dev/null | grep -qi ed25519; then
		openssl pkeyutl -verify -pubin -inkey "$1" -rawin -in "$2" -sigfile "$work/signature.der" >/dev/null 2>&1
	else
		openssl dgst -sha256 -verify "$1" -signature "$work/signature.der" "$2" >/dev/null 2>&1
	fi
}

# Checks the release: the signature of its checksums against the keys the script trusts, then the archive against its checksum and against
# the digest GitHub publishes of it
verify_release() {
	if [ -z "$TRUSTED_KEYS" ]; then
		note "This script carries no key to check the signature of a release with, so the release is checked by its checksum alone."
	elif [ "$unsigned" = 1 ]; then
		warn "The signature of the release is not checked, as --insecure-skip-signature asks: it is checked by its checksum alone."
	elif [ ! -f "$work/checksums.txt.sig" ]; then
		fail "The release ${tag#v} is not signed, so nothing was installed. Run the script with --insecure-skip-signature to install it by its checksum alone."
	else
		check_signature "$work/checksums.txt" "$work/checksums.txt.sig" "$published" "the release ${tag#v}"
		good "The checksums of ${tag#v} carry a signature made with a key this script trusts"
	fi
	want=$(awk -v name="$archive" '
		{
			line = $0; sub(/\r$/, "", line); sub(/^[ \t]+/, "", line); sub(/[ \t]+$/, "", line)
			if (!match(line, /^[0-9a-fA-F]+[ \t]+/)) next
			digest = substr(line, 1, RLENGTH); rest = substr(line, RLENGTH + 1)
			gsub(/[ \t]/, "", digest); sub(/^\*/, "", rest)
			if (length(digest) == 64 && rest == name) { print tolower(digest); exit }
		}' "$work/checksums.txt")
	if [ -z "$want" ]; then
		fail "The checksums of ${tag#v} list no $archive, so nothing was installed."
	fi
	got=$(sha256 "$work/$archive")
	if [ "$got" != "$want" ]; then
		fail "$archive did not download as its checksum says, so nothing was installed. Run the script again."
	fi
	published_digest=${archive_digest:-}
	published_digest=${published_digest#sha256:}
	if [ -n "$published_digest" ] && shaped "$published_digest" '^[0-9a-fA-F]{64}$' &&
		[ "$(printf '%s' "$published_digest" | tr 'A-F' 'a-f')" != "$want" ]; then
		fail "The checksum of $archive and the digest GitHub publishes of it disagree, so nothing was installed."
	fi
	good "$archive matches its checksum"
}

# Takes the program alone out of the archive: one regular file named icebath at its root or in its one top folder, nothing else written
unpack() {
	members=$work/members
	tar -tzf "$work/$archive" >"$members" 2>/dev/null || fail "$archive could not be read as an archive, so nothing was installed."
	member=$(awk '
		{
			name = $0; sub(/^\.\//, "", name)
			if (substr(name, 1, 1) == "/") next
			n = split(name, parts, "/")
			bad = 0
			for (i = 1; i <= n; i++) if (parts[i] == "..") bad = 1
			if (!bad && n <= 2 && parts[n] == "icebath") { print $0; exit }
		}' "$members")
	if [ -z "$member" ]; then
		fail "$archive holds no program icebath, so nothing was installed."
	fi
	kind=$(tar -tvzf "$work/$archive" 2>/dev/null | awk -v name=" $member" '
		{ if (length($0) > length(name) && substr($0, length($0) - length(name) + 1) == name) { print substr($0, 1, 1); exit } }')
	if [ "$kind" != - ]; then
		fail "The icebath of $archive is no plain file, so nothing was installed."
	fi
	mkdir "$work/unpacked"
	(cd "$work/unpacked" && tar -xzf "$work/$archive" "$member") || fail "$archive could not be unpacked, so nothing was installed."
	unpacked=$work/unpacked/${member#./}
	if [ ! -f "$unpacked" ] || [ -h "$unpacked" ]; then
		fail "The icebath of $archive is no plain file, so nothing was installed."
	fi
	size=$(wc -c <"$unpacked" | tr -d ' ')
	if [ "$size" -gt "$PROGRAM_LIMIT" ]; then
		fail "The program in $archive is larger than any program of icebath, so nothing was installed."
	fi
}

# Puts the program in its folder by one rename, so a program running there keeps the file it opened
place_program() {
	if [ -n "$checkout" ]; then
		if [ ! -f "$checkout/icebath" ] || [ -h "$checkout/icebath" ]; then
			fail "$checkout/icebath is not there. Build it first: setup-icebath.sh in the checkout does."
		fi
		chmod 755 "$checkout/icebath"
		return 0
	fi
	if ! mkdir -p "$tree" 2>/dev/null || [ ! -w "$tree" ]; then
		if [ "$system" = 0 ]; then
			fail "$tree can't be written by you. Pass --dir to put icebath in a folder of yours, or run the script with sudo to install it for everyone."
		fi
		fail "$tree can't be written, so icebath was not installed."
	fi
	chmod 755 "$tree" 2>/dev/null || true
	staged=$tree/.icebath.install.$$
	cat "$unpacked" >"$staged" || {
		rm -f "$staged"
		fail "The program could not be written to $tree. Free some space on its disk and run the script again."
	}
	chmod 755 "$staged"
	if [ "$os" = darwin ] && command -v xattr >/dev/null 2>&1; then
		xattr -d com.apple.quarantine "$staged" 2>/dev/null || true
	fi
	mv -f "$staged" "$tree/icebath" || {
		rm -f "$staged"
		fail "The program could not be put in $tree."
	}
	good "icebath ${tag#v} is in $tree"
}

# Makes the command icebath of the folder of commands a link to the program, by the rename of a new link so a shell never finds none
place_launcher() {
	program=$tree/icebath
	if [ -h "$launcher" ] && [ "$(resolve "$launcher")" = "$program" ]; then
		return 0
	fi
	if ! mkdir -p "$bin" 2>/dev/null || [ ! -w "$bin" ]; then
		fail "$bin can't be written, so the command icebath could not be made there. Pass --bin to put it in a folder you can write."
	fi
	fresh=$bin/.icebath.link.$$
	rm -f "$fresh"
	ln -s "$program" "$fresh" || fail "The command icebath could not be made in $bin."
	mv -f "$fresh" "$launcher" || {
		rm -f "$fresh"
		fail "The command icebath could not be made in $bin."
	}
	good "The command icebath of $bin runs it"
}

# The folder as a line of the family writes it: under the home through $HOME, ${HOME} for csh; whole for nushell and PowerShell
home_form() {
	family=$1 folder=$2
	case $family in
	nu | pwsh)
		printf '%s' "$folder"
		return 0
		;;
	esac
	prefix='$HOME'
	if [ "$family" = csh ]; then
		prefix='${HOME}'
	fi
	if [ -n "$home_dir" ] && [ "$folder" = "$home_dir" ]; then
		printf '%s' "$prefix"
	elif [ -n "$home_dir" ] && [ "${folder#"$home_dir"/}" != "$folder" ]; then
		printf '%s/%s' "$prefix" "${folder#"$home_dir"/}"
	else
		printf '%s' "$folder"
	fi
}

# The line that puts the folder first on the PATH of a shell of the family, as PathLine of internal/install writes it; nothing for a
# folder whose name holds characters no line of every shell takes plainly
path_line() {
	family=$1 folder=$2
	case $folder in
	/*) ;;
	*) return 0 ;;
	esac
	case $folder in
	*[!A-Za-z0-9\ _./+,@%~=-]*) return 0 ;;
	esac
	at=$(home_form "$family" "$folder")
	case $family in
	bash | zsh | sh) printf 'case ":$PATH:" in *":%s:"*) ;; *) export PATH="%s:$PATH" ;; esac' "$at" "$at" ;;
	fish) printf 'contains -- "%s" $PATH; or set -gx PATH "%s" $PATH' "$at" "$at" ;;
	nu) printf "\$env.PATH = (\$env.PATH | split row (char esep) | prepend '%s' | uniq)" "$at" ;;
	csh) printf 'setenv PATH "%s:${PATH}"' "$at" ;;
	pwsh) printf "if ((\$env:PATH -split [IO.Path]::PathSeparator) -notcontains '%s') { \$env:PATH = '%s' + [IO.Path]::PathSeparator + \$env:PATH }" "$at" "$at" ;;
	esac
}

# Whether a line of the startup file that is no comment puts the folder on the PATH, as SetsPath of internal/install reads it
sets_path() {
	if [ ! -f "$1" ]; then
		return 1
	fi
	awk -v folder="$2" -v home="$home_dir" -v ends=":\"' );$tab}" '
		function names(line, form,   rest, at, after, c) {
			rest = line
			while ((at = index(rest, form)) > 0) {
				after = substr(rest, at + length(form))
				if (substr(after, 1, 1) == "/") after = substr(after, 2)
				c = substr(after, 1, 1)
				if (after == "" || index(ends, c) > 0) return 1
				rest = substr(rest, at + length(form))
			}
			return 0
		}
		BEGIN {
			n = 1; forms[1] = folder
			if (home != "" && index(folder, home "/") == 1) {
				rel = substr(folder, length(home) + 2)
				forms[2] = "$HOME/" rel; forms[3] = "${HOME}/" rel; forms[4] = "~/" rel; n = 4
			}
		}
		{
			line = $0; sub(/\r$/, "", line); sub(/^[ \t]+/, "", line); sub(/[ \t]+$/, "", line)
			if (line == "" || substr(line, 1, 1) == "#") next
			if (!index(line, "PATH") && !index(line, "fish_add_path") && !index(line, "fish_user_paths") && !index(line, "set path")) next
			for (i = 1; i <= n; i++) if (names(line, forms[i])) { found = 1; exit }
		}
		END { exit !found }' "$1"
}

# Adds the marked line at the end of the startup file as AddShellLine of internal/install does: a blank line, the marker, the line, a file
# that does not end its last line given its end first
append_marked() {
	file=$1 line=$2
	mkdir -p "$(dirname "$file")" || return 1
	if [ -s "$file" ] && [ "$(tail -c 1 "$file" | od -An -c | tr -d ' ')" != '\n' ]; then
		printf '\n' >>"$file" || return 1
	fi
	printf '\n%s\n%s\n' "$MARKER" "$line" >>"$file"
}

# Folder a program keeps its configuration in: XDG_CONFIG_HOME's, else ~/.config, or on macOS for nushell Application Support
config_folder() {
	if [ -n "${XDG_CONFIG_HOME:-}" ] && absolute "$XDG_CONFIG_HOME"; then
		printf '%s/%s' "$XDG_CONFIG_HOME" "$1"
	elif [ "$2" = native ] && [ "$os" = darwin ]; then
		printf '%s/Library/Application Support/%s' "$home_dir" "$1"
	else
		printf '%s/.config/%s' "$home_dir" "$1"
	fi
}

# Folder zsh reads its files in
zdot() {
	if [ -n "${ZDOTDIR:-}" ] && absolute "$ZDOTDIR"; then
		printf '%s' "$ZDOTDIR"
	else
		printf '%s' "$home_dir"
	fi
}

# Files of the family the marked line goes into, one a line, as Targets of internal/install names them
targets() {
	case $1 in
	bash)
		login_file=$home_dir/.profile
		for name in .bash_profile .bash_login .profile; do
			if present "$home_dir/$name"; then
				login_file=$home_dir/$name
				break
			fi
		done
		printf '%s\n%s\n' "$home_dir/.bashrc" "$login_file"
		;;
	zsh) printf '%s\n%s\n' "$(zdot)/.zshrc" "$(zdot)/.zprofile" ;;
	sh) printf '%s\n' "$home_dir/.profile" ;;
	fish) printf '%s\n' "$(config_folder fish plain)/config.fish" ;;
	nu)
		if present "$(config_folder nushell native)/env.nu"; then
			printf '%s\n' "$(config_folder nushell native)/env.nu"
		else
			printf '%s\n' "$(config_folder nushell native)/config.nu"
		fi
		;;
	csh)
		if present "$home_dir/.tcshrc"; then
			printf '%s\n' "$home_dir/.tcshrc"
		else
			printf '%s\n' "$home_dir/.cshrc"
		fi
		;;
	pwsh) printf '%s\n' "$(config_folder powershell plain)/profile.ps1" ;;
	esac
}

# Family of a shell program by its name, as ShellOf of internal/install reads it
family_of() {
	name=${1##*/}
	name=${name#-}
	case $name in
	bash) printf bash ;;
	zsh) printf zsh ;;
	sh | dash | ash | ksh | ksh93 | mksh | pdksh | oksh | yash | posh | busybox) printf sh ;;
	fish) printf fish ;;
	nu | nushell) printf nu ;;
	csh | tcsh) printf csh ;;
	pwsh | powershell) printf pwsh ;;
	esac
}

# The login shell of the person: SHELL, else what the system's record of accounts says
login_shell() {
	if [ -n "${SHELL:-}" ]; then
		printf '%s' "$SHELL"
	elif command -v getent >/dev/null 2>&1; then
		getent passwd "$(id -un)" 2>/dev/null | cut -d: -f7
	elif [ "$os" = darwin ] && command -v dscl >/dev/null 2>&1; then
		dscl . -read "/Users/$(id -un)" UserShell 2>/dev/null | awk '{ print $2 }'
	fi
}

# Whether the person uses the family, as Used of internal/install says: their login shell, or a startup file of it is there; the POSIX
# shells always, as logins and display managers read .profile
uses() {
	if [ "$1" = sh ] || [ "$1" = "$login_family" ]; then
		return 0
	fi
	case $1 in
	bash) any "$home_dir/.bashrc" "$home_dir/.bash_profile" "$home_dir/.bash_login" ;;
	zsh) any "$(zdot)/.zshenv" "$(zdot)/.zprofile" "$(zdot)/.zshrc" "$(zdot)/.zlogin" ;;
	fish) any "$(config_folder fish plain)/config.fish" ;;
	nu) [ -d "$(config_folder nushell native)" ] ;;
	csh) any "$home_dir/.tcshrc" "$home_dir/.cshrc" "$home_dir/.login" ;;
	pwsh) [ -d "$(config_folder powershell plain)" ] ;;
	*) return 1 ;;
	esac
}

# Adds a startup file to those the stamp records, once
record_rc() {
	case "
$rc_files
" in
	*"
$1
"*) return 0 ;;
	esac
	if [ -z "$rc_files" ]; then
		rc_files=$1
	else
		rc_files="$rc_files
$1"
	fi
}

# Puts the folder of the command on the PATH of every shell the person uses, through the marked line of each family's files; an install
# for everyone through /etc/profile.d when /usr/local/bin is not on PATH already
put_on_path() {
	home_dir=$HOME
	rc_files=''
	login_family=''
	# Every shell the person uses finds the folder from its next start, through a line written now or one there already
	path_set=0
	on_path=0
	case ":${PATH:-}:" in
	*":$bin:"*) on_path=1 ;;
	esac
	if [ "$modify_path" = 0 ]; then
		if [ "$on_path" = 0 ]; then
			note "The startup files of your shells were left as they are, as asked. Put $bin on your PATH to run icebath by its name."
		fi
		return 0
	fi
	if [ "$termux" = 1 ] && [ "$bin" = "${PREFIX:-/data/data/com.termux/files/usr}/bin" ]; then
		return 0
	fi
	if [ "$system" = 1 ] && [ "$bin" = /usr/local/bin ]; then
		if [ "$on_path" = 1 ]; then
			return 0
		fi
		home_dir=''
		line=$(path_line sh "$bin")
		profile=/etc/profile.d/icebath.sh
		if sets_path "$profile" "$bin"; then
			path_set=1
		elif [ -d /etc/profile.d ]; then
			if append_marked "$profile" "$line" && chmod 644 "$profile"; then
				record_rc "$profile"
				path_set=1
				good "Logins put $bin on PATH through $profile"
			else
				warn "$profile could not be written. Put $bin on PATH to run icebath by its name."
			fi
		fi
		return 0
	fi
	login=$(login_shell)
	login_family=$(family_of "$login")
	if [ -n "$login" ] && [ -z "$login_family" ]; then
		note "Your login shell $login is none the script knows, so put $bin on its PATH yourself."
	fi
	path_set=1
	for family in bash zsh sh fish nu csh pwsh; do
		if ! uses "$family"; then
			continue
		fi
		line=$(path_line "$family" "$bin")
		if [ -z "$line" ]; then
			warn "$bin holds characters no line of a startup file takes plainly. Put it on your PATH yourself."
			path_set=0
			return 0
		fi
		while IFS= read -r file; do
			if [ -z "$file" ] || sets_path "$file" "$bin"; then
				continue
			fi
			if append_marked "$file" "$line"; then
				record_rc "$file"
				good "$file puts $bin on PATH"
			else
				path_set=0
				warn "$file could not be written. Put $bin on the PATH of $family yourself."
			fi
		done <<EOF
$(targets "$family")
EOF
	done
}

# Lines of the stamp of an earlier install of the tree worth keeping: commands, startup files and completions that are still there
carried() {
	old=$tree/$STAMP_NAME
	if [ ! -f "$old" ]; then
		return 0
	fi
	while IFS= read -r stamp_line; do
		stamp_line=$(printf '%s' "$stamp_line" | tr -d '\r')
		name=${stamp_line%%=*}
		item=${stamp_line#*=}
		case $name in
		launcher)
			if [ "$item" != "$launcher" ] && [ -h "$item" ] && [ "$(resolve "$item")" = "$tree/icebath" ]; then
				printf 'launcher=%s\n' "$item"
			fi
			;;
		rc)
			if [ -f "$item" ] && grep -q "^[[:space:]]*$MARKER[[:space:]]*\$" "$item" 2>/dev/null; then
				printf 'rc=%s\n' "$item"
			fi
			;;
		completion)
			if [ -f "$item" ]; then
				printf 'completion=%s\n' "$item"
			fi
			;;
		esac
	done <"$old"
}

# Writes the stamp, the last file of the install, through a temporary file and a rename, in the order WriteStamp of internal/install writes
# it; only a channel the person named is kept, so it counts as chosen
write_stamp() {
	method=script
	if [ -n "$checkout" ]; then
		method=checkout
		tag=''
		commit=''
		if command -v git >/dev/null 2>&1; then
			commit=$(git -C "$checkout" rev-parse HEAD 2>/dev/null || true)
			if ! shaped "$commit" '^[0-9a-f]{40}$'; then
				commit=''
			fi
			origin=$(git -C "$checkout" remote get-url origin 2>/dev/null || true)
			if [ -n "$origin" ] && [ "$repository" = "$DEFAULT_REPOSITORY" ] && (parse_repository "$origin") >/dev/null 2>&1; then
				parse_repository "$origin"
			fi
		fi
	fi
	kept=$(carried)
	recorded=$(printf '%s\n%s\n' "$rc_files" "$(printf '%s\n' "$kept" | sed -n 's/^rc=//p')" | awk 'NF > 0 && !seen[$0]++')
	stamp=$tree/$STAMP_NAME
	staged=$tree/.icebath-install.$$
	{
		printf 'method=%s\n' "$method"
		if [ -n "$tag" ]; then
			printf 'version=%s\n' "$tag"
		fi
		if [ -n "$commit" ]; then
			printf 'commit=%s\n' "$commit"
		fi
		printf 'repository=%s\n' "$repo_web"
		if [ "$channel_given" = 1 ] && [ -n "$channel" ]; then
			printf 'channel=%s\n' "$channel"
		fi
		printf 'launcher=%s\n' "$launcher"
		printf '%s\n' "$kept" | grep '^launcher=' || true
		if [ -n "$recorded" ]; then
			printf '%s\n' "$recorded" | sed 's/^/rc=/'
		fi
		printf '%s\n' "$kept" | grep '^completion=' || true
		if [ -n "$without" ]; then
			printf '%s\n' "$without" | sed 's/^/without=/'
		fi
		printf 'completed=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	} >"$staged" || {
		rm -f "$staged"
		fail "The stamp of the install could not be written in $tree."
	}
	chmod 644 "$staged"
	mv -f "$staged" "$stamp" || {
		rm -f "$staged"
		fail "The stamp of the install could not be written in $tree."
	}
}

# What the person does next: the version and where it is, what to do for the shell they are in, what the first start does, how to
# uninstall
tell_next() {
	if [ -n "$checkout" ]; then
		good "The command icebath runs the program built in $checkout"
	else
		good "icebath ${tag#v} is installed"
	fi
	case ":${PATH:-}:" in
	*":$bin:"*) say_next "Run icebath to start." ;;
	*)
		reload=". ~/.profile"
		case $login_family in
		zsh) reload=". $(zdot)/.zshrc" ;;
		bash) reload=". ~/.bashrc" ;;
		fish) reload="source $(config_folder fish plain)/config.fish" ;;
		csh)
			reload="source ~/.cshrc"
			if [ -f "$home_dir/.tcshrc" ]; then
				reload="source ~/.tcshrc"
			fi
			;;
		nu) reload="exec nu" ;;
		pwsh) reload=". \$PROFILE.CurrentUserAllHosts" ;;
		esac
		if [ "$system" = 1 ] && [ "$path_set" = 1 ]; then
			reload=". /etc/profile.d/icebath.sh"
		fi
		if [ "$path_set" = 0 ]; then
			say_next "Run $launcher to start, or put $bin on your PATH to run icebath by its name."
		else
			say_next "Open a new terminal, or run $reload in this one, then run icebath to start."
		fi
		;;
	esac
	if [ "$wsl" = 1 ]; then
		note "This installed icebath in this WSL system. Windows itself installs it with PowerShell: irm $SITE | iex"
	fi
	if [ "$container" = 1 ]; then
		note "In a container a command run with docker exec reads no startup file, so run $launcher by its whole path there."
	fi
	if [ -z "$checkout" ]; then
		if [ -n "$without" ]; then
			note "The first time it starts, icebath installs the programs its features use, but $(printf '%s' "$without" | tr '\n' ' ' | sed 's/ $//; s/ /, /g'), and writes the completions of your shells."
		else
			note "The first time it starts, icebath installs the programs its features use, such as Chromium for its browser, and writes the completions of your shells. /programs lists them."
		fi
	fi
	note "To remove icebath, open it and type /uninstall."
}

say_next() {
	printf '\n  %s\n\n' "$1" >&2
}

main() {
	setup_output
	parse "$@"
	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	trap 'exit 129' HUP
	umask 022
	detect_platform
	check_tools
	check_loader
	bar=0
	stay=0
	fetcher=${fetcher:-none}
	busybox_wget=${busybox_wget:-0}
	hasher=${hasher:-}
	decide_places
	tell_existing
	tag='' commit='' published='' archive_digest=''
	if [ -z "$checkout" ]; then
		make_work
		if [ -n "$from" ]; then
			folder_release
		else
			fetch_release
		fi
		verify_release
		unpack
	fi
	place_program
	place_launcher
	put_on_path
	write_stamp
	tell_next
}

main "$@"
