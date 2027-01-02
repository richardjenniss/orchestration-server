# Lets the Wazuh agent of the syslog server read what other devices sent.
step "Giving the messages to the Wazuh agent"
conf=/var/ossec/etc/ossec.conf
[ -f $conf ] || fail "the Wazuh agent is missing"
if ! grep -q '/var/log/wazuh-feed/' $conf; then
  cp -p $conf /root/ossec.before
  cat >> $conf <<'EOF'

<!-- Added by the orchestration server: messages of other devices. -->
<ossec_config>
  <localfile>
    <log_format>syslog</log_format>
    <location>/var/log/wazuh-feed/syslog.log</location>
    <only-future-events>no</only-future-events>
  </localfile>
  <localfile>
    <log_format>syslog</log_format>
    <location>/var/log/wazuh-feed/cef.log</location>
    <only-future-events>no</only-future-events>
  </localfile>
</ossec_config>
EOF
  for f in syslog.log cef.log; do [ -e /var/log/wazuh-feed/$f ] || { : > /var/log/wazuh-feed/$f; chown root:adm /var/log/wazuh-feed/$f; chmod 0640 /var/log/wazuh-feed/$f; }; done
  systemctl restart wazuh-agent.service || { mv -f /root/ossec.before $conf; systemctl restart wazuh-agent.service; fail "the Wazuh agent did not take the settings"; }
  rm -f /root/ossec.before
fi
