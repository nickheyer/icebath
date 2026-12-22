#!/bin/sh
# Go wrapper for .goreleaser.yaml builds. When RELEASE_PREBUILT is set on `go build`,
# copies the prebuilt binary from $RELEASE_PREBUILT/<id>_<target>/<program> after verifying
# GOOS, GOARCH, git commit, clean tree, and version tag. All other commands delegate to `go`.
set -eu

if [ "${1-}" != build ] || [ -z "${RELEASE_PREBUILT-}" ]; then
	exec go "$@"
fi

fail() {
	echo "scripts/release/go.sh: $*" >&2
	exit 1
}

# Extract output path after -o
out=""
previous=""
for word in "$@"; do
	if [ "$previous" = -o ]; then
		out=$word
	fi
	previous=$word
done
[ -n "$out" ] || fail "Missing -o output path, so the prebuilt binary in RELEASE_PREBUILT cannot be located."

name=$(basename "$(dirname "$out")")/$(basename "$out")
built=$RELEASE_PREBUILT/$name
[ -f "$built" ] || fail "Prebuilt binary $name for $GOOS/$GOARCH not found in $RELEASE_PREBUILT."

info=$(go version -m "$built") || fail "$built is not a valid Go binary."
commit=$(git rev-parse HEAD)
# Match a build setting line from go version -m output (e.g., GOOS=linux)
has() {
	printf '%s\n' "$info" | grep -q "^[[:space:]]*build[[:space:]]$1\$"
}
has "GOOS=$GOOS" || fail "$built was not built for GOOS=$GOOS."
has "GOARCH=$GOARCH" || fail "$built was not built for GOARCH=$GOARCH."
has "vcs.revision=$commit" || fail "$built was not built from current HEAD ($commit)."
has "vcs.modified=false" || fail "$built was built from a dirty working tree."
if [ -n "${GORELEASER_CURRENT_TAG-}" ]; then
	module=$(go list -m)
	printf '%s\n' "$info" | grep -Eq "^[[:space:]]*mod[[:space:]]+$module[[:space:]]+$GORELEASER_CURRENT_TAG([[:space:]]|\$)" ||
		fail "$built module version does not match $GORELEASER_CURRENT_TAG for $module."
fi

mkdir -p "$(dirname "$out")"
install -m 0755 "$built" "$out"
