#!/bin/bash
# Debian 13 with Kea, BIND, TFTP and NFS, the boot loaders for an installation
# on a local drive, LXC for the services in containers, QEMU for VMs on the server itself, and a browser for the
# server's own screen. Mesa's drivers are left out, because the browser draws
# without them. Of Ceph's tools, only rbd is needed.
. "$(dirname "$0")/common.sh"
mmrootfs "$WORK/server-base" \
  "$BASE,$FIRMWARE,linux-image-amd64,kea-dhcp4-server,bind9,bind9-utils,tftpd-hpa,nfs-kernel-server,whiptail,e2fsprogs,dosfstools,ntfs-3g,openssl,samba,qemu-utils,lvm2,thin-provisioning-tools,ceph-common,systemd-zram-generator,chrony,nut-server,nut-client,nut-snmp,shim-signed,grub-efi-amd64-signed,smartmontools,clamav-freshclam,fwupd,grub-pc-bin,grub2-common,efibootmgr,squashfs-tools,xz-utils,lxc,lxcfs,apparmor,cage,chromium,seatd,fonts-open-sans,fonts-dejavu-mono,clamav-daemon,cryptsetup-bin,partclone,nvme-cli,zstd,cups,cups-client,cups-filters,printer-driver-foo2zjs,printer-driver-hpcups,printer-driver-brlaser,printer-driver-splix,usb-modeswitch,usb-modeswitch-data,mtr-tiny,nftables,modemmanager,qemu-system-x86,qemu-block-extra,ovmf,seabios,swtpm,swtpm-tools,genisoimage" \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libLLVM*' \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libgallium*' \
  --dpkgopt='path-exclude=/usr/lib/x86_64-linux-gnu/libz3*' \
  --dpkgopt='path-exclude=/usr/bin/radosgw-admin' \
  --dpkgopt='path-exclude=/usr/bin/ceph-dencoder' \
  --dpkgopt='path-exclude=/usr/bin/qemu-system-i386'
