# The first steps in a new container: its network, packages and local login.
# ADDRESS PREFIX GATEWAY DNS DOMAIN HOST USER PASSWORD PORTS
step "Setting the address $ADDRESS"
rm -f /etc/systemd/network/*.network /etc/netplan/*.yaml /run/systemd/network/*netplan*
{
  printf '[Match]\nName=eth0\n\n[Network]\nAddress=%s/%s\nDNS=%s\nDomains=%s\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n' "$ADDRESS" "$PREFIX" "$DNS" "$DOMAIN"
  [ -z "$GATEWAY" ] || printf 'Gateway=%s\n' "$GATEWAY"
} | put 0644 root:root /etc/systemd/network/eth0.network
echo "$HOST" | put 0644 root:root /etc/hostname
printf '127.0.0.1 localhost\n%s %s.%s %s\n::1 localhost ip6-localhost ip6-loopback\n' "$ADDRESS" "$HOST" "$DOMAIN" "$HOST" | put 0644 root:root /etc/hosts
hostname "$HOST"
# An address that DHCP gave it before must go. Otherwise it asks the server from
# that one, and gets no packages.
systemctl stop systemd-networkd.socket systemd-networkd.service >/dev/null 2>&1 || :
ip -4 addr flush dev eth0 scope global
systemctl start systemd-networkd.service
i=0
until ip -4 addr show eth0 | grep -q " $ADDRESS/"; do i=$((i + 1)); [ $i -lt 40 ] || fail "the address was not set"; sleep 0.5; done
rm -f /etc/resolv.conf
printf 'nameserver %s\nsearch %s\n' "$DNS" "$DOMAIN" | put 0644 root:root /etc/resolv.conf
systemctl disable --now systemd-resolved.service >/dev/null 2>&1 || :
# The kernel belongs to the server.
systemctl mask sys-kernel-config.mount sys-kernel-debug.mount sys-kernel-tracing.mount proc-sys-fs-binfmt_misc.automount systemd-binfmt.service >/dev/null 2>&1
systemctl reset-failed >/dev/null 2>&1 || :

if [ -z "${ADDRESS_ONLY:-}" ]; then
# The image of Ubuntu has an account of its own.
if getent passwd ubuntu >/dev/null; then userdel -r ubuntu >/dev/null 2>&1 || :; rm -f /etc/sudoers.d/*ubuntu* /etc/sudoers.d/90-*; fi
step "Loading the lists of packages"
lists
step "Installing updates"
apt --with-new-pkgs upgrade || fail "the updates could not be installed"
step "Installing the basic packages"
install_packages openssh-server sudo nftables rsyslog logrotate cron ca-certificates libpam-pwquality cracklib-runtime aide aide-common curl
fi
