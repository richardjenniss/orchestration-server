# Accounts of the broker, and which topics each may use.
# NAME TLS PLAIN (its port, or empty) USERS RIGHTS DEVICES DEVICE_RIGHTS
step "Setting up the accounts"
d=/etc/mosquitto
printf '%s' "$USERS" | put 0640 root:mosquitto $d/orchestration/users
printf '%s' "$RIGHTS" | put 0640 root:mosquitto $d/orchestration/rights
printf '%s' "$DEVICES" | put 0640 root:mosquitto $d/orchestration/devices
printf '%s' "$DEVICE_RIGHTS" | put 0640 root:mosquitto $d/orchestration/device-rights
new=$({
  cat <<EOC
# Written by the orchestration server. Own settings belong into conf.d.
per_listener_settings true
pid_file /run/mosquitto/mosquitto.pid
persistence true
persistence_location /var/lib/mosquitto/
# A device that never comes back does not fill the disk with what it missed.
persistent_client_expiration 30d
max_queued_messages 1000
log_dest file /var/log/mosquitto/mosquitto.log
log_type error
log_type warning
log_type notice
log_type information
connection_messages true

listener $TLS
certfile /etc/ssl/orchestration/service.crt
keyfile /etc/ssl/orchestration/service.key
tls_version tlsv1.2
allow_anonymous false
password_file $d/orchestration/users
acl_file $d/orchestration/rights
EOC
  [ -z "$PLAIN" ] || cat <<EOC

# For devices that can't do TLS. The accounts of programs don't work here.
listener $PLAIN
allow_anonymous false
password_file $d/orchestration/devices
acl_file $d/orchestration/device-rights
EOC
  printf '\ninclude_dir %s/conf.d\n' "$d"
})
if [ "$new" = "$(cat $d/mosquitto.conf 2>/dev/null)" ] && systemctl is-active -q mosquitto.service; then
  systemctl reload mosquitto.service || fail "the broker did not take the accounts"
else
  printf '%s\n' "$new" | put 0644 root:root $d/mosquitto.conf
  systemctl reset-failed mosquitto.service 2>/dev/null || :
  systemctl restart mosquitto.service || fail "the broker did not start: $(tail -n 1 /var/log/mosquitto/mosquitto.log 2>/dev/null)"
fi
