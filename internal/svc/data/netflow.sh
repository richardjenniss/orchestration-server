# nfcapd from nfdump receives the reports, nfsen-ng shows them, Apache is in front with
# TLS and the sign-in. Runs again for an update or with a new name.
# NAME PROXY, ARCHIVE: that of image/15-nfsen-ng.sh, or empty
at=/usr/local/share/nfsen-ng
data=/var/lib/netflow
step "Installing nfdump, PHP and Apache"
wanted='apache2 nfdump php8.4-cli php8.4-curl php8.4-mbstring php8.4-sqlite3 php8.4-rrd php8.4-inotify libbrotli1 bind9-host'
missing=
for p in $wanted; do installed "$p" || missing=1; done
[ -z "$missing" ] || install_packages $wanted
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
id netflow >/dev/null 2>&1 || useradd --system --user-group --home-dir "$data" --no-create-home --shell /usr/sbin/nologin --comment "NetFlow server" netflow
# Debian's own collector has other folders.
systemctl disable --now nfdump.service nfdump@default.service >/dev/null 2>&1 || :

if [ -n "${ARCHIVE:-}" ]; then
  step "Unpacking nfsen-ng"
  rm -rf "$at.new"; mkdir -p "$at.new"
  tar -xzf "$ARCHIVE" -C "$at.new" --strip-components=1 --no-same-owner || fail "the archive of nfsen-ng is damaged"
  rm -f "$ARCHIVE"
  [ -f "$at.new/backend/app.php" ] && [ -f "$at.new/swoole/openswoole.so" ] || fail "the archive does not hold nfsen-ng"
  chown -R root:root "$at.new"; chmod -R u+rwX,go+rX,go-w "$at.new"
  systemctl stop nfsen-ng.service >/dev/null 2>&1 || :
  rm -rf "$at.old"; [ ! -d "$at" ] || mv "$at" "$at.old"; mv "$at.new" "$at"; rm -rf "$at.old"
fi
[ -f "$at/backend/app.php" ] || fail "nfsen-ng is missing"
# Only this program gets OpenSwoole: with it, other PHP programs would behave differently.
put 0644 root:root /etc/nfsen-ng/php.ini <<EOC
extension=$at/swoole/openswoole.so
memory_limit = 512M
EOC
install -d -o netflow -g netflow -m 0750 "$data" "$data/flows" "$data/flows/live" "$data/graphs" "$data/state"
[ -f /etc/nfsen-ng/limits ] || printf 'DAYS=30\nGB=20\n' | put 0644 root:root /etc/nfsen-ng/limits
[ -f /etc/nfsen-ng/names ] || put 0644 root:root /etc/nfsen-ng/names </dev/null

step "Setting up the collector"
# Every machine that reports gets a folder of its own, called like its address.
put 0644 root:root /etc/systemd/system/nfcapd.service <<EOC
[Unit]
Description=Receives NetFlow and IPFIX
After=network.target

[Service]
User=netflow
Group=netflow
UMask=0027
# File names have the time in them, which must not jump in spring and autumn.
Environment=TZ=UTC
ExecStart=/usr/bin/nfcapd -M $data/flows/live -z=lz4 -S 1 -p 9995 -t 300
Restart=always
RestartSec=3
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
EOC
put 0755 root:root /usr/local/sbin/netflow-sources <<'EOC'
#!/bin/sh
# Tells nfsen-ng which machines report and what they are called. Runs every minute.
set -eu
data=/var/lib/netflow
list=
for d in "$data"/flows/live/*/; do
  id=$(basename "$d")
  case $id in '*'|*[!0-9a-fA-F.:-]*) continue ;; esac
  name=$(awk -v a="$(echo "$id" | tr - .)" '$1 == a { print $2; exit }' /etc/nfsen-ng/names)
  list="$list${list:+,}$id${name:+:$name}"
done
if [ -z "$list" ]; then # it insists on a source
  mkdir -p "$data/flows/live/none"
  list="none:No-machine-reports-yet"
else
  rmdir "$data/flows/live/none" 2>/dev/null || :
fi
. /etc/nfsen-ng/limits
new=$(cat <<EOF
TZ=UTC
NFCAPD_TZ=UTC
NFSEN_SOURCES=$list
NFSEN_PORTS=22,53,80,443,445,3389
NFSEN_NFDUMP_BINARY=/usr/bin/nfdump
NFSEN_NFDUMP_PROFILES=$data/flows
NFSEN_RRD_PATH=$data/graphs
NFSEN_STATE_DIR=$data/state
NFSEN_TOPN_RETENTION_DAYS=$DAYS
NFSEN_IPINFO_URL=http://127.0.0.1:9/{ip}
NFSEN_LOG_LEVEL=warning
EOF
)
if [ "$new" != "$(cat /etc/nfsen-ng/env 2>/dev/null)" ]; then
  echo "$new" > /etc/nfsen-ng/env.new; mv /etc/nfsen-ng/env.new /etc/nfsen-ng/env
  systemctl restart nfsen-ng.service
fi
EOC
put 0755 root:root /usr/local/sbin/netflow-clean <<'EOC'
#!/bin/sh
# Deletes reports that are too old, and the oldest ones when they take too much space.
set -eu
. /etc/nfsen-ng/limits
cd /var/lib/netflow/flows/live
find . -type f -name 'nfcapd.2*' -mmin +$((DAYS * 1440)) -delete
find . -type f -name 'nfcapd.2*' -printf '%T@ %s %p\n' | sort -rn | awk -v max="$((GB * 1073741824))" '{ n += $2; if (n > max) { sub(/^[^ ]+ [^ ]+ /, ""); print } }' | while read -r f; do rm -f -- "$f"; done
find . -mindepth 2 -type d -empty -mtime +1 -delete
# A machine that has nothing left here is forgotten.
find . -mindepth 1 -maxdepth 1 -type d -mtime +"$DAYS" | while read -r d; do [ -n "$(find "$d" -type f -name 'nfcapd.2*' -print -quit)" ] || rm -rf -- "$d"; done
EOC
for x in 'sources|Names of the machines that report|30s|1min' 'clean|Old reports|10min|1h'; do
  IFS='|' read -r n what boot every <<EOC
$x
EOC
  printf '[Unit]\nDescription=%s\n\n[Service]\nType=oneshot\nExecStart=/usr/local/sbin/netflow-%s\n' "$what" "$n" | put 0644 root:root "/etc/systemd/system/netflow-$n.service"
  printf '[Unit]\nDescription=%s\n\n[Timer]\nOnBootSec=%s\nOnUnitActiveSec=%s\nAccuracySec=5s\n\n[Install]\nWantedBy=timers.target\n' "$what" "$boot" "$every" | put 0644 root:root "/etc/systemd/system/netflow-$n.timer"
done
put 0644 root:root /etc/systemd/system/nfsen-ng.service <<EOC
[Unit]
Description=Web page for NetFlow
After=network.target nfcapd.service

[Service]
User=netflow
Group=netflow
UMask=0027
EnvironmentFile=/etc/nfsen-ng/env
Environment=PHP_INI_SCAN_DIR=/etc/php/8.4/cli/conf.d:/etc/nfsen-ng
WorkingDirectory=$data
ExecStart=/usr/bin/php8.4 $at/backend/app.php
Restart=always
RestartSec=3
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
EOC

step "Setting up the web server"
[ -f /etc/apache2/netflow-access.conf ] || echo 'Require all denied' | put 0640 root:root /etc/apache2/netflow-access.conf
put 0644 root:root /etc/apache2/sites-available/netflow.conf <<EOC
# Written by the orchestration server.
ServerName $NAME
ServerTokens Prod
ServerSignature Off
TraceEnable Off
# The state of a page is in the address of such a request.
LimitRequestLine 65536
LimitRequestFieldSize 65536
LDAPTrustedGlobalCert CA_BASE64 /etc/ssl/certs/ca-certificates.crt
LDAPVerifyServerCert On
<VirtualHost *:80>
  ServerName $NAME
  Redirect permanent / https://$NAME/
</VirtualHost>
<VirtualHost *:443>
  ServerName $NAME
  DocumentRoot /var/www/netflow
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Protocols h2 http/1.1
  Header always set X-Content-Type-Options nosniff
  Header always set X-Frame-Options DENY
  # The program has no sign-in of its own.
  <Location />
    AuthType Basic
    AuthName "NetFlow"
    Include /etc/apache2/netflow-access.conf
  </Location>
  # Each page gets its news over a request that never ends.
  SetEnv no-gzip 1
  ProxyPreserveHost On
  ProxyRequests Off
  ProxyTimeout 3600
  RequestHeader unset Authorization
  RequestHeader set X-Forwarded-Proto https
  ProxyPass / http://127.0.0.1:9000/ flushpackets=on disablereuse=on
  ErrorLog \${APACHE_LOG_DIR}/netflow-error.log
  CustomLog \${APACHE_LOG_DIR}/netflow-access.log combined
</VirtualHost>
EOC
mkdir -p /var/www/netflow
a2enmod -q ssl headers proxy proxy_http http2 auth_basic authn_file authnz_ldap ldap >/dev/null
a2dissite -q 000-default >/dev/null 2>&1 || :
a2ensite -q netflow >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
systemctl daemon-reload
systemctl enable apache2.service nfcapd.service nfsen-ng.service netflow-sources.timer netflow-clean.timer >/dev/null 2>&1
systemctl restart nfcapd.service || fail "the collector did not start"
rm -f /etc/nfsen-ng/env
/usr/local/sbin/netflow-sources || fail "the web page did not start"
systemctl restart apache2.service netflow-sources.timer netflow-clean.timer || fail "the web server did not start"
echo "VERSION $(sed -n "s/.*const VERSION = 'v\{0,1\}\([^']*\)'.*/\1/p" "$at/backend/common/Config.php")"
