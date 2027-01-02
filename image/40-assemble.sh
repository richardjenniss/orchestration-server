#!/bin/bash
# Adds our programs and files to the two root file systems, packs them, and
# puts everything into the server's ISO image. Needs no loop devices.
. "$(dirname "$0")/common.sh"
VERSION=${VERSION:-$(git -C "$TOP" describe --tags --always --dirty 2>/dev/null || echo dev)}
A=${WORK:?}/assemble; rm -rf "${WORK:?}/assemble"; mkdir -p "$A"

echo "== programs ($VERSION)"
P=github.com/richardjenniss/orchestration-server/internal
(cd "$TOP" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath \
  -ldflags "-s -w -X $P/server.Version=$VERSION -X $P/agent.Version=$VERSION -X $P/winagent.Version=$VERSION" -o "$A/" ./cmd/...)

rootfs() { # name binary
  local r=$A/$1
  cp -a "$WORK/$1-base" "$r"
  : > "$r/etc/machine-id" # a fresh one is made at every start
  ln -sfn ../run/systemd/resolve/stub-resolv.conf "$r/etc/resolv.conf"
  mkdir -p "$r/usr/local/bin"
  cp -r "$HERE/rootfs-$1/." "$r/"
  for d in etc/systemd etc/sysctl.d etc/chromium etc/fonts usr/local; do [ ! -d "$r/$d" ] || chown -R root:root "$r/$d"; done
  install -m 755 "$A/$2" "$r/usr/local/bin/$2"
  echo "$VERSION" > "$r/etc/orchestration-version"
  if [ "$1" = client ]; then install -D -m 644 "$WORK/left-out-drivers" "$r/usr/local/share/orchestration/left-out-drivers"; fi
  if [ "$1" = server ]; then install -D -m 644 "$A/orch-agent.exe" "$r/usr/local/share/orchestration/orch-agent.exe"; fi
  if [ "$1" = server ]; then install -D -m 644 "$A/orch-linuxagent" "$r/usr/local/share/orchestration/orch-linux-agent"; fi
  if [ "$1" = server ]; then install -D -m 644 "$WORK/nfsen-ng/nfsen-ng.tar.gz" "$r/usr/local/share/orchestration/nfsen-ng.tar.gz"; fi
  if [ "$1" = server ]; then install -D -m 644 "$WORK/node-red/node-red.tar.gz" "$r/usr/local/share/orchestration/node-red.tar.gz"; fi
  if [ "$1" = server ]; then mkdir -p "$r/usr/local/share/orchestration/client"; cp "$ADD"/*.squashfs "$r/usr/local/share/orchestration/client/"; fi
  if [ "$1" = server ]; then install -D -m 755 "$A/orch-signin" "$r/usr/local/share/orchestration/orch-signin"; fi
  sh "$HERE/rootfs-$1.setup" "$r"
  mkdir -p "$A/$1-boot"
  cp "$r"/boot/vmlinuz-* "$A/$1-boot/vmlinuz"
  cp "$r"/boot/initrd.img-* "$A/$1-boot/initrd.img"
  mksquashfs "$r" "$A/$1-boot/filesystem.squashfs" -comp zstd -Xcompression-level "${ZLEVEL:-19}" \
    -noappend -quiet -no-progress -wildcards -e 'boot/*' 'var/lib/apt/lists/*' 'var/cache/apt/*'
}
(cd "$TOP" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -buildvcs=false -trimpath \
  -ldflags "-s -w -X $P/winagent.Version=$VERSION" -o "$A/orch-agent.exe" ./cmd/orch-winagent)

echo "== root file systems"
cp "$WORK/server-base/usr/lib/shim/shimx64.efi.signed" "$A/shimx64.efi"
cp "$WORK/server-base/usr/lib/shim/mmx64.efi.signed" "$A/mmx64.efi"
cp "$WORK/server-base/usr/lib/grub/x86_64-efi-signed/gcdx64.efi.signed" "$A/grubx64.efi" # reads /boot/grub/grub.cfg
mkdir -p "$WORK/server-base/srv/tftp"; rm -rf "$WORK/server-base/srv/tftp/ipxe"
cp -r "$WORK/netboot" "$WORK/server-base/srv/tftp/ipxe"
rootfs client orch-agent & c=$!

echo "== remote terminals"
# What clients load only when they need it goes into the server's own system, see
# serveAddition. Servers on a local drive don't copy other files of the ISO.
ADD=$A/additions; mkdir -p "$ADD"
# Only what the client's own system doesn't have. The agent puts it over that,
# and the browser over both. The fonts' settings are in /etc, which is not covered.
extra() { # name of the pack, where its files come from, and what the client has by then
  local p=$A/$1 from=$WORK/$2 has=() b; shift 2
  for b; do
    has+=(--compare-dest="$WORK/$b/usr/")
    [ "$(ls "$from/usr/lib/modules")" = "$(ls "$WORK/$b/usr/lib/modules")" ] || { echo "two different kernels"; exit 1; }
  done
  rsync -a --no-times --checksum --mkpath --prune-empty-dirs --exclude='/share/doc/*/changelog*' "${has[@]}" "$from/usr/" "$p/usr/"
  mkdir -p "$p/usr/share/orchestration"
  chroot "$from" tar -chC /etc fonts | tar -xC "$p/usr/share/orchestration" # as files, because some links are absolute
}
extra remote-desktop client-rdp client-base & r=$!
extra web-page client-web client-rdp client-base & w=$!
wait $r; wait $w
# The graphics drivers are also in packs of their own, which a client loads to
# find out the best size of its monitor.
pack() { # name, then files and folders below /usr/lib
  local g=$A/graphics/$1 x; shift
  for x; do mkdir -p "$g/lib/$(dirname "$x")"; cp -al "$A/remote-desktop/usr/lib/$x" "$g/lib/$x"; done
  mksquashfs "$g" "$ADD/graphics-${g##*/}.squashfs" -comp zstd -Xcompression-level "${ZLEVEL:-19}" -noappend -quiet -no-progress -all-root
}
D=modules/$(ls "$WORK/client-base/usr/lib/modules")/kernel/drivers/gpu/drm
pack intel "$D/i915" "$D/xe" firmware/i915 firmware/xe
pack amd "$D/amd" "$D/radeon" firmware/amdgpu firmware/radeon
for p in remote-desktop web-page; do
  mksquashfs "$A/$p" "$ADD/$p.squashfs" -comp zstd -Xcompression-level "${ZLEVEL:-19}" -noappend -quiet -no-progress -all-root
done

rootfs server orchd & s=$!
wait $c; wait $s

echo "== drivers"
KV=$(echo "$WORK"/client-base/usr/lib/modules/*)
"$(dirname "$0")/check-drivers.sh" "snd_usb_audio snd_hda_intel" "$KV"
"$(dirname "$0")/check-drivers.sh" "i915 xe" "$KV" "$A/graphics/intel"
"$(dirname "$0")/check-drivers.sh" "amdgpu radeon" "$KV" "$A/graphics/amd"

echo "== ISO image"
# The folder name is unique, so that the kernel can't take another drive with
# an older version for its own.
ID=$(sha256sum "$A/server-boot/filesystem.squashfs" | cut -c1-8)
S=$A/sys; mkdir -p "$S/client" "$S/boot/grub"
mv "$A/server-boot" "$S/live-$ID"; mv "$A"/client-boot/* "$S/client/"
sed "s/@ID@/$ID/g" "$HERE/grub.cfg" > "$S/boot/grub/grub.cfg"
echo "$VERSION" > "$S/version"
# An update from an older version copies only these, see clientFiles.
[ "$(cd "$S/client" && echo *)" = "filesystem.squashfs initrd.img vmlinuz" ] || { echo "the folder for clients has other files"; exit 1; }
# A server that is installed on a local drive keeps these two with its system.
cp "$HERE/args.cfg" "$S/live-$ID/"; echo "$VERSION" > "$S/live-$ID/version"
ISO=$OUT/orchestration-server.iso
MARK=/live-$ID/vmlinuz mkiso "$ISO" ORCH-SYS "$S" "$A/shimx64.efi" "$A/grubx64.efi" "$A/mmx64.efi"
# The save area starts 2 GB into the drive, see orch-setup.
[ "$(stat -c %s "$ISO")" -lt $((2000 << 20)) ] || { echo "the ISO reaches into the save area"; exit 1; }
ls -l "$S/live-$ID" "$S/client"
