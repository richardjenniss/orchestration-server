# The password of the directory's own administrator. ADMIN_PASSWORD
step "Setting the password of the LDAP administrator"
hash=$(printf '%s' "$ADMIN_PASSWORD" > /run/orch-pw && chmod 600 /run/orch-pw && slappasswd -n -T /run/orch-pw -o module-path=/usr/lib/ldap -o module-load=argon2 -h '{ARGON2}'); rm -f /run/orch-pw
[ -n "$hash" ] || fail "the password could not be prepared"
ldapmodify -Q -Y EXTERNAL -H ldapi:/// <<EOF >/dev/null || fail "the password of the LDAP administrator could not be set"
dn: olcDatabase={1}mdb,cn=config
changetype: modify
replace: olcRootPW
olcRootPW: $hash
EOF
