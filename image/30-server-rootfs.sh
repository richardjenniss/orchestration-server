#!/bin/bash
# Debian 13 with Kea, BIND, TFTP and NFS.
. "$(dirname "$0")/common.sh"
mmrootfs "$WORK/server-base" \
  "$BASE,$FIRMWARE,linux-image-amd64,kea-dhcp4-server,bind9,bind9-utils,tftpd-hpa,nfs-kernel-server,whiptail,e2fsprogs,dosfstools,ntfs-3g,openssl,samba,qemu-utils,lvm2,thin-provisioning-tools,shim-signed,grub-efi-amd64-signed,systemd-timesyncd"
