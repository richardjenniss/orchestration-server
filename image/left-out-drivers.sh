#!/bin/bash
# Lists the devices that only have a driver in kernel modules which common.sh
# leaves out of the client's system, so that "Search for drivers" can name them.
# mmdebstrap calls this with the new system's directory, while apt still works.
set -euo pipefail
root=$1 out=$2
t=$(mktemp -d "$root/tmp/left-out.XXXXXX"); trap 'rm -rf "$t"' EXIT
kv=$(ls "$root/usr/lib/modules")
cd "$t"
# The modules are in a package of their own since kernel 7.
APT_CONFIG=${MMDEBSTRAP_APT_CONFIG:?} apt-get -qq -o APT::Sandbox::User=root download "linux-modules-$kv"
mkdir x; dpkg-deb --fsys-tarfile ./*.deb | tar -xC x
[ -d x/lib ] || ln -s usr/lib x/lib # where depmod looks
chroot "$root" depmod -b "/tmp/${t##*/}/x" "$kv"
# The same form as modules.alias, without the modules that the client has.
find "$root/usr/lib/modules/$kv" -name '*.ko*' -printf '%f\n' | sed 's/\.ko.*//; y/-/_/' | sort -u > has
awk 'NR == FNR { has[$1]; next } $1 == "alias" && $2 ~ /^(pci|usb):/ && !($3 in has)' has "x/usr/lib/modules/$kv/modules.alias" > list
[ "$(wc -l < list)" -gt 500 ] && grep -q ' iwlwifi$' list && grep -q ' amdgpu$' list || { echo "the list of left out drivers is not complete"; exit 1; }
mv list "$out"; chmod 644 "$out"
