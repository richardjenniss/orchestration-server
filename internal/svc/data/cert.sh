# The certificate of the service. CERT KEY CA, and GROUP that may read the key
step "Installing the certificate"
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
printf '%s\n' "$CERT" | put 0644 root:root /etc/ssl/orchestration/service.crt
printf '%s\n' "$KEY" | put 0640 root:ssl-cert /etc/ssl/orchestration/service.key
printf '%s\n' "$CA" | put 0644 root:root /usr/local/share/ca-certificates/orchestration.crt
update-ca-certificates >/dev/null
for u in slapd.service apache2.service mosquitto.service; do systemctl try-reload-or-restart "$u" 2>/dev/null || :; done
systemctl try-restart wazuh-dashboard.service 2>/dev/null || :
[ ! -f /etc/rsyslog.d/50-orchestration-server.conf ] || systemctl try-restart rsyslog.service
