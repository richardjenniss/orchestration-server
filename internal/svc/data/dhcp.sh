# The DHCP server Kea, from the packages of Debian. Runs again for an update. PROXY
# It starts only when the server says so, because two in one network disturb each other.
step "Installing Kea"
installed kea-dhcp4-server || {
  # Its package starts it right away, and for everybody.
  printf '#!/bin/sh\nexit 101\n' | put 0755 root:root /usr/sbin/policy-rc.d
  install_packages kea-dhcp4-server || :
  rm -f /usr/sbin/policy-rc.d
  installed kea-dhcp4-server || fail "the packages could not be installed"
  echo '{"Dhcp4":{"interfaces-config":{"interfaces":[]}}}' | put 0644 root:root /etc/kea/kea-dhcp4.conf
}
systemctl disable kea-dhcp4-server.service >/dev/null 2>&1 || :
echo "VERSION $(dpkg-query -W -f='${Version}' kea-dhcp4-server | sed 's/^[0-9]*://; s/-.*//')"
