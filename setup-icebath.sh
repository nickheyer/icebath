#!/bin/sh
# Builds icebath in this source checkout and publishes it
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
		sed -n '2,6p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*) set -- "$@" "$option" ;;
	esac
done

if ! command -v go >/dev/null 2>&1; then
	printf 'Building icebath needs Go, the version go.mod names or newer: https://go.dev/dl\n' >&2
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
# One rename, so an icebath of this checkout that runs keeps the program it opened
mv -f "$staged" "$root/icebath"
printf '%s\n' "ok Built $root/icebath" >&2

if [ "$build_only" = 1 ]; then
	exit 0
fi
exec sh "$root/scripts/install.sh" --checkout "$root" "$@"
