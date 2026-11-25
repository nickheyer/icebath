#!/bin/sh
# Writes the WinGet manifests of a stable release into a folder: its version and date, one installer for every Windows archive of the full
# tier its checksums list, the copyright of its LICENSE and the digest of its icon, both read from the checkout of its tag
set -eu
usage='usage: render.sh <tag> <checksums.txt> <release date YYYY-MM-DD> <out dir>'
[ $# -eq 4 ] || { printf '%s\n' "$usage" >&2; exit 2; }
tag=$1
checksums=$2
date=$3
out=$4
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)

fail() {
    printf 'render: %s\n' "$*" >&2
    exit 1
}

# The text with the characters sed reads in a replacement escaped
escaped() {
    printf '%s' "$1" | sed 's/[&/\]/\\&/g'
}

version=${tag#v}
printf '%s\n' "$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' ||
    fail "$tag is no stable release tag vX.Y.Z, and only stable releases go to WinGet"
printf '%s\n' "$date" | grep -Eq '^[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$' || fail "the release date $date is not YYYY-MM-DD"
[ -f "$checksums" ] || fail "$checksums is not there"
[ -f "$root/LICENSE" ] || fail "$root holds no LICENSE"
icon=$root/assets/ICE_BATH_SQUARE_LOGO.png
[ -f "$icon" ] || fail "$icon is not there"

copyright=$(grep -m1 '^Copyright' "$root/LICENSE" || true)
[ -n "$copyright" ] || fail "$root/LICENSE has no Copyright line"
icon_sha=$(sha256sum "$icon" | cut -d' ' -f1 | tr 'a-f' 'A-F')

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# One line per Windows archive of the full tier the checksums list: its place among the installers, the WinGet architecture, the archive
# and its digest in upper case
awk -v prefix="icebath_${version}_windows_" '
    {
        sum = $1
        name = $2
        sub(/^\*/, "", name)
        if (index(name, prefix) != 1 || substr(name, length(name) - 3) != ".zip") {
            next
        }
        arch = substr(name, length(prefix) + 1, length(name) - length(prefix) - 4)
        if (length(sum) != 64 || sum !~ /^[0-9A-Fa-f]+$/) {
            printf "render: the digest of %s is no sha256\n", name > "/dev/stderr"
            failed = 1
            exit 1
        }
        if (arch == "amd64") { order = 1; winget = "x64" }
        else if (arch == "arm64") { order = 2; winget = "arm64" }
        else if (arch == "386") { order = 3; winget = "x86" }
        else if (arch == "arm") { order = 4; winget = "arm" }
        else {
            printf "render: %s is of the architecture %s, which WinGet has no name for\n", name, arch > "/dev/stderr"
            failed = 1
            exit 1
        }
        if (seen[winget]++) {
            printf "render: the checksums list %s twice\n", name > "/dev/stderr"
            failed = 1
            exit 1
        }
        printf "%d %s %s %s\n", order, winget, name, toupper(sum)
    }
    END { exit failed }
' "$checksums" > "$work/listed" || fail "$checksums could not be read for the Windows archives"
sort -n "$work/listed" > "$work/archives"
[ -s "$work/archives" ] || fail "$checksums lists no Windows archive icebath_${version}_windows_<arch>.zip"

while read -r _ arch name sum; do
    printf '  - Architecture: %s\n' "$arch"
    printf '    InstallerUrl: https://github.com/nickheyer/icebath/releases/download/%s/%s\n' "$tag" "$name"
    printf '    InstallerSha256: %s\n' "$sum"
done < "$work/archives" > "$work/installers"

mkdir -p "$out"
for template in "$here"/nickheyer.icebath*.yaml; do
    awk -v block="$work/installers" '
        $0 == "@INSTALLERS@" {
            while ((getline line < block) > 0) {
                print line
            }
            next
        }
        { print }
    ' "$template" | sed -e "s/@VERSION@/$(escaped "$version")/g" -e "s/@TAG@/$(escaped "$tag")/g" -e "s/@DATE@/$(escaped "$date")/g" \
        -e "s/@COPYRIGHT@/$(escaped "$copyright")/g" -e "s/@ICON_SHA256@/$icon_sha/g" > "$out/$(basename "$template")"
    if grep -n '@[A-Z0-9_]*@' "$out/$(basename "$template")" >&2; then
        fail "$(basename "$template") keeps a marker nothing filled"
    fi
done
printf 'render: nickheyer.icebath %s with %s installers in %s\n' "$version" "$(wc -l < "$work/archives" | tr -d ' ')" "$out"
