# Before Home Assistant's image goes into the container, layer by layer. PROXY
step "Preparing for Home Assistant"
at=/var/lib/home-assistant
for p in zstd apache2; do installed "$p" || install_packages "$p"; done
rm -rf "$at/system.new" "$at/layer"
mkdir -p "$at/system.new"
[ "$(df -Pk "$at" | awk 'NR == 2 { print $4 }')" -gt 6000000 ] || fail "Home Assistant needs 6 GB of free room on the disk of the container"
