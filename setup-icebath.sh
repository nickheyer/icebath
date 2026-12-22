#!/bin/sh
# Builds and installs icebath from this source checkout
set -eu

root=$(cd "$(dirname "$0")" && pwd -P)
build_only=0
count=$#
while [ "$count" -gt 0 ]; do
	option=$1
	shift
	count=$((count - 1))
	case $option in
	--build-only) build_only=1 ;;
	-h | --help)
		printf '%s\n' 'Builds icebath from this source checkout and installs it with scripts/install.sh --checkout.' \
			'Usage: ./setup-icebath.sh [--build-only] [install.sh options]' \
			'  --build-only  Build ./icebath and install nothing' \
			'Other options go to scripts/install.sh, such as --modify-path. Run scripts/install.sh --help for them.'
		exit 0
		;;
	*) set -- "$@" "$option" ;;
	esac
done

if ! command -v go >/dev/null 2>&1; then
	printf 'Go v1.27 or later is required to build icebath: https://go.dev/dl\n' >&2
	exit 1
fi

cd "$root"
printf '%s\n' "-> Building icebath in $root" >&2
staged=$root/.icebath.build.$$
trap 'rm -f "$staged"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
CGO_ENABLED=0 go build -tags goolm -trimpath -ldflags '-s -w' -o "$staged" ./cmd/icebath
chmod 755 "$staged"
# Atomic replace so running instances keep their open binary
mv -f "$staged" "$root/icebath"
printf '%s\n' "ok Built $root/icebath" >&2

if [ "$build_only" = 1 ]; then
	exit 0
fi
exec sh "$root/scripts/install.sh" --checkout "$root" "$@"
