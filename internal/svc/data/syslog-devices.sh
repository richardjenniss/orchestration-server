# Who sent something: address, bytes on the disk, and when the last message came.
cd /var/log/remote
find . -mindepth 2 -maxdepth 2 -type f -size +0 -printf '%h %b %T@\n' | awk '{ b[$1] += $2 * 512; if ($3 > t[$1]) t[$1] = $3 } END { for (d in b) printf "DEV %s %d %d\n", substr(d, 3), b[d], t[d] }'
