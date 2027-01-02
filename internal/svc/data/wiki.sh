# MediaWiki with Apache, PHP and MariaDB. Runs again after an update or with a new name.
# NAME PROXY, and the files of data/wiki
at=/var/lib/mediawiki
ext=$at/extensions/OrchestrationServer
step "Installing MediaWiki, Apache, PHP and MariaDB"
wanted='apache2 mariadb-server mariadb-client mediawiki php-cli php-fpm php-apcu php-curl php-gd php-gmp php-intl php-ldap php-mbstring php-mysql php-xml php-zip php-wikidiff2 python3-pygments imagemagick librsvg2-bin ghostscript poppler-utils diffutils'
missing=
for p in $wanted; do installed "$p" || missing=1; done
[ -z "$missing" ] || install_packages $wanted
php=$(php -r 'echo PHP_MAJOR_VERSION, ".", PHP_MINOR_VERSION;')
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
as_web() { setpriv --reuid=www-data --regid=www-data --init-groups -- "$@"; }

step "Setting up the database"
put 0644 root:root /etc/mysql/mariadb.conf.d/90-orchestration.cnf <<'EOC'
[mariadbd]
# Only programs in this container reach the database, over its socket.
skip-networking
innodb_buffer_pool_size = 256M
innodb_flush_method = fsync
# MediaWiki expects what MariaDB did before 11.6. Otherwise a change right after another one fails with error 1020.
innodb_snapshot_isolation = OFF
EOC
systemctl enable mariadb.service >/dev/null 2>&1
systemctl restart mariadb.service || fail "MariaDB did not start"
# The wiki needs no password for the database: it is recognized by its Linux user.
mariadb <<'EOC' || fail "the database could not be made"
CREATE DATABASE IF NOT EXISTS wiki CHARACTER SET binary;
CREATE USER IF NOT EXISTS 'www-data'@'localhost' IDENTIFIED VIA unix_socket;
GRANT ALL PRIVILEGES ON wiki.* TO 'www-data'@'localhost';
EOC

cat > "/etc/php/$php/mods-available/orchestration.ini" <<'EOC'
; Written by the orchestration server. priority=90
memory_limit = 512M
upload_max_filesize = 100M
post_max_size = 110M
max_execution_time = 300
expose_php = Off
EOC
phpenmod orchestration

if [ ! -f /etc/mediawiki/keys.json ]; then
  step "Installing MediaWiki"
  rm -f /etc/mediawiki/LocalSettings.php
  new=$(mktemp -d /var/tmp/wiki.XXXXXX); chown www-data:www-data "$new"
  openssl rand -hex 24 > "$new/pw"; chown www-data:www-data "$new/pw"
  # Its own settings are not used. The password is changed right after.
  (cd "$at" && as_web php maintenance/run.php install --confpath "$new" --dbtype mysql --dbserver localhost --dbname wiki --dbuser www-data --dbpass '' --installdbuser www-data --installdbpass '' \
    --server "https://$NAME" --scriptpath /w --lang en --passfile "$new/pw" Intranet Localadmin) || { rm -rf "$new"; fail "MediaWiki could not be installed"; }
  rm -rf "$new"
  printf '{"secret":"%s","upgrade":"%s"}\n' "$(openssl rand -hex 32)" "$(openssl rand -hex 8)" | put 0640 root:www-data /etc/mediawiki/keys.json
fi

step "Setting up MediaWiki"
mkdir -p "$ext/i18n"
printf '%s' "$EXTENSION" | put 0644 root:root "$ext/extension.json"
printf '%s' "$MESSAGES" | put 0644 root:root "$ext/i18n/en.json"
printf '%s' "$DIRECTORY" | put 0644 root:root "$ext/Directory.php"
printf '%s' "$SIGNIN" | put 0644 root:root "$ext/SignIn.php"
printf '%s' "$PAGES" | put 0644 root:root "$ext/pages.php"
printf '%s' "$SETUP" | put 0644 root:root "$ext/setup.php"
printf '%s' "$SYNC" | put 0644 root:root "$ext/sync.php"
printf '%s' "$COPY" | put 0644 root:root "$ext/copy.php"
install -d -o www-data -g www-data -m 0750 /var/lib/orchestration-wiki
[ -f /etc/mediawiki/orchestration.json ] || printf '{"url":"https://%s"}\n' "$NAME" | put 0640 root:www-data /etc/mediawiki/orchestration.json
[ -f /etc/mediawiki/own-settings.php ] || put 0640 root:www-data /etc/mediawiki/own-settings.php <<'EOC'
<?php
// Your own settings of MediaWiki. The orchestration server never changes this file.
EOC
printf '%s' "$SETTINGS" | put 0640 root:www-data /etc/mediawiki/LocalSettings.php

step "Updating the database of MediaWiki"
(cd "$at" && as_web php maintenance/run.php update --quick) >/var/tmp/wiki-update.log 2>&1 || { tail -n 20 /var/tmp/wiki-update.log; fail "the database of MediaWiki could not be updated"; }
rm -f /var/tmp/wiki-update.log

step "Setting up the web server"
mkdir -p /var/www/wiki
put 0644 root:root /etc/apache2/sites-available/wiki.conf <<EOC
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
  DocumentRoot /var/www/wiki
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Header always set X-Content-Type-Options nosniff
  # Titles and uploaded files can have slashes in their names.
  AllowEncodedSlashes NoDecode
  Alias /w $at
  RewriteEngine On
  RewriteRule ^/?$ /wiki/ [R=302,L]
  RewriteRule ^/wiki(/.*)?$ $at/index.php [L]
  <Directory $at>
    Options -Indexes +FollowSymLinks
    AllowOverride None
    Require all granted
  </Directory>
  <Directory /usr/share/mediawiki>
    Options -Indexes +FollowSymLinks
    AllowOverride None
    Require all granted
  </Directory>
  <FilesMatch "\.php$">
    SetHandler "proxy:unix:/run/php/php$php-fpm.sock|fcgi://localhost/"
  </FilesMatch>
  # Only what a browser needs. Uploaded files go through img_auth.php, which asks who reads.
  <LocationMatch "^/w/(?!(index|api|load|rest|img_auth|thumb|opensearch_desc)\.php(/|$)|(resources|skins|extensions)/)">
    Require all denied
  </LocationMatch>
  <LocationMatch "^/w/(resources|skins|extensions)/.*\.(php|inc|sh|py|lua|sql)(/|$)">
    Require all denied
  </LocationMatch>
  ErrorLog \${APACHE_LOG_DIR}/wiki-error.log
  CustomLog \${APACHE_LOG_DIR}/wiki-access.log combined
</VirtualHost>
EOC
a2enmod -q ssl rewrite headers proxy_fcgi setenvif >/dev/null
a2disconf -q mediawiki >/dev/null 2>&1 || :
a2dissite -q 000-default >/dev/null 2>&1 || :
a2ensite -q wiki >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
printf '[Unit]\nAfter=mariadb.service\n' | put 0644 root:root /etc/systemd/system/mediawiki-jobrunner.service.d/orchestration.conf
put 0644 root:root /etc/systemd/system/wiki-sync.service <<EOC
[Unit]
Description=Groups of the LDAP server in the wiki
After=mariadb.service

[Service]
Type=oneshot
User=www-data
WorkingDirectory=$at
ExecStart=/usr/bin/php maintenance/run.php ./extensions/OrchestrationServer/sync.php
EOC
put 0644 root:root /etc/systemd/system/wiki-sync.timer <<'EOC'
[Unit]
Description=Groups of the LDAP server in the wiki

[Timer]
OnBootSec=2min
OnUnitActiveSec=5min

[Install]
WantedBy=timers.target
EOC
systemctl daemon-reload
systemctl enable apache2.service "php$php-fpm.service" mediawiki-jobrunner.service wiki-sync.timer >/dev/null 2>&1
systemctl restart "php$php-fpm.service" apache2.service || fail "the web server did not start"
systemctl restart mediawiki-jobrunner.service wiki-sync.timer
echo "VERSION $(sed -n "s/^define( 'MW_VERSION', '\(.*\)' );/\1/p" /usr/share/mediawiki/includes/Defines.php)"
