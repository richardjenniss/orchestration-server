# The settings of the DHCP server. CONFIG
at=/etc/kea/kea-dhcp4.conf
printf '%s' "$CONFIG" | put 0644 root:root $at.test
if ! cmp -s $at.test $at; then
  kea-dhcp4 -t $at.test >/dev/null 2>&1 || fail "the settings of the DHCP server are not valid"
  mv -f $at.test $at
  systemctl try-restart kea-dhcp4-server.service || fail "the DHCP server did not start"
fi
rm -f $at.test
