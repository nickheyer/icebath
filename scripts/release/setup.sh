#!/usr/bin/env bash
# Readies nickheyer/icebath to publish what .github/workflows/release.yml publishes. It makes what can be made here: the release key and the
# keys the packages are signed with (each only when .env has none), the deploy keys of the Homebrew tap and the Scoop bucket and the AUR key,
# the tap and the bucket, the forks of winget-pkgs and termux-packages, and the environment pypi. Every private value is kept in .env at
# the root of the checkout, every public half is written where the tree publishes and trusts it, and every secret release.yml names is set
# on the repository. What only the owner can do on another site is said at the end, and the script fails until nothing is left. make setup
# runs it; make setup DRY_RUN=1, or the script with --dry-run, says everything it would make, write and set, and changes nothing
set -euo pipefail

usage() {
  cat << 'USAGE'
usage: setup.sh [--dry-run]
  --dry-run, -n   say every key, repository, fork, file and secret it would make, write or set, and what is left to the owner, and
                  change nothing; make setup DRY_RUN=1 does the same
USAGE
}

fail() {
  echo "setup: $*" >&2
  exit 1
}

dry=false
case "${DRY_RUN:-}" in
  '' | 0 | false | no) ;;
  *) dry=true ;;
esac
while [ $# -gt 0 ]; do
  case "$1" in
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

cd "$(dirname "$0")/../.."
root=$(pwd)
repo=nickheyer/icebath
owner=${repo%%/*}
env_file=$root/.env
left=()
written=()
# Names of the values a dry run would make
planned=()

for tool in git gh openssl ssh-keygen ssh gpg gpgconf cosign jq curl awk cmp; do
  command -v "$tool" > /dev/null || fail "$tool is not installed, and setup needs it."
done
gh auth status > /dev/null 2>&1 || fail "gh is not signed in. Sign in with gh auth login first."

# Says what a dry run would do in its place
would() {
  echo "setup: would $*"
}

# .env, readable by its owner alone. Its values are read into this run and not exported, so a program it starts sees one only when it is
# handed it, and a GH_TOKEN of .env never takes the place of the account gh is signed in with
if [ -f "$env_file" ]; then
  if ! $dry; then
    chmod 600 "$env_file"
  elif [ -z "$(find "$env_file" -perm 600)" ]; then
    would "make .env readable by you alone"
  fi
  # shellcheck disable=SC1090
  source "$env_file"
elif $dry; then
  would "make .env, readable by you alone, to keep the keys it makes"
else
  (umask 077 && : > "$env_file")
fi

work=$(mktemp -d)
# However the run ends: the agent gpg starts for the keyring of this run stopped, and the folder of this run deleted with its copies of keys
trap 'GNUPGHOME="$work/gnupg" gpgconf --kill all > /dev/null 2>&1 || true; rm -rf "$work"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Keeps a value made here in .env, quoted so bash reads it back whole, and in this run
keep() {
  local name=$1 value=$2
  printf -v "$name" '%s' "$value"
  printf "%s='%s'\n" "$name" "${value//\'/\'\\\'\'}" >> "$env_file"
}

# Whether every line of the key's PEM is in the file
holds() {
  local line
  while read -r line; do
    grep -qF -- "$line" "$2" || return 1
  done < <(printf '%s\n' "$1" | grep -v -- '-----')
}

# The release key trusted by the program and the install scripts, as internal/install/keys.go asks: added today, in use
trust() {
  local pem=$1 day year month date
  day=$(date -u +%Y-%m-%d)
  year=$(date -u +%Y)
  month=$(date -u +%-m)
  date=$(date -u +%-d)
  local keys=internal/install/keys.go sh=scripts/install.sh ps=scripts/install.ps1
  if ! holds "$pem" "$keys"; then
    if $dry; then
      would "add the release key to $keys"
    else
      ENTRY=$(printf '\t{Added: time.Date(%s, %s, %s, 0, 0, 0, 0, time.UTC), PEM: `%s\n`},' "$year" "$month" "$date" "$pem") awk '
        /^var trusted = \[\]Key\{\}$/ { print "var trusted = []Key{"; print ENVIRON["ENTRY"]; print "}"; next }
        /^var trusted = \[\]Key\{$/ { inside = 1 }
        inside && /^}$/ { print ENVIRON["ENTRY"]; inside = 0 }
        { print }' "$keys" > "$work/keys.go"
      holds "$pem" "$work/keys.go" || fail "$keys has no var trusted = []Key{ to add the release key to."
      cat "$work/keys.go" > "$keys"
    fi
    written+=("$keys")
  fi
  if ! holds "$pem" "$sh"; then
    if $dry; then
      would "add the release key to TRUSTED_KEYS of $sh"
    else
      ENTRY=$(printf 'key %s -\n%s' "$day" "$pem") awk '
        /^TRUSTED_KEYS='"''"'$/ { print "TRUSTED_KEYS='"'"'" ENVIRON["ENTRY"] "'"'"'"; next }
        /^TRUSTED_KEYS='"'"'/ { inside = 1 }
        inside && /'"'"'$/ { sub(/'"'"'$/, ""); print; print ENVIRON["ENTRY"] "'"'"'"; inside = 0; next }
        { print }' "$sh" > "$work/install.sh"
      holds "$pem" "$work/install.sh" || fail "$sh has no TRUSTED_KEYS='...' to add the release key to."
      cat "$work/install.sh" > "$sh"
    fi
    written+=("$sh")
  fi
  if ! holds "$pem" "$ps"; then
    if $dry; then
      would "add the release key to \$TrustedKeys of $ps"
    else
      ENTRY=$(printf "    @{ Added = '%s'; Retired = ''; Pem = @'\n%s\n'@ }" "$day" "$pem") awk '
        /^\$TrustedKeys = @\(\)$/ { print "$TrustedKeys = @("; print ENVIRON["ENTRY"]; print ")"; next }
        /^\$TrustedKeys = @\($/ { inside = 1 }
        inside && /^\)$/ { print ENVIRON["ENTRY"]; inside = 0 }
        { print }' "$ps" > "$work/install.ps1"
      holds "$pem" "$work/install.ps1" || fail "$ps has no \$TrustedKeys = @( to add the release key to."
      cat "$work/install.ps1" > "$ps"
    fi
    written+=("$ps")
  fi
}

# The release key: cosign's ECDSA P-256 pair, its private half and password the secrets COSIGN_PRIVATE_KEY and COSIGN_PASSWORD
if [ -z "${COSIGN_PRIVATE_KEY:-}" ]; then
  if $dry; then
    if [ -z "${COSIGN_PASSWORD:-}" ]; then
      would "make a password for the release key and keep it in .env as COSIGN_PASSWORD"
      planned+=(COSIGN_PASSWORD)
    fi
    would "make the release key, cosign's ECDSA P-256 pair, keep it in .env as COSIGN_PRIVATE_KEY, and add its public half to" \
      "internal/install/keys.go, scripts/install.sh and scripts/install.ps1"
    planned+=(COSIGN_PRIVATE_KEY)
    written+=(internal/install/keys.go scripts/install.sh scripts/install.ps1)
  else
    [ -n "${COSIGN_PASSWORD:-}" ] || keep COSIGN_PASSWORD "$(openssl rand -base64 33 | tr -d '\n')"
    (cd "$work" && COSIGN_PASSWORD=$COSIGN_PASSWORD cosign generate-key-pair --output-key-prefix release > /dev/null)
    keep COSIGN_PRIVATE_KEY "$(cat "$work/release.key")"
    echo "setup: made the release key"
  fi
fi
release_pub=''
if [ -n "${COSIGN_PRIVATE_KEY:-}" ]; then
  printf '%s\n' "$COSIGN_PRIVATE_KEY" > "$work/release.key"
  if [ -z "${COSIGN_PASSWORD:-}" ]; then
    left+=("put the password of COSIGN_PRIVATE_KEY in .env as COSIGN_PASSWORD")
  elif ! release_pub=$(COSIGN_PASSWORD=$COSIGN_PASSWORD cosign public-key --key "$work/release.key" 2> /dev/null); then
    release_pub=''
    left+=("COSIGN_PASSWORD does not open COSIGN_PRIVATE_KEY: put the password of that key in .env")
  fi
fi
[ -z "$release_pub" ] || trust "$release_pub"

# The OpenPGP key of the rpm packages and of the apt and rpm repositories of icebath.app, made without a passphrase, a key of the owner's
# opened with REPO_GPG_PASSPHRASE; its public half site/public/keys/icebath.asc, and icebath.gpg unarmored. The keyring is this run's own
export GNUPGHOME=$work/gnupg
mkdir -m 700 "$GNUPGHOME"
if [ -z "${REPO_GPG_KEY:-}" ]; then
  if $dry; then
    would "make the OpenPGP key of the packages and repositories, RSA 4096 with no passphrase, keep it in .env as REPO_GPG_KEY, and" \
      "write its public half to site/public/keys/icebath.asc and site/public/keys/icebath.gpg"
    planned+=(REPO_GPG_KEY)
    written+=(site/public/keys/icebath.asc site/public/keys/icebath.gpg)
  else
    gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-gen-key "icebath <nick@heyer.app>" rsa4096 sign never 2> /dev/null
    keep REPO_GPG_KEY "$(gpg --batch --armor --pinentry-mode loopback --passphrase '' --export-secret-keys)"
    gpg --batch --armor --export > site/public/keys/icebath.asc
    gpg --batch --export > site/public/keys/icebath.gpg
    written+=(site/public/keys/icebath.asc site/public/keys/icebath.gpg)
    echo "setup: made the key of the packages and repositories"
  fi
else
  printf '%s\n' "$REPO_GPG_KEY" | gpg --batch --quiet --import 2> /dev/null || fail "REPO_GPG_KEY in .env is no OpenPGP private key."
fi
if [ -n "${REPO_GPG_KEY:-}" ]; then
  signer=$(gpg --batch --with-colons --list-secret-keys | awk -F: '/^fpr:/ { print $10; exit }')
  published=$(gpg --batch --with-colons --show-keys site/public/keys/icebath.asc 2> /dev/null | awk -F: '/^fpr:/ { print $10; exit }')
  [ "$signer" = "$published" ] || left+=("REPO_GPG_KEY ($signer) is not the private half of site/public/keys/icebath.asc ($published): put that key in .env, or remove REPO_GPG_KEY from .env to make a new one")
  echo signed > "$work/signed"
  # The passphrase goes to gpg on its standard input, never on a command line another user of this computer can read
  if ! printf '%s\n' "${REPO_GPG_PASSPHRASE:-}" | gpg --batch --yes --pinentry-mode loopback --passphrase-fd 0 --local-user "$signer" \
    --detach-sign -o "$work/signed.sig" "$work/signed" 2> /dev/null; then
    left+=("REPO_GPG_PASSPHRASE does not open REPO_GPG_KEY: put its passphrase in .env, or leave it out for a key without one")
  fi
fi

# The RSA key of the apk packages and repository, its public half site/public/keys/icebath.rsa.pub
if [ -z "${APK_RSA_KEY:-}" ]; then
  if $dry; then
    would "make the RSA key of the apk packages, RSA 4096, keep it in .env as APK_RSA_KEY, and write its public half to" \
      "site/public/keys/icebath.rsa.pub"
    planned+=(APK_RSA_KEY)
    written+=(site/public/keys/icebath.rsa.pub)
  else
    keep APK_RSA_KEY "$(openssl genrsa 4096 2> /dev/null)"
    printf '%s\n' "$APK_RSA_KEY" | openssl rsa -pubout -out site/public/keys/icebath.rsa.pub 2> /dev/null
    written+=(site/public/keys/icebath.rsa.pub)
    echo "setup: made the key of the apk packages"
  fi
fi
if [ -n "${APK_RSA_KEY:-}" ]; then
  printf '%s\n' "$APK_RSA_KEY" | openssl rsa -pubout -outform DER -out "$work/apk.der" 2> /dev/null || fail "APK_RSA_KEY in .env is no RSA private key."
  openssl pkey -pubin -in site/public/keys/icebath.rsa.pub -outform DER -out "$work/published.der" 2> /dev/null ||
    fail "site/public/keys/icebath.rsa.pub is no RSA public key. Remove APK_RSA_KEY from .env to make a new pair, or put back the public half of it."
  cmp -s "$work/apk.der" "$work/published.der" || left+=("APK_RSA_KEY is not the private half of site/public/keys/icebath.rsa.pub: put that key in .env, or remove APK_RSA_KEY from .env to make a new one")
fi

# A public repository of the owner, made when it is missing
ensure_repo() {
  gh repo view "$owner/$1" > /dev/null 2>&1 && return
  if $dry; then
    would "make the public repository $owner/$1, \"$2\""
    return
  fi
  gh repo create "$owner/$1" --public --description "$2" --homepage https://icebath.app > /dev/null
}

# An SSH key kept in .env under the name, made when .env has none, written to a file of the same name in the folder of this run; its public
# half in pub, empty when a dry run would make the key
pub=''
ssh_key() {
  rm -f "$work/$1" "$work/$1.pub"
  pub=''
  if [ -z "${!1:-}" ]; then
    if $dry; then
      would "make the SSH key $1, ed25519 with no passphrase, and keep it in .env"
      planned+=("$1")
      return
    fi
    ssh-keygen -q -t ed25519 -N '' -C "icebath release" -f "$work/$1"
    keep "$1" "$(cat "$work/$1")"
    echo "setup: made $1"
  fi
  printf '%s\n' "${!1}" > "$work/$1"
  chmod 600 "$work/$1"
  # -P '' so a key with a passphrase fails here rather than ask for it
  pub=$(ssh-keygen -y -P '' -f "$work/$1" 2> /dev/null | cut -d ' ' -f 1,2) || fail "$1 in .env is no SSH private key without a passphrase."
}

# The public half of the key as a deploy key with write access on the repository, unless it has it
ensure_deploy_key() {
  local keys
  ssh_key "$2"
  if [ -z "$pub" ] || ! keys=$(gh repo deploy-key list -R "$owner/$1" --json key -q '.[].key' 2> /dev/null); then
    $dry || fail "The deploy keys of $owner/$1 could not be read. Check that gh may administer it, then run make setup again."
    would "add the public half of $2 to $owner/$1 as a deploy key with write access"
    return
  fi
  grep -qxF -- "$pub" <<< "$keys" && return
  if $dry; then
    would "add the public half of $2 to $owner/$1 as a deploy key with write access"
    return
  fi
  printf '%s icebath-release\n' "$pub" > "$work/$2.pub"
  gh repo deploy-key add "$work/$2.pub" -R "$owner/$1" --allow-write -t "icebath release" > /dev/null
}

ensure_repo homebrew-tap "Homebrew tap for icebath"
ensure_repo scoop-bucket "Scoop bucket for icebath"
ensure_deploy_key homebrew-tap HOMEBREW_TAP_KEY
ensure_deploy_key scoop-bucket SCOOP_BUCKET_KEY

# The AUR takes the key of the owner's account, which only its site adds; the key is good once its SSH interface lets it in. A dry run
# keeps the AUR's host key in its own folder, out of yours
ssh_key AUR_KEY
if [ -z "$pub" ]; then
  left+=("add the SSH key setup makes as AUR_KEY to your account on https://aur.archlinux.org (My Account, SSH Public Key)")
else
  hosts=()
  if $dry; then
    hosts=(-o "UserKnownHostsFile=$work/known_hosts")
  fi
  if ! ssh -i "$work/AUR_KEY" ${hosts[@]+"${hosts[@]}"} -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new \
    -o ConnectTimeout=20 aur@aur.archlinux.org list-repos > /dev/null 2>&1; then
    left+=("add this SSH key to your account on https://aur.archlinux.org (My Account, SSH Public Key): $pub")
  fi
fi

# A fork of the repository under the owner's account, the one the pull requests of WinGet and Termux come from, made when it is missing;
# false in a dry run that would make it
fork() {
  local name=${1#*/}
  gh repo view "$owner/$name" > /dev/null 2>&1 && return 0
  if $dry; then
    would "fork $1 to $owner/$name"
    return 1
  fi
  gh repo fork "$1" --clone=false > /dev/null 2>&1 || fail "$1 could not be forked to $owner/$name. Fork it on GitHub, then run make setup again."
}

# Whether the token can push to the owner's fork of the repository
can_push() {
  [ "$(GH_TOKEN=$1 gh api "repos/$owner/$2" -q ".fork and .parent.full_name == \"$3\" and .permissions.push" 2> /dev/null)" = true ]
}
if fork microsoft/winget-pkgs && [ -n "${WINGET_TOKEN:-}" ] && ! can_push "$WINGET_TOKEN" winget-pkgs microsoft/winget-pkgs; then
  left+=("give WINGET_TOKEN push access to $owner/winget-pkgs, a fork of microsoft/winget-pkgs (a classic token with public_repo)")
fi
if fork termux/termux-packages && [ -n "${TERMUX_TOKEN:-}" ] && ! can_push "$TERMUX_TOKEN" termux-packages termux/termux-packages; then
  left+=("give TERMUX_TOKEN push access to $owner/termux-packages, a fork of termux/termux-packages (a classic token with public_repo)")
fi

# Cloudflare's own check of the token the site is deployed with: a token of the owner's user, else one of the account site/wrangler.jsonc
# deploys to. The token goes to curl on its standard input, never on a command line another user of this computer can read
verify_cloudflare() {
  printf 'Authorization: Bearer %s\n' "$CLOUDFLARE_API_TOKEN" | curl -fsS --max-time 30 -H @- "$1" 2> /dev/null |
    jq -r '.result.status // empty' 2> /dev/null || true
}
if [ -n "${CLOUDFLARE_API_TOKEN:-}" ]; then
  status=$(verify_cloudflare https://api.cloudflare.com/client/v4/user/tokens/verify)
  account=$(awk -F'"' '/"account_id"/ { print $4; exit }' site/wrangler.jsonc)
  if [ "$status" != active ] && [ -n "$account" ]; then
    status=$(verify_cloudflare "https://api.cloudflare.com/client/v4/accounts/$account/tokens/verify")
  fi
  [ "$status" = active ] || left+=("CLOUDFLARE_API_TOKEN is not an active Cloudflare API token: make one that may edit Workers")
fi

# The environment the PyPI publisher names
if gh api "repos/$repo/environments/pypi" > /dev/null 2>&1; then
  :
elif $dry; then
  would "make the environment pypi on $repo"
else
  gh api -X PUT "repos/$repo/environments/pypi" > /dev/null 2>&1 || left+=("make the environment pypi in the settings of $repo, Environments")
fi

# Every secret release.yml and the workflows it calls name; those it needs for every release, then those of a stable one
required=(COSIGN_PRIVATE_KEY COSIGN_PASSWORD REPO_GPG_KEY APK_RSA_KEY HOMEBREW_TAP_KEY SCOOP_BUCKET_KEY AUR_KEY WINGET_TOKEN CHOCOLATEY_API_KEY
  TERMUX_TOKEN CLOUDFLARE_API_TOKEN)
optional=(REPO_GPG_PASSPHRASE PYPI_API_TOKEN SKILLS_INDEX_TOKEN)
for name in "${required[@]}" "${optional[@]}"; do
  if [ -n "${!name:-}" ]; then
    if $dry; then
      would "set the secret $name on $repo"
    else
      printf '%s' "${!name}" | gh secret set "$name" -R "$repo"
    fi
  elif [[ " ${planned[*]-} " == *" $name "* ]]; then
    would "set the secret $name on $repo to the value it makes"
  elif [[ " ${required[*]} " == *" $name "* ]]; then
    case "$name" in
      WINGET_TOKEN) left+=("put WINGET_TOKEN in .env: a classic GitHub token of $owner with public_repo, for the pull requests to microsoft/winget-pkgs") ;;
      TERMUX_TOKEN) left+=("put TERMUX_TOKEN in .env: a classic GitHub token of $owner with public_repo, for the pull requests to termux/termux-packages") ;;
      CHOCOLATEY_API_KEY) left+=("put CHOCOLATEY_API_KEY in .env: the API key of your account on https://community.chocolatey.org/account") ;;
      CLOUDFLARE_API_TOKEN) left+=("put CLOUDFLARE_API_TOKEN in .env: a Cloudflare API token that may edit Workers, for icebath.app") ;;
      *) left+=("put $name in .env") ;;
    esac
  fi
done

# What only the owner can do on PyPI and on GitHub's package pages. Reading a package's visibility takes the scope read:packages, which gh
# does not ask for when it signs in, so its refusal is told apart from a package that is not published yet
pypi=$(curl -fsS --max-time 30 -o /dev/null -w '%{http_code}' https://pypi.org/pypi/icebath-cli/json 2> /dev/null || true)
if [ "$pypi" != 200 ]; then
  left+=("add a pending publisher on https://pypi.org/manage/account/publishing/ for the project icebath-cli: owner $owner, repository icebath, workflow release.yml, environment pypi; and a second with the workflow pypi.yml")
fi
for image in icebath icebath-sandbox; do
  if visibility=$(gh api "users/$owner/packages/container/$image" -q .visibility 2> "$work/gh.err"); then
    if [ "$visibility" = private ]; then
      left+=("make ghcr.io/$owner/$image public: https://github.com/users/$owner/packages/container/$image/settings, Danger Zone, Change visibility")
    fi
  elif grep -qF 'HTTP 404' "$work/gh.err"; then
    echo "setup: ghcr.io/$owner/$image is published by the first release, private until it is made public on its settings page" >&2
  else
    left+=("let gh read your packages, so setup can check that ghcr.io/$owner/$image is public: gh auth refresh -h github.com -s read:packages")
  fi
done

if [ ${#written[@]} -gt 0 ]; then
  if $dry; then
    echo "setup: would write the public halves of the keys into these files, which a release must carry: commit them before make release"
  else
    echo "setup: wrote the public halves of the keys into these files, which a release must carry: commit them before make release"
  fi
  printf '  %s\n' "${written[@]}"
fi
if [ ${#left[@]} -gt 0 ]; then
  echo "setup: before make release" >&2
  printf '  %s\n' "${left[@]}" >&2
fi
if $dry; then
  echo "setup: a dry run, so nothing was made, written or set"
  exit 0
fi
[ ${#left[@]} -eq 0 ] || exit 1
echo "setup: every release secret is set on $repo"
