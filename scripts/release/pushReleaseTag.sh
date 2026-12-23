#!/usr/bin/env bash
# Creates and pushes the next release tag with the current branch to trigger .github/workflows/release.yml:
# vX.Y.Z on main for stable releases, or vX.Y.Z-<channel>.N with --channel.
# Invoked by `make release` with RELEASE_FLAGS (e.g., RELEASE_FLAGS="--channel canary -n").
set -euo pipefail

usage() {
  cat << 'USAGE'
usage: pushReleaseTag.sh [--patch | --minor | --major | --set X.Y.Z] [--channel NAME] [--dry-run]
  --patch         v1.0.8 -> v1.0.9 (default; starts at v0.1.0 if no release exists)
  --minor         v1.0.8 -> v1.1.0
  --major         v1.0.8 -> v2.0.0
  --set X.Y.Z     set exact version vX.Y.Z
  --channel NAME  tag a channel prerelease vX.Y.Z-NAME.N (increments N past the channel's latest build)
  --dry-run, -n   check origin and print the tag and push plan without making changes
USAGE
}

fail() {
  echo "pushReleaseTag: $*" >&2
  exit 1
}

# Version and tag patterns matching release.yml and the channel archive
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
      [ $# -ge 2 ] || fail "--set requires a version (e.g., --set 1.4.0)."
      exact=$2
      shift
      ;;
    --channel)
      [ $# -ge 2 ] || fail "--channel requires a channel name (e.g., --channel canary)."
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
      fail "Unknown option: $1"
      ;;
  esac
  shift
done

top=$(git rev-parse --show-toplevel) || fail "Not inside a git repository. Run make release from the repository root."
cd "$top"
branch=$(git symbolic-ref -q --short HEAD) || fail "HEAD is detached. Check out a branch before releasing."
if [ -z "$channel" ] && [ "$branch" != main ]; then
  fail "Stable releases must be tagged from main (current branch: $branch). Switch to main or pass --channel."
fi
if [ -n "$(git status --porcelain)" ]; then
  git status --short >&2
  fail "Working tree has uncommitted changes. Commit or stash them before tagging."
fi

# Combine local tags with remote tags via ls-remote to avoid overwriting existing local tags
remote_tags=$(git ls-remote --tags --refs origin 'v*') ||
  fail "Cannot reach origin to inspect existing release tags. Check your network and try again."
tags=$({
  git tag --list 'v*'
  printf '%s\n' "$remote_tags" | awk -F'\t' 'NF == 2 { sub("^refs/tags/", "", $2); print $2 }'
} | sort -u)
git fetch --quiet --no-tags origin main
if git ls-remote --exit-code --heads origin "$branch" > /dev/null; then
  git fetch --quiet --no-tags origin "$branch"
  git merge-base --is-ancestor "origin/$branch" HEAD || fail "origin/$branch has commits missing from local $branch. Pull first."
fi

# Latest stable release tag used as the base for version bumping
base=$(printf '%s\n' "$tags" | { grep -E "$stable" || true; } | sort -V | tail -n 1)
base=${base#v}
if [ -n "$exact" ]; then
  [[ $exact =~ $semver ]] || fail "--set $exact is not a valid X.Y.Z version."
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
  [ "$next" != "$base" ] && [ "$newest" = "$next" ] || fail "v$next is not greater than the latest release v$base."
fi

if [ -z "$channel" ]; then
  tag="v$next"
else
  if ! [[ $channel =~ ^[a-z0-9]+(-[a-z0-9]+)*$ ]] || [ ${#channel} -gt 32 ]; then
    fail "Invalid channel name '$channel': use up to 32 lowercase alphanumeric characters and hyphens (e.g., canary)."
  fi
  case "$channel" in
    stable | main | index) fail "Channel name '$channel' is reserved." ;;
    con | prn | aux | nul | com[1-9] | lpt[1-9]) fail "Channel name '$channel' is a reserved Windows device name." ;;
  esac
  # Determine next sequence number from existing tags and the channel record on main
  last=0
  while read -r name; do
    if [[ $name =~ $prerelease ]] && [ "${BASH_REMATCH[4]}" = "$channel" ] && [ "${BASH_REMATCH[6]}" -gt "$last" ]; then
      last=${BASH_REMATCH[6]}
    fi
  done <<< "$tags"
  if record=$(git show "origin/main:releases/channels/$channel.json" 2> /dev/null); then
    command -v jq > /dev/null || fail "jq is required to parse the channel record for $channel."
    state=$(jq -er '.state' <<< "$record") && policy=$(jq -er '.policy' <<< "$record") &&
      head=$(jq -er '.head.sequence // 0' <<< "$record") && [[ $head =~ ^[0-9]+$ ]] ||
      fail "Invalid channel record at releases/channels/$channel.json on main (expected state, policy, and head)."
    [ "$state" = active ] || fail "Channel $channel is retired and cannot publish new builds."
    [ "$policy" = release ] || fail "Channel $channel follows a branch and cannot publish tagged builds."
    [ "$head" -le "$last" ] || last=$head
  fi
  tag="v$next-$channel.$((last + 1))"
fi

if git rev-parse -q --verify "refs/tags/$tag" > /dev/null; then
  fail "Tag $tag already exists locally."
fi
if grep -qxF -- "$tag" <<< "$tags"; then
  fail "Tag $tag already exists on origin."
fi

echo "pushReleaseTag: $tag at $(git rev-parse --short HEAD) on $branch (latest stable: ${base:+v}${base:-none})"
if $dry; then
  echo "  would tag HEAD as $tag (\"icebath ${tag#v}\") and atomically push $branch and $tag to origin"
  exit 0
fi
git tag -a "$tag" -m "icebath ${tag#v}"
if ! git push --atomic origin "HEAD:refs/heads/$branch" "refs/tags/$tag"; then
  git tag -d "$tag" > /dev/null
  fail "Atomic push of $branch and $tag failed, so the local tag $tag was deleted. Retry when ready."
fi
echo "pushReleaseTag: pushed $tag. Workflow: https://github.com/lotekrelay/icebath/actions/workflows/release.yml"
