#!/usr/bin/env bash
# Builds dist/site and dist/site-packages.txt for icebath.app.
# Requires bash, git, Go, tar, and Docker.
# Environment variables:
#   TAG                  Stable release tag (e.g., v1.4.2)
#   PACKAGES             Directory containing .deb, .rpm, and .apk release files
#   REPO_GPG_KEY_FILE    Armored OpenPGP private key for apt and rpm repos (matches site/public/keys/icebath.asc)
#   REPO_GPG_PASSPHRASE  GPG key passphrase (empty if unencrypted)
#   APK_RSA_KEY_FILE     PEM RSA private key for apk repo (matches site/public/keys/icebath.rsa.pub)
#   GITHUB_TOKEN         Optional GitHub token for skills index rebuild
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

# Pin Debian to match the runtime container image.
debian=debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
alpine=alpine:3.22

fail() {
  echo "$*" >&2
  exit 1
}

tag=${TAG:?TAG is required (e.g., v1.4.2)}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "Invalid TAG $tag: expected a stable release tag like v1.4.2."
version=${tag#v}
packages=$(realpath "${PACKAGES:?PACKAGES directory is required}")
gpg_key=$(realpath "${REPO_GPG_KEY_FILE:?REPO_GPG_KEY_FILE is required}")
apk_key=$(realpath "${APK_RSA_KEY_FILE:?APK_RSA_KEY_FILE is required}")
out=$root/dist/site
list=$root/dist/site-packages.txt
owner="$(id -u):$(id -g)"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

rm -rf "$out" "$list"
mkdir -p "$out"
cp -R site/public/. "$out/"

echo "Copying install scripts for $tag"
git archive --format=tar "$tag" scripts/install.sh scripts/install.ps1 scripts/install.cmd | tar -x -C "$work"
for name in install.sh install.ps1 install.cmd; do
  [ -s "$work/scripts/$name" ] || fail "Empty or missing file: scripts/$name at $tag."
  cp "$work/scripts/$name" "$out/$name"
done
[ "$(head -n 1 "$out/install.sh")" = '#!/bin/sh' ] || fail "scripts/install.sh at $tag must start with #!/bin/sh."

echo "Generating site documents"
ICEBATH_SITE_OUT=$out go run -tags goolm ./site/internal/documents

# Omit signature verification instructions when no release key is bundled.
if [ ! -f "$out/keys/release.pub" ]; then
  grep -q '<!-- signed -->' "$out/index.html" || fail "site/public/index.html missing <!-- signed --> markers."
  awk '/<!-- signed -->/ { skip = 1 } !skip { print } /<!-- \/signed -->/ { skip = 0 }' "$out/index.html" > "$work/index.html"
  mv "$work/index.html" "$out/index.html"
fi

echo "Building images from assets/"
docker run --rm -v "$root/assets:/assets:ro" -v "$out:/out" -e OWNER="$owner" "$debian" bash -euo pipefail -c '
apt-get update -qq
apt-get install -qq -y --no-install-recommends imagemagick webp > /dev/null
im=$(command -v magick || command -v convert)
clean="-strip -define png:exclude-chunk=date,time"
art=/assets/ICE_BATH_BANNER_ART.png
pale=/assets/ICE_BATH_BANNER_TEXT_WHITE.png
black=/assets/ICE_BATH_BANNER_TEXT_BLACK.png
square=/assets/ICE_BATH_SQUARE_LOGO.png
tmp=$(mktemp -d)
"$im" "$art" -resize 1800x $clean "$tmp/art.png"
"$im" "$art" -resize 900x $clean "$tmp/art-900.png"
"$im" "$pale" -fuzz 2% -trim +repage -resize 1200x $clean "$tmp/wordmark-light.png"
"$im" "$black" -fuzz 2% -trim +repage -resize 1200x $clean "$tmp/wordmark-dark.png"
for name in art art-900; do cwebp -quiet -q 80 -alpha_q 90 -m 6 "$tmp/$name.png" -o "/out/$name.webp"; done
for name in wordmark-light wordmark-dark; do cwebp -quiet -q 90 -alpha_q 100 -m 6 "$tmp/$name.png" -o "/out/$name.webp"; done
"$im" -size 256x256 xc:"#05070a" \( "$square" -resize 216x216 \) -gravity center -composite $clean PNG32:/out/icon.png
"$im" -size 180x180 xc:"#05070a" \( "$square" -resize 148x148 \) -gravity center -composite $clean PNG32:/out/apple-touch-icon.png
"$im" /out/icon.png -define icon:auto-resize=48,32,16 /out/favicon.ico
"$im" -size 1200x630 xc:"#05070a" \( "$art" -resize 1200x \) -gravity south -composite \
  \( "$pale" -fuzz 2% -trim +repage -resize 480x \) -gravity northwest -geometry +64+56 -composite $clean PNG24:/out/og.png
chown -R "$OWNER" /out
'

echo "Verifying packages for $tag"
shopt -s nullglob
debs=("$packages"/*.deb)
rpms=("$packages"/*.rpm)
apks=("$packages"/*.apk)
shopt -u nullglob
for arch in amd64 arm64; do
  [ -f "$packages/icebath_${version}_$arch.deb" ] || fail "Missing icebath_${version}_$arch.deb for $tag."
done
for arch in x86_64 aarch64; do
  compgen -G "$packages/icebath-$version-*.$arch.rpm" > /dev/null || fail "Missing icebath-$version-*.$arch.rpm for $tag."
  [ -f "$packages/icebath_${version}_$arch.apk" ] || fail "Missing icebath_${version}_$arch.apk for $tag."
done
# Validate package filenames against worker redirect patterns.
for deb in "${debs[@]}"; do
  [[ $(basename "$deb") =~ ^icebath_${version//./\\.}_(amd64|arm64)\.deb$ ]] || fail "Unexpected deb filename: $(basename "$deb")"
done
for rpm in "${rpms[@]}"; do
  [[ $(basename "$rpm") =~ ^icebath-${version//./\\.}-[0-9]+\.(x86_64|aarch64)\.rpm$ ]] || fail "Unexpected rpm filename: $(basename "$rpm")"
done
for apk in "${apks[@]}"; do
  [[ $(basename "$apk") =~ ^icebath_${version//./\\.}_(x86_64|aarch64)\.apk$ ]] || fail "Unexpected apk filename: $(basename "$apk")"
done

echo "Building apt and rpm repositories"
docker run --rm -v "$out:/out" -v "$packages:/packages:ro" -v "$gpg_key:/key.asc:ro" -v "$root/site/public/keys/icebath.asc:/published.asc:ro" \
  -e OWNER="$owner" -e PASSPHRASE="${REPO_GPG_PASSPHRASE:-}" "$debian" bash -euo pipefail -c '
apt-get update -qq
apt-get install -qq -y --no-install-recommends apt-utils createrepo-c gnupg > /dev/null
export GNUPGHOME=$(mktemp -d)
gpg --batch --quiet --import /key.asc
signer=$(gpg --batch --with-colons --list-secret-keys | awk -F: "/^fpr:/ { print \$10; exit }")
published=$(gpg --batch --with-colons --show-keys /published.asc | awk -F: "/^fpr:/ { print \$10; exit }")
if [ -z "$signer" ] || [ "$signer" != "$published" ]; then
  echo "REPO_GPG_KEY fingerprint ($signer) does not match site/public/keys/icebath.asc ($published)" >&2
  exit 1
fi
mkdir -p /out/apt/pool /out/rpm
cp /packages/*.deb /out/apt/pool/
cp /packages/*.rpm /out/rpm/
cd /out/apt
for arch in amd64 arm64; do
  mkdir -p dists/stable/main/binary-$arch
  apt-ftparchive --arch $arch packages pool > dists/stable/main/binary-$arch/Packages
  grep -q "^Package: icebath$" dists/stable/main/binary-$arch/Packages
  gzip -9nkf dists/stable/main/binary-$arch/Packages
done
apt-ftparchive \
  -o APT::FTPArchive::Release::Origin=icebath \
  -o APT::FTPArchive::Release::Label=icebath \
  -o APT::FTPArchive::Release::Suite=stable \
  -o APT::FTPArchive::Release::Codename=stable \
  -o "APT::FTPArchive::Release::Architectures=amd64 arm64" \
  -o APT::FTPArchive::Release::Components=main \
  -o "APT::FTPArchive::Release::Description=icebath, https://icebath.app" \
  release dists/stable > dists/stable/Release
sign() { gpg --batch --yes --pinentry-mode loopback --passphrase "$PASSPHRASE" --local-user "$signer" "$@"; }
sign --clearsign -o dists/stable/InRelease dists/stable/Release
sign --armor --detach-sign -o dists/stable/Release.gpg dists/stable/Release
createrepo_c --quiet --general-compress-type=gz /out/rpm
sign --armor --detach-sign /out/rpm/repodata/repomd.xml
chown -R "$OWNER" /out
'

echo "Building apk repository"
docker run --rm -v "$out:/out" -v "$packages:/packages:ro" -v "$apk_key:/icebath.rsa:ro" \
  -v "$root/site/public/keys/icebath.rsa.pub:/published.rsa.pub:ro" -e OWNER="$owner" "$alpine" sh -euc '
apk add -q abuild openssl > /dev/null
openssl rsa -in /icebath.rsa -pubout -outform DER -out /tmp/signer.der 2> /dev/null
openssl pkey -pubin -in /published.rsa.pub -outform DER -out /tmp/published.der
if ! cmp -s /tmp/signer.der /tmp/published.der; then
  echo "APK_RSA_KEY does not match site/public/keys/icebath.rsa.pub" >&2
  exit 1
fi
for arch in x86_64 aarch64; do
  mkdir -p /out/apk/$arch
  cp /packages/*_$arch.apk /out/apk/$arch/
  cd /out/apk/$arch
  apk index -q --allow-untrusted -o APKINDEX.tar.gz ./*.apk
  abuild-sign -q -k /icebath.rsa -p icebath.rsa.pub APKINDEX.tar.gz
done
chown -R "$OWNER" /out/apk
'

# Record repository package paths for post-deploy redirect checks.
{
  for deb in "${debs[@]}"; do echo "apt/pool/$(basename "$deb")"; done
  for rpm in "${rpms[@]}"; do echo "rpm/$(basename "$rpm")"; done
  for arch in x86_64 aarch64; do
    tar -xzOf "$out/apk/$arch/APKINDEX.tar.gz" APKINDEX |
      awk -v arch="$arch" '/^P:/ { p = substr($0, 3) } /^V:/ { v = substr($0, 3) } /^$/ { if (p != "") print "apk/" arch "/" p "-" v ".apk"; p = "" }
        END { if (p != "") print "apk/" arch "/" p "-" v ".apk" }'
  done
} > "$list"
while read -r path; do
  case $path in
    apk/*) [[ $path =~ ^apk/(x86_64|aarch64)/icebath-${version//./\\.}(-r[0-9]+)?\.apk$ ]] || fail "Unexpected apk index path: $path" ;;
  esac
done < "$list"
rm -f "$out"/apt/pool/*.deb "$out"/rpm/*.rpm "$out"/apk/*/*.apk

echo "Verifying dist/site outputs"
for name in index.html robots.txt install.sh install.ps1 install.cmd art.webp art-900.webp wordmark-light.webp wordmark-dark.webp \
  icon.png apple-touch-icon.png favicon.ico og.png api/extension-catalog.json \
  api/skills-index.json.gz api/optional-skills.tar.zst oauth/client-metadata.json keys/icebath.asc keys/icebath.gpg keys/icebath.rsa.pub rpm/icebath.repo \
  rpm/repodata/repomd.xml rpm/repodata/repomd.xml.asc apt/dists/stable/InRelease apt/dists/stable/Release.gpg \
  apt/dists/stable/main/binary-amd64/Packages.gz apt/dists/stable/main/binary-arm64/Packages.gz apk/x86_64/APKINDEX.tar.gz \
  apk/aarch64/APKINDEX.tar.gz; do
  [ -s "$out/$name" ] || fail "Missing output: dist/site/$name"
done
large=$(find "$out" -type f -size +25M)
[ -z "$large" ] || fail "Files exceed 25 MiB limit: $large"
find "$out" -type f | wc -l | xargs printf 'dist/site contains %s files\n'
