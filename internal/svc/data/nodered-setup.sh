# The sign-in of Node-RED and of the pages that flows make.
# SETTINGS TALK PEOPLE (for orch-signin) USER PASSWORD OPEN, and with LDAP: LDAP_URL LDAP_USER LDAP_PASSWORD GROUPS_ALLOWED
step "Setting up the sign-in"
node=/usr/local/lib/node-red/bin/node
printf '%s' "$PEOPLE" | put 0640 root:node-red /etc/node-red/people.json
printf '%s' "$TALK" | put 0644 root:root /usr/local/lib/node-red/talk.js
hash=$(printf '%s' "$PASSWORD" | "$node" -e 'const c = require("crypto"), s = c.randomBytes(16), p = require("fs").readFileSync(0, "utf8"); console.log(JSON.stringify({ user: process.argv[1], salt: s.toString("hex"), hash: c.scryptSync(p, s, 32).toString("hex") }))' "$USER") || fail "the password could not be prepared"
printf '%s\n' "$hash" | put 0640 root:node-red /etc/node-red/local.json
printf '%s' "$SETTINGS" | put 0644 root:root /etc/node-red/settings.js
hash=$(printf '%s' "$PASSWORD" | htpasswd -niB "$USER") || fail "the password could not be prepared"
printf '%s\n' "$hash" | put 0640 root:www-data /etc/apache2/node-red-users
if [ -n "$OPEN" ]; then
  echo 'Require all granted'
else
  if [ -n "${LDAP_URL:-}" ]; then
    echo 'AuthBasicProvider file ldap'
    printf 'AuthLDAPURL "%s"\nAuthLDAPBindDN "%s"\nAuthLDAPBindPassword "%s"\n' "$LDAP_URL" "$LDAP_USER" "$LDAP_PASSWORD"
    printf 'AuthLDAPGroupAttribute member\nAuthLDAPGroupAttributeIsDN on\n'
  else
    echo 'AuthBasicProvider file'
  fi
  echo 'AuthUserFile /etc/apache2/node-red-users'
  echo '<RequireAny>'
  echo "  Require user $USER"
  [ -z "${LDAP_URL:-}" ] || printf '%s\n' "$GROUPS_ALLOWED" | while read -r g; do [ -z "$g" ] || echo "  Require ldap-group $g"; done
  echo '</RequireAny>'
fi | put 0640 root:root /etc/apache2/node-red-access.conf
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
systemctl reload-or-restart apache2.service || fail "the web server did not start"
systemctl restart node-red.service || fail "Node-RED did not start"
