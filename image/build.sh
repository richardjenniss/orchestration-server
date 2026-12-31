#!/bin/bash
# Builds both USB images into dist/. Run as root on Debian or Ubuntu; see
# docs/BUILDING.md for the packages it needs.
. "$(dirname "$0")/common.sh"
pids=()
for s in 10-ipxe 20-client-rootfs 30-server-rootfs; do
  "$HERE/$s.sh" > "$WORK/$s.log" 2>&1 & pids+=($!)
done
for p in "${pids[@]}"; do wait "$p" || { tail -n 25 "$WORK"/[123]0-*.log; exit 1; }; done
"$HERE/40-assemble.sh"
