#!/bin/bash
# Prints the state of a Linux machine for finding faults. It changes nothing.
# Programs are listed without their arguments, because those can hold passwords.
export LC_ALL=C.UTF-8 PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export SYSTEMD_COLORS=0 SYSTEMD_PAGER=
have() { command -v "$1" >/dev/null 2>&1; }
t() { have "$1" && timeout -k 1 8 "$@" 2>&1; }
val() { [ -r "$1" ] && tr -d '\0' <"$1" 2>/dev/null; }
# first or last says which lines the short version keeps, and how many
sec() { echo; echo "@@ $1 $2 $3"; }
none() { local x; x=$(cat); echo "${x:-None}"; }

sec first 20 "System"
. /etc/os-release 2>/dev/null
echo "System:     ${PRETTY_NAME:-Linux}, kernel $(uname -r)"
echo "Machine:    $(val /sys/class/dmi/id/sys_vendor) $(val /sys/class/dmi/id/product_name), BIOS $(val /sys/class/dmi/id/bios_version) $(val /sys/class/dmi/id/bios_date)"
echo "Started in: $([ -d /sys/firmware/efi ] && echo UEFI || echo BIOS) mode, $(t systemd-detect-virt | grep -vx none || echo not a virtual machine)"
echo "Processor:  $(awk -F': ' '/^model name/ { print $2; exit }' /proc/cpuinfo), $(nproc) threads"
echo "Clock:      $(date '+%Y-%m-%d %H:%M:%S %Z')"
echo "Running:    $(awk '{ d = int($1 / 86400); h = int($1 % 86400 / 3600); m = int($1 % 3600 / 60); print d " d " h " h " m " min" }' /proc/uptime), load $(cut -d' ' -f1-3 /proc/loadavg)"
echo "Started by: $(sed -E 's/((token|key|password|secret|fp)=)[^ ]+/\1.../g' /proc/cmdline)"
[ -e /run/reboot-required ] && echo "A restart is needed to finish updates"

sec first 25 "Memory"
awk '/^(MemTotal|MemFree|MemAvailable|Buffers|Cached|Shmem|AnonPages|Slab|SUnreclaim|KernelStack|PageTables|SwapTotal|SwapFree|Committed_AS|HugePages_Total|Hugetlb|Unaccepted):/ {
  if ($3 == "kB") printf "%-16s %9.0f MB\n", $1, $2 / 1024; else print $1, $2 }' /proc/meminfo
t zramctl --output NAME,DISKSIZE,DATA,COMPR,TOTAL
val /proc/pressure/memory | sed 's/^/Waiting for memory: /'
echo "Files that are kept in memory:"
t df -h -t tmpfs -t devtmpfs -t squashfs -t overlay --output=target,fstype,size,used | awk 'NR == 1 || $4 != "0"'

sec first 13 "Memory by program"
echo "      MB  Number  Program"
ps -eo rss=,comm= | awk '{ n = $2; for (i = 3; i <= NF; i++) n = n " " $i; s[n] += $1; c[n]++ } END { for (n in s) printf "%8.0f  %6d  %s\n", s[n] / 1024, c[n], n }' | sort -rn | head -25

sec last 8 "Programs ended because memory ran out"
if have journalctl; then t journalctl -k -q --no-pager --no-hostname -o short-iso --since -14d -g 'out of memory|oom-kill|oom_reaper' | cut -c1-300 | tail -15 | none; else dmesg 2>/dev/null | grep -i 'out of memory' | tail | none; fi

sec first 8 "Processor time by program"
echo "  Percent  Program"
ps -eo pcpu=,comm= --sort=-pcpu | head -12 | sed 's/^/   /'

sec first 30 "Drives"
t lsblk -o NAME,SIZE,TYPE,FSTYPE,RO,RM,TRAN,MODEL,MOUNTPOINTS || t lsblk

sec first 12 "Space on drives"
t df -hT -x tmpfs -x devtmpfs -x squashfs -x overlay -x efivarfs | none

sec first 12 "Health of the drives"
if have smartctl; then
  for d in $(lsblk -dn -o NAME,TYPE | awk '$2 == "disk" && $1 !~ /^(zram|nbd|loop|ram)/ { print $1 }'); do
    echo "$d: $(t smartctl -n standby -H -A "/dev/$d" | awk -F: '/overall-health|SMART Health Status/ { h = $2 } /STANDBY/ { h = " asleep" } /^Percentage Used|^Media and Data|^Temperature:/ { x = x ", " tolower($1) $2 } /Reallocated_Sector|Current_Pending|Offline_Uncorrect/ { n = split($0, f, " "); x = x ", " f[2] " " f[10] } END { gsub(/  +/, " ", x); print (h ? h : " not known") x }')"
  done | none
else echo "smartctl is not installed"; fi

sec first 30 "Network"
for d in /sys/class/net/*; do
  n=${d##*/}; [ "$n" = lo ] && continue
  drv=$(readlink "$d/device/driver")
  echo "$n: $(val "$d/operstate"), $(val "$d/speed" || echo '?') Mb/s, driver ${drv##*/}, received $(($(val "$d/statistics/rx_bytes") / 1048576)) MB, sent $(($(val "$d/statistics/tx_bytes") / 1048576)) MB, errors $(val "$d/statistics/rx_errors")/$(val "$d/statistics/tx_errors"), dropped $(val "$d/statistics/rx_dropped")/$(val "$d/statistics/tx_dropped")"
done
echo "Addresses:"; t ip -br address
echo "Routes:"; t ip route
echo "DNS:"; f=/run/systemd/resolve/resolv.conf; [ -r $f ] || f=/etc/resolv.conf; grep -E '^(nameserver|search)' $f

sec first 30 "Graphics"
for d in /sys/bus/pci/devices/*; do
  case "$(val "$d/class")" in 0x03*) drv=$(readlink "$d/driver"); drv=${drv##*/}; echo "Chip ${d##*/}: $(val "$d/vendor"):$(val "$d/device"), driver ${drv:-none}" ;; esac
done
echo "Drivers in memory: $(awk '$1 ~ /^(amdgpu|radeon|i915|xe|nouveau|nvidia|ast|mgag200|bochs|virtio_gpu|vfio_pci)$/ { print $1 }' /proc/modules | xargs)"
d=/var/lib/orch-graphics # on a client, what it got from the server
[ -d $d ] && (cd $d && for f in *.squashfs; do [ -e "$f" ] && echo "Loaded from the server: $f, $(stat -c %s "$f") bytes, $(mountpoint -q "${f%.squashfs}" && echo in use || echo not in use)"; done)
for d in /sys/class/drm/card*; do
  n=${d##*/}
  case "$n" in
    *-*) echo "  $n: $(val "$d/status"), $(val "$d/enabled"), best size $(head -1 "$d/modes" 2>/dev/null)" ;;
    *) drv=$(readlink "$d/device/driver"); echo "$n: $(val "$d/device/vendor"):$(val "$d/device/device"), driver ${drv##*/}" ;;
  esac
done | grep -v '^card\*' | none
echo "Picture of the text screen: $(val /proc/fb | tr '\n' ' ') $(val /sys/class/graphics/fb0/virtual_size)"
t journalctl -k -b -q --no-pager -o cat -g 'drm|\bfb0|simpledrm|amdgpu|radeon|i915|nouveau|\bxe\b|firmware' | cut -c1-200 | awk '{ l[NR] = $0 } END { for (i = 1; i <= NR; i++) if (NR <= 60 || i <= 20 || i > NR - 40) print l[i]; else if (i == 21) print "..." }'

sec first 15 "Devices without a driver"
for d in /sys/bus/pci/devices/*; do
  [ -e "$d/driver" ] && continue
  c=$(val "$d/class")
  case "$c" in 0x06*|0x05*|0x08*|0x0b*|0x13*|"") continue ;; esac # parts of the mainboard need none
  echo "${d##*/}: kind $c, maker and device $(val "$d/vendor"):$(val "$d/device")"
done | none

sec first 15 "Failed services"
t systemctl --failed --plain --no-legend | none

sec last 25 "Messages of the orchestration programs"
t journalctl -q --no-pager --no-hostname -o short-iso -n 120 -u 'orch*' | cut -c1-400 | none

sec last 20 "Errors since the start"
t journalctl -b -q --no-pager --no-hostname -o short-iso -p err -n 80 | cut -c1-400 | none

sec last 12 "Warnings of the kernel since the start"
t journalctl -k -b -q --no-pager --no-hostname -o short-iso -p warning -n 80 | cut -c1-300 | none

if [ -d /var/log/apt ]; then
  sec last 8 "Updates"
  grep -hE '^(Start-Date|Commandline|Error)' /var/log/apt/history.log 2>/dev/null | cut -c1-200 | tail -24 | none
  echo "Waiting: $(t apt-get -s -o Debug::NoLocking=1 dist-upgrade | grep -c '^Inst')"
fi
if have coredumpctl; then
  sec last 6 "Programs that crashed"
  t coredumpctl list -q --no-pager --no-legend -n 10 | none
fi
exit 0
