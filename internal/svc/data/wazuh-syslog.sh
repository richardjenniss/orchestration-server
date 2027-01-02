# The decoders for what the syslog server hands on. PROGRAM
step "Setting up the decoders for UniFi and MikroTik"
put 0600 root:root /root/wazuh-syslog.py <<EOF
$PROGRAM
EOF
/var/wazuh-manager/framework/python/bin/python3 -I /root/wazuh-syslog.py || { rm -f /root/wazuh-syslog.py; fail "the decoders could not be set up"; }
rm -f /root/wazuh-syslog.py
