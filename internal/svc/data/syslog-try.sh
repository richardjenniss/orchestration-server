# Sends a message over the network to this server itself, and waits for it. SELF
systemctl is-active -q rsyslog.service || fail "rsyslog is not running"
mark="test $(date +%s%N)"
logger --server 127.0.0.1 --port 514 --tcp --tag orchestration --rfc3164 "$mark" || fail "the syslog server does not take messages"
i=0
until grep -qs "$mark" /var/log/remote/127.0.0.1/*.log; do
  i=$((i + 1))
  [ $i -lt 40 ] || fail "a test message did not arrive in the log"
  sleep 0.5
done
rm -rf /var/log/remote/127.0.0.1
systemctl kill -s HUP --kill-whom=main rsyslog.service
