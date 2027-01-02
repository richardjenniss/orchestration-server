#!/bin/bash
# Fails when a kernel module, or one that it needs, is missing in the given
# folders. On a client such a driver would not load, and nothing else tells.
# Usage: check-drivers.sh "module..." folder...
# The first folder has modules.builtin in it.
set -euo pipefail
want=$1; shift
declare -A file have
while IFS= read -r f; do
  m=${f##*/}; m=${m%%.ko*}; file[${m//-/_}]=$f
done < <(find "$@" -name '*.ko*' -type f)
while IFS= read -r f; do
  m=${f##*/}; m=${m%.ko}; have[${m//-/_}]=1
done < "$1/modules.builtin"
complete() {
  local m=${1//-/_} d deps
  [ -z "${have[$m]:-}" ] || return 0
  have[$m]=1
  [ -n "${file[$m]:-}" ] || { echo "The kernel module $m is missing, $2." >&2; exit 1; }
  deps=$(modinfo -F depends "${file[$m]}")
  for d in ${deps//,/ }; do complete "$d" "and $m needs it"; done
}
for m in $want; do complete "$m" "a driver of the clients"; done
