# Nothing to set: its folder is that of the server.
[ -f /srv/tftp/boot.ipxe ] || fail "the files of the server are not there"
systemctl is-active -q tftpd-hpa.service || systemctl restart tftpd-hpa.service || fail "the TFTP server did not start"
