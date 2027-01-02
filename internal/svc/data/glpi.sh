# GLPI with Apache, PHP and MariaDB. Runs again for an update.
# ARCHIVE: the unpacked name of the release's archive, NAME DOMAIN PROXY, SETUP: the PHP program
at=/usr/share/glpi
step "Installing Apache, PHP and MariaDB"
wanted='apache2 mariadb-server mariadb-client php-cli php-fpm php-apcu php-bcmath php-bz2 php-curl php-gd php-intl php-ldap php-mbstring php-mysql php-xml php-zip'
missing=
for p in $wanted; do installed "$p" || missing=1; done
[ -z "$missing" ] || install_packages $wanted
php=$(php -r 'echo PHP_MAJOR_VERSION, ".", PHP_MINOR_VERSION;')
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
as_web() { setpriv --reuid=www-data --regid=www-data --init-groups -- "$@"; }

step "Setting up the database"
put 0644 root:root /etc/mysql/mariadb.conf.d/90-orchestration.cnf <<'EOF'
[mariadbd]
# Only programs in this container reach the database, over its socket.
skip-networking
innodb_buffer_pool_size = 512M
innodb_flush_method = fsync
EOF
systemctl enable mariadb.service >/dev/null 2>&1
systemctl restart mariadb.service || fail "MariaDB did not start"
# GLPI needs no password for the database: it is recognized by its Linux user.
mariadb <<'EOF' || fail "the database could not be made"
CREATE DATABASE IF NOT EXISTS glpi CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
CREATE USER IF NOT EXISTS 'www-data'@'localhost' IDENTIFIED VIA unix_socket;
GRANT ALL PRIVILEGES ON glpi.* TO 'www-data'@'localhost';
GRANT SELECT ON mysql.time_zone_name TO 'www-data'@'localhost';
EOF
mariadb-tzinfo-to-sql /usr/share/zoneinfo 2>/dev/null | mariadb mysql

if [ -n "${ARCHIVE:-}" ]; then
  step "Unpacking GLPI"
  rm -rf "$at.new"; mkdir -p "$at.new"
  tar -xzf "$ARCHIVE" -C "$at.new" --strip-components=1 --no-same-owner || fail "the archive of GLPI is damaged"
  rm -f "$ARCHIVE"
  [ -f "$at.new/bin/console" ] && [ -d "$at.new/public" ] || fail "the archive does not hold GLPI"
  rm -rf "$at.new/files" "$at.new/config"; mkdir "$at.new/config"
  put 0644 root:root "$at.new/inc/downstream.php" <<'EOF'
<?php
// Written by the orchestration server. Settings and files are kept apart from the program.
define('GLPI_CONFIG_DIR', '/etc/glpi');
define('GLPI_VAR_DIR', '/var/lib/glpi');
define('GLPI_MARKETPLACE_DIR', '/var/lib/glpi/_marketplace');
define('GLPI_LOG_DIR', '/var/log/glpi');
define('GLPI_SYSTEM_CRON', true);
EOF
  chown -R root:root "$at.new"; chmod -R u+rwX,go+rX,go-w "$at.new"
  systemctl stop apache2.service "php$php-fpm.service" glpi-cron.timer >/dev/null 2>&1 || :
  rm -rf "$at.old"; [ ! -d "$at" ] || mv "$at" "$at.old"; mv "$at.new" "$at"
fi
install -d -o www-data -g www-data -m 0750 /etc/glpi /var/lib/glpi /var/log/glpi
for d in _cache _cron _graphs _inventories _locales _lock _marketplace _pictures _plugins _rss _sessions _themes _tmp _uploads; do install -d -o www-data -g www-data -m 0750 "/var/lib/glpi/$d"; done

cat > "/etc/php/$php/mods-available/orchestration.ini" <<'EOF'
; Written by the orchestration server. priority=90
memory_limit = 512M
upload_max_filesize = 100M
post_max_size = 110M
max_execution_time = 300
expose_php = Off
session.cookie_httponly = On
session.cookie_secure = On
session.cookie_samesite = Lax
EOF
phpenmod orchestration

cd "$at"
if [ ! -f /etc/glpi/config_db.php ]; then
  step "Installing GLPI, which takes a few minutes"
  as_web php bin/console database:install --no-interaction --no-telemetry --default-language=en_US --db-host=localhost --db-name=glpi --db-user=www-data --db-password= || { rm -f /etc/glpi/config_db.php; fail "GLPI could not be installed"; }
else
  step "Updating the database of GLPI"
  as_web php bin/console database:update --no-interaction --no-telemetry || fail "the database of GLPI could not be updated"
fi
as_web php bin/console database:enable_timezones --no-interaction >/dev/null || echo "NOTE time zones are not available"

step "Setting up the web server"
put 0644 root:root /etc/apache2/sites-available/glpi.conf <<EOF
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
  DocumentRoot $at/public
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Header always set X-Content-Type-Options nosniff
  <Directory $at/public>
    Options -Indexes
    AllowOverride None
    Require all granted
    CGIPassAuth On
    RewriteEngine On
    RewriteCond %{REQUEST_FILENAME} !-f
    RewriteRule ^ index.php [QSA,L]
  </Directory>
  <FilesMatch "\.php$">
    SetHandler "proxy:unix:/run/php/php$php-fpm.sock|fcgi://localhost/"
  </FilesMatch>
  ErrorLog \${APACHE_LOG_DIR}/glpi-error.log
  CustomLog \${APACHE_LOG_DIR}/glpi-access.log combined
</VirtualHost>
EOF
a2enmod -q ssl rewrite headers proxy_fcgi setenvif >/dev/null
a2dissite -q 000-default >/dev/null 2>&1 || :
a2ensite -q glpi >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
put 0644 root:root /etc/systemd/system/glpi-cron.service <<EOF
[Unit]
Description=Automatic actions of GLPI
After=mariadb.service

[Service]
Type=oneshot
User=www-data
ExecStart=/usr/bin/php $at/front/cron.php
EOF
put 0644 root:root /etc/systemd/system/glpi-cron.timer <<'EOF'
[Unit]
Description=Automatic actions of GLPI

[Timer]
OnBootSec=2min
OnUnitActiveSec=1min

[Install]
WantedBy=timers.target
EOF
put 0644 root:root /etc/logrotate.d/glpi <<'EOF'
/var/log/glpi/*.log {
  weekly
  rotate 8
  size 1M
  compress
  missingok
  notifempty
  su www-data www-data
  create 0640 www-data www-data
}
EOF
systemctl daemon-reload
systemctl enable apache2.service "php$php-fpm.service" glpi-cron.timer >/dev/null 2>&1
systemctl restart "php$php-fpm.service" apache2.service || fail "the web server did not start"
systemctl restart glpi-cron.timer
rm -rf "$at.old"
echo "VERSION $(php -r 'chdir("/usr/share/glpi"); require "vendor/autoload.php"; echo defined("GLPI_VERSION") ? GLPI_VERSION : "";' 2>/dev/null)"
