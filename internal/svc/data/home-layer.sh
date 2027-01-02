# One layer of the image over the others. WHAT
step "$WHAT"
at=/var/lib/home-assistant
l=$at/layer t=$at/system.new
tar -tf "$l" > "$at/list" || fail "a part of the image is damaged"
# A layer deletes what an earlier one brought with such names.
grep -E '(^|/)\.wh\.[^/]+$' "$at/list" | while read -r f; do
  d=$(dirname "$f") n=$(basename "$f")
  case "/$f/" in */../*) continue ;; esac
  if [ "$n" = .wh..wh..opq ]; then
    [ ! -d "$t/$d" ] || find "$t/$d" -mindepth 1 -delete
  else
    rm -rf "${t:?}/$d/${n#.wh.}"
  fi
done || :
tar -xpf "$l" -C "$t" --numeric-owner --exclude='.wh.*' --exclude='dev/*' || fail "the image could not be unpacked"
rm -f "$l" "$at/list"
