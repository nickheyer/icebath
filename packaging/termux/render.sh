#!/bin/sh
# Writes the build.sh of the Termux package of a stable release into a folder, the recipe termux-packages builds icebath from: the source
# of the tag cloned with its history, so the program names its version and commit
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
    fail "$tag is no stable release tag vX.Y.Z, and only stable releases go to Termux"
version=${tag#v}
mkdir -p "$out"
sed -e "s/@VERSION@/$version/g" "$here/build.sh" > "$out/build.sh"
if grep -n '@[A-Z0-9_]*@' "$out/build.sh" >&2; then
    fail "build.sh keeps a marker nothing filled"
fi
bash -n "$out/build.sh" || fail "build.sh is no bash script"
printf 'render: icebath %s in %s/build.sh\n' "$version" "$out"
