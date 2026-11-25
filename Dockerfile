# syntax=docker/dockerfile:1
# The image of icebath: one program, whose server is the container's first process. It starts as root, does what an image start needs
# (the account remapped, the volume handed to it, the Docker socket's group, the image's tools), then becomes the account icebath by itself.
#
#   docker build .                          builds the program from this checkout (TIER=full|noextras|core)
#   docker run -p 127.0.0.1:7433:7433 -v icebath:/opt/data -e ICEBATH_UID=$(id -u) -e ICEBATH_GID=$(id -g) <image>
#
# BINARY_SOURCE=release takes the program goreleaser built, at <context>/<os>/<arch>/icebath, as the release does.
ARG BINARY_SOURCE=source

# The program built from the checkout, on the platform of the build for the platform of the image: the flags and tags of the Makefile, cgo
# off as the releases are. The checkout's repository is mounted for the build alone, so Go stamps the version and the commit into the
# program's build info as go build does in a checkout; a context with no repository gives them through VERSION, REVISION and COMMITTED
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build-source
ARG TARGETOS
ARG TARGETARCH
ARG TIER=full
ARG VERSION=
ARG REVISION=
ARG COMMITTED=
WORKDIR /src
RUN --mount=type=bind,source=go.mod,target=go.mod \
    --mount=type=bind,source=go.sum,target=go.sum \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download
RUN --mount=type=bind,target=/src,rw \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build <<'EOF'
set -eu
case "$TIER" in
    full) tags=goolm ;;
    noextras) tags="goolm icebath_noextras" ;;
    core) tags="goolm icebath_core" ;;
    *) echo "TIER is full, noextras or core, not $TIER." >&2; exit 1 ;;
esac
ldflags="-s -w"
if command -v git >/dev/null 2>&1 && git config --global --add safe.directory /src && \
    git -C /src rev-parse --verify --quiet HEAD >/dev/null 2>&1; then
    vcs=true
else
    vcs=false
    stamp=github.com/nickheyer/icebath/internal/install
    [ -z "$VERSION" ] || ldflags="$ldflags -X $stamp.tagged=v${VERSION#v}"
    [ -z "$REVISION" ] || ldflags="$ldflags -X $stamp.revision=$REVISION"
    [ -z "$COMMITTED" ] || ldflags="$ldflags -X $stamp.dated=$COMMITTED"
fi
mkdir -p /out
CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -buildvcs="$vcs" -trimpath -ldflags "$ldflags" -tags "$tags" -o /out/icebath ./cmd/icebath
# What the program was stamped with, for the image's provenance marker
go version -m /out/icebath > /out/buildinfo
version=$(awk '$1 == "mod" { print $3 }' /out/buildinfo)
revision=$(sed -n 's/^[[:space:]]*build[[:space:]]*vcs\.revision=//p' /out/buildinfo)
[ "$version" != "(devel)" ] || version=""
version=${version%+dirty}
printf '%s\n' "${version:-$VERSION}" > /out/version
printf '%s\n' "${revision:-$REVISION}" > /out/revision
printf '%s\n' "$TIER" > /out/tier
EOF

# The program goreleaser built for the platform of the image
FROM scratch AS build-release
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/icebath /out/icebath

FROM build-${BINARY_SOURCE} AS binary

# What the image carries of the package manager's pins, read from its own lock files and checked by their sha256: the archives of the
# programs the package manager installs at the image's first start into the volume's store, with no network, each named by its sha256 in
# /opt/icebath/downloads; and Chromium unpacked as Playwright lays a browser out, its program named in /etc/icebath/chromium-executable-path,
# the one the browser runs in the image
FROM --platform=$BUILDPLATFORM debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS downloads
ARG TARGETARCH
RUN apt-get -o Acquire::Retries=5 update \
    && apt-get -o Acquire::Retries=5 install -y --no-install-recommends ca-certificates curl jq unzip \
    && rm -rf /var/lib/apt/lists/*
COPY internal/packages/runtimes.json /pins/runtimes.json
COPY internal/plugins/defaults/tools/browser/packages/lock.json /pins/browser.json
COPY internal/speech/packages/lock.json /pins/speech.json
COPY internal/plugins/defaults/tools/files/packages/lock.json /pins/files.json
RUN <<'EOF'
set -eu
case "$TARGETARCH" in
    amd64) target=linux-x64 ;;
    arm64) target=linux-arm64 ;;
    *) echo "The image is built for amd64 and arm64, not $TARGETARCH." >&2; exit 1 ;;
esac
# Fetches the pinned artifact of a package for the target into a file and checks it against its sha256; prints the sha256
fetch() {
    artifact=$(jq -ec --arg name "$2" --arg target "$target" '.packages[$name].artifacts | .[$target] // .any' "/pins/$1") || {
        echo "The lock $1 pins no $2 for $target." >&2
        exit 1
    }
    url=$(printf '%s' "$artifact" | jq -er .url)
    sha=$(printf '%s' "$artifact" | jq -er .sha256)
    for try in 1 2 3 4 5; do
        curl -fsSL -o "$3" "$url" && break
        [ "$try" != 5 ] || { echo "$url could not be downloaded." >&2; exit 1; }
        sleep 5
    done
    printf '%s  %s\n' "$sha" "$3" | sha256sum -c - >/dev/null
    printf '%s' "$sha"
}
mkdir -p /opt/icebath/downloads
for pin in runtimes.json:python runtimes.json:uv runtimes.json:node runtimes.json:npm runtimes.json:gh speech.json:ffmpeg \
    files.json:ripgrep; do
    sha=$(fetch "${pin%%:*}" "${pin#*:}" /tmp/artifact)
    mv /tmp/artifact "/opt/icebath/downloads/$sha"
done
version=$(jq -er '.packages.chromium.version' /pins/browser.json)
browser=/opt/icebath/chromium/chromium-${version%%+*}
fetch browser.json chromium /tmp/chromium.zip >/dev/null
mkdir -p "$browser"
unzip -q /tmp/chromium.zip -d "$browser"
rm /tmp/chromium.zip
: > "$browser/INSTALLATION_COMPLETE"
# The program as the package manager finds one in a browser it installed: the first file named chrome or chromium
program=$(find "$browser" -type f \( -name chrome -o -name chromium \) | sort | head -n 1)
[ -n "$program" ] || { echo "The Chromium archive holds no chrome program." >&2; exit 1; }
mkdir -p /etc/icebath
printf '%s\n' "$program" > /etc/icebath/chromium-executable-path
chmod -R a+rX,go-w /opt/icebath /etc/icebath
EOF

FROM debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS runtime
# The agent desktop (TigerVNC's Xvnc and the core of Xfce) is built in, as the published image carries it; 0 builds an image without it
ARG ICEBATH_DESKTOP=1
ARG DEBIAN_FRONTEND=noninteractive
# Tools of the agent's terminal and of the program itself that no package manager of icebath fetches, the libraries Chrome for Testing
# links, fonts its pages render with, and the desktop
RUN <<'EOF'
set -eu
desktop=""
if [ "$ICEBATH_DESKTOP" = 1 ]; then
    desktop="tigervnc-standalone-server xfce4-panel xfwm4 xfdesktop4 xfce4-settings xfce4-terminal dbus dbus-x11 x11-xserver-utils
        x11-utils x11-xkb-utils xauth"
fi
apt-get -o Acquire::Retries=5 update
apt-get -o Acquire::Retries=5 install -y --no-install-recommends \
    ca-certificates curl git openssh-client procps iputils-ping docker-cli xz-utils unzip less tmux passwd tzdata \
    libasound2t64 libatk-bridge2.0-0t64 libatk1.0-0t64 libatspi2.0-0t64 libcairo2 libcups2t64 libdbus-1-3 libdrm2 libgbm1 \
    libglib2.0-0t64 libnspr4 libnss3 libpango-1.0-0 libx11-6 libxcb1 libxcomposite1 libxdamage1 libxext6 libxfixes3 libxkbcommon0 \
    libxrandr2 fonts-liberation fonts-dejavu-core fonts-noto-color-emoji \
    $desktop
rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin /var/log/apt /var/log/dpkg.log /var/cache/ldconfig/aux-cache
EOF

# Chromium's policy that keeps the browser from calling Google's services on its own, where Chrome for Testing and Chromium read it
RUN <<'EOF'
set -eu
policy='{"AIModeSettings":1,"AlternateErrorPagesEnabled":false,"BrowserNetworkTimeQueriesEnabled":false,"BrowserSignin":0,"ChromeVariations":2,"ComponentUpdatesEnabled":false,"DefaultBrowserSettingEnabled":false,"DomainReliabilityAllowed":false,"EnableMediaRouter":false,"GenAILocalFoundationalModelSettings":1,"MetricsReportingEnabled":false,"NetworkPredictionOptions":2,"NewTabPageLocation":"about:blank","PasswordLeakDetectionEnabled":false,"PromotionsEnabled":false,"SafeBrowsingProtectionLevel":0,"SearchSuggestEnabled":false,"SpellCheckServiceEnabled":false,"SpellcheckEnabled":false,"SyncDisabled":true,"TranslateEnabled":false,"UrlKeyedAnonymizedDataCollectionEnabled":false}'
for dir in /etc/opt/chrome_for_testing/policies/managed /etc/chromium/policies/managed; do
    mkdir -p "$dir"
    printf '%s\n' "$policy" > "$dir/icebath.json"
    chmod 0644 "$dir/icebath.json"
done
EOF

# The service account the program becomes, remapped at its start to ICEBATH_UID and ICEBATH_GID, and the data volume it owns
RUN groupadd --gid 10000 icebath \
    && useradd --uid 10000 --gid 10000 --home-dir /opt/data --no-create-home --shell /bin/bash icebath \
    && install -d -o 10000 -g 10000 -m 0700 /opt/data

# The image's settings, seeded into the volume at the first start where it has none: a derived image adds or replaces files here
COPY --chmod=0644 <<'EOF' /opt/icebath/defaults/config.yaml
# Settings every profile shares, as the icebath image starts them. A port published to a container reaches only an address of its network,
# so the server answers on every address inside the container, and only the ports a person publishes reach it.
server:
  address: 0.0.0.0:7433
EOF

# A login shell's /etc/profile drops the folder the package manager links programs into under --user
COPY --chmod=0644 <<'EOF' /etc/profile.d/icebath.sh
case ":$PATH:" in
    *:/opt/data/.local/bin:*) ;;
    *) PATH="$PATH:/opt/data/.local/bin" ;;
esac
export PATH
EOF

COPY --from=downloads /opt/icebath/ /opt/icebath/
COPY --from=downloads /etc/icebath/chromium-executable-path /etc/icebath/chromium-executable-path

# The program, and the marker of the image that names it: how an update and an uninstall know this icebath came in an image. The release
# gives the version and the commit; a build from the checkout gives what Go stamped into the program
ARG IMAGE=ghcr.io/nickheyer/icebath
ARG VERSION=
ARG REVISION=
ARG TIER=full
RUN --mount=type=bind,from=binary,source=/out,target=/tmp/build <<'EOF'
set -eu
install -m 0755 /tmp/build/icebath /usr/local/bin/icebath
version=${VERSION#v}
[ -n "$version" ] || version=$(cat /tmp/build/version 2>/dev/null || true)
version=${version#v}
revision=$REVISION
[ -n "$revision" ] || revision=$(cat /tmp/build/revision 2>/dev/null || true)
tier=$(cat /tmp/build/tier 2>/dev/null || printf '%s' "$TIER")
for value in "$IMAGE" "$version" "$revision" "$tier"; do
    case "$value" in
        *[!0-9A-Za-z./:+_-]*) echo "The image's provenance can't hold $value." >&2; exit 1 ;;
    esac
done
mkdir -p /etc/icebath
printf '{"schema": 1, "image": "%s", "version": "%s", "revision": "%s", "manager": "docker", "program": "/usr/local/bin/icebath", "tier": "%s"}\n' \
    "$IMAGE" "$version" "$revision" "$tier" > /etc/icebath/image-provenance.json
chmod 0444 /etc/icebath/image-provenance.json
EOF

ARG CREATED=
LABEL org.opencontainers.image.title="icebath" \
      org.opencontainers.image.description="A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall" \
      org.opencontainers.image.url="https://icebath.app" \
      org.opencontainers.image.documentation="https://icebath.app" \
      org.opencontainers.image.source="https://github.com/nickheyer/icebath" \
      org.opencontainers.image.vendor="Nicholas W. Heyer" \
      org.opencontainers.image.authors="Nicholas W. Heyer" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}"

ENV ICEBATH_HOME=/opt/data \
    XDG_RUNTIME_DIR=/tmp/icebath-runtime \
    ICEBATH_DOWNLOADS=/opt/icebath/downloads \
    LANG=C.UTF-8 \
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/opt/data/.local/bin
WORKDIR /opt/data
VOLUME ["/opt/data"]
# The server and the HTTP API
EXPOSE 7433
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:7433/healthz"]
ENTRYPOINT ["/usr/local/bin/icebath"]
CMD ["server"]
