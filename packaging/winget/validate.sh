#!/bin/sh
# Checks a folder of WinGet manifests before they are submitted: each file against the schema of the type and version it names, the files
# against each other, and against the release itself: every installer downloads with its digest and holds the program at the path the
# manifest names, built for the architecture it declares, and every address and the icon answer as the manifest says
set -eu
[ $# -eq 1 ] || { printf 'usage: validate.sh <manifest dir>\n' >&2; exit 2; }
dir=$1

fail() {
    printf 'validate: %s\n' "$*" >&2
    exit 1
}

# Value of a key at the start of a line of the file, its quotes taken off; empty when the file has none
field() {
    awk -v k="$1" 'index($0, k ": ") == 1 { v = substr($0, length(k) + 3); gsub(/^"|"$/, "", v); print v; exit }' "$2"
}

# Number the bytes of the file at the offset make, read as an unsigned little endian integer
little() {
    od -An -tu1 -j"$2" -N"$3" "$1" | awk '{ for (i = 1; i <= NF; i++) b[n++] = $i } END { v = 0; for (i = n - 1; i >= 0; i--) v = v * 256 + b[i]; print v }'
}

# WinGet architecture of a Windows program, by the machine its PE header names; empty for a file that is no Windows program
machine() {
    [ "$(little "$1" 0 2)" = 23117 ] || return 0
    offset=$(little "$1" 60 4)
    [ "$(little "$1" "$offset" 4)" = 17744 ] || return 0
    case $(little "$1" $((offset + 4)) 2) in
        34404) echo x64 ;;
        43620) echo arm64 ;;
        332) echo x86 ;;
        452) echo arm ;;
    esac
}

command -v check-jsonschema > /dev/null || fail "check-jsonschema is not on PATH (pipx install check-jsonschema)"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

id='' version='' manifest='' versions=0 installers=0 defaults=0 default_locale='' package_locale='' installer='' locale=''
for f in "$dir"/*.yaml; do
    [ -f "$f" ] || fail "$dir holds no manifest"
    type=$(field ManifestType "$f")
    mv=$(field ManifestVersion "$f")
    [ -n "$type" ] && [ -n "$mv" ] || fail "$f names no ManifestType or ManifestVersion"
    check-jsonschema --schemafile "https://aka.ms/winget-manifest.$type.$mv.schema.json" "$f" ||
        fail "$f does not match the $type schema $mv"
    fid=$(field PackageIdentifier "$f")
    fver=$(field PackageVersion "$f")
    : "${id:=$fid}" "${version:=$fver}" "${manifest:=$mv}"
    [ "$fid" = "$id" ] && [ "$fver" = "$version" ] && [ "$mv" = "$manifest" ] ||
        fail "$f names $fid $fver at manifest $mv, another file $id $version at manifest $manifest"
    case $type in
        version) versions=$((versions + 1)) default_locale=$(field DefaultLocale "$f") want=$id.yaml ;;
        installer) installers=$((installers + 1)) installer=$f want=$id.installer.yaml ;;
        defaultLocale) defaults=$((defaults + 1)) locale=$f package_locale=$(field PackageLocale "$f") want=$id.locale.$package_locale.yaml ;;
        locale) want=$id.locale.$(field PackageLocale "$f").yaml ;;
        *) fail "$f is a $type manifest, and a set of several files holds version, installer and locale manifests" ;;
    esac
    [ "$(basename "$f")" = "$want" ] || fail "$f must be named $want"
    if grep -n '@[A-Z0-9_]*@' "$f" >&2; then
        fail "$f keeps a marker of its template"
    fi
done
[ "$versions" = 1 ] && [ "$installers" = 1 ] && [ "$defaults" = 1 ] ||
    fail "$dir holds $versions version, $installers installer and $defaults defaultLocale manifests, and one of each is needed"
[ "$default_locale" = "$package_locale" ] || fail "DefaultLocale $default_locale has no defaultLocale manifest, which is $package_locale"

# The program the installers hold, at the path the manifest names
inner=$(awk '/^NestedInstallerFiles:/ { on = 1; next } on && /^[^ ]/ { exit } on && /RelativeFilePath:/ { sub(/.*RelativeFilePath: */, ""); gsub(/"/, ""); print; exit }' "$installer")
[ -n "$inner" ] || fail "$installer names no RelativeFilePath"

# Each installer as a line: its architecture, address and digest, whatever the order of its keys
awk '
    /^Installers:/ { on = 1; next }
    on && /^[^ ]/ { on = 0 }
    !on { next }
    /^  - / { if (n++) print a, u, s; a = u = s = ""; sub(/^  - /, "    ") }
    /^    Architecture: / { a = $2 }
    /^    InstallerUrl: / { u = $2 }
    /^    InstallerSha256: / { s = $2 }
    END { if (n) print a, u, s }
' "$installer" > "$work/installers"
[ -s "$work/installers" ] || fail "$installer lists no installer"
while read -r arch url sum; do
    [ -n "$arch" ] && [ -n "$url" ] && [ -n "$sum" ] || fail "an installer of $installer lacks its Architecture, InstallerUrl or InstallerSha256"
    archive=$work/$arch.zip
    curl -fsSL --retry 3 -o "$archive" "$url" || fail "$url did not download"
    got=$(sha256sum "$archive" | cut -d' ' -f1)
    [ "$(printf '%s' "$got" | tr 'a-f' 'A-F')" = "$(printf '%s' "$sum" | tr 'a-f' 'A-F')" ] || fail "$url has the sha256 $got, the manifest says $sum"
    unzip -Z1 "$archive" | grep -Fxq "$inner" || fail "$url holds no $inner at its root"
    unzip -p "$archive" "$inner" > "$work/program"
    built=$(machine "$work/program")
    [ "$built" = "$arch" ] || fail "$inner of $url is built for ${built:-no Windows machine}, the manifest says $arch"
    printf 'validate: %s %s holds %s for %s\n' "$arch" "$(basename "$url")" "$inner" "$built"
done < "$work/installers"

# Every address of the locale answers, and the icon is the one its digest names
for key in PublisherUrl PublisherSupportUrl PackageUrl LicenseUrl CopyrightUrl ReleaseNotesUrl; do
    url=$(field "$key" "$locale")
    [ -z "$url" ] || curl -fsSL --retry 3 -o /dev/null "$url" || fail "$key $url does not answer"
done
awk '/DocumentUrl: / { sub(/.*DocumentUrl: */, ""); print }' "$locale" | while read -r url; do
    curl -fsSL --retry 3 -o /dev/null "$url" || fail "DocumentUrl $url does not answer"
done
icon_url=$(awk '/IconUrl: / { sub(/.*IconUrl: */, ""); print; exit }' "$locale")
icon_sum=$(awk '/IconSha256: / { sub(/.*IconSha256: */, ""); gsub(/"/, ""); print; exit }' "$locale")
if [ -n "$icon_url" ]; then
    curl -fsSL --retry 3 -o "$work/icon" "$icon_url" || fail "IconUrl $icon_url does not answer"
    got=$(sha256sum "$work/icon" | cut -d' ' -f1 | tr 'a-f' 'A-F')
    [ -z "$icon_sum" ] || [ "$got" = "$(printf '%s' "$icon_sum" | tr 'a-f' 'A-F')" ] || fail "the icon $icon_url has the sha256 $got, the manifest says $icon_sum"
fi
printf 'validate: %s %s at manifest %s matches its schemas and its release\n' "$id" "$version" "$manifest"
