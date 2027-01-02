# Settings inside of GLPI. SETUP: the PHP program, SETTINGS: what it reads, as JSON
step "Setting up GLPI"
put 0644 root:root /usr/share/glpi-setup.php <<EOF
$SETUP
EOF
printf '%s' "$SETTINGS" | setpriv --reuid=www-data --regid=www-data --init-groups -- php /usr/share/glpi-setup.php || fail "GLPI could not be set up"
rm -f /usr/share/glpi-setup.php
