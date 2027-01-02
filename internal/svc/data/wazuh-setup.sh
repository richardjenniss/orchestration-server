# Settings inside of Wazuh. SETUP: the Python program, SETTINGS: what it reads, as JSON
# NAME ADDRESS, HEAP: memory of the indexer in MB
sans="WAZUH_MANAGER_REMOTED_CERT_SANS='$NAME,$ADDRESS'"
cert=/etc/wazuh-manager/certs/remoted.pem
if [ ! -s "$cert" ] || ! openssl x509 -in "$cert" -noout -checkhost "$NAME" | grep -q 'does match' || ! openssl x509 -in "$cert" -noout -checkip "$ADDRESS" | grep -q 'does match'; then
  step "Making the certificate for the agents"
  touch /etc/wazuh-manager/local.env; chmod 0600 /etc/wazuh-manager/local.env
  sed -i '/^WAZUH_MANAGER_REMOTED_CERT_SANS=/d' /etc/wazuh-manager/local.env
  echo "$sans" >> /etc/wazuh-manager/local.env
  systemctl stop wazuh-manager.service
  rm -f "$cert" /etc/wazuh-manager/certs/remoted-key.pem
  /var/wazuh-manager/bin/wazuh-manager-resolve-credentials --install -q || :
  [ -s "$cert" ] || fail "the certificate for the agents could not be made"
  systemctl start wazuh-manager.service || fail "the manager of Wazuh did not start"
fi
heap=/etc/wazuh-indexer/jvm.options.d/orchestration.options
if [ "$(cat $heap 2>/dev/null)" != "$(printf -- '-Xms%sm\n-Xmx%sm' "$HEAP" "$HEAP")" ]; then
  step "Setting the memory of the database"
  printf -- '-Xms%sm\n-Xmx%sm\n' "$HEAP" "$HEAP" | put 0640 root:wazuh-indexer $heap
  systemctl restart wazuh-indexer.service || fail "the indexer of Wazuh did not start"
fi
step "Setting up Wazuh"
put 0600 root:root /root/wazuh-setup.py <<EOF
$SETUP
EOF
printf '%s' "$SETTINGS" | /var/wazuh-manager/framework/python/bin/python3 -I /root/wazuh-setup.py || fail "Wazuh could not be set up"
rm -f /root/wazuh-setup.py
