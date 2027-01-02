# The LDAP server is gone: only the local login works again.
step "Disconnecting the sign-in from LDAP"
systemctl disable --now sssd.service >/dev/null 2>&1 || :
pam-auth-update --package --remove sss || :
rm -f /etc/sssd/sssd.conf /etc/sudoers.d/50-ldap-administrators /var/lib/sss/db/*
