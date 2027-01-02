# Who may see the page, how long reports are kept, and names for the machines.
# USER PASSWORD DAYS GB NAMES, and with LDAP: LDAP_URL LDAP_USER LDAP_PASSWORD GROUPS_ALLOWED (one DN per line)
step "Setting up the sign-in"
hash=$(printf '%s' "$PASSWORD" | htpasswd -niB "$USER") || fail "the password could not be prepared"
printf '%s\n' "$hash" | put 0640 root:www-data /etc/apache2/netflow-users
{
  if [ -n "${LDAP_URL:-}" ]; then
    echo 'AuthBasicProvider file ldap'
    printf 'AuthLDAPURL "%s"\nAuthLDAPBindDN "%s"\nAuthLDAPBindPassword "%s"\n' "$LDAP_URL" "$LDAP_USER" "$LDAP_PASSWORD"
    printf 'AuthLDAPGroupAttribute member\nAuthLDAPGroupAttributeIsDN on\n'
  else
    echo 'AuthBasicProvider file'
  fi
  echo 'AuthUserFile /etc/apache2/netflow-users'
  echo '<RequireAny>'
  echo "  Require user $USER"
  [ -z "${LDAP_URL:-}" ] || printf '%s\n' "$GROUPS_ALLOWED" | while read -r g; do [ -z "$g" ] || echo "  Require ldap-group $g"; done
  echo '</RequireAny>'
} | put 0640 root:root /etc/apache2/netflow-access.conf
apache2ctl -t 2>/dev/null || fail "the settings of the web server are not valid"
systemctl reload-or-restart apache2.service || fail "the web server did not start"
printf 'DAYS=%s\nGB=%s\n' "$DAYS" "$GB" | put 0644 root:root /etc/nfsen-ng/limits
printf '%s\n' "$NAMES" | put 0644 root:root /etc/nfsen-ng/names
/usr/local/sbin/netflow-sources || fail "the web page did not start"
systemctl start --no-block netflow-clean.service
