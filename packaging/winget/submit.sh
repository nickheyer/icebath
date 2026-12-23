#!/bin/sh
# Submits WinGet manifests from <manifest dir> to microsoft/winget-pkgs.
set -eu
[ $# -eq 1 ] || { printf 'usage: submit.sh <manifest dir>\n' >&2; exit 2; }
dir=$1
: "${WINGET_TOKEN:?submit: WINGET_TOKEN is not set}"
: "${GITHUB_SERVER_URL:?submit: GITHUB_SERVER_URL is not set}" "${GITHUB_REPOSITORY:?submit: GITHUB_REPOSITORY is not set}"
: "${GITHUB_RUN_ID:?submit: GITHUB_RUN_ID is not set}"
api=${GITHUB_API_URL:-https://api.github.com}
id=lotekrelay.icebath
fork=lotekrelay/winget-pkgs
upstream=microsoft/winget-pkgs
base=master
owner=${fork%%/*}
version=$(awk 'index($0, "PackageVersion: ") == 1 { v = substr($0, 17); gsub(/^"|"$/, "", v); print v; exit }' "$dir/$id.yaml")
[ -n "$version" ] || { printf 'submit: missing PackageVersion in %s/%s.yaml\n' "$dir" "$id" >&2; exit 1; }
branch=icebath-$version
package=manifests/l/lotekrelay/icebath
path=$package/$version
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
body=$work/body
request=$work/request

# Send a GitHub API request ($1=method, $2=path, [$3=json]), storing the response in $body and the HTTP status in $code.
call() {
    if [ $# -eq 2 ]; then
        code=$(curl -sS -o "$body" -w '%{http_code}' -H "Authorization: Bearer $WINGET_TOKEN" -H 'Accept: application/vnd.github+json' \
            -H 'X-GitHub-Api-Version: 2022-11-28' -X "$1" "$api$2")
    else
        printf '%s' "$3" > "$request"
        code=$(curl -sS -o "$body" -w '%{http_code}' -H "Authorization: Bearer $WINGET_TOKEN" -H 'Accept: application/vnd.github+json' \
            -H 'X-GitHub-Api-Version: 2022-11-28' -H 'Content-Type: application/json' -X "$1" --data-binary @"$request" "$api$2")
    fi
}

refuse() {
    printf 'submit: %s %s returned %s: %s\n' "$1" "$2" "$code" "$(jq -r '.message // empty' "$body" 2>/dev/null || cat "$body")" >&2
    exit 1
}

# Fetch open PRs for $id by $login, newest first, into $body.
mine() {
    query=$(printf 'repo:%s is:pr is:open author:%s in:title %s' "$upstream" "$login" "$id" | jq -sRr '@uri')
    call GET "/search/issues?q=$query&sort=created&order=desc&per_page=100"
    [ "$code" = 200 ] || refuse GET /search/issues
}

# Close older open PRs for $id by $login and link the superseding PR.
supersede() {
    mine
    jq -r --argjson n "$1" '.items[].number | select(. != $n)' "$body" > "$work/older"
    while read -r other; do
        call POST "/repos/$upstream/issues/$other/comments" "$(jq -n --arg b "Superseded by #$1." '{body: $b}')"
        [ "$code" = 201 ] || refuse POST "/repos/$upstream/issues/$other/comments"
        call PATCH "/repos/$upstream/pulls/$other" '{"state":"closed"}'
        [ "$code" = 200 ] || refuse PATCH "/repos/$upstream/pulls/$other"
        printf 'submit: closed pull request #%s, superseded by #%s\n' "$other" "$1"
    done < "$work/older"
}

call GET "/repos/$upstream/contents/$path?ref=$base"
case $code in
    200) printf 'submit: %s (%s) already contains %s, so there is nothing to submit\n' "$upstream" "$base" "$path"; exit 0 ;;
    404) ;;
    *) refuse GET "/repos/$upstream/contents/$path" ;;
esac

call GET "/repos/$upstream/contents/$package?ref=$base"
case $code in
    200) kind='New version' ;;
    404) kind='New package' ;;
    *) refuse GET "/repos/$upstream/contents/$package" ;;
esac
title="$kind: $id version $version"

call GET "/repos/$fork"
[ "$code" = 200 ] || refuse GET "/repos/$fork"
[ "$(jq -r '.fork' "$body")" = true ] && [ "$(jq -r '.parent.full_name' "$body")" = "$upstream" ] ||
    { printf 'submit: %s is not a fork of %s (run scripts/release/setup.sh)\n' "$fork" "$upstream" >&2; exit 1; }
[ "$(jq -r '.permissions.push' "$body")" = true ] ||
    { printf 'submit: WINGET_TOKEN lacks push permission on %s (requires public_repo scope)\n' "$fork" >&2; exit 1; }

# Reuse the branch from the latest open PR if it targets $base from $fork.
call GET /user
[ "$code" = 200 ] || refuse GET /user
login=$(jq -r '.login' "$body")
mine
kept=$(jq -r '.items[0].number // empty' "$body")
if [ -n "$kept" ]; then
    call GET "/repos/$upstream/pulls/$kept"
    [ "$code" = 200 ] || refuse GET "/repos/$upstream/pulls/$kept"
    if [ "$(jq -r '.head.repo.full_name' "$body")" = "$fork" ] && [ "$(jq -r '.base.ref' "$body")" = "$base" ]; then
        branch=$(jq -r '.head.ref' "$body")
        printf 'submit: reusing open PR #%s branch %s for version %s\n' "$kept" "$branch" "$version"
    fi
fi

# Skip upstream sync: merging workflow changes requires the workflow token scope, and manifests sit in a new version directory.
call GET "/repos/$fork/git/ref/heads/$branch"
case $code in
    200)
        head=$(jq -r '.object.sha' "$body")
        printf 'submit: branch %s of %s is at %s\n' "$branch" "$fork" "$head"
        ;;
    404)
        call GET "/repos/$fork/git/ref/heads/$base"
        [ "$code" = 200 ] || refuse GET "/repos/$fork/git/ref/heads/$base"
        head=$(jq -r '.object.sha' "$body")
        call POST "/repos/$fork/git/refs" "$(jq -n --arg r "refs/heads/$branch" --arg s "$head" '{ref: $r, sha: $s}')"
        [ "$code" = 201 ] || refuse POST "/repos/$fork/git/refs"
        printf 'submit: created branch %s in %s at %s\n' "$branch" "$fork" "$head"
        ;;
    *) refuse GET "/repos/$fork/git/ref/heads/$branch" ;;
esac

: > "$work/entries"
for name in "$id.yaml" "$id.installer.yaml" $(cd "$dir" && ls "$id".locale.*.yaml); do
    call POST "/repos/$fork/git/blobs" "$(jq -n --arg c "$(base64 -w0 < "$dir/$name")" '{content: $c, encoding: "base64"}')"
    [ "$code" = 201 ] || refuse POST "/repos/$fork/git/blobs"
    jq -c --arg p "$path/$name" '{path: $p, mode: "100644", type: "blob", sha: .sha}' "$body" >> "$work/entries"
done

# Remove stale unmerged version directories from the branch so the PR contains only the target version.
call GET "/repos/$fork/contents/$package?ref=$branch"
case $code in
    200) jq -r --arg v "$version" '.[] | select(.type == "dir" and .name != $v) | .name' "$body" > "$work/held" ;;
    404) : > "$work/held" ;;
    *) refuse GET "/repos/$fork/contents/$package" ;;
esac
while read -r old; do
    call GET "/repos/$upstream/contents/$package/$old?ref=$base"
    case $code in
        200) continue ;;
        404) ;;
        *) refuse GET "/repos/$upstream/contents/$package/$old" ;;
    esac
    call GET "/repos/$fork/contents/$package/$old?ref=$branch"
    [ "$code" = 200 ] || refuse GET "/repos/$fork/contents/$package/$old"
    jq -c '.[] | select(.type == "file") | {path: .path, mode: "100644", type: "blob", sha: null}' "$body" >> "$work/entries"
    printf 'submit: removed %s from branch %s\n' "$package/$old" "$branch"
done < "$work/held"

call GET "/repos/$fork/git/commits/$head"
[ "$code" = 200 ] || refuse GET "/repos/$fork/git/commits/$head"
tree=$(jq -r '.tree.sha' "$body")
call POST "/repos/$fork/git/trees" "$(jq -n --arg t "$tree" --slurpfile e "$work/entries" '{base_tree: $t, tree: $e}')"
[ "$code" = 201 ] || refuse POST "/repos/$fork/git/trees"
made=$(jq -r '.sha' "$body")
if [ "$made" = "$tree" ]; then
    printf 'submit: branch %s already matches these manifests\n' "$branch"
else
    call POST "/repos/$fork/git/commits" "$(jq -n --arg m "$title" --arg t "$made" --arg p "$head" '{message: $m, tree: $t, parents: [$p]}')"
    [ "$code" = 201 ] || refuse POST "/repos/$fork/git/commits"
    commit=$(jq -r '.sha' "$body")
    call PATCH "/repos/$fork/git/refs/heads/$branch" "$(jq -n --arg s "$commit" '{sha: $s, force: false}')"
    [ "$code" = 200 ] || refuse PATCH "/repos/$fork/git/refs/heads/$branch"
    printf 'submit: committed %s to %s as %s\n' "$path" "$branch" "$commit"
fi

call GET "/repos/$upstream/pulls?state=open&head=$owner:$branch&base=$base"
[ "$code" = 200 ] || refuse GET "/repos/$upstream/pulls"
number=$(jq -r '.[0].number // empty' "$body")
if [ -n "$number" ]; then
    printf 'submit: pull request already open: %s\n' "$(jq -r '.[0].html_url' "$body")"
    if [ "$(jq -r '.[0].title' "$body")" != "$title" ]; then
        call PATCH "/repos/$upstream/pulls/$number" "$(jq -n --arg t "$title" '{title: $t}')"
        [ "$code" = 200 ] || refuse PATCH "/repos/$upstream/pulls/$number"
        printf 'submit: updated PR #%s title to %s\n' "$number" "$title"
    fi
    supersede "$number"
    exit 0
fi

call GET "/repos/$upstream/contents/.github/PULL_REQUEST_TEMPLATE.md?ref=$base"
case $code in
    200) jq -r '.content' "$body" | base64 -d > "$work/template" ;;
    404) : > "$work/template" ;;
    *) refuse GET "/repos/$upstream/contents/.github/PULL_REQUEST_TEMPLATE.md" ;;
esac
printf '\n###### Submitted by the icebath release workflow (%s/%s/actions/runs/%s)\n' "$GITHUB_SERVER_URL" "$GITHUB_REPOSITORY" \
    "$GITHUB_RUN_ID" >> "$work/template"
call POST "/repos/$upstream/pulls" "$(jq -n --arg t "$title" --arg h "$owner:$branch" --arg b "$base" --rawfile d "$work/template" \
    '{title: $t, head: $h, base: $b, body: $d, draft: false, maintainer_can_modify: true}')"
[ "$code" = 201 ] || refuse POST "/repos/$upstream/pulls"
number=$(jq -r '.number' "$body")
printf 'submit: opened %s\n' "$(jq -r '.html_url' "$body")"
supersede "$number"
