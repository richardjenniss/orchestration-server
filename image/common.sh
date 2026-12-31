# Shared settings for the image build scripts. Sourced, not executed.
set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
TOP=$(dirname "$HERE")
WORK=${WORK:-$TOP/build}
OUT=${OUT:-$TOP/dist}
MIRROR=${MIRROR:-http://deb.debian.org/debian}
SECMIRROR=${SECMIRROR:-http://deb.debian.org/debian-security}
SUITE=trixie
mkdir -p "$WORK" "$OUT"

# mmrootfs <output directory> <comma separated packages> [extra mmdebstrap args...]
mmrootfs() {
  local out=$1 pkgs=$2; shift 2
  rm -rf "${out:?}" "${out:?}.tmp"
  mmdebstrap --format=directory --variant=minbase --mode="${MMMODE:-root}" --architectures=amd64 \
    --keyring=/usr/share/keyrings/debian-archive-keyring.gpg \
    --aptopt='Acquire::Retries "5"' \
    --dpkgopt='path-exclude=/usr/share/man/*' \
    --dpkgopt='path-exclude=/usr/share/doc/*' \
    --dpkgopt='path-include=/usr/share/doc/*/copyright' \
    --dpkgopt='path-exclude=/usr/share/locale/*' \
    --dpkgopt='path-exclude=/usr/share/info/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/sound/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/media/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/staging/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/iio/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/net/wireless/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/gpu/drm/amd/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/gpu/drm/nouveau/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/gpu/drm/radeon/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/gpu/drm/i915/*' \
    --dpkgopt='path-exclude=/usr/lib/modules/*/kernel/drivers/gpu/drm/xe/*' \
    --include="$pkgs" "$@" \
    "$SUITE" "$out.tmp" \
    "deb $MIRROR $SUITE main non-free-firmware" \
    "deb $MIRROR $SUITE-updates main non-free-firmware" \
    "deb $SECMIRROR $SUITE-security main non-free-firmware" \
    "deb $MIRROR $SUITE-backports main non-free-firmware"
  mv "$out.tmp" "$out"
}

FIRMWARE=firmware-realtek,firmware-bnx2,firmware-bnx2x,firmware-misc-nonfree,firmware-qlogic,firmware-netxen,intel-microcode,amd64-microcode
BASE=systemd,systemd-sysv,systemd-resolved,udev,dbus,kmod,live-boot,live-boot-initramfs-tools,initramfs-tools,busybox,zstd,wget,iproute2,iputils-ping,ethtool,pciutils,usbutils,dmidecode,procps,util-linux,fdisk,less,ca-certificates,nfs-common,cifs-utils
