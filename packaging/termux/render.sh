#!/bin/sh
# Renders packaging/termux/build.sh for a stable release tag into <out dir>.
set -eu
usage='usage: render.sh <tag> <out dir>'
[ $# -eq 2 ] || { printf '%s\n' "$usage" >&2; exit 2; }
tag=$1
out=$2
here=$(cd "$(dirname "$0")" && pwd)

fail() {
    printf 'render: %s\n' "$*" >&2
    exit 1
}

printf '%s\n' "$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' ||
    fail "$tag is not a stable release tag (expected vX.Y.Z)"
version=${tag#v}
mkdir -p "$out"
sed -e "s/@VERSION@/$version/g" "$here/build.sh" > "$out/build.sh"
if grep -n '@[A-Z0-9_]*@' "$out/build.sh" >&2; then
    fail "build.sh contains unreplaced template markers"
fi
bash -n "$out/build.sh" || fail "build.sh failed bash syntax check"
printf 'render: icebath %s in %s/build.sh\n' "$version" "$out"
