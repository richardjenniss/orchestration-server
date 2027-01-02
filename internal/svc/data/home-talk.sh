# talk ACTION runs talk.py in the system of Home Assistant. INPUT
talk() {
  printf '%s' "$INPUT" | unshare -m sh -c 's=/var/lib/home-assistant/system
mount --rbind /dev $s/dev && mount --bind /var/lib/home-assistant/config $s/config && mount --bind /usr/local/lib/home-assistant $s/usr/local/lib/home-assistant || { echo "FAILED the system of Home Assistant can not be opened"; exit 1; }
exec chroot --userspec=homeassistant:homeassistant $s /usr/bin/env -i HOME=/config LANG=C.UTF-8 PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/python3 -P /usr/local/lib/home-assistant/talk.py "$1"' sh "$1"
}
