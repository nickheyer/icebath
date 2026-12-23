#!/usr/bin/env bash
# Prepares lotekrelay/icebath for .github/workflows/release.yml: generates missing signing keys in .env,
# creates Homebrew tap and Scoop bucket repositories with deploy keys, verifies AUR/Cloudflare/token access,
# writes public keys into the repo, and sets GitHub Actions secrets. Reports remaining manual steps at the end.
# Run via `make setup` (or `make setup DRY_RUN=1` / `--dry-run` to preview changes).
set -euo pipefail

usage() {
  cat << 'USAGE'
usage: setup.sh [--dry-run]
  --dry-run, -n   preview all keys, repositories, forks, files, secrets, and manual steps without making changes (same as make setup DRY_RUN=1)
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
      fail "Unknown option: $1"
      ;;
  esac
  shift
done

cd "$(dirname "$0")/../.."
root=$(pwd)
repo=lotekrelay/icebath
owner=${repo%%/*}
env_file=$root/.env
left=()
written=()
# Secret names that a dry run would generate
planned=()

for tool in git gh openssl ssh-keygen ssh gpg gpgconf cosign jq curl awk cmp; do
  command -v "$tool" > /dev/null || fail "Missing required tool: $tool"
done
gh auth status > /dev/null 2>&1 || fail "gh is not authenticated. Run 'gh auth login' first."

would() {
  echo "setup: would $*"
}

# Load .env with 0600 permissions without exporting variables so child tools (e.g., gh) keep their own auth
if [ -f "$env_file" ]; then
  if ! $dry; then
    chmod 600 "$env_file"
  elif [ -z "$(find "$env_file" -perm 600)" ]; then
    would "restrict .env permissions to 0600"
  fi
  # shellcheck disable=SC1090
  source "$env_file"
elif $dry; then
  would "create .env (0600) to store generated keys"
else
  (umask 077 && : > "$env_file")
fi

work=$(mktemp -d)
# Stop ephemeral gpg-agent and remove temporary keyring/work directory on exit
trap 'GNUPGHOME="$work/gnupg" gpgconf --kill all > /dev/null 2>&1 || true; rm -rf "$work"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Save generated value to .env (shell-quoted) and current shell
keep() {
  local name=$1 value=$2
  printf -v "$name" '%s' "$value"
  printf "%s='%s'\n" "$name" "${value//\'/\'\\\'\'}" >> "$env_file"
}

# Check that every non-header line of PEM ($1) exists in file ($2)
holds() {
  local line
  while read -r line; do
    grep -qF -- "$line" "$2" || return 1
  done < <(printf '%s\n' "$1" | grep -v -- '-----')
}

# Register release public key in internal/install/keys.go and installer scripts
trust() {
  local pem=$1 day year month date
  day=$(date -u +%Y-%m-%d)
  year=$(date -u +%Y)
  month=$(date -u +%-m)
  date=$(date -u +%-d)
  local keys=internal/install/keys.go sh=scripts/install.sh ps=scripts/install.ps1
  if ! holds "$pem" "$keys"; then
    if $dry; then
      would "add release public key to $keys"
    else
      ENTRY=$(printf '\t{Added: time.Date(%s, %s, %s, 0, 0, 0, 0, time.UTC), PEM: `%s\n`},' "$year" "$month" "$date" "$pem") awk '
        /^var trusted = \[\]Key\{\}$/ { print "var trusted = []Key{"; print ENVIRON["ENTRY"]; print "}"; next }
        /^var trusted = \[\]Key\{$/ { inside = 1 }
        inside && /^}$/ { print ENVIRON["ENTRY"]; inside = 0 }
        { print }' "$keys" > "$work/keys.go"
      holds "$pem" "$work/keys.go" || fail "Could not find 'var trusted = []Key{' in $keys."
      cat "$work/keys.go" > "$keys"
    fi
    written+=("$keys")
  fi
  if ! holds "$pem" "$sh"; then
    if $dry; then
      would "add release public key to TRUSTED_KEYS in $sh"
    else
      ENTRY=$(printf 'key %s -\n%s' "$day" "$pem") awk '
        /^TRUSTED_KEYS='"''"'$/ { print "TRUSTED_KEYS='"'"'" ENVIRON["ENTRY"] "'"'"'"; next }
        /^TRUSTED_KEYS='"'"'/ { inside = 1 }
        inside && /'"'"'$/ { sub(/'"'"'$/, ""); print; print ENVIRON["ENTRY"] "'"'"'"; inside = 0; next }
        { print }' "$sh" > "$work/install.sh"
      holds "$pem" "$work/install.sh" || fail "Could not find 'TRUSTED_KEYS=...' in $sh."
      cat "$work/install.sh" > "$sh"
    fi
    written+=("$sh")
  fi
  if ! holds "$pem" "$ps"; then
    if $dry; then
      would "add release public key to \$TrustedKeys in $ps"
    else
      ENTRY=$(printf "    @{ Added = '%s'; Retired = ''; Pem = @'\n%s\n'@ }" "$day" "$pem") awk '
        /^\$TrustedKeys = @\(\)$/ { print "$TrustedKeys = @("; print ENVIRON["ENTRY"]; print ")"; next }
        /^\$TrustedKeys = @\($/ { inside = 1 }
        inside && /^\)$/ { print ENVIRON["ENTRY"]; inside = 0 }
        { print }' "$ps" > "$work/install.ps1"
      holds "$pem" "$work/install.ps1" || fail "Could not find '\$TrustedKeys = @(' in $ps."
      cat "$work/install.ps1" > "$ps"
    fi
    written+=("$ps")
  fi
}

# Release signing key (cosign ECDSA P-256) stored as COSIGN_PRIVATE_KEY and COSIGN_PASSWORD
if [ -z "${COSIGN_PRIVATE_KEY:-}" ]; then
  if $dry; then
    if [ -z "${COSIGN_PASSWORD:-}" ]; then
      would "generate COSIGN_PASSWORD and save to .env"
      planned+=(COSIGN_PASSWORD)
    fi
    would "generate cosign ECDSA P-256 key pair, save COSIGN_PRIVATE_KEY to .env, and add public key to" \
      "internal/install/keys.go, scripts/install.sh, and scripts/install.ps1"
    planned+=(COSIGN_PRIVATE_KEY)
    written+=(internal/install/keys.go scripts/install.sh scripts/install.ps1)
  else
    [ -n "${COSIGN_PASSWORD:-}" ] || keep COSIGN_PASSWORD "$(openssl rand -base64 33 | tr -d '\n')"
    (cd "$work" && COSIGN_PASSWORD=$COSIGN_PASSWORD cosign generate-key-pair --output-key-prefix release > /dev/null)
    keep COSIGN_PRIVATE_KEY "$(cat "$work/release.key")"
    echo "setup: generated release key"
  fi
fi
release_pub=''
if [ -n "${COSIGN_PRIVATE_KEY:-}" ]; then
  printf '%s\n' "$COSIGN_PRIVATE_KEY" > "$work/release.key"
  if [ -z "${COSIGN_PASSWORD:-}" ]; then
    left+=("set COSIGN_PASSWORD for COSIGN_PRIVATE_KEY in .env")
  elif ! release_pub=$(COSIGN_PASSWORD=$COSIGN_PASSWORD cosign public-key --key "$work/release.key" 2> /dev/null); then
    release_pub=''
    left+=("COSIGN_PASSWORD failed to decrypt COSIGN_PRIVATE_KEY; update COSIGN_PASSWORD in .env")
  fi
fi
[ -z "$release_pub" ] || trust "$release_pub"

# OpenPGP key for RPM packages and apt/rpm repositories, with its public keys exported to site/public/keys/
export GNUPGHOME=$work/gnupg
mkdir -m 700 "$GNUPGHOME"
if [ -z "${REPO_GPG_KEY:-}" ]; then
  if $dry; then
    would "generate RSA 4096 OpenPGP key (no passphrase), save REPO_GPG_KEY to .env, and" \
      "export public keys to site/public/keys/icebath.asc and site/public/keys/icebath.gpg"
    planned+=(REPO_GPG_KEY)
    written+=(site/public/keys/icebath.asc site/public/keys/icebath.gpg)
  else
    gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-gen-key "icebath <nick@heyer.app>" rsa4096 sign never 2> /dev/null
    keep REPO_GPG_KEY "$(gpg --batch --armor --pinentry-mode loopback --passphrase '' --export-secret-keys)"
    gpg --batch --armor --export > site/public/keys/icebath.asc
    gpg --batch --export > site/public/keys/icebath.gpg
    written+=(site/public/keys/icebath.asc site/public/keys/icebath.gpg)
    echo "setup: generated OpenPGP package/repository key"
  fi
else
  printf '%s\n' "$REPO_GPG_KEY" | gpg --batch --quiet --import 2> /dev/null || fail "REPO_GPG_KEY in .env is not a valid OpenPGP private key."
fi
if [ -n "${REPO_GPG_KEY:-}" ]; then
  signer=$(gpg --batch --with-colons --list-secret-keys | awk -F: '/^fpr:/ { print $10; exit }')
  published=$(gpg --batch --with-colons --show-keys site/public/keys/icebath.asc 2> /dev/null | awk -F: '/^fpr:/ { print $10; exit }')
  [ "$signer" = "$published" ] || left+=("REPO_GPG_KEY ($signer) does not match site/public/keys/icebath.asc ($published); update or remove REPO_GPG_KEY in .env")
  echo signed > "$work/signed"
  # Pass passphrase via stdin so it does not appear in process arguments
  if ! printf '%s\n' "${REPO_GPG_PASSPHRASE:-}" | gpg --batch --yes --pinentry-mode loopback --passphrase-fd 0 --local-user "$signer" \
    --detach-sign -o "$work/signed.sig" "$work/signed" 2> /dev/null; then
    left+=("REPO_GPG_PASSPHRASE failed to unlock REPO_GPG_KEY; update or remove REPO_GPG_PASSPHRASE in .env")
  fi
fi

# RSA 4096 key for apk packages and repository (public key in site/public/keys/icebath.rsa.pub)
if [ -z "${APK_RSA_KEY:-}" ]; then
  if $dry; then
    would "generate RSA 4096 APK_RSA_KEY in .env and write public key to" \
      "site/public/keys/icebath.rsa.pub"
    planned+=(APK_RSA_KEY)
    written+=(site/public/keys/icebath.rsa.pub)
  else
    keep APK_RSA_KEY "$(openssl genrsa 4096 2> /dev/null)"
    printf '%s\n' "$APK_RSA_KEY" | openssl rsa -pubout -out site/public/keys/icebath.rsa.pub 2> /dev/null
    written+=(site/public/keys/icebath.rsa.pub)
    echo "setup: generated APK RSA key"
  fi
fi
if [ -n "${APK_RSA_KEY:-}" ]; then
  printf '%s\n' "$APK_RSA_KEY" | openssl rsa -pubout -outform DER -out "$work/apk.der" 2> /dev/null || fail "APK_RSA_KEY in .env is not a valid RSA private key."
  openssl pkey -pubin -in site/public/keys/icebath.rsa.pub -outform DER -out "$work/published.der" 2> /dev/null ||
    fail "site/public/keys/icebath.rsa.pub is not a valid RSA public key. Remove APK_RSA_KEY from .env to regenerate, or restore the matching public key."
  cmp -s "$work/apk.der" "$work/published.der" || left+=("APK_RSA_KEY does not match site/public/keys/icebath.rsa.pub; update or remove APK_RSA_KEY in .env")
fi

# Ensure public GitHub repository exists under owner
ensure_repo() {
  gh repo view "$owner/$1" > /dev/null 2>&1 && return
  if $dry; then
    would "create public repository $owner/$1 (\"$2\")"
    return
  fi
  gh repo create "$owner/$1" --public --description "$2" --homepage https://icebath.app > /dev/null
}

# Load or generate passwordless SSH key into .env and write public key to $pub
pub=''
ssh_key() {
  rm -f "$work/$1" "$work/$1.pub"
  pub=''
  if [ -z "${!1:-}" ]; then
    if $dry; then
      would "generate passwordless ed25519 SSH key $1 and save to .env"
      planned+=("$1")
      return
    fi
    ssh-keygen -q -t ed25519 -N '' -C "icebath release" -f "$work/$1"
    keep "$1" "$(cat "$work/$1")"
    echo "setup: generated $1"
  fi
  printf '%s\n' "${!1}" > "$work/$1"
  chmod 600 "$work/$1"
  # Empty passphrase (-P '') causes immediate failure if key is encrypted
  pub=$(ssh-keygen -y -P '' -f "$work/$1" 2> /dev/null | cut -d ' ' -f 1,2) || fail "$1 in .env is not a valid passwordless SSH private key."
}

# Ensure SSH public key is registered as a write deploy key on $owner/$1
ensure_deploy_key() {
  local keys
  ssh_key "$2"
  if [ -z "$pub" ] || ! keys=$(gh repo deploy-key list -R "$owner/$1" --json key -q '.[].key' 2> /dev/null); then
    $dry || fail "Failed to list deploy keys for $owner/$1. Verify gh admin access and retry."
    would "add $2 public key as a write deploy key on $owner/$1"
    return
  fi
  grep -qxF -- "$pub" <<< "$keys" && return
  if $dry; then
    would "add $2 public key as a write deploy key on $owner/$1"
    return
  fi
  printf '%s icebath-release\n' "$pub" > "$work/$2.pub"
  gh repo deploy-key add "$work/$2.pub" -R "$owner/$1" --allow-write -t "icebath release" > /dev/null
}

ensure_repo homebrew-tap "Homebrew tap for icebath"
ensure_repo scoop-bucket "Scoop bucket for icebath"
ensure_deploy_key homebrew-tap HOMEBREW_TAP_KEY
ensure_deploy_key scoop-bucket SCOOP_BUCKET_KEY

# AUR needs its public key uploaded by hand, so only SSH auth is verified here (with isolated known_hosts during a dry run)
ssh_key AUR_KEY
if [ -z "$pub" ]; then
  left+=("add the generated AUR_KEY public key to https://aur.archlinux.org (My Account -> SSH Public Key)")
else
  hosts=()
  if $dry; then
    hosts=(-o "UserKnownHostsFile=$work/known_hosts")
  fi
  if ! ssh -i "$work/AUR_KEY" ${hosts[@]+"${hosts[@]}"} -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new \
    -o ConnectTimeout=20 aur@aur.archlinux.org list-repos > /dev/null 2>&1; then
    left+=("add this SSH public key to https://aur.archlinux.org (My Account -> SSH Public Key): $pub")
  fi
fi

# Ensure owner's fork of upstream repo exists (returns 1 if dry run would create it)
fork() {
  local name=${1#*/}
  gh repo view "$owner/$name" > /dev/null 2>&1 && return 0
  if $dry; then
    would "fork $1 to $owner/$name"
    return 1
  fi
  gh repo fork "$1" --org "$owner" --clone=false > /dev/null 2>&1 || fail "Failed to fork $1 to $owner/$name. Fork it manually on GitHub and retry."
}

# Verify token has push permission on the fork
can_push() {
  [ "$(GH_TOKEN=$1 gh api "repos/$owner/$2" -q ".fork and .parent.full_name == \"$3\" and .permissions.push" 2> /dev/null)" = true ]
}
if fork microsoft/winget-pkgs && [ -n "${WINGET_TOKEN:-}" ] && ! can_push "$WINGET_TOKEN" winget-pkgs microsoft/winget-pkgs; then
  left+=("grant WINGET_TOKEN push access to $owner/winget-pkgs (fork of microsoft/winget-pkgs; classic token with public_repo scope)")
fi
# Termux PRs use TERMUX_TOKEN if set, falling back to WINGET_TOKEN
termux_token=${TERMUX_TOKEN:-${WINGET_TOKEN:-}}
if fork termux/termux-packages && [ -n "$termux_token" ] && ! can_push "$termux_token" termux-packages termux/termux-packages; then
  left+=("grant WINGET_TOKEN push access to $owner/termux-packages (fork of termux/termux-packages; classic token with public_repo scope)")
fi

# Verify the Cloudflare API token (user-level or account-level), passing the header on stdin so no process argument shows it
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
  [ "$status" = active ] || left+=("CLOUDFLARE_API_TOKEN is inactive; create a Cloudflare API token with Workers edit permissions")
fi

# GitHub Actions secrets required by release.yml (TERMUX_TOKEN falls back to WINGET_TOKEN when unset)
required=(COSIGN_PRIVATE_KEY COSIGN_PASSWORD REPO_GPG_KEY APK_RSA_KEY HOMEBREW_TAP_KEY SCOOP_BUCKET_KEY AUR_KEY WINGET_TOKEN CHOCOLATEY_API_KEY
  PYPI_API_TOKEN CLOUDFLARE_API_TOKEN)
optional=(REPO_GPG_PASSPHRASE TERMUX_TOKEN SKILLS_INDEX_TOKEN)
for name in "${required[@]}" "${optional[@]}"; do
  if [ -n "${!name:-}" ]; then
    if $dry; then
      would "set GitHub secret $name on $repo"
    else
      printf '%s' "${!name}" | gh secret set "$name" -R "$repo"
    fi
  elif [[ " ${planned[*]-} " == *" $name "* ]]; then
    would "set GitHub secret $name on $repo to the generated value"
  elif [[ " ${required[*]} " == *" $name "* ]]; then
    case "$name" in
      WINGET_TOKEN) left+=("add WINGET_TOKEN to .env: classic GitHub token with public_repo scope from an account that can push to $owner/winget-pkgs (for microsoft/winget-pkgs PRs)") ;;
      PYPI_API_TOKEN) left+=("add PYPI_API_TOKEN to .env: PyPI API token from https://pypi.org/manage/account/token/ (for icebath-server)") ;;
      CHOCOLATEY_API_KEY) left+=("add CHOCOLATEY_API_KEY to .env: API key from https://community.chocolatey.org/account") ;;
      CLOUDFLARE_API_TOKEN) left+=("add CLOUDFLARE_API_TOKEN to .env: Cloudflare API token with Workers edit permissions (for icebath.app)") ;;
      *) left+=("add $name to .env") ;;
    esac
  fi
done

# Check GHCR package visibility (requires read:packages scope; 404 means unpublished)
for image in icebath icebath-sandbox; do
  if visibility=$(gh api "orgs/$owner/packages/container/$image" -q .visibility 2> "$work/gh.err"); then
    if [ "$visibility" != public ]; then
      left+=("set ghcr.io/$owner/$image visibility to public: https://github.com/orgs/$owner/packages/container/$image/settings -> Danger Zone -> Change visibility")
    fi
  elif grep -qF 'HTTP 404' "$work/gh.err"; then
    echo "setup: ghcr.io/$owner/$image will be created private on the first release. Make it public in its package settings afterward." >&2
  else
    left+=("grant gh read:packages scope to verify ghcr.io/$owner/$image visibility: gh auth refresh -h github.com -s read:packages")
  fi
done

if [ ${#written[@]} -gt 0 ]; then
  if $dry; then
    echo "setup: would write public keys to the following files (commit before running make release):"
  else
    echo "setup: wrote public keys to the following files (commit before running make release):"
  fi
  printf '  %s\n' "${written[@]}"
fi
if [ ${#left[@]} -gt 0 ]; then
  echo "setup: remaining manual steps before make release:" >&2
  printf '  %s\n' "${left[@]}" >&2
fi
if $dry; then
  echo "setup: dry run complete, and nothing was changed."
  exit 0
fi
[ ${#left[@]} -eq 0 ] || exit 1
echo "setup: all release secrets configured on $repo"
