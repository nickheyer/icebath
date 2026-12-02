#!/bin/sh
# go as goreleaser runs it for the builds of .goreleaser.yaml (their tool). A release compiles each target in a job of its own, so no
# target waits for another (the build jobs of .github/workflows/release.yml, each running goreleaser build for one target), and the job
# that publishes takes those programs instead of compiling them a second time: where RELEASE_PREBUILT names the folder they were
# downloaded into, a build into dist/<id>_<target>/<program> puts that folder's <id>_<target>/<program> there, once the program reads
# as the build goreleaser asked for: of its target, of the commit checked out with nothing changed, and of the release's version.
# Every other command, and every build where RELEASE_PREBUILT names no folder, is go's own, so goreleaser builds from any checkout
set -eu

if [ "${1-}" != build ] || [ -z "${RELEASE_PREBUILT-}" ]; then
	exec go "$@"
fi

fail() {
	echo "scripts/release/go.sh: $*" >&2
	exit 1
}

# The program goreleaser asked for is the word after -o
out=""
previous=""
for word in "$@"; do
	if [ "$previous" = -o ]; then
		out=$word
	fi
	previous=$word
done
[ -n "$out" ] || fail "The build names no program with -o, so no program of RELEASE_PREBUILT is known to be it."

name=$(basename "$(dirname "$out")")/$(basename "$out")
built=$RELEASE_PREBUILT/$name
[ -f "$built" ] || fail "$RELEASE_PREBUILT holds no $name, the program a build job of this release makes for $GOOS/$GOARCH."

info=$(go version -m "$built") || fail "$built is no program Go built."
commit=$(git rev-parse HEAD)
# One setting of the build info, such as GOOS=linux, as go version -m prints it on a line of its own
has() {
	printf '%s\n' "$info" | grep -q "^[[:space:]]*build[[:space:]]$1\$"
}
has "GOOS=$GOOS" || fail "$built was not built for $GOOS."
has "GOARCH=$GOARCH" || fail "$built was not built for $GOARCH."
has "vcs.revision=$commit" || fail "$built was not built from $commit, the commit checked out."
has "vcs.modified=false" || fail "$built was built from a tree with changes not committed."
if [ -n "${GORELEASER_CURRENT_TAG-}" ]; then
	module=$(go list -m)
	printf '%s\n' "$info" | grep -Eq "^[[:space:]]*mod[[:space:]]+$module[[:space:]]+$GORELEASER_CURRENT_TAG([[:space:]]|\$)" ||
		fail "$built does not name $GORELEASER_CURRENT_TAG of $module as its version."
fi

mkdir -p "$(dirname "$out")"
install -m 0755 "$built" "$out"
