# Zabbix from Debian with PostgreSQL, Apache and PHP. Runs again for an update or with a new name.
# NAME PROXY
step "Installing Zabbix, PostgreSQL, Apache and PHP"
wanted='zabbix-server-pgsql zabbix-frontend-php postgresql postgresql-client apache2 php-cli php-fpm php-pgsql php-ldap php-curl php-bcmath php-gd php-mbstring php-xml fping locales'
missing=
for p in $wanted; do installed "$p" || missing=1; done
[ -z "$missing" ] || install_packages $wanted
php=$(php -r 'echo PHP_MAJOR_VERSION, ".", PHP_MINOR_VERSION;')
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
# The web page offers only languages that the system has.
if ! locale -a | grep -qix 'en_US.utf-\{0,1\}8'; then
  sed -ri 's/^# *(en_US.UTF-8 UTF-8|en_GB.UTF-8 UTF-8|fr_FR.UTF-8 UTF-8)/\1/' /etc/locale.gen
  locale-gen >/dev/null || fail "the languages could not be set up"
fi

step "Setting up the database"
pg=$(ls /etc/postgresql | sort -V | tail -n 1)
at=/etc/postgresql/$pg/main
[ -f "$at/postgresql.conf" ] || fail "PostgreSQL has no database"
put 0644 postgres:postgres "$at/conf.d/orchestration.conf" <<'EOF'
# Only programs in this container reach the database, over its socket.
listen_addresses = ''
shared_buffers = 768MB
effective_cache_size = 2GB
work_mem = 16MB
maintenance_work_mem = 256MB
max_connections = 150
max_wal_size = 2GB
checkpoint_completion_target = 0.9
random_page_cost = 1.1
# A power cut can cost the last half second, but never damages the database.
synchronous_commit = off
EOF
# No password is needed: the server and the web page are recognized by their Linux users.
grep -q '^zabbix ' "$at/pg_ident.conf" || printf 'zabbix zabbix zabbix\nzabbix www-data zabbix\nzabbix root zabbix\n' >> "$at/pg_ident.conf"
grep -q 'map=zabbix' "$at/pg_hba.conf" || { { echo 'local zabbix zabbix peer map=zabbix'; cat "$at/pg_hba.conf"; } | put 0640 postgres:postgres "$at/pg_hba.conf"; }
systemctl enable postgresql.service >/dev/null 2>&1
systemctl restart "postgresql@$pg-main.service" || fail "PostgreSQL did not start"
as_pg() { setpriv --reuid=postgres --regid=postgres --init-groups -- "$@"; }
cd /
i=0
until as_pg psql -qAtc 'SELECT 1' >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || fail "PostgreSQL does not answer"; sleep 1; done
sql() { psql -qAt -v ON_ERROR_STOP=1 -U zabbix zabbix "$@"; }
[ -n "$(as_pg psql -qAtc "SELECT 1 FROM pg_roles WHERE rolname = 'zabbix'")" ] || as_pg createuser --no-createdb --no-createrole --no-superuser zabbix || fail "the database could not be made"
if [ -z "$(as_pg psql -qAtc "SELECT 1 FROM pg_database WHERE datname = 'zabbix'")" ] || ! sql -c 'SELECT mandatory FROM dbversion' >/dev/null 2>&1; then
  step "Filling the database, which takes a few minutes"
  systemctl stop zabbix-server.service >/dev/null 2>&1 || :
  as_pg dropdb --if-exists --force zabbix
  as_pg createdb -O zabbix -E UTF8 -T template0 --locale=C.UTF-8 zabbix || fail "the database could not be made"
  # All or nothing. Nobody can sign in until zabbix-setup.sh has set the password.
  { zcat /usr/share/zabbix-server-pgsql/schema.sql.gz /usr/share/zabbix-server-pgsql/images.sql.gz /usr/share/zabbix-server-pgsql/data.sql.gz; echo "UPDATE users SET passwd = '!';"; } | PGOPTIONS='-c client_min_messages=error' sql -1 >/dev/null || fail "the database could not be filled"
fi

step "Setting up the server"
put 0640 root:zabbix /etc/zabbix/zabbix_server.conf.d/orchestration.conf <<'EOF'
# Written by the orchestration server.
DBHost=
DBName=zabbix
DBUser=zabbix
DBPassword=
# Only the web page in this container gives it values.
ListenIP=127.0.0.1
CacheSize=128M
HistoryCacheSize=64M
HistoryIndexCacheSize=16M
TrendCacheSize=32M
ValueCacheSize=128M
StartPingers=3
StartPollersUnreachable=3
Timeout=10
EOF
put 0644 root:root /etc/systemd/system/zabbix-server.service.d/orchestration.conf <<'EOF'
[Unit]
After=postgresql.service
Wants=postgresql.service

[Service]
Restart=always
RestartSec=5
TimeoutStopSec=90
EOF

# The package lets it run nmap as root, which is not installed. Nobody needs that here.
echo '# Emptied by the orchestration server.' | put 0440 root:root /etc/sudoers.d/zabbix

step "Setting up the web server"
put 0640 root:www-data /etc/zabbix/zabbix.conf.php <<'EOF'
<?php
// Written by the orchestration server.
$DB['TYPE'] = 'POSTGRESQL';
$DB['SERVER'] = '';
$DB['PORT'] = '0';
$DB['DATABASE'] = 'zabbix';
$DB['USER'] = 'zabbix';
$DB['PASSWORD'] = '';
$DB['SCHEMA'] = '';
$DB['ENCRYPTION'] = false;
$DB['VERIFY_HOST'] = false;
$DB['VAULT'] = '';
$ZBX_SERVER = '127.0.0.1';
$ZBX_SERVER_PORT = '10051';
$ZBX_SERVER_NAME = '';
$IMAGE_FORMAT_DEFAULT = IMAGE_FORMAT_PNG;
$ALLOW_HTTP_AUTH = false;
EOF
ln -sfn /etc/zabbix/zabbix.conf.php /usr/share/zabbix/conf/zabbix.conf.php
cat > "/etc/php/$php/mods-available/orchestration.ini" <<'EOF'
; Written by the orchestration server. priority=90
memory_limit = 512M
upload_max_filesize = 16M
post_max_size = 32M
max_execution_time = 300
max_input_time = 300
max_input_vars = 10000
expose_php = Off
session.cookie_httponly = On
session.cookie_secure = On
EOF
phpenmod orchestration
put 0644 root:root /etc/apache2/sites-available/zabbix.conf <<EOF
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
  DocumentRoot /usr/share/zabbix
  SSLEngine on
  SSLProtocol -all +TLSv1.2 +TLSv1.3
  SSLCertificateFile /etc/ssl/orchestration/service.crt
  SSLCertificateKeyFile /etc/ssl/orchestration/service.key
  Header always set X-Content-Type-Options nosniff
  <Directory /usr/share/zabbix>
    Options FollowSymLinks
    AllowOverride None
    Require all granted
    CGIPassAuth On
    DirectoryIndex index.php
  </Directory>
  <DirectoryMatch "^/usr/share/zabbix/(conf|app|include|local|vendor|locale)(/|\$)">
    Require all denied
  </DirectoryMatch>
  <Files "setup.php">
    Require all denied
  </Files>
  <FilesMatch "\.php$">
    SetHandler "proxy:unix:/run/php/php$php-fpm.sock|fcgi://localhost/"
  </FilesMatch>
  ErrorLog \${APACHE_LOG_DIR}/zabbix-error.log
  CustomLog \${APACHE_LOG_DIR}/zabbix-access.log combined
</VirtualHost>
EOF
# The package of the web page brings PHP as a part of Apache along. Here it runs on its own.
a2dismod -q -f "php$php" mpm_prefork >/dev/null 2>&1 || :
a2enmod -q mpm_event ssl headers proxy_fcgi setenvif >/dev/null
a2dissite -q 000-default >/dev/null 2>&1 || :
a2disconf -q zabbix-frontend-php >/dev/null 2>&1 || :
a2ensite -q zabbix >/dev/null
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
systemctl daemon-reload
systemctl enable apache2.service "php$php-fpm.service" zabbix-server.service >/dev/null 2>&1
systemctl restart "php$php-fpm.service" apache2.service || fail "the web server did not start"
systemctl restart zabbix-server.service || fail "the Zabbix server did not start"
echo "VERSION $(dpkg-query -W -f='${Version}' zabbix-server-pgsql | sed 's/^[0-9]*://; s/[+-].*//')"
