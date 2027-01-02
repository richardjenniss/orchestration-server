# Wazuh: indexer, manager and dashboard on one machine. Runs again for an update.
# REPO_KEY: the key of Wazuh's packages, NAME ADDRESS PROXY, ADMIN_PASSWORD: for a new one
step "Adding the packages of Wazuh"
printf '%s\n' "$REPO_KEY" | put 0644 root:root /usr/share/keyrings/wazuh.asc
# Over HTTP only as far as the server, which goes on with HTTPS.
echo 'deb [arch=amd64 signed-by=/usr/share/keyrings/wazuh.asc] http://packages.wazuh.com/production/5.x/apt/ stable main' | put 0644 root:root /etc/apt/sources.list.d/wazuh.list
lists
version_of() { dpkg-query -W -f='${Version}' "$1" 2>/dev/null | sed 's/-.*//'; }
before=$(version_of wazuh-manager)

# The packages make their own certificates and passwords. Only these are ours.
secret() { # secret FILE : its input becomes the values that a package reads
  mkdir -p "$(dirname "$1")"; put 0600 root:root "$1"
}
if ! installed wazuh-indexer; then
  install -d -m 0750 /etc/wazuh-indexer /etc/wazuh-manager
  printf "WAZUH_INDEXER_ADMIN_PASSWORD='%s'\n" "$ADMIN_PASSWORD" | secret /etc/wazuh-indexer/local.env
  printf "WAZUH_MANAGER_REMOTED_CERT_SANS='%s,%s'\n" "$NAME" "$ADDRESS" | secret /etc/wazuh-manager/local.env
fi

# add PACKAGE UNIT : in this order, because each one takes what it needs to
# know from the one before.
add() {
  step "Installing $1, which takes a few minutes"
  apt --no-install-recommends --allow-change-held-packages install "$1" || fail "$1 could not be installed"
  # Updates of Debian or Ubuntu leave it alone. This script updates all three together.
  apt-mark hold "$1" >/dev/null
  systemctl daemon-reload
  systemctl enable "$2" >/dev/null 2>&1
}
# Its service protects folders of the kernel that are not there in a container,
# and /tmp may not hold programs here (CIS 1.1.2.1), which Java needs.
put 0644 root:root /etc/systemd/system/wazuh-indexer.service.d/container.conf <<'EOF'
[Service]
ReadOnlyPaths=
ReadOnlyPaths=-/etc/os-release -/usr/lib/os-release
Environment=OPENSEARCH_TMPDIR=/var/lib/wazuh-indexer/tmp
ExecStartPre=+/usr/bin/install -d -o wazuh-indexer -g wazuh-indexer -m 0700 /var/lib/wazuh-indexer/tmp
EOF
# On a slow drive, or after a hard stop, the database needs longer than the 3 minutes
# that the package gives it. Nobody would start it again then.
for u in indexer manager; do
  put 0644 root:root /etc/systemd/system/wazuh-$u.service.d/patience.conf <<'EOF'
[Service]
TimeoutStartSec=10min
Restart=on-failure
RestartSec=15
EOF
done
add wazuh-indexer wazuh-indexer.service
# A container may not lock its memory. This server has no swap for it anyway.
sed -ri 's/^#?\s*bootstrap\.memory_lock:.*/bootstrap.memory_lock: false/' /etc/wazuh-indexer/opensearch.yml
systemctl restart wazuh-indexer.service || fail "the indexer of Wazuh did not start"
if [ ! -e /var/lib/wazuh-indexer/.orchestration-security ]; then
  step "Preparing the database"
  i=0
  until /usr/share/wazuh-indexer/bin/indexer-security-init.sh >/tmp/wazuh-init.log 2>&1; do
    i=$((i + 1)); [ $i -lt 30 ] || { tail -n 20 /tmp/wazuh-init.log; fail "the database of Wazuh could not be prepared"; }
    sleep 5
  done
  rm -f /tmp/wazuh-init.log
  : > /var/lib/wazuh-indexer/.orchestration-security
fi
# The value is only for the first start.
sed -i '/^WAZUH_INDEXER_ADMIN_PASSWORD=/d' /etc/wazuh-indexer/local.env
add wazuh-manager wazuh-manager.service
systemctl restart wazuh-manager.service || fail "the manager of Wazuh did not start"
add wazuh-dashboard wazuh-dashboard.service

step "Setting up the web page"
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
usermod -aG ssl-cert wazuh-dashboard
conf=/etc/wazuh-dashboard/opensearch_dashboards.yml
setting() { # setting KEY VALUE
  if grep -Eq "^#?\s*$1:" "$conf"; then sed -ri "s|^#?\s*$1:.*|$1: $2|" "$conf"; else echo "$1: $2" >> "$conf"; fi
}
setting server.host 0.0.0.0
setting server.port 443
setting server.ssl.enabled true
setting server.ssl.certificate /etc/ssl/orchestration/service.crt
setting server.ssl.key /etc/ssl/orchestration/service.key
systemctl restart wazuh-dashboard.service || fail "the web page of Wazuh did not start"

# Files that change all the time are not for the daily integrity check.
if [ -d /etc/aide/aide.conf.d ]; then
  printf '!%s\n' /var/lib/wazuh-indexer /var/lib/wazuh-dashboard /usr/share/wazuh-dashboard/data /usr/share/wazuh-indexer/engine /var/wazuh-manager/queue /var/wazuh-manager/logs /var/wazuh-manager/var /var/wazuh-manager/tmp /var/wazuh-manager/data /var/wazuh-manager/api/configuration /var/log |
    put 0644 root:root /etc/aide/aide.conf.d/31_orchestration_wazuh
fi
now=$(version_of wazuh-manager)
[ "$before" = "$now" ] || echo "NOTE Wazuh ${before:-is new} -> $now"
echo "VERSION $now"
