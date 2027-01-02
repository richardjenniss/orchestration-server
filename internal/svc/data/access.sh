# The local login and the firewall. Runs again after a change or a restore.
# CLOSED: not empty for a container without SSH
# USER PASSWORD PORTS (such as 443 or udp/9995, or 514@10.0.0.0/8,10.9.9.9 for some networks only)
step "Setting the local login"
getent group sshusers >/dev/null || groupadd --system sshusers
id "$USER" >/dev/null 2>&1 || useradd --create-home --shell /bin/bash --comment "Local administrator" "$USER"
usermod -aG sudo,sshusers "$USER"
hash=$(hashed "$PASSWORD")
case $hash in '$y$'*) ;; *) fail "the password of $USER could not be prepared" ;; esac
printf '%s:%s\n' "$USER" "$hash" | chpasswd -e || fail "the password of $USER could not be set"
faillock --user "$USER" --reset 2>/dev/null || :
passwd -q -l root

step "Setting up the firewall"
{
  cat <<'EOF'
#!/usr/sbin/nft -f
# Written by the orchestration server.
flush ruleset
table inet filter {
  chain input {
    type filter hook input priority filter; policy drop;
    iif lo accept
    ip saddr 127.0.0.0/8 drop
    ip6 saddr ::1 drop
    ct state established,related accept
    ct state invalid drop
    icmp type echo-request limit rate 10/second accept
EOF
  [ -n "${CLOSED:-}" ] && ssh= || ssh=22
  for p in $ssh $PORTS; do
    from=
    case $p in *@*) from="ip saddr { $(printf %s "${p#*@}" | sed 's/,/, /g') } "; p=${p%%@*} ;; esac
    case $p in udp/*) echo "    ${from}udp dport ${p#udp/} accept" ;; *) echo "    ${from}tcp dport $p accept" ;; esac
  done
  cat <<'EOF'
  }
  chain forward { type filter hook forward priority filter; policy drop; }
  chain output { type filter hook output priority filter; policy accept; }
}
EOF
} | put 0600 root:root /etc/nftables.conf
systemctl enable nftables.service >/dev/null 2>&1
nft -f /etc/nftables.conf || fail "the firewall could not be set up"
