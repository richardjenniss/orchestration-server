# An OpenLDAP server. BASE ORG DC ADMIN_PASSWORD PROXY. Runs again without harm.
step "Installing OpenLDAP"
if ! installed slapd; then
  printf 'slapd slapd/no_configuration boolean true\n' | debconf-set-selections
  install_packages slapd ldap-utils
fi
systemctl stop slapd.service 2>/dev/null || :
step "Setting up the directory $BASE"
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
usermod -aG ssl-cert openldap
sed -ri 's|^SLAPD_SERVICES=.*|SLAPD_SERVICES="ldaps:/// ldapi:///"|' /etc/default/slapd
if [ ! -d /etc/ldap/slapd.d/cn=config ]; then
  rm -rf /etc/ldap/slapd.d; install -d -o openldap -g openldap -m 0750 /etc/ldap/slapd.d /var/lib/ldap
  printf "%s\n" "$SCHEMA" > /etc/ldap/schema/rfc2307bis.ldif
  cat > /root/config.ldif <<EOF
dn: cn=config
objectClass: olcGlobal
cn: config
olcPidFile: /run/slapd/slapd.pid
olcArgsFile: /run/slapd/slapd.args
olcLogLevel: stats
olcDisallows: bind_anon
olcRequires: authc
olcIdleTimeout: 900
olcTLSCertificateFile: /etc/ssl/orchestration/service.crt
olcTLSCertificateKeyFile: /etc/ssl/orchestration/service.key
olcTLSCACertificateFile: /etc/ssl/certs/ca-certificates.crt
olcTLSProtocolMin: 3.3
olcLocalSSF: 128
olcSecurity: ssf=128

dn: cn=module{0},cn=config
objectClass: olcModuleList
cn: module{0}
olcModulePath: /usr/lib/ldap
olcModuleLoad: back_mdb
olcModuleLoad: argon2
olcModuleLoad: memberof
olcModuleLoad: refint
olcModuleLoad: ppolicy
olcModuleLoad: unique

dn: cn=schema,cn=config
objectClass: olcSchemaConfig
cn: schema

include: file:///etc/ldap/schema/core.ldif
include: file:///etc/ldap/schema/cosine.ldif
include: file:///etc/ldap/schema/inetorgperson.ldif
include: file:///etc/ldap/schema/rfc2307bis.ldif

dn: olcDatabase={-1}frontend,cn=config
objectClass: olcDatabaseConfig
objectClass: olcFrontendConfig
olcDatabase: {-1}frontend
olcPasswordHash: {ARGON2}
olcSizeLimit: 5000
olcAccess: {0}to dn.base="" by * read
olcAccess: {1}to dn.base="cn=Subschema" by * read

dn: olcDatabase={0}config,cn=config
objectClass: olcDatabaseConfig
olcDatabase: {0}config
olcAccess: {0}to * by dn.exact=gidNumber=0+uidNumber=0,cn=peercred,cn=external,cn=auth manage by * none

dn: olcDatabase={1}mdb,cn=config
objectClass: olcDatabaseConfig
objectClass: olcMdbConfig
olcDatabase: {1}mdb
olcDbDirectory: /var/lib/ldap
olcSuffix: $BASE
olcRootDN: cn=admin,$BASE
olcDbMaxSize: 1073741824
olcDbIndex: objectClass eq
olcDbIndex: uid,cn,mail eq,sub
olcDbIndex: uidNumber,gidNumber eq
olcDbIndex: member,memberOf eq
olcLastMod: TRUE
olcAccess: {0}to attrs=userPassword by self =xw by anonymous auth by dn.exact=gidNumber=0+uidNumber=0,cn=peercred,cn=external,cn=auth manage by * none
olcAccess: {1}to dn.subtree="ou=services,$BASE" by self read by dn.exact=gidNumber=0+uidNumber=0,cn=peercred,cn=external,cn=auth manage by * none
olcAccess: {2}to * by dn.exact=gidNumber=0+uidNumber=0,cn=peercred,cn=external,cn=auth manage by users read by * none

dn: olcOverlay={0}memberof,olcDatabase={1}mdb,cn=config
objectClass: olcOverlayConfig
objectClass: olcMemberOf
olcOverlay: {0}memberof
olcMemberOfGroupOC: groupOfMembers
olcMemberOfMemberAD: member
olcMemberOfMemberOfAD: memberOf
olcMemberOfRefInt: TRUE

dn: olcOverlay={1}refint,olcDatabase={1}mdb,cn=config
objectClass: olcOverlayConfig
objectClass: olcRefintConfig
olcOverlay: {1}refint
olcRefintAttribute: member

dn: olcOverlay={2}ppolicy,olcDatabase={1}mdb,cn=config
objectClass: olcOverlayConfig
objectClass: olcPPolicyConfig
olcOverlay: {2}ppolicy
olcPPolicyDefault: cn=default,ou=policies,$BASE
olcPPolicyHashCleartext: TRUE
olcPPolicyUseLockout: TRUE

dn: olcOverlay={3}unique,olcDatabase={1}mdb,cn=config
objectClass: olcOverlayConfig
objectClass: olcUniqueConfig
olcOverlay: {3}unique
olcUniqueURI: ldap:///ou=people,$BASE?uid?sub
olcUniqueURI: ldap:///ou=people,$BASE?uidNumber?sub
olcUniqueURI: ldap:///ou=groups,$BASE?gidNumber?sub
EOF
  slapadd -n 0 -F /etc/ldap/slapd.d -l /root/config.ldif || { rm -rf /etc/ldap/slapd.d; fail "the settings of the directory are not valid"; }
  rm -f /root/config.ldif
  cat > /root/base.ldif <<EOF
dn: $BASE
objectClass: dcObject
objectClass: organization
dc: $DC
o: $ORG

dn: ou=people,$BASE
objectClass: organizationalUnit
ou: people

dn: ou=groups,$BASE
objectClass: organizationalUnit
ou: groups

dn: ou=services,$BASE
objectClass: organizationalUnit
ou: services

dn: ou=policies,$BASE
objectClass: organizationalUnit
ou: policies

dn: cn=default,ou=policies,$BASE
objectClass: device
objectClass: pwdPolicy
cn: default
pwdAttribute: userPassword
pwdMinLength: $MIN_PASSWORD
pwdCheckQuality: 2
pwdInHistory: 5
pwdLockout: TRUE
pwdMaxFailure: 5
pwdLockoutDuration: 900
pwdFailureCountInterval: 900
pwdAllowUserChange: TRUE
pwdSafeModify: FALSE
pwdMustChange: FALSE

dn: cn=administrators,ou=groups,$BASE
objectClass: groupOfMembers
objectClass: posixGroup
cn: administrators
gidNumber: 20000
description: Administrators

dn: cn=readonly,ou=groups,$BASE
objectClass: groupOfMembers
objectClass: posixGroup
cn: readonly
gidNumber: 20001
description: Read only

dn: cn=technicians,ou=groups,$BASE
objectClass: groupOfMembers
objectClass: posixGroup
cn: technicians
gidNumber: 20003
description: Technicians

dn: cn=users,ou=groups,$BASE
objectClass: groupOfMembers
objectClass: posixGroup
cn: users
gidNumber: 20002
description: Users
EOF
  slapadd -n 1 -F /etc/ldap/slapd.d -l /root/base.ldif || { rm -rf /etc/ldap/slapd.d; fail "the directory could not be made"; }
  rm -f /root/base.ldif
fi
chown -R openldap:openldap /etc/ldap/slapd.d /var/lib/ldap
systemctl enable slapd.service >/dev/null 2>&1
systemctl restart slapd.service || fail "OpenLDAP did not start"
echo "VERSION $(dpkg-query -W -f='${Version}' slapd | sed 's/^[0-9]*://; s/[+-].*//')"
