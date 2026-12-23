#!/bin/sh
# Installs icebath on Linux, macOS, WSL, and Termux: downloads and verifies the requested release,
# installs the binary, updates shell PATH configuration if requested, and writes the install stamp.
# Usage: curl -fsSL https://icebath.app | sh
# Keep stamp/layout/shell/key behavior in sync with internal/install/*.go.
# All top-level execution happens in main "$@" at the end so partial downloads do not run.

set -eu

# Default release repository, channel archive, site URL, PATH marker, and limits
DEFAULT_REPOSITORY='https://github.com/lotekrelay/icebath'
CHANNEL_ARCHIVE='https://raw.githubusercontent.com/lotekrelay/icebath/main/releases'
SITE='https://icebath.app'
MARKER='# added by icebath'
STAMP_NAME='.icebath-install'
# Max allowed binary size inside a release archive (matches internal/install/release.go)
PROGRAM_LIMIT=1073741824

# Trusted release signing keys (must match internal/install/keys.go): "key ADDED RETIRED" + PKIX PEM
TRUSTED_KEYS='key 2026-12-02 -
-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEB0FbRI6v8AkU97VfEzjV9ZL0GzHO
Gu2U0jbZgXOTyoh08BHB7gOExFpQGHlt6LBF2fvVFASqJD/ROTqzFoXWAw==
-----END PUBLIC KEY-----'

# Parse JSON into tab-separated "path\tvalue" lines without evaluating string contents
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

# Compare two semver strings, each with an optional leading 'v', as internal/install Compare does: prints -1, 0, or 1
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

cleanup() {
	if [ -n "$work" ] && [ -d "$work" ]; then
		rm -rf "$work"
	fi
}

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
Installs icebath. Usage:  curl -fsSL $SITE | sh
Pass options after sh -s --, e.g.:  curl -fsSL $SITE | sh -s -- --channel main

  --channel NAME        Follow a release channel: stable (default), main, or an archive
                        channel such as canary
  --version VERSION     Install a specific release version (e.g., 1.4.2)
  --dir DIR             Install directory: ~/.local/share/icebath, or
                        /usr/local/lib/icebath when run as root
  --bin DIR             Binary symlink directory: ~/.local/bin or /usr/local/bin
  --repository URL      GitHub repository URL for releases ($DEFAULT_REPOSITORY)
  --from DIR            Install offline from a directory containing the archive,
                        checksums.txt, and checksums.txt.sig
  --checkout DIR        Install a binary built in a local source checkout (used by
                        setup-icebath.sh)
  --without NAME        Leave a program out: the server removes it from the profile it
                        starts on, once, after this install (repeatable)
  --skip-browser        Equivalent to --without chromium
  --skip-computer-use   Equivalent to --without cua-driver
  --modify-path         Update shell startup files to include the binary directory
  --insecure-skip-signature
                        Skip signature verification and verify by SHA-256 checksum only
  -q, --quiet           Suppress non-error output
  -h, --help            Show this help message

Environment variables: ICEBATH_INSTALL_CHANNEL, ICEBATH_VERSION, ICEBATH_INSTALL_DIR,
ICEBATH_INSTALL_BIN, ICEBATH_REPO_URL, ICEBATH_INSTALL_FROM, ICEBATH_MODIFY_PATH=1, and
ICEBATH_INSTALL_UNSIGNED=1 mirror the flags above. GITHUB_TOKEN or ICEBATH_GITHUB_TOKEN raises
GitHub API rate limits. https_proxy and no_proxy configure proxy settings. ICEBATH_HOME names
the settings folder the icebath server serves.
EOF
}

shaped() {
	printf '%s\n' "$1" | grep -Eq "$2"
}

later() {
	awk -v a="$1" -v b="$2" 'BEGIN { exit !(a > b) }'
}

absolute() {
	case $1 in
	/*) return 0 ;;
	esac
	return 1
}

present() {
	[ -e "$1" ] || [ -h "$1" ]
}

in_path() {
	if [ -z "$1" ]; then
		return 1
	fi
	seek=$(cd "$1" 2>/dev/null && pwd -P) || seek=$1
	left=${PATH:-}:
	while [ -n "$left" ]; do
		part=${left%%:*}
		left=${left#*:}
		while [ "$part" != / ] && [ "${part%/}" != "$part" ]; do
			part=${part%/}
		done
		case $part in
		/*) ;;
		*) continue ;;
		esac
		if [ "$part" = "$1" ] || [ "$(cd "$part" 2>/dev/null && pwd -P)" = "$seek" ]; then
			return 0
		fi
	done
	return 1
}

any() {
	for path in "$@"; do
		if present "$path"; then
			return 0
		fi
	done
	return 1
}

# Print package installation hint for the current system
packages_hint() {
	sudo='sudo '
	if [ "$(id -u)" = 0 ]; then
		sudo=''
	fi
	if [ "${termux:-0}" = 1 ]; then
		# Termux packages openssl under openssl-tool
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
		printf 'Install %s using your system package manager.' "$1"
	fi
}

# Abort if required command is missing
need() {
	if ! command -v "$1" >/dev/null 2>&1; then
		fail "Missing required command: $1. $(packages_hint "$2")"
	fi
}

# Parse the installer's options and environment variables
parse() {
	channel=${ICEBATH_INSTALL_CHANNEL:-}
	channel_given=0
	if [ -n "$channel" ]; then
		channel_given=1
	fi
	version=${ICEBATH_VERSION:-}
	tree=${ICEBATH_INSTALL_DIR:-}
	bin=${ICEBATH_INSTALL_BIN:-}
	repository=${ICEBATH_REPO_URL:-}
	from=${ICEBATH_INSTALL_FROM:-}
	checkout=''
	without=''
	modify_path=0
	case ${ICEBATH_MODIFY_PATH:-} in
	1 | true | yes) modify_path=1 ;;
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
		--channel | --version | --dir | --bin | --repository | --from | --checkout | --without)
			if [ "$given" = 0 ]; then
				if [ $# -eq 0 ]; then
					fail "$option requires an argument. Run with --help for usage."
				fi
				value=$1
				shift
			fi
			if [ -z "$value" ]; then
				fail "$option requires an argument. Run with --help for usage."
			fi
			;;
		*)
			if [ "$given" = 1 ]; then
				fail "$option does not accept an argument. Run with --help for usage."
			fi
			;;
		esac
		case $option in
		--channel)
			channel=$value
			channel_given=1
			;;
		--version) version=$value ;;
		--dir) tree=$value ;;
		--bin) bin=$value ;;
		--repository) repository=$value ;;
		--from) from=$value ;;
		--checkout) checkout=$value ;;
		--without) add_without "$value" ;;
		--skip-browser) add_without chromium ;;
		--skip-computer-use) add_without cua-driver ;;
		--modify-path) modify_path=1 ;;
		--insecure-skip-signature) unsigned=1 ;;
		-q | --quiet) quiet=1 ;;
		-h | --help)
			usage
			exit 0
			;;
		*) fail "Unknown option: $option. Run with --help for usage." ;;
		esac
	done
	check_options
}

add_without() {
	if ! shaped "$1" '^[a-z0-9][a-z0-9._-]{0,63}$'; then
		fail "Invalid component name '$1' (expected lowercase identifier such as chromium or cua-driver)."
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

# Validate parsed options
check_options() {
	if [ -n "$channel" ]; then
		if ! shaped "$channel" '^[a-z0-9]+(-[a-z0-9]+)*$' || [ "${#channel}" -gt 32 ]; then
			fail "Invalid channel name '$channel': use up to 32 lowercase alphanumeric characters and hyphens (e.g., stable, main, canary)."
		fi
	fi
	if [ -n "$version" ]; then
		version=${version#v}
		if ! shaped "$version" '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$'; then
			fail "Invalid version '$version' (expected e.g. 1.4.2 or 1.5.0-main.4)."
		fi
	fi
	if [ -n "$checkout" ] && [ -n "$from" ]; then
		fail "Cannot combine --checkout and --from."
	fi
	if [ -n "$checkout" ] && { [ -n "$version" ] || [ "$channel_given" = 1 ]; }; then
		fail "Cannot combine --checkout with --version or --channel."
	fi
	if [ -n "$version" ] && [ "$channel_given" = 1 ] && [ -z "$from" ]; then
		note "Keeping channel '$channel' for future updates while installing release $version."
	fi
	for folder in "$tree" "$bin" "$from" "$checkout"; do
		if [ -n "$folder" ] && ! absolute "$folder"; then
			fail "Path must be absolute: '$folder' (e.g., \$HOME/apps/icebath)."
		fi
	done
	if [ -z "$repository" ]; then
		repository=$DEFAULT_REPOSITORY
	fi
	parse_repository "$repository"
	token=${ICEBATH_GITHUB_TOKEN:-${GITHUB_TOKEN:-}}
	if [ -n "$token" ] && ! shaped "$token" '^[A-Za-z0-9_.-]+$'; then
		warn "GITHUB_TOKEN contains invalid characters, so the installer ignores it."
		token=''
	fi
}

# Parse GitHub HTTPS or SSH repository URL into web and API endpoints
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
		fail "Invalid repository URL '$raw'. Expected a URL such as $DEFAULT_REPOSITORY."
		;;
	esac
	repo_path=${repo_path%/}
	repo_path=${repo_path%.git}
	case $repo_path in
	*/*) ;;
	*) fail "Invalid repository URL '$raw'. Expected a URL such as $DEFAULT_REPOSITORY." ;;
	esac
	repo_owner=${repo_path%%/*}
	repo_name=${repo_path#*/}
	if [ -z "$host" ] || ! shaped "$repo_owner" '^[A-Za-z0-9._-]+$' || ! shaped "$repo_name" '^[A-Za-z0-9._-]+$' ||
		! shaped "$host" '^[A-Za-z0-9.:-]+$'; then
		fail "Invalid repository URL '$raw'. Expected a URL such as $DEFAULT_REPOSITORY."
	fi
	repo_web="$scheme://$host/$repo_owner/$repo_name"
	if [ "$(printf '%s' "$host" | tr 'A-Z' 'a-z')" = github.com ]; then
		repo_api="https://api.github.com/repos/$repo_owner/$repo_name"
	else
		repo_api="$scheme://$host/api/v3/repos/$repo_owner/$repo_name"
	fi
	if [ "$scheme" = http ]; then
		warn "$repo_web uses plain HTTP, so downloads are neither encrypted nor authenticated in transit."
	fi
}

# Detect OS, CPU architecture, WSL, Termux, and container environment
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
		# Termux runs Android binaries linked against Bionic
		if [ "$termux" = 1 ]; then
			os=android
		fi
		;;
	Darwin) os=darwin ;;
	MINGW* | MSYS* | CYGWIN* | Windows_NT)
		fail "This shell runs on Windows. Open PowerShell and run: irm $SITE | iex"
		;;
	*)
		fail "Unsupported OS: $kernel. icebath supports Linux, macOS, and Windows (PowerShell: irm $SITE | iex)."
		;;
	esac
	case $os:$machine in
	*:x86_64 | *:amd64) arch=amd64 ;;
	android:aarch64 | android:arm64) arch=arm64 ;;
	android:armv7l | android:armv8l | android:arm*) arch=arm ;;
	android:i686 | android:i386) arch=386 ;;
	*:aarch64 | *:arm64 | *:armv8*) arch=arm64 ;;
	*)
		fail "Unsupported architecture: $machine. icebath supports x86_64/amd64 and arm64, and 32-bit ARM and x86 on Termux."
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

# Verify the Linux glibc dynamic linker exists, and install gcompat on Alpine when running as root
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
			step "Installing gcompat for glibc binary compatibility on musl"
			apk add --no-cache gcompat >&2 || fail "Failed to install gcompat. Run 'apk add gcompat' and retry."
			if [ -e "$loader" ]; then
				return 0
			fi
			fail "gcompat is installed, but $loader is still missing."
		fi
		fail "This system uses musl libc, and icebath requires glibc compatibility. Run 'sudo apk add gcompat' and retry."
	fi
	if [ "$musl" = 1 ]; then
		fail "This system uses musl libc and is missing $loader. Install a glibc compatibility layer (such as gcompat) and retry."
	fi
	if [ -e /etc/NIXOS ]; then
		fail "NixOS requires programs.nix-ld to provide $loader for prebuilt binaries. Enable it and retry."
	fi
	if [ "$(getconf LONG_BIT 2>/dev/null || echo 64)" = 32 ]; then
		fail "This system runs a 32-bit userland on a 64-bit CPU. icebath requires a 64-bit OS."
	fi
	fail "Missing required glibc dynamic linker: $loader."
}

# Verify the required tools and normalize lowercase proxy environment variables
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
			fail "Either curl or wget is required to download releases. $(packages_hint curl)"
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
			fail "Requires sha256sum, shasum, or openssl to verify checksums. $(packages_hint coreutils)"
		fi
	fi
	# wget reads lowercase proxy variables only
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

# Follow symlinks up to 40 hops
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

# Read first matching key=value from stamp file
stamp_value() {
	sed -n "s/^[[:space:]]*$2[[:space:]]*=[[:space:]]*//p" "$1" 2>/dev/null | head -n 1 | tr -d '\r'
}

# Find directory containing .icebath-install (binary dir or parent)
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

# Identify package manager or container image owning $1
steward_of() {
	case $1 in
	/nix/store/*) printf 'Nix' ;;
	*/Cellar/* | */Caskroom/* | /opt/homebrew/* | /home/linuxbrew/.linuxbrew/*) printf 'Homebrew' ;;
	*/pipx/venvs/* | */site-packages/*) printf 'pipx' ;;
	*)
		if [ -f /etc/icebath/image-provenance.json ]; then
			printf 'the icebath container image'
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

# Determine install directory and bin directory
decide_places() {
	system=0
	if [ "$(id -u)" = 0 ]; then
		system=1
	fi
	if [ -z "${HOME:-}" ] || ! absolute "$HOME"; then
		fail "HOME is unset or not an absolute path. Set HOME and try again."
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
			fail "icebath is installed system-wide in $tree. Re-run with sudo to upgrade, or pass --dir for a user install."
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
			# Termux includes its bin directory on PATH by default
			bin=${PREFIX:-/data/data/com.termux/files/usr}/bin
		elif [ "$system" = 1 ] && [ "$tree" = /usr/local/lib/icebath ]; then
			bin=/usr/local/bin
			if [ "$modify_path" = 0 ] && ! in_path "$bin"; then
				bin=''
			fi
		else
			bin=''
			if [ "$modify_path" = 1 ]; then
				bin=$HOME/.local/bin
			fi
			for usual in "$HOME/.local/bin" "$HOME/bin" /usr/local/bin; do
				if in_path "$usual" && [ -d "$usual" ] && [ -w "$usual" ]; then
					bin=$usual
					break
				fi
			done
		fi
	fi
	bin=${bin%/}
	if [ "$system" = 1 ] && [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then
		note "Running under sudo: installing system-wide for all users (future updates will also require sudo). Run without sudo to install for $SUDO_USER only."
	fi
	if [ -e "$tree" ] && [ ! -d "$tree" ]; then
		fail "$tree exists and is a file, not a directory. Pass --dir to choose another location."
	fi
	if [ -n "$bin" ] && [ -d "$bin/icebath" ]; then
		fail "$bin/icebath is a directory. Pass --bin to choose another bin directory."
	fi
	check_launcher
}

# Verify $bin/icebath can be safely replaced without clobbering unrelated binaries
check_launcher() {
	launcher=''
	if [ -z "$bin" ]; then
		return 0
	fi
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
			note "Replacing icebath symlink at $launcher (previously pointed to $leads)."
			return 0
		fi
		owner=$(steward_of "$leads")
		if [ -n "$owner" ]; then
			fail "$launcher is managed by $owner. Remove that installation first or pass --bin for a different directory."
		fi
		if grep -q -F 'github.com/lotekrelay/icebath' "$leads" 2>/dev/null; then
			note "Replacing icebath symlink at $launcher (previously pointed to $leads)."
			return 0
		fi
		fail "$launcher points to $leads, which is not icebath. Pass --bin to choose another directory."
	fi
	if grep -q -F 'github.com/lotekrelay/icebath' "$launcher" 2>/dev/null || grep -q -F "$tree" "$launcher" 2>/dev/null; then
		note "Replacing manually copied icebath binary at $launcher with a symlink."
		return 0
	fi
	fail "$launcher is an unrelated binary. Pass --bin to choose another directory."
}

# Inform user about existing icebath installations
tell_existing() {
	if [ -z "$existing" ] || [ "$existing" = "$tree/icebath" ]; then
		if [ -f "$tree/icebath" ]; then
			note "Replacing existing icebath installation in $tree."
		fi
		return 0
	fi
	if [ -z "$bin" ]; then
		return 0
	fi
	if [ "$existing_method" = checkout ]; then
		note "icebath currently points to the checkout at $existing_tree. New shells will use this install. Run setup-icebath.sh there to publish the checkout again."
		return 0
	fi
	if [ -n "$existing_tree" ] && [ "$existing_method" = script ]; then
		note "Another icebath installation exists at $existing_tree. New shells will use this install. To remove the other one, start its server with $existing_tree/icebath and send /uninstall program from your icebath client."
		return 0
	fi
	owner=$(steward_of "$existing")
	if [ -n "$owner" ]; then
		note "Another icebath installation managed by $owner exists at $existing. New shells will use this install first on PATH. Uninstall the other one with $owner if you do not want it."
		return 0
	fi
	if [ "$(dirname "$existing")" != "$bin" ]; then
		note "Another icebath installation exists at $existing. New shells will use this install first on PATH."
	fi
}

make_work() {
	parent=${TMPDIR:-/tmp}
	parent=${parent%/}
	work=$(mktemp -d "$parent/icebath-install.XXXXXX" 2>/dev/null || true)
	if [ -z "$work" ]; then
		work=$parent/icebath-install.$$
		(umask 077 && mkdir "$work") || fail "Failed to create temporary directory in $parent. Set TMPDIR to a writable directory."
	fi
	chmod 700 "$work"
	work=$(cd "$work" && pwd -P)
}

# Perform one HTTP request into $req_out, setting $status, $code, and $work/error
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

# Format unreachable-host error message
unreached() {
	said=''
	if [ -f "$work/error" ]; then
		said=$(tr '\n' ' ' <"$work/error" | sed 's/  */ /g; s/ $//' | cut -c 1-300)
	fi
	if [ -n "$said" ]; then
		printf '%s is unreachable (%s). Check your internet connection or set https_proxy.' "$1" "$said"
	else
		printf '%s is unreachable. Check your internet connection or set https_proxy.' "$1"
	fi
}

# Download $dl_url to $dl_out with up to 5 attempts and range resume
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
			# Range not satisfiable (416): file is already complete
			if [ "$dl_resume" = 1 ]; then
				return 0
			fi
			;;
		404 | 410) return 1 ;;
		esac
		# Server ignored range request and returned full 200 or curl 33: restart from scratch
		if [ "$dl_resume" = 1 ] && { [ "$status" = 200 ] || [ "$code" = 33 ]; }; then
			rm -f "$dl_out"
		fi
		if [ "$dl_attempt" -lt 5 ]; then
			sleep "$dl_attempt"
		fi
	done
	return 1
}

# Download a release asset or abort
release_file() {
	if ! download "$1" "$2"; then
		case $status in
		404 | 410) fail "Release ${tag#v} lists $3, but it returned 404/410 from $repo_web. Installation aborted." ;;
		000) fail "Failed to download $3. $(unreached "$repo_web")" ;;
		esac
		fail "Failed to download $3 (HTTP $status). Try again later."
	fi
}

# Query the GitHub API into $api_out, dropping an invalid token on 401 and retrying transient errors up to 5 times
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
				warn "GitHub rejected GITHUB_TOKEN (401). Retrying without it."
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
				fail "GitHub API rate limit exceeded$until. Set GITHUB_TOKEN and try again."
			fi
			;;
		404)
			if [ -n "$api_mode" ]; then
				return 1
			fi
			fail "GitHub returned 404 for $api_url."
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
		fail "GitHub returned HTTP $status for $api_url. Try again later."
	done
}

# Flatten JSON into "path\tvalue" lines
flatten() {
	awk "$JSON_AWK" "$1" >"$1.flat" || fail "Invalid JSON in $2."
}

# Look up path in flattened JSON
value() {
	awk -F "$tab" -v want="$2" '$1 == want { print $2; exit }' "$1.flat"
}

# Look up asset field by filename in flattened release JSON
asset() {
	awk -F "$tab" -v name="$2" -v field="$3" '
		$1 ~ /^assets\.[0-9]+\.name$/ && $2 == name { split($1, parts, "."); want = "assets." parts[2] "." field }
		{ seen[$1] = $2 }
		END { if (want != "" && (want in seen)) print seen[want] }' "$1.flat"
}

# Check whether semver $1 < $2
older() {
	[ "$(awk -v a="$1" -v b="$2" "$SEMVER_AWK")" = -1 ]
}

# Release archive filename for tag $1
archive_name() {
	printf 'icebath_%s_%s_%s.tar.gz' "${1#v}" "$os" "$arch"
}

# Fetch release metadata for tag $1, rejecting drafts
read_tagged() {
	api "$repo_api/releases/tags/$1" "$work/release.json" missing ||
		fail "Release $1 not found in $repo_web (see $repo_web/releases)."
	flatten "$work/release.json" "release $1"
	if [ "$(value "$work/release.json" draft)" = true ]; then
		fail "Release $1 in $repo_web is a draft and cannot be installed."
	fi
}

# Find newest published release targeting branch $1 (including prereleases)
newest_of_branch() {
	best='' best_at=''
	page=1
	while [ "$page" -le 10 ]; do
		api "$repo_api/releases?per_page=100&page=$page" "$work/page.json"
		flatten "$work/page.json" "release list from $repo_web"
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
		fail "No published release found for branch '$1' in $repo_web."
	fi
	printf '%s' "$best"
}

# Fetch and verify a file from the channel archive, returning 1 on 404/410
archive_file() {
	af_key=$1 af_out=$2 af_digest=$3
	if ! shaped "$af_key" '^[A-Za-z0-9._/-]+$' || [ "${af_key#*..}" != "$af_key" ]; then
		fail "Invalid channel archive path: $af_key"
	fi
	if [ "$fetcher" = none ]; then
		fail "Channels other than stable and main require curl or wget. $(packages_hint curl)"
	fi
	# Disallow redirects from channel archive (matches internal/update/archive.go)
	stay=1
	if ! download "$CHANNEL_ARCHIVE/$af_key" "$af_out"; then
		stay=0
		case $status in
		404 | 410) return 1 ;;
		000) fail "$(unreached 'Channel archive')" ;;
		esac
		fail "Channel archive returned HTTP $status for $af_key."
	fi
	stay=0
	if [ -n "$af_digest" ] && [ "$(sha256 "$af_out")" != "$af_digest" ]; then
		fail "Checksum mismatch for channel archive file $af_key. Installation aborted."
	fi
	if [ -n "$TRUSTED_KEYS" ] && [ "$unsigned" = 0 ]; then
		stay=1
		if ! download "$CHANNEL_ARCHIVE/$af_key.sig" "$af_out.sig"; then
			stay=0
			fail "Channel archive file $af_key is missing a .sig signature. Installation aborted."
		fi
		stay=0
		check_signature "$af_out" "$af_out.sig" '' "channel archive file $af_key"
	fi
	return 0
}

# Fetch and validate channel record (matches internal/update/archive.go)
channel_record() {
	cr_name=$1 cr_out=$work/channel-$1.json
	archive_file "channels/$cr_name.json" "$cr_out" '' ||
		fail "Unknown channel '$cr_name'. Available channels: stable, main, or those in $CHANNEL_ARCHIVE/channels."
	flatten "$cr_out" "channel record for $cr_name"
	slug=$(printf '%s/%s' "$repo_owner" "$repo_name" | tr 'A-Z' 'a-z')
	if [ "$(value "$cr_out" schema)" != 1 ]; then
		fail "Channel '$cr_name' uses an unsupported schema version. Update via the stable channel first."
	fi
	if [ "$(value "$cr_out" name)" != "$cr_name" ]; then
		fail "Channel record for '$cr_name' belongs to another channel. Installation aborted."
	fi
	if [ "$(value "$cr_out" repository | tr 'A-Z' 'a-z')" != "$slug" ]; then
		fail "Channel '$cr_name' belongs to a different repository than $repo_web."
	fi
	case $(value "$cr_out" state) in
	active | retired) ;;
	*) fail "Channel '$cr_name' has an invalid state." ;;
	esac
	case $(value "$cr_out" policy) in
	release) ;;
	branch)
		branch=$(value "$cr_out" branch)
		if [ -z "$branch" ] || [ "${branch#*..}" != "$branch" ] || [ "${branch#-}" != "$branch" ] || ! shaped "$branch" '^[A-Za-z0-9._/-]+$'; then
			fail "Channel '$cr_name' references an invalid branch name."
		fi
		;;
	*) fail "Channel '$cr_name' has an unsupported delivery policy." ;;
	esac
	for part in head retired.head; do
		if [ -n "$(value "$cr_out" "$part.manifest")" ] && ! valid_head "$cr_out" "$part"; then
			fail "Channel '$cr_name' has an invalid head reference."
		fi
	done
}

# Validate channel head fields
valid_head() {
	sequence=$(value "$1" "$2.sequence")
	shaped "$sequence" '^[1-9][0-9]*$' &&
		shaped "$(value "$1" "$2.manifest")" '^channel-builds/[0-9a-f]{32}/build\.json$' &&
		shaped "$(value "$1" "$2.sha256")" '^[0-9a-f]{64}$'
}

# Resolve tag and commit for an archive channel, following retired redirects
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
			fail "Retired channel '$asked' is missing a valid destination."
		fi
		if [ "$destination" = "$asked" ]; then
			fail "Retired channel '$asked' points to itself."
		fi
		note "Channel '$asked' is retired, so the installer follows '$destination' instead."
		if [ "$destination" = stable ] || [ "$destination" = main ]; then
			channel=$destination
			resolve_tag
			return 0
		fi
		channel_record "$destination"
		terminal=$work/channel-$destination.json
		if [ "$(value "$terminal" state)" != active ] || [ "$(value "$terminal" policy)" != release ] || ! valid_head "$terminal" head; then
			fail "Channel '$asked' redirects to '$destination', which does not publish releases."
		fi
		if [ "$(value "$record" retired.head.sequence)" -gt "$(value "$terminal" head.sequence)" ]; then
			fail "Channel '$asked' references a build sequence newer than '$destination' has published."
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
		fail "Channel '$target' has not published any builds yet."
	fi
	sequence=$(value "$record" "$head.sequence")
	manifest=$work/manifest.json
	archive_file "$(value "$record" "$head.manifest")" "$manifest" "$(value "$record" "$head.sha256")" ||
		fail "Build manifest for channel '$target' is missing from the channel archive."
	flatten "$manifest" "build manifest for channel $target"
	built_version=$(value "$manifest" version)
	tag=$(value "$manifest" tag)
	commit=$(value "$manifest" commit)
	if [ "$(value "$manifest" schema)" != 1 ] || [ "$(value "$manifest" channel)" != "$target" ] ||
		[ "$(value "$manifest" sequence)" != "$sequence" ] ||
		[ "$(value "$manifest" repository | tr 'A-Z' 'a-z')" != "$(printf '%s/%s' "$repo_owner" "$repo_name" | tr 'A-Z' 'a-z')" ]; then
		fail "Build manifest for channel '$target' failed validation. Installation aborted."
	fi
	if ! shaped "$commit" '^[0-9a-f]{40}$' || [ -z "$tag" ] || ! shaped "${built_version#v}" '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' ||
		[ "${tag#v}" != "${built_version#v}" ]; then
		fail "Build manifest for channel '$target' has inconsistent commit, tag, or version."
	fi
	if [ -n "$minimum" ] && older "$built_version" "$minimum"; then
		fail "Retired channel '$asked' redirected to $target $built_version, which is older than minimum version $minimum."
	fi
}

# Resolve release tag from explicit version or channel
resolve_tag() {
	commit=''
	if [ -n "$version" ]; then
		tag=v$version
		return 0
	fi
	case ${channel:-stable} in
	stable)
		api "$repo_api/releases/latest" "$work/latest.json" missing || fail "No stable release published yet in $repo_web. Pass --channel main for the latest build."
		flatten "$work/latest.json" "latest release from $repo_web"
		tag=$(value "$work/latest.json" tag_name)
		if [ "$(value "$work/latest.json" draft)" = true ] || [ "$(value "$work/latest.json" prerelease)" = true ] ||
			! shaped "$tag" '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
			fail "Latest release $tag in $repo_web is not a valid stable release."
		fi
		;;
	main) tag=$(newest_of_branch main) ;;
	*) resolve_channel "$channel" ;;
	esac
}

# Resolve release metadata and download checksums, signature, and archive
fetch_release() {
	resolve_tag
	if ! shaped "$tag" '^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
		fail "Invalid release tag format: $tag."
	fi
	read_tagged "$tag"
	published=$(value "$work/release.json" published_at)
	archive=$(archive_name "$tag")
	archive_url=$(asset "$work/release.json" "$archive" browser_download_url)
	archive_digest=$(asset "$work/release.json" "$archive" digest)
	sums_url=$(asset "$work/release.json" checksums.txt browser_download_url)
	signature_url=$(asset "$work/release.json" checksums.txt.sig browser_download_url)
	if [ -z "$archive_url" ]; then
		fail "Release $tag has no $os/$arch asset ($archive). See $repo_web/releases/tag/$tag."
	fi
	if [ -z "$sums_url" ]; then
		fail "Release $tag is missing checksums.txt. Installation aborted."
	fi
	for address in "$archive_url" "$sums_url" "$signature_url"; do
		case $address in
		'' | https://*) ;;
		http://*) if [ "$scheme" != http ]; then fail "Release $tag asset URL uses plain HTTP. Installation aborted."; fi ;;
		*) fail "Release $tag asset URL uses an unsupported scheme. Installation aborted." ;;
		esac
	done
	if [ -z "$commit" ]; then
		# Best-effort commit lookup for the install stamp
		if api "$repo_api/commits/$tag" "$work/commit.json" soft; then
			flatten "$work/commit.json" "commit metadata for $tag"
			commit=$(value "$work/commit.json" sha)
		fi
		if ! shaped "$commit" '^[0-9a-f]{40}$'; then
			commit=''
		fi
	fi
	step "Downloading icebath ${tag#v} for $os/$arch"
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

# Stage offline release files from --from directory
folder_release() {
	if [ ! -d "$from" ]; then
		fail "$from is not a directory. Pass --from with a directory containing the release archive, checksums.txt, and checksums.txt.sig."
	fi
	if [ -n "$version" ]; then
		archive=$(archive_name "v$version")
		tag=v$version
	else
		prefix=icebath
		archive=''
		for candidate in "$from/${prefix}"_*_"${os}_${arch}".tar.gz; do
			if [ -f "$candidate" ]; then
				if [ -n "$archive" ]; then
					fail "Multiple release archives found in $from. Pass --version to select one."
				fi
				archive=$(basename "$candidate")
			fi
		done
		if [ -z "$archive" ]; then
			fail "No $os/$arch release archive found in $from (expected e.g. $(archive_name v1.0.0))."
		fi
		tag=${archive#"$prefix"_}
		tag=v${tag%%_*}
	fi
	for file in "$archive" checksums.txt; do
		if [ ! -f "$from/$file" ]; then
			fail "Missing $file for release ${tag#v} in $from."
		fi
		cp "$from/$file" "$work/$file"
	done
	if [ -f "$from/checksums.txt.sig" ]; then
		cp "$from/checksums.txt.sig" "$work/checksums.txt.sig"
	fi
	published=''
	commit=''
	step "Installing icebath ${tag#v} for $os/$arch from $from"
}

sha256() {
	case $hasher in
	sha256sum) sha256sum "$1" | awk '{ print $1 }' ;;
	shasum) shasum -a 256 "$1" | awk '{ print $1 }' ;;
	openssl) openssl dgst -sha256 "$1" | sed 's/^.*= *//' ;;
	esac | tr 'A-F' 'a-f'
}

# Verify base64 signature against $TRUSTED_KEYS, rejecting keys retired before $when
check_signature() {
	file=$1 signature=$2 when=$3 what=$4
	if ! command -v openssl >/dev/null 2>&1; then
		fail "openssl is required to verify the signature of $what. $(packages_hint openssl) Or pass --insecure-skip-signature to verify by checksum only."
	fi
	tr -d ' \t\r\n' <"$signature" >"$work/signature.b64"
	if [ ! -s "$work/signature.b64" ] || ! openssl base64 -d -A -in "$work/signature.b64" -out "$work/signature.der" 2>/dev/null ||
		[ ! -s "$work/signature.der" ]; then
		fail "Signature for $what is not valid base64. Installation aborted."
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
			# Reject keys retired before publication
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
		fail "Signature for $what used a key retired before publication. Installation aborted."
	fi
	fail "Signature for $what did not match any trusted key. Installation aborted."
}

# Verify ECDSA P-256 (SHA-256) or Ed25519 signature via openssl
openssl_verifies() {
	if openssl pkey -pubin -in "$1" -noout -text 2>/dev/null | grep -qi ed25519; then
		openssl pkeyutl -verify -pubin -inkey "$1" -rawin -in "$2" -sigfile "$work/signature.der" >/dev/null 2>&1
	else
		openssl dgst -sha256 -verify "$1" -signature "$work/signature.der" "$2" >/dev/null 2>&1
	fi
}

# Verify checksums.txt signature and archive SHA-256 against checksums.txt and GitHub asset digest
verify_release() {
	if [ -z "$TRUSTED_KEYS" ]; then
		note "No trusted signing keys are configured, so the installer verifies the release by SHA-256 checksum only."
	elif [ "$unsigned" = 1 ]; then
		warn "Skipping signature verification as --insecure-skip-signature asks. The installer verifies by SHA-256 checksum only."
	elif [ ! -f "$work/checksums.txt.sig" ]; then
		fail "Release ${tag#v} is unsigned. Pass --insecure-skip-signature to verify it by checksum only."
	else
		check_signature "$work/checksums.txt" "$work/checksums.txt.sig" "$published" "release ${tag#v}"
		good "Verified signature on checksums for ${tag#v}"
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
		fail "$archive not listed in checksums.txt for ${tag#v}; installation aborted."
	fi
	got=$(sha256 "$work/$archive")
	if [ "$got" != "$want" ]; then
		fail "SHA-256 mismatch for $archive. The download may be corrupted. Try again."
	fi
	published_digest=${archive_digest:-}
	published_digest=${published_digest#sha256:}
	if [ -n "$published_digest" ] && shaped "$published_digest" '^[0-9a-fA-F]{64}$' &&
		[ "$(printf '%s' "$published_digest" | tr 'A-F' 'a-f')" != "$want" ]; then
		fail "Checksum in checksums.txt disagrees with GitHub asset digest for $archive. Installation aborted."
	fi
	good "Verified SHA-256 checksum for $archive"
}

# Extract only the icebath binary from the archive (root or single top-level directory)
unpack() {
	members=$work/members
	tar -tzf "$work/$archive" >"$members" 2>/dev/null || fail "Failed to list archive contents for $archive. Installation aborted."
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
		fail "$archive does not contain icebath. Installation aborted."
	fi
	kind=$(tar -tvzf "$work/$archive" 2>/dev/null | awk -v name=" $member" '
		{ if (length($0) > length(name) && substr($0, length($0) - length(name) + 1) == name) { print substr($0, 1, 1); exit } }')
	if [ "$kind" != - ]; then
		fail "icebath entry in $archive is not a regular file. Installation aborted."
	fi
	mkdir "$work/unpacked"
	(cd "$work/unpacked" && tar -xzf "$work/$archive" "$member") || fail "Failed to extract $archive. Installation aborted."
	unpacked=$work/unpacked/${member#./}
	if [ ! -f "$unpacked" ] || [ -h "$unpacked" ]; then
		fail "Extracted icebath from $archive is not a regular file. Installation aborted."
	fi
	size=$(wc -c <"$unpacked" | tr -d ' ')
	if [ "$size" -gt "$PROGRAM_LIMIT" ]; then
		fail "icebath in $archive exceeds the size limit. Installation aborted."
	fi
}

# Atomically install binary into $tree
place_program() {
	if [ -n "$checkout" ]; then
		if [ ! -f "$checkout/icebath" ] || [ -h "$checkout/icebath" ]; then
			fail "$checkout/icebath not found. Build it first with setup-icebath.sh."
		fi
		chmod 755 "$checkout/icebath"
		return 0
	fi
	if ! mkdir -p "$tree" 2>/dev/null || [ ! -w "$tree" ]; then
		if [ "$system" = 0 ]; then
			fail "$tree is not writable. Pass --dir for a writable directory, or run with sudo to install system-wide."
		fi
		fail "$tree is not writable. Installation aborted."
	fi
	chmod 755 "$tree" 2>/dev/null || true
	staged=$tree/.icebath.install.$$
	cat "$unpacked" >"$staged" || {
		rm -f "$staged"
		fail "Failed to write binary to $tree. Free disk space and retry."
	}
	chmod 755 "$staged"
	if [ "$os" = darwin ] && command -v xattr >/dev/null 2>&1; then
		xattr -d com.apple.quarantine "$staged" 2>/dev/null || true
	fi
	mv -f "$staged" "$tree/icebath" || {
		rm -f "$staged"
		fail "Failed to install binary to $tree."
	}
	good "Installed icebath ${tag#v} to $tree"
}

# Atomically create $bin/icebath symlink to $tree/icebath
place_launcher() {
	program=$tree/icebath
	if [ -z "$launcher" ]; then
		return 0
	fi
	if [ -h "$launcher" ] && [ "$(resolve "$launcher")" = "$program" ]; then
		return 0
	fi
	if ! mkdir -p "$bin" 2>/dev/null || [ ! -w "$bin" ]; then
		fail "$bin is not writable, so the icebath symlink cannot be created there. Pass --bin for a writable directory."
	fi
	fresh=$bin/.icebath.link.$$
	rm -f "$fresh"
	ln -s "$program" "$fresh" || fail "Failed to create icebath symlink in $bin."
	mv -f "$fresh" "$launcher" || {
		rm -f "$fresh"
		fail "Failed to create icebath symlink in $bin."
	}
	good "Linked $bin/icebath -> $tree/icebath"
}

# Format folder relative to $HOME for shell config lines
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

# Generate shell-specific PATH prepend snippet (matches internal/install PathLine)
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

# Check whether a startup file already adds $2 to PATH (matches internal/install SetsPath)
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

# Append marker and PATH snippet to shell startup file
append_marked() {
	file=$1 line=$2
	mkdir -p "$(dirname "$file")" || return 1
	if [ -s "$file" ] && [ "$(tail -c 1 "$file" | od -An -c | tr -d ' ')" != '\n' ]; then
		printf '\n' >>"$file" || return 1
	fi
	printf '\n%s\n%s\n' "$MARKER" "$line" >>"$file"
}

# Resolve config directory (XDG_CONFIG_HOME, ~/.config, or macOS Application Support)
config_folder() {
	if [ -n "${XDG_CONFIG_HOME:-}" ] && absolute "$XDG_CONFIG_HOME"; then
		printf '%s/%s' "$XDG_CONFIG_HOME" "$1"
	elif [ "$2" = native ] && [ "$os" = darwin ]; then
		printf '%s/Library/Application Support/%s' "$home_dir" "$1"
	else
		printf '%s/.config/%s' "$home_dir" "$1"
	fi
}

zdot() {
	if [ -n "${ZDOTDIR:-}" ] && absolute "$ZDOTDIR"; then
		printf '%s' "$ZDOTDIR"
	else
		printf '%s' "$home_dir"
	fi
}

# List target startup files per shell family (matches internal/install Targets)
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

# Map shell binary name to shell family (matches internal/install ShellOf)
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

login_shell() {
	if [ -n "${SHELL:-}" ]; then
		printf '%s' "$SHELL"
	elif command -v getent >/dev/null 2>&1; then
		getent passwd "$(id -un)" 2>/dev/null | cut -d: -f7
	elif [ "$os" = darwin ] && command -v dscl >/dev/null 2>&1; then
		dscl . -read "/Users/$(id -un)" UserShell 2>/dev/null | awk '{ print $2 }'
	fi
}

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

# Record modified startup file path once for the install stamp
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

# Add $bin to PATH in startup files for detected shells (or /etc/profile.d for system installs)
put_on_path() {
	home_dir=$HOME
	rc_files=''
	login_family=''
	# Ensure $bin is added to PATH for future shells
	path_set=0
	on_path=0
	if in_path "$bin"; then
		on_path=1
	fi
	if [ "$modify_path" = 0 ]; then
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
				good "Added $bin to PATH via $profile"
			else
				warn "Could not write $profile. Add $bin to PATH manually."
			fi
		fi
		return 0
	fi
	login=$(login_shell)
	login_family=$(family_of "$login")
	if [ -n "$login" ] && [ -z "$login_family" ]; then
		note "Unrecognized login shell '$login'. Add $bin to PATH yourself."
	fi
	path_set=1
	for family in bash zsh sh fish nu csh pwsh; do
		if ! uses "$family"; then
			continue
		fi
		line=$(path_line "$family" "$bin")
		if [ -z "$line" ]; then
			warn "$bin contains characters that shell startup snippets cannot hold. Add it to PATH yourself."
			path_set=0
			return 0
		fi
		while IFS= read -r file; do
			if [ -z "$file" ] || sets_path "$file" "$bin"; then
				continue
			fi
			if append_marked "$file" "$line"; then
				record_rc "$file"
				good "Added $bin to PATH in $file"
			else
				path_set=0
				warn "Could not write $file. Add $bin to PATH for $family manually."
			fi
		done <<EOF
$(targets "$family")
EOF
	done
}

# Preserve valid launcher and rc entries from an existing stamp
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
		esac
	done <"$old"
}

# Write .icebath-install stamp atomically (matches internal/install WriteStamp)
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
		if [ -n "$launcher" ]; then
			printf 'launcher=%s\n' "$launcher"
		fi
		printf '%s\n' "$kept" | grep '^launcher=' || true
		if [ -n "$recorded" ]; then
			printf '%s\n' "$recorded" | sed 's/^/rc=/'
		fi
		if [ -n "$without" ]; then
			printf '%s\n' "$without" | sed 's/^/without=/'
		fi
		printf 'completed=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	} >"$staged" || {
		rm -f "$staged"
		fail "Failed to write install stamp in $tree."
	}
	chmod 644 "$staged"
	mv -f "$staged" "$stamp" || {
		rm -f "$staged"
		fail "Failed to write install stamp in $tree."
	}
}

tell_next() {
	if [ -n "$checkout" ]; then
		good "icebath command now points to checkout at $checkout"
	else
		good "icebath ${tag#v} installed"
	fi
	if [ -z "$launcher" ]; then
		launcher=$tree/icebath
	fi
	reached=0
	if in_path "$bin"; then
		reached=1
	fi
	case $reached in
	1) say_next "Run 'icebath' to start the icebath server." ;;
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
			printf '%s\n' "$launcher"
			say_next "Run '$launcher' to start the icebath server."
			note "To put icebath on PATH, send /path setup --yes from your icebath client once the server runs."
		else
			say_next "Open a new shell or run '$reload' in this one, then run 'icebath' to start the icebath server."
		fi
		;;
	esac
	note "icebath takes no arguments. Its server serves the settings folder $(settings_folder), listens on 127.0.0.1:7433 unless the server.address setting gives another address, and prints its address when it starts."
	note "Connect your icebath client to it. /server shows the password and the link a client on another computer connects with."
	note "With no client on this computer, choose the server password yourself: start the server as ICEBATH_SERVER_TOKEN='<password>' icebath, and clients on other computers connect with that password."
	note "To keep the server running in the background, send /service install --start from a client on this computer."
	if [ "$wsl" = 1 ]; then
		note "Installed inside WSL. To install on Windows natively, run in PowerShell: irm $SITE | iex"
	fi
	if [ "$container" = 1 ]; then
		note "In containers, commands run with docker exec skip shell startup files, so start the server with $launcher."
	fi
	note "To uninstall icebath, send /uninstall program from your icebath client. It lists what it removes and the word that confirms it."
}

# Print the settings folder the icebath server of this account serves (matches internal/profile/home Resolve): ICEBATH_HOME, or the
# icebath folder in the user config folder.
settings_folder() {
	if [ -n "${ICEBATH_HOME:-}" ]; then
		printf '%s' "$ICEBATH_HOME"
	elif [ "$os" = darwin ]; then
		printf '%s/Library/Application Support/icebath' "$HOME"
	elif [ -n "${XDG_CONFIG_HOME:-}" ] && absolute "$XDG_CONFIG_HOME"; then
		printf '%s/icebath' "$XDG_CONFIG_HOME"
	else
		printf '%s/.config/icebath' "$HOME"
	fi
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
