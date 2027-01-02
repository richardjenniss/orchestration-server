# Finds lines in the logs, the newest first. FROM TO: times in UTC, such as
# 2027-01-02T17:11:51.064404, IP: only from this address, LEVELS: only these severities,
# TEXT: words, one for each line, MAX, OUT: the file for the result, SECONDS_MAX: no further
# day is begun after that
begun=$(date +%s)
umask 077
: > "$OUT"
cd /var/log/remote
having() { # having WORD... : lines with all of them
  if [ $# = 0 ]; then cat; else w=$1; shift; { grep -aiF -e "$w" || :; } | having "$@"; fi
}
set -f
IFS='
'
set -- $TEXT
unset IFS
set +f
n=0
for day in $(find . -mindepth 2 -type f -path "./${IP:-*}/*" -printf '%f\n' | cut -c1-10 | sort -ru); do
  [ $(($(date +%s) - begun)) -lt "$SECONDS_MAX" ] || { echo "UNTIL $day"; break; }
  case $day in "${FROM%%T*}") ;; *) [ "$(printf '%s\n%s\n' "$day" "${FROM%%T*}" | sort | head -n 1)" != "$day" ] || break ;; esac
  case $day in "${TO%%T*}") ;; *) [ "$(printf '%s\n%s\n' "$day" "${TO%%T*}" | sort | head -n 1)" = "$day" ] || continue ;; esac
  out=$(for f in ./${IP:-*}/$day.log ./${IP:-*}/$day.log.gz; do
    [ -f "$f" ] || continue
    ip=${f#./}
    gzip -cdfq -- "$f" 2>/dev/null | having "$@" | awk -v ip="${ip%%/*}" -v from="$FROM" -v to="$TO" -v levels=" $LEVELS " '
      substr($1, 1, 26) >= from && substr($1, 1, 26) <= to && (levels == "  " || index(levels, " " $2 " ")) { i = index($0, " "); print substr($0, 1, i) ip substr($0, i) }' | tail -n "$MAX" | tac
  done | sort -s -r -k1,1 | head -n $((MAX - n)))
  [ -n "$out" ] || continue
  printf '%s\n' "$out" >> "$OUT"
  n=$((n + $(printf '%s\n' "$out" | wc -l)))
  [ $n -lt "$MAX" ] || break
done
