#!/bin/sh
# Prepares the firmware of VMs in a root file system. $1 is its directory.
set -eu
r=${1:?}
# VMs with Secure Boot also accept what Microsoft signs with its keys of 2023, as
# new PCs do. Debian's firmware only knows those of 2011, which expired in 2026.
k=$(dirname "$0")/secure-boot ms=77fa9abd-0359-4d32-bd60-28f4e78f784b v=$r/usr/share/OVMF/OVMF_VARS_4M.ms.fd
virt-fw-vars -l ERROR -i "$v" -o "$v.new" --add-kek $ms "$k/MicrosoftCorporationKEK2KCA2023.pem" \
  --add-db $ms "$k/WindowsUEFICA2023.pem" --add-db $ms "$k/MicrosoftUEFICA2023.pem"
mv "$v.new" "$v"
# The firmware of VMs shows no logo, so that people at a client don't see that it is a VM.
"$(dirname "$0")/quiet-firmware.py" "$r/usr/share/OVMF/OVMF_CODE_4M.fd" "$r/usr/share/OVMF/OVMF_CODE_4M.secboot.fd"
