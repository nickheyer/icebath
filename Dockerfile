# syntax=docker/dockerfile:1
# Entrypoint starts as root to remap UID/GID and configure /opt/data and Docker socket access, then drops privileges to user icebath.
# Build: docker build .
# Run:   docker run -d -p 127.0.0.1:7433:7433 -e ICEBATH_SERVER_ADDRESS=0.0.0.0:7433 -e ICEBATH_SERVER_TOKEN=<password> -v icebath:/opt/data -e ICEBATH_UID=$(id -u) -e ICEBATH_GID=$(id -g) <image>
# Set BINARY_SOURCE=release to copy a prebuilt goreleaser binary from <context>/<os>/<arch>/icebath.
ARG BINARY_SOURCE=source

# Cross-compile from source with CGO disabled. Bind-mount .git for VCS stamping, or pass VERSION, REVISION, and COMMITTED.
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build-source
ARG TARGETOS
ARG TARGETARCH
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
ldflags="-s -w"
if command -v git >/dev/null 2>&1 && git config --global --add safe.directory /src && \
    git -C /src rev-parse --verify --quiet HEAD >/dev/null 2>&1; then
    vcs=true
else
    vcs=false
    # Format for internal/install.built: builder,version,revision,committed, (empty if unset).
    ldflags="$ldflags -X github.com/lotekrelay/icebath/v2/internal/install.built=icebath-build,${VERSION:+v${VERSION#v}},$REVISION,$COMMITTED,"
fi
mkdir -p /out
CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -buildvcs="$vcs" -trimpath -ldflags "$ldflags" -tags goolm -o /out/icebath ./cmd/icebath
# Extract stamped module version and VCS revision for image provenance.
go version -m /out/icebath > /out/buildinfo
version=$(awk '$1 == "mod" { print $3 }' /out/buildinfo)
revision=$(sed -n 's/^[[:space:]]*build[[:space:]]*vcs\.revision=//p' /out/buildinfo)
[ "$version" != "(devel)" ] || version=""
version=${version%+dirty}
printf '%s\n' "${version:-$VERSION}" > /out/version
printf '%s\n' "${revision:-$REVISION}" > /out/revision
EOF

# Prebuilt goreleaser binary for TARGETPLATFORM.
FROM scratch AS build-release
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/icebath /out/icebath

FROM build-${BINARY_SOURCE} AS binary

# Pre-fetch pinned runtime archives into /opt/icebath/downloads/<sha256> and unpack Chromium into /opt/icebath/chromium for offline first-boot setup.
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
    *) echo "unsupported TARGETARCH: $TARGETARCH (expected amd64 or arm64)" >&2; exit 1 ;;
esac
# Download pinned artifact for $target, verify sha256, and print the digest.
fetch() {
    artifact=$(jq -ec --arg name "$2" --arg target "$target" '.packages[$name].artifacts | .[$target] // .any' "/pins/$1") || {
        echo "missing artifact in $1: package=$2 target=$target" >&2
        exit 1
    }
    url=$(printf '%s' "$artifact" | jq -er .url)
    sha=$(printf '%s' "$artifact" | jq -er .sha256)
    for try in 1 2 3 4 5; do
        curl -fsSL -o "$3" "$url" && break
        [ "$try" != 5 ] || { echo "download failed: $url" >&2; exit 1; }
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
# Locate the Chromium binary (first chrome or chromium executable).
program=$(find "$browser" -type f \( -name chrome -o -name chromium \) | sort | head -n 1)
[ -n "$program" ] || { echo "chrome executable not found in Chromium archive" >&2; exit 1; }
mkdir -p /etc/icebath
printf '%s\n' "$program" > /etc/icebath/chromium-executable-path
chmod -R a+rX,go-w /opt/icebath /etc/icebath
EOF

# Native base stage (buildable standalone via --target system) with OS packages, Chromium policy, service user, and default config.
FROM debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS system
# Include TigerVNC and minimal Xfce desktop packages (set ICEBATH_DESKTOP=0 to omit).
ARG ICEBATH_DESKTOP=1
ARG DEBIAN_FRONTEND=noninteractive
# Install the shell tools the agent's commands use, Chrome for Testing shared library dependencies, fonts, and optional Xfce/TigerVNC desktop.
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

# Managed Chromium/Chrome for Testing policy disabling telemetry, sync, and background Google service calls.
RUN <<'EOF'
set -eu
policy='{"AIModeSettings":1,"AlternateErrorPagesEnabled":false,"BrowserNetworkTimeQueriesEnabled":false,"BrowserSignin":0,"ChromeVariations":2,"ComponentUpdatesEnabled":false,"DefaultBrowserSettingEnabled":false,"DomainReliabilityAllowed":false,"EnableMediaRouter":false,"GenAILocalFoundationalModelSettings":1,"MetricsReportingEnabled":false,"NetworkPredictionOptions":2,"NewTabPageLocation":"about:blank","PasswordLeakDetectionEnabled":false,"PromotionsEnabled":false,"SafeBrowsingProtectionLevel":0,"SearchSuggestEnabled":false,"SpellCheckServiceEnabled":false,"SpellcheckEnabled":false,"SyncDisabled":true,"TranslateEnabled":false,"UrlKeyedAnonymizedDataCollectionEnabled":false}'
for dir in /etc/opt/chrome_for_testing/policies/managed /etc/chromium/policies/managed; do
    mkdir -p "$dir"
    printf '%s\n' "$policy" > "$dir/icebath.json"
    chmod 0644 "$dir/icebath.json"
done
EOF

# Service user (remapped to ICEBATH_UID/ICEBATH_GID at container startup) and data directory.
RUN groupadd --gid 10000 icebath \
    && useradd --uid 10000 --gid 10000 --home-dir /opt/data --no-create-home --shell /bin/bash icebath \
    && install -d -o 10000 -g 10000 -m 0700 /opt/data

# Default configuration copied to /opt/data on first boot if missing.
COPY --chmod=0644 <<'EOF' /opt/icebath/defaults/config.yaml
# Bind all interfaces inside the container so Docker port publishing works. The host's publish bindings restrict who reaches it.
server:
  address: 0.0.0.0:7433
EOF

# Ensure login shells preserve /opt/data/.local/bin in PATH after /etc/profile runs.
COPY --chmod=0644 <<'EOF' /etc/profile.d/icebath.sh
case ":$PATH:" in
    *:/opt/data/.local/bin:*) ;;
    *) PATH="$PATH:/opt/data/.local/bin" ;;
esac
export PATH
EOF

FROM system AS runtime
COPY --from=downloads /opt/icebath/ /opt/icebath/
COPY --from=downloads /etc/icebath/chromium-executable-path /etc/icebath/chromium-executable-path

# Install the icebath binary and write image-provenance.json for update/uninstall detection.
ARG IMAGE=ghcr.io/lotekrelay/icebath
ARG VERSION=
ARG REVISION=
RUN --mount=type=bind,from=binary,source=/out,target=/tmp/build <<'EOF'
set -eu
install -m 0755 /tmp/build/icebath /usr/local/bin/icebath
version=${VERSION#v}
[ -n "$version" ] || version=$(cat /tmp/build/version 2>/dev/null || true)
version=${version#v}
revision=$REVISION
[ -n "$revision" ] || revision=$(cat /tmp/build/revision 2>/dev/null || true)
for value in "$IMAGE" "$version" "$revision"; do
    case "$value" in
        *[!0-9A-Za-z./:+_-]*) echo "invalid provenance field value: $value" >&2; exit 1 ;;
    esac
done
mkdir -p /etc/icebath
printf '{"schema": 1, "image": "%s", "version": "%s", "revision": "%s", "manager": "docker", "program": "/usr/local/bin/icebath"}\n' \
    "$IMAGE" "$version" "$revision" > /etc/icebath/image-provenance.json
chmod 0444 /etc/icebath/image-provenance.json
EOF

# The license of icebath and the notices of the third-party code its binary contains.
COPY --chmod=0644 LICENSE THIRD_PARTY_NOTICES /usr/share/licenses/icebath/

ARG CREATED=
LABEL org.opencontainers.image.title="icebath" \
      org.opencontainers.image.description="A headless agentic harness and netrunner toolkit for a deep dive beyond the blackwall" \
      org.opencontainers.image.url="https://icebath.app" \
      org.opencontainers.image.documentation="https://icebath.app" \
      org.opencontainers.image.source="https://github.com/lotekrelay/icebath" \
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
EXPOSE 7433
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:7433/healthz"]
ENTRYPOINT ["/usr/local/bin/icebath"]
