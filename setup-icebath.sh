#!/bin/sh
# Builds icebath in this source checkout and publishes it: the command icebath on the PATH of your shells runs the program built here, and
# the stamp in the checkout tells icebath, its updates and its uninstall that it is one. The publishing is scripts/install.sh of this
# checkout with --checkout, so it puts the command and the PATH lines where an install of a release would.
#   --build-only        build, publish nothing
#   --tier TIER         full (the default), noextras or core
# Any other option goes on to scripts/install.sh, such as --no-modify-path or --bin DIR.
set -eu

root=$(cd "$(dirname "$0")" && pwd -P)
tier=full
build_only=0
count=$#
while [ "$count" -gt 0 ]; do
	option=$1
	shift
	count=$((count - 1))
	case $option in
	--build-only) build_only=1 ;;
	--tier)
		if [ "$count" -eq 0 ]; then
			printf '%s\n' '--tier needs full, noextras or core after it.' >&2
			exit 2
		fi
		tier=$1
		shift
		count=$((count - 1))
		;;
	--tier=*) tier=${option#*=} ;;
	-h | --help)
		sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*) set -- "$@" "$option" ;;
	esac
done

case $tier in
full) tags=goolm ;;
noextras) tags='goolm icebath_noextras' ;;
core) tags='goolm icebath_core' ;;
*)
	printf '%s is no tier of icebath: give full, noextras or core.\n' "$tier" >&2
	exit 2
	;;
esac

if ! command -v go >/dev/null 2>&1; then
	printf 'Building icebath needs Go, the version go.mod names or newer: https://go.dev/dl\n' >&2
	exit 1
fi

cd "$root"
printf '%s\n' "-> Building icebath ($tier) in $root" >&2
staged=$root/.icebath.build.$$
trap 'rm -f "$staged"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
CGO_ENABLED=0 go build -tags "$tags" -trimpath -ldflags '-s -w' -o "$staged" ./cmd/icebath
chmod 755 "$staged"
# One rename, so an icebath of this checkout that runs keeps the program it opened
mv -f "$staged" "$root/icebath"
printf '%s\n' "ok Built $root/icebath" >&2

if [ "$build_only" = 1 ]; then
	exit 0
fi
exec sh "$root/scripts/install.sh" --checkout "$root" "$@"
