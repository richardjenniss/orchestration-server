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
    --dpkgopt='path-include=/usr/lib/modules/*/kernel/drivers/media/cec/core/*' \
    --dpkgopt='path-include=/usr/lib/modules/*/kernel/drivers/media/rc/rc-core.ko*' \
    --dpkgopt='path-include=/usr/lib/modules/*/kernel/drivers/media/mc/*' \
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

# mkiso <output file> <volume label> <directory> <loader.efi> [more files for the EFI folder...]
# Makes an ISO that starts on BIOS and UEFI machines from a disc, and from a
# USB drive that it was written to byte by byte. The directory also has to work
# when a tool copies its files to a FAT32 drive, so the EFI loader is in it too.
# It holds boot/grub/grub.cfg and, at the path in $MARK, a file that GRUB can
# recognize this ISO by.
mkiso() {
  local iso=$1 label=$2 dir=$3 loader=$4 g=/usr/lib/grub/i386-pc t f; shift 4
  t=$(mktemp -d "$WORK/iso.XXXXXX")
  mkdir -p "$dir/EFI/BOOT" "$dir/boot/grub/i386-pc" "$dir/.disk"
  cp "$loader" "$dir/EFI/BOOT/BOOTX64.EFI"
  for f; do cp "$f" "$dir/EFI/BOOT/"; done
  echo "$label ${VERSION:-}" > "$dir/.disk/info"
  cp "$g"/*.mod "$g"/*.lst "$dir/boot/grub/i386-pc/"

  printf 'search --no-floppy --file --set=root %s\nset prefix=($root)/boot/grub\nconfigfile $prefix/grub.cfg\n' "$MARK" > "$t/early.cfg"
  grub-mkimage -O i386-pc-eltorito -o "$dir/boot/grub/i386-pc/eltorito.img" -c "$t/early.cfg" -p /boot/grub \
    biosdisk part_msdos part_gpt iso9660 fat exfat ntfs search search_fs_file normal linux linux16 configfile echo test all_video gfxterm minicmd

  # The same loader in a partition of its own, for UEFI firmware.
  local mb=$(( $(du -smL "$dir/EFI" | cut -f1) + 4 ))
  truncate -s ${mb}M "$t/efi.img"; mkfs.vfat -F 16 -s 1 -n ORCH-EFI "$t/efi.img" >/dev/null
  mcopy -s -i "$t/efi.img" "$dir/EFI" ::/
  mmd -i "$t/efi.img" ::/boot ::/boot/grub
  mcopy -i "$t/efi.img" "$t/early.cfg" ::/boot/grub/grub.cfg

  rm -f "$iso"
  xorriso -as mkisofs -quiet -r -J -joliet-long -iso-level 3 -V "$label" -o "$iso" \
    --grub2-mbr "$g/boot_hybrid.img" -partition_offset 16 --mbr-force-bootable \
    -append_partition 2 0xef "$t/efi.img" \
    -c /boot/boot.cat -b /boot/grub/i386-pc/eltorito.img -no-emul-boot -boot-load-size 4 -boot-info-table --grub2-boot-info \
    -eltorito-alt-boot -e '--interval:appended_partition_2:all::' -no-emul-boot "$dir"
  rm -rf "$t"
  ls -l "$iso"
}
