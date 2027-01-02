# The rules of the CIS Debian Linux 13 Benchmark v1.1.0, Level 1 - Server, that
# make sense in a container. It follows cis-harden from
# https://github.com/richardjenniss/Debian_Server_Trixie_Kernel7.3_CIS_L1, and the
# numbers are those of the benchmark. What is left out is listed in harden.go.
# KEEP: packages that the service needs although the benchmark removes them. USER
step "Applying the CIS Level 1 rules"

# 1.1.2 Mount options
mkdir -p /etc/systemd/system/tmp.mount.d
[ -e /usr/lib/systemd/system/tmp.mount ] || cp /usr/share/systemd/tmp.mount /etc/systemd/system/tmp.mount
printf '[Mount]\nOptions=mode=1777,strictatime,nosuid,nodev,noexec,size=50%%%%\n' | put 0644 root:root /etc/systemd/system/tmp.mount.d/60-cis.conf
systemctl unmask tmp.mount >/dev/null 2>&1 || :
systemctl enable tmp.mount >/dev/null 2>&1 || ln -sf /usr/lib/systemd/system/tmp.mount /etc/systemd/system/local-fs.target.wants/tmp.mount 2>/dev/null || :
put 0644 root:root /etc/systemd/system/cis-shm.service <<'EOF'
[Unit]
Description=Mount options of /dev/shm (CIS 1.1.2.2)
DefaultDependencies=no
After=local-fs.target
Before=sysinit.target

[Service]
Type=oneshot
ExecStart=/bin/mount -o remount,bind,nosuid,nodev,noexec /dev/shm
RemainAfterExit=yes

[Install]
WantedBy=sysinit.target
EOF

# 1.2 Package sources
put 0644 root:root /etc/apt/apt.conf.d/60-cis <<'EOF'
// CIS 1.2.1.12 - 1.2.1.15
Acquire::AllowInsecureRepositories "0";
Acquire::AllowWeakRepositories "0";
Acquire::AllowDowngradeToInsecureRepositories "0";
Acquire::Check-Date "true";
EOF
mkdir -p /etc/apt/auth.conf.d /etc/apt/trusted.gpg.d
chown root:root /etc/apt/auth.conf.d /etc/apt/trusted.gpg.d /etc/apt/sources.list.d /usr/share/keyrings
chmod 0755 /etc/apt/auth.conf.d /etc/apt/trusted.gpg.d /etc/apt/sources.list.d /usr/share/keyrings

# 1.5.6, 2.1, 2.2 Software that must not be present
remove=
for p in prelink apport autofs avahi-daemon isc-dhcp-server kea-dhcp4-server kea-dhcp6-server bind9 dnsmasq vsftpd slapd dovecot-core \
  cyrus-imapd nfs-kernel-server ypserv nis cups rpcbind rsync samba snmpd telnetd inetutils-telnetd tftpd-hpa squid apache2 nginx xinetd \
  rsh-client rsh-redone-client talk inetutils-talk telnet inetutils-telnet telnet-ssl ldap-utils ftp tnftp atftp inetutils-ftp ftp-ssl bluez systemd-timesyncd; do
  case " $KEEP " in *" $p "*) continue ;; esac
  installed "$p" || continue
  # Never take along what the service needs, as MariaDB needs rsync.
  others=
  for o in $(apt-get -s purge "$p" | sed -nE 's/^(Purg|Remv) ([^ :]+).*/\2/p'); do
    case " $p$remove " in *" $o "*) ;; *) others="$others $o" ;; esac
  done
  if [ -n "$others" ]; then echo "NOTE $p stays, because these packages need it:$others"; else remove="$remove $p"; fi
done
[ -z "$remove" ] || apt purge $remove || fail "a package could not be removed:$remove"

# 1.5.10 - 1.5.12 Core dumps, 3.3 Network
echo '* hard core 0' | put 0644 root:root /etc/security/limits.d/60-cis.conf
printf '[Coredump]\nProcessSizeMax=0\nStorage=none\n' | put 0644 root:root /etc/systemd/coredump.conf.d/60-coredump.conf
put 0644 root:root /etc/sysctl.d/60-cis.conf <<'EOF'
# CIS 3.3. The settings of the kernel itself belong to the server.
-net.ipv4.ip_forward = 0
-net.ipv4.conf.all.forwarding = 0
-net.ipv4.conf.default.forwarding = 0
-net.ipv4.conf.all.send_redirects = 0
-net.ipv4.conf.default.send_redirects = 0
-net.ipv4.icmp_ignore_bogus_error_responses = 1
-net.ipv4.icmp_echo_ignore_broadcasts = 1
-net.ipv4.conf.all.accept_redirects = 0
-net.ipv4.conf.default.accept_redirects = 0
-net.ipv4.conf.all.secure_redirects = 0
-net.ipv4.conf.default.secure_redirects = 0
-net.ipv4.conf.all.rp_filter = 1
-net.ipv4.conf.default.rp_filter = 1
-net.ipv4.conf.*.rp_filter = 1
-net.ipv4.conf.all.accept_source_route = 0
-net.ipv4.conf.default.accept_source_route = 0
-net.ipv4.conf.all.log_martians = 1
-net.ipv4.conf.default.log_martians = 1
-net.ipv4.tcp_syncookies = 1
-net.ipv6.conf.all.forwarding = 0
-net.ipv6.conf.default.forwarding = 0
-net.ipv6.conf.all.accept_redirects = 0
-net.ipv6.conf.default.accept_redirects = 0
-net.ipv6.conf.all.accept_source_route = 0
-net.ipv6.conf.default.accept_source_route = 0
-net.ipv6.conf.all.accept_ra = 0
-net.ipv6.conf.default.accept_ra = 0
EOF
sysctl -q --system >/dev/null 2>&1 || :

# 1.6 Banners
for f in /etc/motd /etc/issue /etc/issue.net; do echo 'Authorized users only. All activity may be monitored and reported.' | put 0644 root:root "$f"; done
for f in /etc/pam.d/sshd /etc/pam.d/login; do
  [ ! -f "$f" ] || sed -ri 's|^(session\s+\S+\s+pam_motd\.so.*motd=/run/motd\.dynamic.*)$|# CIS 1.6.4: \1|' "$f"
done

# 2.4 Job schedulers
systemctl enable cron.service >/dev/null 2>&1
chown root:root /etc/crontab; chmod 0600 /etc/crontab
for d in hourly daily weekly monthly yearly d; do [ ! -d "/etc/cron.$d" ] || { chown root:root "/etc/cron.$d"; chmod 0700 "/etc/cron.$d"; }; done
[ -e /etc/cron.allow ] || echo root > /etc/cron.allow
chown root:root /etc/cron.allow; chmod 0640 /etc/cron.allow

# 5.1 SSH server
sed -i '/^# BEGIN CIS$/,/^# END CIS$/d' /etc/ssh/sshd_config
# Only what this version of OpenSSH knows.
kex=
for k in mlkem768x25519-sha256 sntrup761x25519-sha512 sntrup761x25519-sha512@openssh.com curve25519-sha256 curve25519-sha256@libssh.org ecdh-sha2-nistp256 ecdh-sha2-nistp384 ecdh-sha2-nistp521 \
  diffie-hellman-group-exchange-sha256 diffie-hellman-group16-sha512 diffie-hellman-group18-sha512; do
  if ssh -Q kex | grep -qxF "$k"; then kex=${kex:+$kex,}$k; fi
done
{
  cat <<'EOF'
# BEGIN CIS
# First match wins in sshd, so these lines take precedence over sshd_config.d.
AllowGroups sshusers administrators
Banner /etc/issue.net
Ciphers chacha20-poly1305@openssh.com,aes256-gcm@openssh.com,aes128-gcm@openssh.com,aes256-ctr,aes192-ctr,aes128-ctr
MACs hmac-sha2-512-etm@openssh.com,hmac-sha2-256-etm@openssh.com,hmac-sha2-512,hmac-sha2-256
ClientAliveInterval 15
ClientAliveCountMax 3
DisableForwarding yes
GSSAPIAuthentication no
HostbasedAuthentication no
IgnoreRhosts yes
LoginGraceTime 60
LogLevel VERBOSE
MaxAuthTries 4
MaxSessions 8
MaxStartups 10:30:60
PermitEmptyPasswords no
PermitRootLogin no
PermitUserEnvironment no
UsePAM yes
EOF
  printf 'KexAlgorithms %s\n# END CIS\n' "$kex"
  cat /etc/ssh/sshd_config
} | put 0600 root:root /etc/ssh/sshd_config
mkdir -p /etc/ssh/sshd_config.d /run/sshd
chown root:root /etc/ssh/sshd_config.d; chmod 0700 /etc/ssh/sshd_config.d
find /etc/ssh/sshd_config.d -type f -exec chmod 0600 {} +
ls /etc/ssh/ssh_host_*_key >/dev/null 2>&1 || ssh-keygen -A >/dev/null
chmod 0600 /etc/ssh/ssh_host_*_key; chmod 0644 /etc/ssh/ssh_host_*_key.pub
sshd -t || fail "the settings of the SSH server are not valid"
# Ubuntu starts it for each connection.
if [ -e /usr/lib/systemd/system/ssh.socket ]; then systemctl disable --now ssh.socket >/dev/null 2>&1 || :; fi
systemctl enable ssh.service >/dev/null 2>&1; systemctl restart ssh.service

# 5.2 Privilege escalation
printf '# CIS 5.2.2, 5.2.3, 5.2.6\nDefaults use_pty\nDefaults logfile="/var/log/sudo.log"\nDefaults timestamp_timeout=15\n' | put 0440 root:root /etc/sudoers.d/60-cis
visudo -cq || fail "the settings of sudo are not valid"
getent group sugroup >/dev/null || groupadd --system sugroup
grep -q 'pam_wheel.so use_uid group=sugroup' /etc/pam.d/su || sed -ri '/^auth\s+sufficient\s+pam_rootok\.so/a auth required pam_wheel.so use_uid group=sugroup' /etc/pam.d/su
grep -q '^auth required pam_wheel.so' /etc/pam.d/su || fail "su could not be limited"

# 5.3 PAM. Debian's own profile allows empty passwords.
if [ -z "$(dpkg-divert --list /usr/share/pam-configs/unix)" ]; then
  mkdir -p /usr/share/cis
  dpkg-divert --local --rename --divert /usr/share/cis/pam-config-unix.distrib --add /usr/share/pam-configs/unix >/dev/null
fi
put 0644 root:root /usr/share/pam-configs/unix <<'EOF'
Name: Unix authentication
Default: yes
Priority: 256
Auth-Type: Primary
Auth:
	[success=end default=ignore]	pam_unix.so try_first_pass
Auth-Initial:
	[success=end default=ignore]	pam_unix.so
Account-Type: Primary
Account:
	[success=end new_authtok_reqd=done default=ignore]	pam_unix.so
Account-Initial:
	[success=end new_authtok_reqd=done default=ignore]	pam_unix.so
Session-Type: Additional
Session:
	required	pam_unix.so
Session-Initial:
	required	pam_unix.so
Password-Type: Primary
Password:
	[success=end default=ignore]	pam_unix.so obscure use_authtok try_first_pass yescrypt
Password-Initial:
	[success=end default=ignore]	pam_unix.so obscure yescrypt
EOF
put 0644 root:root /usr/share/pam-configs/faillock <<'EOF'
Name: Enable pam_faillock to deny access
Default: yes
Priority: 0
Auth-Type: Primary
Auth:
	[default=die]	pam_faillock.so authfail
EOF
put 0644 root:root /usr/share/pam-configs/faillock_notify <<'EOF'
Name: Notify of failed login attempts and reset count upon success
Default: yes
Priority: 1024
Auth-Type: Primary
Auth:
	requisite	pam_faillock.so preauth
Account-Type: Primary
Account:
	required	pam_faillock.so
EOF
put 0644 root:root /usr/share/pam-configs/pwhistory <<'EOF'
Name: pwhistory password history checking
Default: yes
Priority: 512
Password-Type: Primary
Password:
	requisite	pam_pwhistory.so remember=24 enforce_for_root try_first_pass use_authtok
EOF
pam-auth-update --package --force --enable unix faillock faillock_notify pwquality pwhistory
printf '# CIS 5.3.3.1.1, 5.3.3.1.2\ndeny = 5\nunlock_time = 900\n' | put 0644 root:root /etc/security/faillock.conf
printf '# CIS 5.3.3.2.x\ndifok = 2\nminlen = 14\nminclass = 3\nmaxrepeat = 3\nmaxsequence = 3\ndictcheck = 1\nenforcing = 1\nenforce_for_root\n' | put 0644 root:root /etc/security/pwquality.conf.d/60-cis.conf

# 5.4 Accounts
login_def() { if grep -Eq "^\s*$1\s" /etc/login.defs; then sed -ri "s/^\s*$1\s.*/$1 $2/" /etc/login.defs; else echo "$1 $2" >> /etc/login.defs; fi; }
login_def PASS_MAX_DAYS 365; login_def PASS_WARN_AGE 7; login_def ENCRYPT_METHOD YESCRYPT; login_def UMASK 027
useradd -D -f 45 >/dev/null
# The saved local login is the way in when LDAP is down, so it must not expire.
chage --maxdays -1 --inactive -1 "$USER"
printf '# CIS 5.4.3.3\numask 027\n' | put 0644 root:root /etc/profile.d/50-cis-umask.sh
put 0644 root:root /etc/profile.d/50-cis-tmout.sh <<'EOF'
# CIS 5.4.3.2: idle shells are closed after 15 minutes
if (unset TMOUT) 2>/dev/null; then
	TMOUT=900
	readonly TMOUT
	export TMOUT
fi
EOF

# 6.1 Logging
put 0644 root:root /etc/systemd/journald.conf.d/60-cis.conf <<'EOF'
# CIS 6.1.1.1.x
[Journal]
Storage=persistent
Compress=yes
ForwardToSyslog=yes
SystemMaxUse=200M
SystemKeepFree=200M
MaxFileSec=1month
EOF
systemctl mask systemd-journal-remote.socket systemd-journal-remote.service >/dev/null 2>&1
printf '# CIS 6.1.2.3\n$FileCreateMode 0640\n' | put 0644 root:root /etc/rsyslog.d/00-cis.conf
# The kernel's log is that of the server and can't be read here.
sed -ri 's/^(module\(load="imklog".*)$/# Not in a container: \1/' /etc/rsyslog.conf
systemctl enable rsyslog.service >/dev/null 2>&1; systemctl restart systemd-journald.service rsyslog.service
sed -ri 's/^(\s*create\s+)0?6[0-7][1-7]\b/\10640/' /etc/logrotate.d/* 2>/dev/null || :
find /var/log -type f ! -path '*/apt/*' ! -name 'wtmp*' ! -name 'btmp*' ! -name 'lastlog*' -exec chmod u-x,g-wx,o-rwx {} +

# 7.1 System files
chmod u-x,go-wx /etc/passwd /etc/group /etc/shells
chown root:shadow /etc/shadow /etc/gshadow; chmod u-x,g-wx,o-rwx /etc/shadow /etc/gshadow
systemctl daemon-reload
systemctl enable --now cis-shm.service >/dev/null 2>&1 || :
if [ -n "${CLOSED:-}" ]; then # only the server itself gets in
  systemctl disable --now ssh.service >/dev/null 2>&1 || :
fi
