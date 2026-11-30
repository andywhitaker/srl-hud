#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

PKG_NAME="srl-hud"
VERSION="${VERSION:-0.1.0}"
ARCH="${ARCH:-amd64}"
OUT_DEB="dist/${PKG_NAME}_${VERSION}_${ARCH}.deb"

mkdir -p bin dist

echo "==> Building static ${PKG_NAME} (${VERSION}, linux/${ARCH})..."
CGO_ENABLED=0 GOOS=linux GOARCH="${ARCH}" go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o "bin/${PKG_NAME}" \
    ./cmd/srl-hud

chmod 0755 packaging/postinstall.sh

if command -v nfpm >/dev/null 2>&1; then
    echo "==> Packaging ${OUT_DEB} with nfpm..."
    VERSION="${VERSION}" nfpm pkg \
        --config packaging/nfpm.yaml \
        --packager deb \
        --target "${OUT_DEB}"
elif command -v dpkg-deb >/dev/null 2>&1; then
    echo "==> Packaging ${OUT_DEB} with dpkg-deb..."
    STAGE_DIR="$(mktemp -d)"
    trap 'rm -rf "${STAGE_DIR}"' EXIT
    chmod 0755 "${STAGE_DIR}"

    install -d -m 0755 "${STAGE_DIR}/DEBIAN" "${STAGE_DIR}/usr" "${STAGE_DIR}/usr/local" "${STAGE_DIR}/usr/local/bin"
    install -m 0755 "bin/${PKG_NAME}" "${STAGE_DIR}/usr/local/bin/${PKG_NAME}"
    install -m 0755 packaging/postinstall.sh "${STAGE_DIR}/DEBIAN/postinst"

    INSTALLED_SIZE="$(du -sk "${STAGE_DIR}/usr" | awk '{print $1}')"
    cat > "${STAGE_DIR}/DEBIAN/control" <<EOF
Package: ${PKG_NAME}
Version: ${VERSION}
Section: net
Priority: optional
Architecture: ${ARCH}
Installed-Size: ${INSTALLED_SIZE}
Maintainer: Andy Whitaker <32944047+andywhitaker@users.noreply.github.com>
Description: On-box contextual HUD and YANG X-Ray wrapper for Nokia SR Linux sr_cli
 Standalone interactive TUI wrapper around sr_cli providing click-to-inspect
 YANG schema X-Ray, live gNMI leafref previews (interface bindings, routing
 policies, prefix-sets), and a collapsible right-hand contextual HUD panel.
EOF

    dpkg-deb --build --root-owner-group "${STAGE_DIR}" "${OUT_DEB}"
else
    echo "ERROR: neither nfpm nor dpkg-deb found in PATH" >&2
    exit 1
fi

echo "==> Built ${OUT_DEB} ($(du -h "${OUT_DEB}" | awk '{print $1}'))"
if command -v dpkg-deb >/dev/null 2>&1; then
    dpkg-deb -I "${OUT_DEB}"
    dpkg-deb -c "${OUT_DEB}"
fi
