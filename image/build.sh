#!/bin/bash
# Builds both ISO images into dist/. Run as root on Debian or Ubuntu; see
# docs/BUILDING.md for the packages it needs.
. "$(dirname "$0")/common.sh"
pids=()
for s in 10-ipxe 15-nfsen-ng 16-node-red 20-client-rootfs 25-remote-desktop "25-remote-desktop web" 30-server-rootfs; do
  # shellcheck disable=SC2086 # the second word is an argument
  set -- $s
  "$HERE/$1.sh" ${2:+"$2"} > "$WORK/${s/ /-}.log" 2>&1 & pids+=($!)
done
for p in "${pids[@]}"; do wait "$p" || { tail -n 25 "$WORK"/[123]?-*.log; exit 1; }; done
"$HERE/40-assemble.sh"
