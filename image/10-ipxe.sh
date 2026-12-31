#!/bin/bash
# Builds iPXE from the Debian source package with our script embedded, and
# wraps it in an ISO image that starts on both BIOS and UEFI machines.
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

D=$B/iso; rm -rf "${B:?}/iso"; mkdir -p "$D/boot/grub"
cp src/bin/ipxe.lkrn "$D/ipxe.lkrn"
printf 'set timeout=0\nmenuentry "Network iPXE drive" {\n  linux16 /ipxe.lkrn\n}\n' > "$D/boot/grub/grub.cfg"
MARK=/ipxe.lkrn mkiso "$OUT/orchestration-client-ipxe.iso" ORCH-IPXE "$D" src/bin-x86_64-efi/ipxe.efi
