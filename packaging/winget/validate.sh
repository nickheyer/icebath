#!/bin/sh
# Validates WinGet manifests and release binaries in <manifest dir>.
set -eu
[ $# -eq 1 ] || { printf 'usage: validate.sh <manifest dir>\n' >&2; exit 2; }
dir=$1

fail() {
    printf 'validate: %s\n' "$*" >&2
    exit 1
}

# Extract unquoted scalar value for top-level YAML key $1 from file $2.
field() {
    awk -v k="$1" 'index($0, k ": ") == 1 { v = substr($0, length(k) + 3); gsub(/^"|"$/, "", v); print v; exit }' "$2"
}

# Read an unsigned little-endian integer from $1 at offset $2 with length $3.
little() {
    od -An -tu1 -j"$2" -N"$3" "$1" | awk '{ for (i = 1; i <= NF; i++) b[n++] = $i } END { v = 0; for (i = n - 1; i >= 0; i--) v = v * 256 + b[i]; print v }'
}

# Map PE COFF machine type in binary $1 to WinGet architecture name.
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
    [ -f "$f" ] || fail "no manifest files found in $dir"
    type=$(field ManifestType "$f")
    mv=$(field ManifestVersion "$f")
    [ -n "$type" ] && [ -n "$mv" ] || fail "missing ManifestType or ManifestVersion in $f"
    check-jsonschema --schemafile "https://aka.ms/winget-manifest.$type.$mv.schema.json" "$f" ||
        fail "$f failed $type schema $mv validation"
    fid=$(field PackageIdentifier "$f")
    fver=$(field PackageVersion "$f")
    : "${id:=$fid}" "${version:=$fver}" "${manifest:=$mv}"
    [ "$fid" = "$id" ] && [ "$fver" = "$version" ] && [ "$mv" = "$manifest" ] ||
        fail "$f has ($fid $fver, manifest $mv), expected ($id $version, manifest $manifest)"
    case $type in
        version) versions=$((versions + 1)) default_locale=$(field DefaultLocale "$f") want=$id.yaml ;;
        installer) installers=$((installers + 1)) installer=$f want=$id.installer.yaml ;;
        defaultLocale) defaults=$((defaults + 1)) locale=$f package_locale=$(field PackageLocale "$f") want=$id.locale.$package_locale.yaml ;;
        locale) want=$id.locale.$(field PackageLocale "$f").yaml ;;
        *) fail "unsupported ManifestType $type in $f" ;;
    esac
    [ "$(basename "$f")" = "$want" ] || fail "$f must be named $want"
    if grep -n '@[A-Z0-9_]*@' "$f" >&2; then
        fail "unreplaced template markers in $f"
    fi
    # Reject fields restricted to verified publishers in microsoft/winget-pkgs.
    if grep -nE '^[[:space:]]*(- )?(Icons|Agreement|DownloadCommandProhibited):' "$f" >&2; then
        fail "$f contains a verified-publisher-only field"
    fi
done
[ "$versions" = 1 ] && [ "$installers" = 1 ] && [ "$defaults" = 1 ] ||
    fail "$dir has $versions version, $installers installer, and $defaults defaultLocale manifests (expected 1 of each)"
[ "$default_locale" = "$package_locale" ] || fail "DefaultLocale $default_locale does not match defaultLocale manifest ($package_locale)"

inner=$(awk '/^NestedInstallerFiles:/ { on = 1; next } on && /^[^ ]/ { exit } on && /RelativeFilePath:/ { sub(/.*RelativeFilePath: */, ""); gsub(/"/, ""); print; exit }' "$installer")
[ -n "$inner" ] || fail "missing RelativeFilePath in $installer"

# Emit "<arch> <url> <sha256>" per installer entry regardless of key order.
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
[ -s "$work/installers" ] || fail "no installer entries found in $installer"
while read -r arch url sum; do
    [ -n "$arch" ] && [ -n "$url" ] && [ -n "$sum" ] || fail "installer entry in $installer missing Architecture, InstallerUrl, or InstallerSha256"
    archive=$work/$arch.zip
    curl -fsSL --retry 3 -o "$archive" "$url" || fail "failed to download $url"
    got=$(sha256sum "$archive" | cut -d' ' -f1)
    [ "$(printf '%s' "$got" | tr 'a-f' 'A-F')" = "$(printf '%s' "$sum" | tr 'a-f' 'A-F')" ] || fail "$url sha256 mismatch: got $got, expected $sum"
    unzip -Z1 "$archive" | grep -Fxq "$inner" || fail "missing $inner at root of $url"
    unzip -p "$archive" "$inner" > "$work/program"
    built=$(machine "$work/program")
    [ "$built" = "$arch" ] || fail "$inner in $url is built for ${built:-unknown}, expected $arch"
    printf 'validate: %s %s contains %s (%s)\n' "$arch" "$(basename "$url")" "$inner" "$built"
done < "$work/installers"

# Verify all locale URLs respond.
for key in PublisherUrl PublisherSupportUrl PackageUrl LicenseUrl CopyrightUrl ReleaseNotesUrl; do
    url=$(field "$key" "$locale")
    [ -z "$url" ] || curl -fsSL --retry 3 -o /dev/null "$url" || fail "unreachable $key URL: $url"
done
awk '/DocumentUrl: / { sub(/.*DocumentUrl: */, ""); print }' "$locale" | while read -r url; do
    curl -fsSL --retry 3 -o /dev/null "$url" || fail "unreachable DocumentUrl: $url"
done
printf 'validate: verified %s %s (manifest %s)\n' "$id" "$version" "$manifest"
