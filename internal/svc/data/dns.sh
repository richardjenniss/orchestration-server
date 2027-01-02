# The DNS server BIND, from the packages of Debian. Runs again for an update. PROXY
step "Installing BIND"
installed bind9 || install_packages bind9
# No lookups over IPv6, which the container does not have.
sed -i 's/^OPTIONS=.*/OPTIONS="-u bind -4"/' /etc/default/named
systemctl enable named.service >/dev/null 2>&1
echo "VERSION $(dpkg-query -W -f='${Version}' bind9 | sed 's/^[0-9]*://; s/-.*//')"
