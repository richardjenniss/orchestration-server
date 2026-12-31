#!/bin/bash
# Adds our programs and files to the two root file systems, packs them, and
# puts everything into the server's bootable USB image. Needs no loop devices.
. "$(dirname "$0")/common.sh"
VERSION=${VERSION:-$(git -C "$TOP" describe --tags --always --dirty 2>/dev/null || echo dev)}
A=${WORK:?}/assemble; rm -rf "${WORK:?}/assemble"; mkdir -p "$A"

echo "== programs ($VERSION)"
P=github.com/richardjenniss/orchestration-server/internal
(cd "$TOP" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath \
  -ldflags "-s -w -X $P/server.Version=$VERSION -X $P/agent.Version=$VERSION" -o "$A/" ./cmd/...)

rootfs() { # name binary
  local r=$A/$1
  cp -a "$WORK/$1-base" "$r"
  : > "$r/etc/machine-id" # a fresh one is made at every start
  ln -sfn ../run/systemd/resolve/stub-resolv.conf "$r/etc/resolv.conf"
  mkdir -p "$r/usr/local/bin"
  cp -r "$HERE/rootfs-$1/." "$r/"
  chown -R root:root "$r/etc/systemd" "$r/usr/local"
  install -m 755 "$A/$2" "$r/usr/local/bin/$2"
  echo "$VERSION" > "$r/etc/orchestration-version"
  sh "$HERE/rootfs-$1.setup" "$r"
  mkdir -p "$A/$1-boot"
  cp "$r"/boot/vmlinuz-* "$A/$1-boot/vmlinuz"
  cp "$r"/boot/initrd.img-* "$A/$1-boot/initrd.img"
  mksquashfs "$r" "$A/$1-boot/filesystem.squashfs" -comp zstd -Xcompression-level "${ZLEVEL:-19}" \
    -noappend -quiet -no-progress -wildcards -e 'boot/*' 'var/lib/apt/lists/*' 'var/cache/apt/*'
}
echo "== root file systems"
cp "$WORK/server-base/usr/lib/shim/shimx64.efi.signed" "$A/shimx64.efi"
cp "$WORK/server-base/usr/lib/shim/mmx64.efi.signed" "$A/mmx64.efi"
cp "$WORK/server-base/usr/lib/grub/x86_64-efi-signed/grubx64.efi.signed" "$A/grubx64.efi"
rootfs client orch-agent & c=$!
rootfs server orchd & s=$!
wait $c; wait $s

echo "== disk image"
S=$A/sys; mkdir -p "$S/live" "$S/client" "$S/grub"
mv "$A"/server-boot/* "$S/live/"; mv "$A"/client-boot/* "$S/client/"
cp "$HERE/grub.cfg" "$S/grub/grub.cfg"
echo "$VERSION" > "$S/version"
SEC=2048 # sectors per MB
SYS=$(( $(du -sm "$S" | cut -f1) * 106 / 100 + 48 )); EFI=64; DATA=256
mkfs.ext4 -q -L ORCH-SYS -m 0 -O ^has_journal -E root_owner=0:0 -d "$S" "$A/sys.img" "${SYS}M"
mkfs.ext4 -q -L ORCH-DATA -m 1 -E root_owner=0:0 "$A/data.img" "${DATA}M"
truncate -s ${EFI}M "$A/efi.img"; mkfs.vfat -F 32 -s 1 -n ORCH-EFI "$A/efi.img" >/dev/null
mmd -i "$A/efi.img" ::/EFI ::/EFI/BOOT ::/EFI/debian
mcopy -i "$A/efi.img" "$A/shimx64.efi" ::/EFI/BOOT/BOOTX64.EFI
mcopy -i "$A/efi.img" "$A/grubx64.efi" ::/EFI/BOOT/grubx64.efi
mcopy -i "$A/efi.img" "$A/mmx64.efi" ::/EFI/BOOT/mmx64.efi
printf 'search --no-floppy --label ORCH-SYS --set=root\nset prefix=($root)/grub\nconfigfile /grub/grub.cfg\n' > "$A/early.cfg"
mcopy -i "$A/efi.img" "$A/early.cfg" ::/EFI/debian/grub.cfg
grub-mkimage -O i386-pc -o "$A/core.img" -c "$A/early.cfg" -p /grub \
  biosdisk part_gpt ext2 search search_label normal linux configfile echo test all_video gfxterm minicmd

IMG=$OUT/orchestration-server.img
P1=1; P2=2; P3=$((P2+EFI)); P4=$((P3+SYS)); END=$((P4+DATA+1))
rm -f "$IMG"; truncate -s ${END}M "$IMG"
sfdisk -q "$IMG" <<T
label: gpt
start=$((P1*SEC)),size=$SEC,type=21686148-6449-6E6F-744E-656564454649,name=bios
start=$((P2*SEC)),size=$((EFI*SEC)),type=uefi,name=efi
start=$((P3*SEC)),size=$((SYS*SEC)),type=linux,name=system
start=$((P4*SEC)),size=$((DATA*SEC)),type=linux,name=data
T
put() { dd if="$1" of="$IMG" bs=1M seek="$2" conv=notrunc,sparse status=none; }
put "$A/efi.img" $P2; put "$A/sys.img" $P3; put "$A/data.img" $P4
# GRUB for BIOS, as grub-bios-setup would do it: the boot sector and the first
# sector of the core image hold the position of what follows them.
G=/usr/lib/grub/i386-pc
python3 - "$IMG" "$G/boot.img" "$A/core.img" $((P1*SEC)) <<'PY'
import struct, sys
img, lba = sys.argv[1], int(sys.argv[4])
boot, core = (bytearray(open(p, 'rb').read()) for p in sys.argv[2:4])
assert len(boot) == 512 and len(core) <= 1 << 20
struct.pack_into('<Q', boot, 0x5c, lba)
struct.pack_into('<Q', core, 0x1f4, lba + 1)
struct.pack_into('<H', core, 0x1fc, (len(core) + 511) // 512 - 1)
with open(img, 'r+b') as f:
    f.write(boot[:440])  # keep the partition table that follows
    f.seek(lba * 512)
    f.write(core)
PY
ls -l "$IMG" "$S"/live "$S"/client
