# Starts or stops the DHCP server. VERB
systemctl "$VERB" kea-dhcp4-server.service || fail "the DHCP server did not $VERB"
