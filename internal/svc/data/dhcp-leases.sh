# Takes over the addresses that are in use, from a list that the server put here.
systemctl stop kea-dhcp4-server.service
rm -f /var/lib/kea/kea-leases4.csv*
install -d -o _kea -g _kea -m 0750 /var/lib/kea
install -o _kea -g _kea -m 0640 /root/leases.csv /var/lib/kea/kea-leases4.csv
rm -f /root/leases.csv
