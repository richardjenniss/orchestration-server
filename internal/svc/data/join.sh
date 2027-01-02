# People from the LDAP server sign in to this container.
# LDAP_HOST LDAP_BASE LDAP_USER LDAP_PASSWORD PROXY
step "Connecting the sign-in with LDAP"
if ! installed sssd-ldap || ! installed libpam-sss || ! installed libnss-sss; then
  lists
  install_packages sssd-ldap libpam-sss libnss-sss sssd-tools
fi
put 0600 root:root /etc/sssd/sssd.conf <<EOF
# Written by the orchestration server.
[sssd]
services = nss, pam
domains = ldap

[nss]
filter_users = root

[pam]
offline_credentials_expiration = 7

[domain/ldap]
id_provider = ldap
auth_provider = ldap
chpass_provider = ldap
access_provider = simple
simple_allow_groups = administrators
ldap_uri = ldaps://$LDAP_HOST
ldap_search_base = $LDAP_BASE
ldap_user_search_base = ou=people,$LDAP_BASE
ldap_group_search_base = ou=groups,$LDAP_BASE
ldap_schema = rfc2307bis
ldap_group_object_class = groupOfMembers
ldap_group_member = member
ldap_default_bind_dn = $LDAP_USER
ldap_default_authtok = $LDAP_PASSWORD
ldap_tls_cacert = /etc/ssl/certs/ca-certificates.crt
ldap_tls_reqcert = demand
ldap_id_mapping = false
ldap_account_expire_policy =
cache_credentials = true
enumerate = false
fallback_homedir = /home/%u
override_shell = /bin/bash
min_id = 20000
EOF
# Newer versions run as an account of their own. Older ones insist on root.
if grep -qsE "^User=sssd" /usr/lib/systemd/system/sssd.service; then chown root:sssd /etc/sssd/sssd.conf; chmod 0640 /etc/sssd/sssd.conf; fi
pam-auth-update --package --force --enable sss mkhomedir
echo '%administrators ALL=(ALL:ALL) ALL' | put 0440 root:root /etc/sudoers.d/50-ldap-administrators
visudo -cq || fail "the settings of sudo are not valid"
rm -f /var/lib/sss/db/*
# One at a time: with one that this version doesn't have, none would be turned off.
for s in nss pam pam-priv sudo ssh autofs pac; do systemctl disable --now "sssd-$s.socket" >/dev/null 2>&1 || :; done
systemctl reset-failed "sssd-*.socket" 2>/dev/null || :
systemctl enable sssd.service >/dev/null 2>&1
systemctl restart sssd.service || fail "the sign-in service did not start"
i=0
until getent group administrators >/dev/null; do i=$((i + 1)); [ $i -lt 30 ] || fail "the container can't read the groups of the LDAP server"; sleep 1; done
