# The TFTP server tftpd-hpa, from the packages of Debian. Runs again for an update. PROXY
# The files are those of the server, which shows its folder here. Nobody can write to it.
step "Installing the TFTP server"
installed tftpd-hpa || install_packages tftpd-hpa
put 0644 root:root /etc/default/tftpd-hpa <<'EOF'
# Written by the orchestration server.
TFTP_USERNAME="tftp"
TFTP_DIRECTORY="/srv/tftp"
TFTP_ADDRESS="0.0.0.0:69"
TFTP_OPTIONS="--secure --ipv4 --verbose"
EOF
systemctl enable tftpd-hpa.service >/dev/null 2>&1
systemctl restart tftpd-hpa.service || fail "the TFTP server did not start"
echo "VERSION $(dpkg-query -W -f='${Version}' tftpd-hpa | sed 's/^[0-9]*://; s/-.*//')"
