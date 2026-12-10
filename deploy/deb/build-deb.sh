#!/bin/sh
set -eu

SRC_DIR="${SRC_DIR:-/src}"
ARCH="${ARCH:-arm64}"
DEB_VERSION="${DEB_VERSION:?DEB_VERSION is required}"
BIN_PATH="${BIN_PATH:-${SRC_DIR}/dist/gammu-smsd-go-linux-${ARCH}}"
OUT_DIR="${OUT_DIR:-${SRC_DIR}/dist}"

case "$DEB_VERSION" in
    [0-9]*) ;;
    *)
        echo "error: DEB_VERSION must start with a digit (got: $DEB_VERSION)" >&2
        exit 1
        ;;
esac

if [ ! -f "$BIN_PATH" ]; then
    echo "error: binary not found at $BIN_PATH" >&2
    exit 1
fi

STAGE_DIR="/tmp/gammu-smsd-go-deb.$$"
trap 'rm -rf "$STAGE_DIR"' EXIT INT TERM
rm -rf "$STAGE_DIR"

mkdir -p \
    "$STAGE_DIR/DEBIAN" \
    "$STAGE_DIR/usr/bin" \
    "$STAGE_DIR/usr/lib/systemd/system" \
    "$STAGE_DIR/etc/gammu-smsd-go" \
    "$STAGE_DIR/usr/share/gammu-smsd-go/sql" \
    "$STAGE_DIR/usr/share/doc/gammu-smsd-go"

install -m 0755 "$BIN_PATH" "$STAGE_DIR/usr/bin/gammu-smsd-go"

sed 's|ExecStart=/usr/local/bin/gammu-smsd-go|ExecStart=/usr/bin/gammu-smsd-go|g' \
    "$SRC_DIR/deploy/gammu-smsd-go.service" > "$STAGE_DIR/usr/lib/systemd/system/gammu-smsd-go.service"
chmod 0644 "$STAGE_DIR/usr/lib/systemd/system/gammu-smsd-go.service"

install -m 0644 "$SRC_DIR/config.example.yaml" "$STAGE_DIR/etc/gammu-smsd-go/config.example.yaml"
install -m 0644 "$SRC_DIR/deploy/sql/gammu_mysql.sql" "$STAGE_DIR/usr/share/gammu-smsd-go/sql/gammu_mysql.sql"
install -m 0644 "$SRC_DIR/README.md" "$STAGE_DIR/usr/share/doc/gammu-smsd-go/README.md"

install -m 0755 "$SRC_DIR/deploy/deb/postinst" "$STAGE_DIR/DEBIAN/postinst"
install -m 0755 "$SRC_DIR/deploy/deb/prerm" "$STAGE_DIR/DEBIAN/prerm"
install -m 0755 "$SRC_DIR/deploy/deb/postrm" "$STAGE_DIR/DEBIAN/postrm"

cat <<'EOF' > "$STAGE_DIR/DEBIAN/conffiles"
/etc/gammu-smsd-go/config.example.yaml
EOF
chmod 0644 "$STAGE_DIR/DEBIAN/conffiles"

INSTALLED_SIZE=$(du -sk "$STAGE_DIR/usr" "$STAGE_DIR/etc" | awk '{s+=$1} END {print s}')

cat <<EOF > "$STAGE_DIR/DEBIAN/control"
Package: gammu-smsd-go
Version: ${DEB_VERSION}
Section: comm
Priority: optional
Architecture: ${ARCH}
Installed-Size: ${INSTALLED_SIZE}
Depends: libgammu8t64 (>= 1.42) | libgammu8 (>= 1.42), ca-certificates, passwd
Maintainer: gammu-smsd-go Maintainers <noreply@github.com>
Homepage: https://github.com/luuray/gammu_go
Description: Multi-TTY libgammu SMS gateway daemon and CLI with MySQL & Telegram support
 Linux multi-TTY SMS gateway built with Go and libgammu (CGo).
 Supports concurrent TTY monitoring with hot-plug auto-recovery, UDH multipart
 reassembly, Gammu-compatible MySQL storage with automatic reconnect, dynamic
 SIM ICCID/MSISDN probing and alias routing, Telegram Bot push notifications
 and commands, and a local Unix socket CLI.
EOF
chmod 0644 "$STAGE_DIR/DEBIAN/control"

(
    cd "$STAGE_DIR"
    find usr etc -type f -print0 | sort -z | xargs -0 md5sum > DEBIAN/md5sums
)
chmod 0644 "$STAGE_DIR/DEBIAN/md5sums"

mkdir -p "$OUT_DIR"
OUT_DEB="${OUT_DIR}/gammu-smsd-go_${DEB_VERSION}_${ARCH}.deb"
dpkg-deb --root-owner-group -Zxz --build "$STAGE_DIR" "$OUT_DEB"
echo "Built Debian package: $OUT_DEB"
