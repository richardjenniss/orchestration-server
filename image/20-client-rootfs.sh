#!/bin/bash
# Debian 13 with the backports kernel, QEMU and the tools the agent uses.
. "$(dirname "$0")/common.sh"
mmrootfs "$WORK/client-base" \
  "$BASE,$FIRMWARE,linux-image-amd64/trixie-backports,qemu-system-x86,qemu-block-extra,genisoimage,efibootmgr,ntfs-3g,qemu-utils,ovmf,seabios,systemd-zram-generator"
