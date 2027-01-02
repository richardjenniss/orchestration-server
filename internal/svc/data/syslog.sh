# rsyslog receives the logs of other machines and keeps a file for each of them and
# each day. Debian has it installed already. Runs again for an update. PROXY
step "Installing the syslog server"
installed rsyslog-openssl && installed rsyslog-relp || install_packages rsyslog-openssl rsyslog-relp
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
install -d -o root -g adm -m 0750 /var/log/remote /var/log/wazuh-feed
put 0755 root:root /usr/local/sbin/syslog-clean <<'EOC'
#!/bin/sh
# Packs the logs of earlier days, and deletes what is too old. When all of it takes too
# much space, the oldest days go first. Runs every 5 minutes.
set -eu
. /etc/orchestration-syslog
cd /var/log/remote
today=$(date -u +%F)
# A message from just before midnight may still be on its way, so wait half an hour.
if [ "$(date -u +%H%M)" -ge 0030 ]; then
  find . -mindepth 2 -type f -name '*.log' ! -name "$today.log" | while read -r f; do nice gzip -f -- "$f"; done
fi
old=$(date -u -d "$DAYS days ago" +%F)
find . -mindepth 2 -type f | while read -r f; do
  d=$(basename "$f"); d=${d%%.*}
  if [ "$(printf '%s\n%s\n' "$d" "$old" | sort | head -n 1)" = "$d" ] && [ "$d" != "$old" ]; then rm -f -- "$f"; fi
done
# The name of the file is its day.
find . -mindepth 2 -type f -printf '%f %b %p\n' | sort -r | awk -v max="$((GB * 2097152))" '{ n += $2; if (n > max) print $3 }' | while read -r f; do
  # rsyslog still has the one of today open.
  case $f in */"$today.log") : > "$f" ;; *) rm -f -- "$f" ;; esac
done
find . -mindepth 1 -maxdepth 1 -type d -empty -mtime +1 -delete
# What the Wazuh agent reads. It waits while Wazuh is away, so then the file may grow.
cd /var/log/wazuh-feed
for f in syslog.log cef.log; do
  size=$(stat -c %s "$f" 2>/dev/null || echo 0)
  if grep -qs "^status='connected'" /var/ossec/var/run/wazuh-agentd.state; then max=100000000; else max=2000000000; fi
  if [ "$size" -gt $max ]; then
    mv -f "$f" "$f.1"
    systemctl kill -s HUP --kill-whom=main rsyslog.service
  fi
done
EOC
# One service that stays, because a timer would put lines into the log every few minutes,
# and Wazuh would report each of them.
put 0644 root:root /etc/systemd/system/syslog-clean.service <<'EOF'
[Unit]
Description=Packs and deletes old logs of other machines

[Service]
ExecStart=/bin/sh -c 'while :; do /usr/local/sbin/syslog-clean || :; sleep 300; done'
Restart=always
Nice=10

[Install]
WantedBy=multi-user.target
EOF
[ -f /etc/orchestration-syslog ] || printf 'DAYS=90\nGB=40\n' | put 0644 root:root /etc/orchestration-syslog
if [ -d /etc/aide/aide.conf.d ]; then
  printf '!%s\n' /var/log/remote /var/log/wazuh-feed /etc/rsyslog-names.json | put 0644 root:root /etc/aide/aide.conf.d/31_orchestration_syslog
fi
systemctl daemon-reload
systemctl enable syslog-clean.service >/dev/null 2>&1
systemctl restart syslog-clean.service
echo "VERSION $(dpkg-query -W -f='${Version}' rsyslog | sed 's/^[0-9]*://; s/[-+].*//')"
