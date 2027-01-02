# Node-RED with a Node.js of its own, and Apache in front with TLS. Runs again for
# an update or with a new name.
# NAME PROXY, ARCHIVE: that of image/16-node-red.sh, or empty, SIGNIN: orch-signin, or empty
at=/usr/local/lib/node-red
data=/var/lib/node-red
step "Installing Apache"
installed apache2 || install_packages apache2
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
id node-red >/dev/null 2>&1 || useradd --system --user-group --home-dir "$data" --no-create-home --shell /usr/sbin/nologin --comment "Node-RED" node-red

if [ -n "${ARCHIVE:-}" ]; then
  step "Unpacking Node-RED"
  rm -rf "$at.new"; mkdir -p "$at.new"
  tar -xzf "$ARCHIVE" -C "$at.new" --strip-components=1 --no-same-owner || fail "the archive of Node-RED is damaged"
  rm -f "$ARCHIVE"
  [ -x "$at.new/bin/node" ] && [ -f "$at.new/node_modules/node-red/red.js" ] || fail "the archive does not hold Node-RED"
  chown -R root:root "$at.new"; chmod -R u+rwX,go+rX,go-w "$at.new"
  systemctl stop node-red.service >/dev/null 2>&1 || :
  rm -rf "$at.old"; [ ! -d "$at" ] || mv "$at" "$at.old"; mv "$at.new" "$at"; rm -rf "$at.old"
fi
[ -x "$at/bin/node" ] || fail "Node-RED is missing"
# For the palette of the editor, which installs more nodes.
ln -sfn ../node_modules/npm/bin/npm-cli.js "$at/bin/npm"
if [ -n "${SIGNIN:-}" ]; then install -m 0755 "$SIGNIN" /usr/local/bin/orch-signin; rm -f "$SIGNIN"; fi
install -d -o node-red -g node-red -m 0750 "$data"
install -d -o root -g node-red -m 0750 /etc/node-red
# It encrypts the passwords in the flows, and a backup has it, too.
[ -s /etc/node-red/secret ] || { head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' | put 0640 root:node-red /etc/node-red/secret; }
[ -f /etc/node-red/own-settings.js ] || put 0644 root:root /etc/node-red/own-settings.js <<'EOC'
// Own settings of Node-RED, see https://nodered.org/docs/user-guide/runtime/configuration
// This server never changes this file. The sign-in, the addresses and the port can't be changed here.
module.exports = {
};
EOC
[ -f /etc/node-red/env ] || : | put 0600 root:root /etc/node-red/env
put 0644 root:root /etc/systemd/system/node-red.service <<EOC
[Unit]
Description=Node-RED
After=network.target

[Service]
User=node-red
Group=node-red
UMask=0027
WorkingDirectory=$data
# The MQTT broker of this server, for the flows.
EnvironmentFile=/etc/node-red/env
Environment=HOME=$data
Environment=PATH=$at/bin:/usr/local/bin:/usr/bin:/bin
# This has the certificate authority of this server, too.
Environment=NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt
ExecStart=$at/bin/node $at/node_modules/node-red/red.js --userDir $data --settings /etc/node-red/settings.js
Restart=always
RestartSec=5
KillSignal=SIGINT
TimeoutStopSec=45
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
EOC

step "Setting up the web server"
[ -f /etc/apache2/node-red-access.conf ] || echo 'Require all denied' | put 0640 root:root /etc/apache2/node-red-access.conf
put 0644 root:root /etc/apache2/sites-available/node-red.conf <<EOC
# Written by the orchestration server.
ServerName $NAME
ServerTokens Prod
ServerSignature Off
TraceEnable Off
LDAPTrustedGlobalCert CA_BASE64 /etc/ssl/certs/ca-certificates.crt
LDAPVerifyServerCert On
<VirtualHost *:80>
  ServerName $NAME
  Redirect permanent / https://$NAME/
</VirtualHost>
<VirtualHost *:443>
  ServerName $NAME
  DocumentRoot /var/www/node-red
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Protocols h2 http/1.1
  Header always set X-Content-Type-Options nosniff
  # What the flows offer, such as a dashboard.
  <Location />
    AuthType Basic
    AuthName "Pages of Node-RED"
    Include /etc/apache2/node-red-access.conf
  </Location>
  # The editor has a sign-in of its own.
  <LocationMatch "^/(editor(/.*)?)?$">
    AuthType None
    Require all granted
    Header always set X-Frame-Options SAMEORIGIN
  </LocationMatch>
  RedirectMatch ^/$ /editor/
  RedirectMatch ^/editor$ /editor/
  ProxyPreserveHost On
  ProxyRequests Off
  ProxyTimeout 3600
  RequestHeader set X-Forwarded-Proto https
  ProxyPassMatch ^/$ !
  ProxyPassMatch ^/editor$ !
  ProxyPass / http://127.0.0.1:1880/ upgrade=websocket disablereuse=on
  ErrorLog \${APACHE_LOG_DIR}/node-red-error.log
  CustomLog \${APACHE_LOG_DIR}/node-red-access.log combined
</VirtualHost>
EOC
mkdir -p /var/www/node-red
a2enmod -q ssl headers proxy proxy_http http2 auth_basic authn_file authnz_ldap ldap >/dev/null
a2dissite -q 000-default >/dev/null 2>&1 || :
a2ensite -q node-red >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
systemctl daemon-reload
systemctl enable apache2.service node-red.service >/dev/null 2>&1
systemctl restart apache2.service || fail "the web server did not start"
[ ! -f /etc/node-red/settings.js ] || systemctl restart node-red.service || fail "Node-RED did not start"
echo "VERSION $(sed -n 's/^ *"version": "\(.*\)".*/\1/p' "$at/node_modules/node-red/package.json" | head -n 1)"
