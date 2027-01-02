# The programs of Zabbix run.
for u in zabbix-server apache2; do systemctl is-active -q "$u" || fail "$u does not run in the container"; done
[ -n "$(ss -Hltn 'sport = :10051')" ] || fail "the Zabbix server is still starting"
