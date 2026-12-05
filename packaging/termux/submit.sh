#!/bin/sh
# Proposes the Termux package of a release to termux/termux-packages
set -eu
[ $# -eq 1 ] || { printf 'usage: submit.sh <recipe dir>\n' >&2; exit 2; }
dir=$1
: "${TERMUX_TOKEN:?submit: TERMUX_TOKEN is not set}"
: "${GITHUB_SERVER_URL:?submit: GITHUB_SERVER_URL is not set}" "${GITHUB_REPOSITORY:?submit: GITHUB_REPOSITORY is not set}"
: "${GITHUB_RUN_ID:?submit: GITHUB_RUN_ID is not set}"
api=${GITHUB_API_URL:-https://api.github.com}
fork=nickheyer/termux-packages
upstream=termux/termux-packages
base=master
owner=${fork%%/*}
path=packages/icebath/build.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
body=$work/body
request=$work/request

# Version a recipe names, its quotes taken off
recipe_version() {
    awk 'index($0, "TERMUX_PKG_VERSION=") == 1 { v = substr($0, 20); gsub(/^"|"$/, "", v); print v; exit }' "$1"
}

version=$(recipe_version "$dir/build.sh")
[ -n "$version" ] || { printf 'submit: %s/build.sh names no TERMUX_PKG_VERSION\n' "$dir" >&2; exit 1; }
branch=icebath-$version

# Sends one request to the API, with a JSON body when one is given, leaving the answer in $body and its status in $code
call() {
    if [ $# -eq 2 ]; then
        code=$(curl -sS -o "$body" -w '%{http_code}' -H "Authorization: Bearer $TERMUX_TOKEN" -H 'Accept: application/vnd.github+json' \
            -H 'X-GitHub-Api-Version: 2022-11-28' -X "$1" "$api$2")
    else
        printf '%s' "$3" > "$request"
        code=$(curl -sS -o "$body" -w '%{http_code}' -H "Authorization: Bearer $TERMUX_TOKEN" -H 'Accept: application/vnd.github+json' \
            -H 'X-GitHub-Api-Version: 2022-11-28' -H 'Content-Type: application/json' -X "$1" --data-binary @"$request" "$api$2")
    fi
}

# Stops the submission with the request, its status and what the API said
refuse() {
    printf 'submit: %s %s answered %s: %s\n' "$1" "$2" "$code" "$(jq -r '.message // empty' "$body" 2>/dev/null || cat "$body")" >&2
    exit 1
}

# Closes every other open pull request of this package the token's account opened, naming the one that replaces it
supersede() {
    call GET /user
    [ "$code" = 200 ] || refuse GET /user
    login=$(jq -r '.login' "$body")
    query=$(printf 'repo:%s is:pr is:open author:%s in:title main/icebath' "$upstream" "$login" | jq -sRr '@uri')
    call GET "/search/issues?q=$query&per_page=100"
    [ "$code" = 200 ] || refuse GET /search/issues
    jq -r --argjson n "$1" '.items[].number | select(. != $n)' "$body" > "$work/older"
    while read -r other; do
        call POST "/repos/$upstream/issues/$other/comments" "$(jq -n --arg b "Superseded by #$1." '{body: $b}')"
        [ "$code" = 201 ] || refuse POST "/repos/$upstream/issues/$other/comments"
        call PATCH "/repos/$upstream/pulls/$other" '{"state":"closed"}'
        [ "$code" = 200 ] || refuse PATCH "/repos/$upstream/pulls/$other"
        printf 'submit: closed pull request #%s, superseded by #%s\n' "$other" "$1"
    done < "$work/older"
}

# The recipe to commit: ours for a new package, else termux-packages' own moved to the version, its revision dropped as a new version
# starts again without one
call GET "/repos/$upstream/contents/$path?ref=$base"
case $code in
    200)
        jq -r '.content' "$body" | base64 -d > "$work/theirs"
        theirs=$(recipe_version "$work/theirs")
        newest=$(printf '%s\n%s\n' "$theirs" "$version" | sort -V | tail -n 1)
        if [ "$theirs" = "$version" ] || [ "$newest" = "$theirs" ]; then
            printf 'submit: %s %s has icebath %s already, nothing to submit\n' "$upstream" "$base" "$theirs"
            exit 0
        fi
        sed -e "s/^TERMUX_PKG_VERSION=.*/TERMUX_PKG_VERSION=\"$version\"/" -e '/^TERMUX_PKG_REVISION=/d' "$work/theirs" > "$work/recipe"
        if grep -q '^TERMUX_PKG_SHA256=' "$work/recipe"; then
            source=$(awk 'index($0, "TERMUX_PKG_SRCURL=") == 1 { v = substr($0, 19); gsub(/^"|"$/, "", v); print v; exit }' "$work/recipe")
            case $source in
                'https://github.com/nickheyer/icebath/archive/refs/tags/v${TERMUX_PKG_VERSION}.tar.gz') ;;
                *) printf 'submit: the recipe of %s takes its source from %s, which this script does not move to a version\n' "$upstream" \
                    "$source" >&2; exit 1 ;;
            esac
            curl -fsSL --retry 3 -o "$work/source.tar.gz" "https://github.com/nickheyer/icebath/archive/refs/tags/v$version.tar.gz"
            sum=$(sha256sum "$work/source.tar.gz" | cut -d' ' -f1)
            sed -i -e "s/^TERMUX_PKG_SHA256=.*/TERMUX_PKG_SHA256=$sum/" "$work/recipe"
        fi
        title="bump(main/icebath): $version"
        ;;
    404)
        # dont propose to termux twice for same package
        call GET /user
        [ "$code" = 200 ] || refuse GET /user
        login=$(jq -r '.login' "$body")
        query=$(printf 'repo:%s is:pr is:unmerged author:%s in:title main/icebath' "$upstream" "$login" | jq -sRr '@uri')
        call GET "/search/issues?q=$query&sort=created&order=desc&per_page=100"
        [ "$code" = 200 ] || refuse GET /search/issues
        asked=$(jq -r '.items[0] | select(.) | "\(.html_url) (\(.state))"' "$body")
        if [ -n "$asked" ]; then
            printf 'submit: icebath is proposed to %s already in %s, nothing to submit\n' "$upstream" "$asked"
            exit 0
        fi
        cp "$dir/build.sh" "$work/recipe"
        title='addpkg(main/icebath): A tiling agentic harness and netrunner toolkit'
        ;;
    *) refuse GET "/repos/$upstream/contents/$path" ;;
esac

# The fork the pull request comes from, made here when the account has none: GitHub makes a fork in its own time, so it is asked for until
# it is there
call GET "/repos/$fork"
if [ "$code" = 404 ]; then
    call POST "/repos/$upstream/forks" '{"default_branch_only":true}'
    [ "$code" = 202 ] || refuse POST "/repos/$upstream/forks"
    printf 'submit: asked GitHub for %s, a fork of %s\n' "$fork" "$upstream"
    tries=0
    while :; do
        sleep 10
        call GET "/repos/$fork"
        [ "$code" = 200 ] && break
        tries=$((tries + 1))
        [ "$tries" -lt 30 ] || refuse GET "/repos/$fork"
    done
fi
[ "$code" = 200 ] || refuse GET "/repos/$fork"
[ "$(jq -r '.fork' "$body")" = true ] && [ "$(jq -r '.parent.full_name' "$body")" = "$upstream" ] ||
    { printf 'submit: %s is not a fork of %s\n' "$fork" "$upstream" >&2; exit 1; }
[ "$(jq -r '.permissions.push' "$body")" = true ] ||
    { printf 'submit: the GitHub token can not push to %s; it needs the public_repo scope of that account\n' "$fork" >&2; exit 1; }

call POST "/repos/$fork/merge-upstream" "$(jq -n --arg b "$base" '{branch: $b}')"
[ "$code" = 200 ] || refuse POST "/repos/$fork/merge-upstream"
printf 'submit: %s %s synced with %s (%s)\n' "$fork" "$base" "$upstream" "$(jq -r '.merge_type' "$body")"

call GET "/repos/$fork/git/ref/heads/$branch"
case $code in
    200) head=$(jq -r '.object.sha' "$body") ;;
    404)
        call GET "/repos/$fork/git/ref/heads/$base"
        [ "$code" = 200 ] || refuse GET "/repos/$fork/git/ref/heads/$base"
        head=$(jq -r '.object.sha' "$body")
        call POST "/repos/$fork/git/refs" "$(jq -n --arg r "refs/heads/$branch" --arg s "$head" '{ref: $r, sha: $s}')"
        [ "$code" = 201 ] || refuse POST "/repos/$fork/git/refs"
        printf 'submit: made branch %s of %s at %s\n' "$branch" "$fork" "$head"
        ;;
    *) refuse GET "/repos/$fork/git/ref/heads/$branch" ;;
esac

call POST "/repos/$fork/git/blobs" "$(jq -n --arg c "$(base64 -w0 < "$work/recipe")" '{content: $c, encoding: "base64"}')"
[ "$code" = 201 ] || refuse POST "/repos/$fork/git/blobs"
blob=$(jq -r '.sha' "$body")
call GET "/repos/$fork/git/commits/$head"
[ "$code" = 200 ] || refuse GET "/repos/$fork/git/commits/$head"
tree=$(jq -r '.tree.sha' "$body")
call POST "/repos/$fork/git/trees" "$(jq -n --arg t "$tree" --arg p "$path" --arg b "$blob" \
    '{base_tree: $t, tree: [{path: $p, mode: "100644", type: "blob", sha: $b}]}')"
[ "$code" = 201 ] || refuse POST "/repos/$fork/git/trees"
made=$(jq -r '.sha' "$body")
if [ "$made" = "$tree" ]; then
    printf 'submit: branch %s already holds the recipe\n' "$branch"
else
    message="$title

Recipe kept with icebath in packaging/termux of $GITHUB_SERVER_URL/$GITHUB_REPOSITORY.

Assisted-by: AI coding agent"
    call POST "/repos/$fork/git/commits" "$(jq -n --arg m "$message" --arg t "$made" --arg p "$head" '{message: $m, tree: $t, parents: [$p]}')"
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
    supersede "$number"
    exit 0
fi

: > "$work/template"
for name in .github/PULL_REQUEST_TEMPLATE.md .github/pull_request_template.md; do
    call GET "/repos/$upstream/contents/$name?ref=$base"
    case $code in
        200) jq -r '.content' "$body" | base64 -d > "$work/template"; break ;;
        404) ;;
        *) refuse GET "/repos/$upstream/contents/$name" ;;
    esac
done
printf '\n###### Submitted by the icebath release workflow (%s/%s/actions/runs/%s)\n' "$GITHUB_SERVER_URL" "$GITHUB_REPOSITORY" \
    "$GITHUB_RUN_ID" >> "$work/template"
call POST "/repos/$upstream/pulls" "$(jq -n --arg t "$title" --arg h "$owner:$branch" --arg b "$base" --rawfile d "$work/template" \
    '{title: $t, head: $h, base: $b, body: $d, draft: false, maintainer_can_modify: true}')"
[ "$code" = 201 ] || refuse POST "/repos/$upstream/pulls"
number=$(jq -r '.number' "$body")
printf 'submit: opened %s\n' "$(jq -r '.html_url' "$body")"
supersede "$number"
