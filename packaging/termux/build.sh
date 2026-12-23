TERMUX_PKG_HOMEPAGE=https://icebath.app
TERMUX_PKG_DESCRIPTION="A headless agentic harness and netrunner toolkit"
TERMUX_PKG_LICENSE="MIT"
# The package ships the notices of the third-party code the binary contains beside its own license.
TERMUX_PKG_LICENSE_FILE="LICENSE, THIRD_PARTY_NOTICES"
TERMUX_PKG_MAINTAINER="@lotekrelay"
TERMUX_PKG_VERSION="@VERSION@"
TERMUX_PKG_SRCURL=git+https://github.com/lotekrelay/icebath
TERMUX_PKG_AUTO_UPDATE=true
TERMUX_PKG_DEPENDS="resolv-conf"
TERMUX_PKG_RECOMMENDS="git, termux-api"
TERMUX_PKG_SUGGESTS="termux-services"
TERMUX_PKG_BUILD_IN_SRC=true

termux_step_make() {
	termux_setup_golang

	local commit committed
	commit="$(git -C "$TERMUX_PKG_SRCDIR" rev-parse HEAD)"
	committed="$(git -C "$TERMUX_PKG_SRCDIR" log -1 --format=%cI)"

	# Pass version/commit/timestamp to internal/install.built and disable VCS stamping so builder tree changes do not affect metadata.
	go build \
		-trimpath \
		-buildvcs=false \
		-mod=readonly \
		-modcacherw \
		-tags goolm \
		-ldflags "-s -w \
		-X github.com/lotekrelay/icebath/v2/internal/install.built=icebath-build,v${TERMUX_PKG_VERSION},${commit},${committed}, \
		" \
		-o icebath \
		./cmd/icebath
}

termux_step_make_install() {
	install -Dm700 icebath "$TERMUX_PREFIX/bin/icebath"
}
