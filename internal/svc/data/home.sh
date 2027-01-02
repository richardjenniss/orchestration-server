# Home Assistant from its official image, without Docker: a unit of systemd runs
# its Python with the image as the root directory. Apache in front does TLS. Runs
# again for an update or with a new name.
# NAME, VERSION: of the image that is waiting in system.new, SIGNIN: orch-signin, or empty
at=/var/lib/home-assistant
sys=$at/system
step "Setting up Home Assistant"
id homeassistant >/dev/null 2>&1 || useradd --system --user-group --home-dir "$at/config" --no-create-home --shell /usr/sbin/nologin --comment "Home Assistant" homeassistant
install -d -o root -g root -m 0755 "$at" /usr/local/lib/home-assistant
install -d -o homeassistant -g homeassistant -m 0750 "$at/config"
install -d -o root -g homeassistant -m 0750 /etc/home-assistant
if [ -d "$at/system.new" ]; then
  new=$at/system.new
  [ -x "$new/usr/local/bin/python3" ] && [ -d "$new/usr/src/homeassistant" ] || fail "the image does not hold Home Assistant"
  # It installs what an integration needs into its own Python, as in the container of its makers.
  for d in $(echo "$new"/usr/local/lib/python3.*/site-packages) "$new/usr/local/bin"; do chown -R homeassistant:homeassistant "$d"; done
  mkdir -p "$new/config" "$new/etc/home-assistant" "$new/usr/local/lib/home-assistant" "$new/usr/local/share/ca-certificates"
  [ -e "$new/usr/local/bin/orch-signin" ] || : > "$new/usr/local/bin/orch-signin"
  for f in resolv.conf hosts hostname; do [ -e "$new/etc/$f" ] || : > "$new/etc/$f"; done
  id=$(id -u homeassistant) gid=$(id -g homeassistant)
  grep -q '^homeassistant:' "$new/etc/passwd" || echo "homeassistant:x:$id:$gid::/config:/bin/sh" >> "$new/etc/passwd"
  grep -q '^homeassistant:' "$new/etc/group" || echo "homeassistant:x:$gid:" >> "$new/etc/group"
  systemctl stop home-assistant.service >/dev/null 2>&1 || :
  rm -rf "$at/system.old"; [ ! -d "$sys" ] || mv "$sys" "$at/system.old"; mv "$new" "$sys"; rm -rf "$at/system.old"
  echo "$VERSION" | put 0644 root:root /etc/home-assistant/version
fi
[ -x "$sys/usr/local/bin/python3" ] || fail "Home Assistant is missing"
if [ -n "${SIGNIN:-}" ]; then install -m 0755 "$SIGNIN" /usr/local/bin/orch-signin; rm -f "$SIGNIN"; fi
if [ ! -f "$at/config/configuration.yaml" ]; then
  for f in automations scripts scenes; do [ -f "$at/config/$f.yaml" ] || : | put 0644 homeassistant:homeassistant "$at/config/$f.yaml"; done
  put 0644 homeassistant:homeassistant "$at/config/configuration.yaml" <<'EOC'
# The orchestration server wrote this file once. It is yours now.

# Loads what Home Assistant usually has. Do not remove.
default_config:

# The sign-in with the accounts of the orchestration server. Do not remove.
homeassistant:
  auth_providers: !include /etc/home-assistant/auth.yaml
orchestration_server:

automation: !include automations.yaml
script: !include scripts.yaml
scene: !include scenes.yaml
EOC
fi
put 0644 root:root /etc/systemd/system/home-assistant.service <<EOC
[Unit]
Description=Home Assistant
After=network-online.target
Wants=network-online.target

[Service]
User=homeassistant
Group=homeassistant
UMask=0027
RootDirectory=$sys
BindPaths=/proc /sys /dev $at/config:/config
BindReadOnlyPaths=/etc/resolv.conf /etc/hosts /etc/hostname /etc/home-assistant /usr/local/lib/home-assistant /usr/local/share/ca-certificates /etc/ssl/certs/ca-certificates.crt /usr/local/bin/orch-signin
TemporaryFileSystem=/run /tmp:mode=1777
WorkingDirectory=/config
Environment=HOME=/config LANG=C.UTF-8 PATH=/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin PYTHONMALLOC=mimalloc
Environment=UV_SYSTEM_PYTHON=true UV_NO_CACHE=true UV_EXTRA_INDEX_URL=https://wheels.home-assistant.io/musllinux-index/ PIP_EXTRA_INDEX_URL=https://wheels.home-assistant.io/musllinux-index/
AmbientCapabilities=CAP_NET_RAW CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
# Its own list of authorities needs the one of this server, too.
ExecStartPre=/usr/local/bin/python3 -P /usr/local/lib/home-assistant/ca.py
ExecStart=/usr/local/bin/python3 -P -m homeassistant --config /config
# This is how it asks for a restart.
SuccessExitStatus=100
Restart=always
RestartSec=3
TimeoutStopSec=240

[Install]
WantedBy=multi-user.target
EOC

step "Setting up the web server"
put 0644 root:root /etc/apache2/sites-available/home-assistant.conf <<EOC
# Written by the orchestration server.
ServerName $NAME
ServerTokens Prod
ServerSignature Off
TraceEnable Off
<VirtualHost *:80>
  ServerName $NAME
  Redirect permanent / https://$NAME/
</VirtualHost>
<VirtualHost *:443>
  ServerName $NAME
  DocumentRoot /var/www/home-assistant
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Protocols h2 http/1.1
  ProxyPreserveHost On
  ProxyRequests Off
  ProxyTimeout 3600
  LimitRequestBody 0
  RequestHeader set X-Forwarded-Proto https
  ProxyPass / http://127.0.0.1:8123/ upgrade=websocket disablereuse=on
  ErrorLog \${APACHE_LOG_DIR}/home-assistant-error.log
  CustomLog \${APACHE_LOG_DIR}/home-assistant-access.log combined
</VirtualHost>
EOC
mkdir -p /var/www/home-assistant
a2enmod -q ssl headers proxy proxy_http http2 >/dev/null
a2dissite -q 000-default >/dev/null 2>&1 || :
a2ensite -q home-assistant >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
# Home Assistant changes these all the time.
if [ -d /etc/aide/aide.conf.d ]; then printf '!%s\n' "$at" | put 0644 root:root /etc/aide/aide.conf.d/31_orchestration_home; fi
systemctl daemon-reload
systemctl enable apache2.service home-assistant.service >/dev/null 2>&1
systemctl restart apache2.service || fail "the web server did not start"
[ ! -f /etc/home-assistant/auth.yaml ] || systemctl restart home-assistant.service || fail "Home Assistant did not start"
echo "VERSION $(cat /etc/home-assistant/version)"
