#!/bin/sh
# Renders WinGet manifests for a stable release into <out dir>.
# Omit Icons because winget-pkgs restricts them to verified publishers.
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

# Escape sed replacement metacharacters.
escaped() {
    printf '%s' "$1" | sed 's/[&/\]/\\&/g'
}

version=${tag#v}
printf '%s\n' "$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' ||
    fail "$tag is not a stable release tag (expected vX.Y.Z)"
printf '%s\n' "$date" | grep -Eq '^[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$' || fail "invalid release date $date (expected YYYY-MM-DD)"
[ -f "$checksums" ] || fail "missing checksums file: $checksums"
[ -f "$root/LICENSE" ] || fail "missing LICENSE in $root"

copyright=$(grep -m1 '^Copyright' "$root/LICENSE" || true)
[ -n "$copyright" ] || fail "missing Copyright line in $root/LICENSE"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Emit "<sort-order> <winget-arch> <filename> <SHA256>" for each Windows release zip.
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
            printf "render: invalid SHA-256 digest for %s\n", name > "/dev/stderr"
            failed = 1
            exit 1
        }
        if (arch == "amd64") { order = 1; winget = "x64" }
        else if (arch == "arm64") { order = 2; winget = "arm64" }
        else if (arch == "386") { order = 3; winget = "x86" }
        else if (arch == "arm") { order = 4; winget = "arm" }
        else {
            printf "render: unsupported WinGet architecture %s in %s\n", arch, name > "/dev/stderr"
            failed = 1
            exit 1
        }
        if (seen[winget]++) {
            printf "render: duplicate entry for %s in checksums\n", name > "/dev/stderr"
            failed = 1
            exit 1
        }
        printf "%d %s %s %s\n", order, winget, name, toupper(sum)
    }
    END { exit failed }
' "$checksums" > "$work/listed" || fail "failed to parse Windows archives from $checksums"
sort -n "$work/listed" > "$work/archives"
[ -s "$work/archives" ] || fail "no Windows archives (icebath_${version}_windows_<arch>.zip) found in $checksums"

while read -r _ arch name sum; do
    printf '  - Architecture: %s\n' "$arch"
    printf '    InstallerUrl: https://github.com/lotekrelay/icebath/releases/download/%s/%s\n' "$tag" "$name"
    printf '    InstallerSha256: %s\n' "$sum"
done < "$work/archives" > "$work/installers"

mkdir -p "$out"
for template in "$here"/lotekrelay.icebath*.yaml; do
    awk -v block="$work/installers" '
        $0 == "@INSTALLERS@" {
            while ((getline line < block) > 0) {
                print line
            }
            next
        }
        { print }
    ' "$template" | sed -e "s/@VERSION@/$(escaped "$version")/g" -e "s/@TAG@/$(escaped "$tag")/g" -e "s/@DATE@/$(escaped "$date")/g" \
        -e "s/@COPYRIGHT@/$(escaped "$copyright")/g" > "$out/$(basename "$template")"
    if grep -n '@[A-Z0-9_]*@' "$out/$(basename "$template")" >&2; then
        fail "unreplaced template markers in $(basename "$template")"
    fi
done
printf 'render: wrote lotekrelay.icebath %s (%s installers) to %s\n' "$version" "$(wc -l < "$work/archives" | tr -d ' ')" "$out"
