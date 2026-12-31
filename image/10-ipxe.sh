#!/bin/bash
# Builds iPXE from the Debian source package with our script embedded, and
# wraps it in a USB image that starts on both BIOS and UEFI machines.
. "$(dirname "$0")/common.sh"
VER=1.21.1+git20250501.dad20602+dfsg
SHA=d11c3fdca632eef46f877be0a0e059b2a6b25febbd51e632192260384871dc7c
B=$WORK/ipxe; mkdir -p "$B"; cd "$B"
if [ ! -f src.tar.xz ]; then
  curl -fsSL --retry 5 -o src.tmp "https://deb.debian.org/debian/pool/main/i/ipxe/ipxe_$VER.orig.tar.xz"
  mv src.tmp src.tar.xz
fi
echo "$SHA  src.tar.xz" | sha256sum -c -
[ -d src ] || { mkdir -p x && tar xf src.tar.xz -C x --strip-components=1 && mv x/src src; }
cp "$HERE/ipxe/embed.ipxe" src/embed.ipxe
make -C src -j"$(nproc)" NO_WERROR=1 EMBED=embed.ipxe bin/ipxe.lkrn bin-x86_64-efi/ipxe.efi >make.log 2>&1 \
  || { tail -30 make.log; exit 1; }

# One 64 MB FAT partition in an MBR disk: syslinux for BIOS, removable path for UEFI.
IMG=$OUT/orchestration-client-ipxe.img
START=2048; SECT=131072
rm -f "$IMG"; truncate -s $(( (START+SECT)*512 )) "$IMG"
echo "start=$START,size=$SECT,type=ef,bootable" | sfdisk -q "$IMG"
rm -f part.fat; truncate -s $((SECT*512)) part.fat
mkfs.vfat -F 32 -s 1 -h $START -n ORCH-IPXE part.fat >/dev/null
mmd -i part.fat ::/EFI ::/EFI/BOOT
mcopy -i part.fat src/bin-x86_64-efi/ipxe.efi ::/EFI/BOOT/BOOTX64.EFI
mcopy -i part.fat src/bin/ipxe.lkrn ::/ipxe.krn
printf 'DEFAULT ipxe\nPROMPT 0\nTIMEOUT 0\nLABEL ipxe\n  KERNEL ipxe.krn\n' > syslinux.cfg
mcopy -i part.fat syslinux.cfg ::/syslinux.cfg
syslinux --install part.fat
dd if=part.fat of="$IMG" bs=512 seek=$START conv=notrunc status=none
dd if=/usr/lib/syslinux/mbr/mbr.bin of="$IMG" bs=440 count=1 conv=notrunc status=none
ls -l "$IMG"
