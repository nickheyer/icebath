#!/usr/bin/env bash
# Tags the next release of icebath on the branch checked out and pushes the branch and the tag together, which .github/workflows/release.yml
# then publishes: a stable release vX.Y.Z of main, or with --channel a build vX.Y.Z-<channel>.N of a channel of the channel archive. make
# release runs it with the flags RELEASE_FLAGS holds: make release RELEASE_FLAGS=--minor, make release RELEASE_FLAGS="--channel canary -n"
set -euo pipefail

usage() {
  cat << 'USAGE'
usage: pushReleaseTag.sh [--patch | --minor | --major | --set X.Y.Z] [--channel NAME] [--dry-run]
  --patch         v1.0.8 -> v1.0.9 (the default; the first release is v0.1.0, as the builds of main count from it)
  --minor         v1.0.8 -> v1.1.0
  --major         v1.0.8 -> v2.0.0
  --set X.Y.Z     exactly vX.Y.Z
  --channel NAME  a build of the channel NAME instead, vX.Y.Z-NAME.N, X.Y.Z as above and N one past the channel's last build
  --dry-run, -n   read origin as a release does and say what would be tagged and pushed; no tag is made and nothing is pushed
USAGE
}

fail() {
  echo "pushReleaseTag: $*" >&2
  exit 1
}

# Versions and tags as release.yml and the channel archive read them
semver='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
stable='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
prerelease='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-([a-z0-9]+(-[a-z0-9]+)*)\.([1-9][0-9]*)$'

bump=patch
exact=''
channel=''
dry=false
while [ $# -gt 0 ]; do
  case "$1" in
    --major | major) bump=major ;;
    --minor | minor) bump=minor ;;
    --patch | patch) bump=patch ;;
    --set)
      [ $# -ge 2 ] || fail "--set needs the version, such as --set 1.4.0."
      exact=$2
      shift
      ;;
    --channel)
      [ $# -ge 2 ] || fail "--channel needs the name of the channel, such as --channel canary."
      channel=$2
      shift
      ;;
    --dry-run | -n) dry=true ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      usage >&2
      fail "There is no option $1."
      ;;
  esac
  shift
done

top=$(git rev-parse --show-toplevel) || fail "This is no checkout of icebath. Run make release at the root of one."
cd "$top"
branch=$(git symbolic-ref -q --short HEAD) || fail "HEAD is detached. Check out the branch to release first."
if [ -z "$channel" ] && [ "$branch" != main ]; then
  fail "A stable release is made from main, and $branch is checked out. Check out main, or name a channel with --channel."
fi
if [ -n "$(git status --porcelain)" ]; then
  git status --short >&2
  fail "These changes are not committed, and the tag would leave them out. Commit them first."
fi

# The tags of icebath here and on origin, origin's read without fetching them, so a tag of this checkout is never overwritten
remote_tags=$(git ls-remote --tags --refs origin 'v*') ||
  fail "origin can't be reached, so its latest release is not known. Try again once it can."
tags=$({
  git tag --list 'v*'
  printf '%s\n' "$remote_tags" | awk -F'\t' 'NF == 2 { sub("^refs/tags/", "", $2); print $2 }'
} | sort -u)
git fetch --quiet --no-tags origin main
if git ls-remote --exit-code --heads origin "$branch" > /dev/null; then
  git fetch --quiet --no-tags origin "$branch"
  git merge-base --is-ancestor "origin/$branch" HEAD || fail "origin/$branch has commits $branch lacks. Pull them first."
fi

# The latest stable release, which every new version counts from
base=$(printf '%s\n' "$tags" | { grep -E "$stable" || true; } | sort -V | tail -n 1)
base=${base#v}
if [ -n "$exact" ]; then
  [[ $exact =~ $semver ]] || fail "--set $exact is no version X.Y.Z."
  next=$exact
elif [ -z "$base" ]; then
  next=0.1.0
  [ "$bump" != major ] || next=1.0.0
else
  IFS=. read -r major minor patch <<< "$base"
  case "$bump" in
    major) next="$((major + 1)).0.0" ;;
    minor) next="$major.$((minor + 1)).0" ;;
    patch) next="$major.$minor.$((patch + 1))" ;;
  esac
fi
if [ -z "$channel" ] && [ -n "$base" ]; then
  newest=$(printf '%s\n%s\n' "$base" "$next" | sort -V | tail -n 1)
  [ "$next" != "$base" ] && [ "$newest" = "$next" ] || fail "v$next is not after the latest release v$base."
fi

if [ -z "$channel" ]; then
  tag="v$next"
else
  if ! [[ $channel =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || [ ${#channel} -gt 32 ]; then
    fail "$channel is no channel name: lower case letters and digits in words joined by dashes, 32 at most, such as canary."
  fi
  case "$channel" in
    stable | main | index) fail "No channel of the archive may be named $channel: stable is the releases and main the builds release.yml makes." ;;
    con | prn | aux | nul | com[1-9] | lpt[1-9]) fail "No channel may be named $channel, a name Windows keeps for a device." ;;
  esac
  # The channel's last build: the highest N any of its tags has had, and the head of its record in the archive on main
  last=0
  while read -r name; do
    if [[ $name =~ $prerelease ]] && [ "${BASH_REMATCH[4]}" = "$channel" ] && [ "${BASH_REMATCH[6]}" -gt "$last" ]; then
      last=${BASH_REMATCH[6]}
    fi
  done <<< "$tags"
  if record=$(git show "origin/main:releases/channels/$channel.json" 2> /dev/null); then
    command -v jq > /dev/null || fail "jq reads the record of the channel $channel in the archive, and it is not installed."
    state=$(jq -er '.state' <<< "$record") && policy=$(jq -er '.policy' <<< "$record") &&
      head=$(jq -er '.head.sequence // 0' <<< "$record") && [[ $head =~ ^[0-9]+$ ]] ||
      fail "releases/channels/$channel.json on main does not read as the record of a channel, with its state, policy and head."
    [ "$state" = active ] || fail "The channel $channel is retired in the archive, so it does not publish builds."
    [ "$policy" = release ] || fail "The channel $channel follows a branch in the archive, so it does not publish builds."
    [ "$head" -le "$last" ] || last=$head
  fi
  tag="v$next-$channel.$((last + 1))"
fi

if git rev-parse -q --verify "refs/tags/$tag" > /dev/null; then
  fail "$tag exists here already."
fi
if grep -qxF -- "$tag" <<< "$tags"; then
  fail "$tag exists on origin already."
fi

echo "pushReleaseTag: $tag at $(git rev-parse --short HEAD) of $branch, the latest release being ${base:+v}${base:-none}"
if $dry; then
  echo "  would tag HEAD $tag, \"icebath ${tag#v}\", and push $branch and $tag to origin together"
  exit 0
fi
git tag -a "$tag" -m "icebath ${tag#v}"
if ! git push --atomic origin "HEAD:refs/heads/$branch" "refs/tags/$tag"; then
  git tag -d "$tag" > /dev/null
  fail "origin took neither $branch nor $tag, and the tag made here is deleted again. Try again once the push can go through."
fi
echo "pushReleaseTag: pushed $tag; release.yml publishes it: https://github.com/nickheyer/icebath/actions/workflows/release.yml"
