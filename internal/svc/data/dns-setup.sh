# The settings and names of the DNS server. OPTIONS LOCAL FORWARD REVERSE GLPI SERIAL
conf= names=
new() { # new PATH TEXT : writes it if it differs
  [ ! -f "$1" ] || [ "$(cat "$1")" != "$(printf '%s' "$2")" ] || return 1
  printf '%s' "$2" | put 0644 root:root "$1"
}
zone() { ! new "/var/lib/bind/$1.src" "$2" || { sed "0,/SERIAL/s//$SERIAL/" "/var/lib/bind/$1.src" | put 0644 root:root "/var/lib/bind/$1"; names=1; }; }
zone orch.zone "$FORWARD"
zone orch.rev "$REVERSE"
[ -z "$GLPI" ] || zone orch.glpi "$GLPI"
! new /etc/bind/named.conf.options "$OPTIONS" || conf=1
! new /etc/bind/named.conf.local "$LOCAL" || conf=1
if [ -n "$conf" ]; then
  named-checkconf -z >/dev/null || fail "the settings of the DNS server are not valid"
  systemctl restart named.service || fail "the DNS server did not start"
elif [ -n "$names" ]; then
  rndc reload >/dev/null || systemctl restart named.service || fail "the DNS server did not start"
elif ! systemctl is-active -q named.service; then
  systemctl restart named.service || fail "the DNS server did not start"
fi
