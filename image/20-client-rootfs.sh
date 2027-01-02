#!/bin/bash
# Debian 13 with the backports kernel, QEMU, LXC and the tools the agent uses. The
# excluded files are graphics drivers that stress-ng could test but never does here.
# 25-remote-desktop.sh makes the same with more: [output name] [more packages] [more options...]
. "$(dirname "$0")/common.sh"
LEFT=()
if [ -z "${1:-}" ]; then LEFT=(--customize-hook="'$HERE/left-out-drivers.sh' \"\$1\" '$WORK/left-out-drivers'"); fi
mmrootfs "$WORK/${1:-client-base}" \
  "$BASE,$FIRMWARE,linux-image-amd64/trixie-backports,qemu-system-x86,qemu-block-extra,qemu-utils,ovmf,seabios,swtpm,swtpm-tools,systemd-zram-generator,stress-ng,memtester,smartmontools,genisoimage,efibootmgr,ntfs-3g,cryptsetup-bin,alsa-utils,firmware-sof-signed,firmware-intel-sound,firmware-cirrus,partclone,nvme-cli,clamav-daemon,fwupd,fwupd-signed,udisks2,lxc,lxcfs,apparmor,e2fsprogs,dosfstools,samba,nfs-kernel-server,mtr-tiny,nftables,nut-server,nut-client${2:+,$2}" \
  --dpkgopt='path-include=/usr/lib/modules/*/kernel/sound/*' \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libLLVM*' \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libgallium*' \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libz3*' \
  --dpkgopt='path-exclude=/usr/bin/qemu-system-i386' "${LEFT[@]}" "${@:3}"
