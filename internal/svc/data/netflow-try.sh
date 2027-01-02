# The collector listens, and nothing has stopped.
for u in nfcapd nfsen-ng apache2 netflow-sources.timer netflow-clean.timer; do systemctl is-active -q "$u" || fail "$u does not run in the container"; done
[ -n "$(ss -Hlun 'sport = :9995')" ] || fail "nothing receives the reports"
