# What the syslog server does with the messages.
# DAYS GB, NAMES: lines with an address and a name, LOCAL: addresses whose messages are
# not for Wazuh, WAZUH: 1 when its agent is here, SELF: the address of this container
step "Setting up the syslog server"
keep=$(printf 'DAYS=%s\nGB=%s' "$DAYS" "$GB")
if [ "$keep" != "$(cat /etc/orchestration-syslog 2>/dev/null)" ]; then
  printf '%s\n' "$keep" | put 0644 root:root /etc/orchestration-syslog
  systemctl restart syslog-clean.service
fi
# Names for the lines that Wazuh gets. rsyslog looks them up by the address.
{
  printf '{"version":1,"nomatch":"","type":"string","table":['
  printf '%s\n' "$NAMES" | awk 'NF == 2 { printf "%s{\"index\":\"%s\",\"value\":\"%s\"}", n++ ? "," : "", $1, $2 } END { if (!n) printf "{\"index\":\"0.0.0.0\",\"value\":\"none\"}" }'
  printf ']}\n'
} | put 0644 root:root /etc/rsyslog-names.json
quiet=
for a in $LOCAL; do quiet="$quiet${quiet:+,}\"$a\""; done
new=$({
  cat <<'EOF'
# Written by the orchestration server. Own settings belong into a file of their own.
global(DefaultNetstreamDriver="ossl"
  DefaultNetstreamDriverCAFile="/etc/ssl/certs/ca-certificates.crt"
  DefaultNetstreamDriverCertFile="/etc/ssl/orchestration/service.crt"
  DefaultNetstreamDriverKeyFile="/etc/ssl/orchestration/service.key"
  maxMessageSize="64k" net.enableDNS="off" net.permitACLWarning="off")
module(load="imudp")
module(load="imptcp")
module(load="imrelp" ruleset="devices")
module(load="imtcp" StreamDriver.Name="ossl" StreamDriver.Mode="1" StreamDriver.AuthMode="anon" MaxSessions="500" KeepAlive="on")
lookup_table(name="names" file="/etc/rsyslog-names.json" reloadOnHUP="on")

# One line is: time, severity, facility, and the message as it came. Times are in UTC.
template(name="devfile" type="string" string="/var/log/remote/%fromhost-ip%/%timegenerated:1:10:date-rfc3339,date-utc%.log")
template(name="devline" type="string" string="%timegenerated:::date-rfc3339,date-utc% %syslogseverity-text% %syslogfacility-text% %$.text:::drop-last-lf%\n")
template(name="feedsyslog" type="string" string="%timegenerated:::date-rfc3164,date-utc% %$.name% %$.tag%%msg:::sp-if-no-1st-sp%%msg:::drop-last-lf%\n")
template(name="feedcef" type="string" string="%timegenerated:::date-rfc3339,date-utc% %$.name% %$.cef%\n")

ruleset(name="devices" queue.type="LinkedList" queue.size="200000" queue.workerThreads="1") {
  # MikroTik ends each CEF message with CR and LF. rsyslog writes a CR as #015.
  set $.text = replace(replace($rawmsg-after-pri, "#015#012", ""), "#015", "");
  if ($.text == "") then stop
  action(type="omfile" dynaFile="devfile" template="devline" dynaFileCacheSize="200" fileOwner="root" fileGroup="adm" fileCreateMode="0640" dirCreateMode="0750" asyncWriting="on" flushInterval="1" ioBufferSize="64k")
EOF
  if [ "$WAZUH" = 1 ]; then
    [ -z "$quiet" ] || printf '  if ($fromhost-ip == [%s]) then stop\n' "$quiet"
    cat <<'EOF'
  set $.name = lookup("names", $fromhost-ip);
  if ($.name == "") then set $.name = $fromhost-ip;
  set $.cef = re_extract($.text, '(CEF:[0-9]+[|].*)', 0, 1, '');
  if ($.cef != "") then {
    action(type="omfile" file="/var/log/wazuh-feed/cef.log" template="feedcef" fileOwner="root" fileGroup="adm" fileCreateMode="0640" asyncWriting="on" flushInterval="1" ioBufferSize="64k")
  } else {
    set $.tag = $syslogtag;
    # In the newer format (RFC 5424), the name of the program has no colon, which Wazuh looks for.
    if ($protocol-version == "1") then {
      if ($procid == "-") then set $.tag = $app-name & ":"; else set $.tag = $app-name & "[" & $procid & "]:";
    }
    action(type="omfile" file="/var/log/wazuh-feed/syslog.log" template="feedsyslog" fileOwner="root" fileGroup="adm" fileCreateMode="0640" asyncWriting="on" flushInterval="1" ioBufferSize="64k")
  }
EOF
  fi
  cat <<'EOF'
}
# Its own messages, next to those of the others.
template(name="selffile" type="string" string="/var/log/remote/SELF/%timegenerated:1:10:date-rfc3339,date-utc%.log")
template(name="selfline" type="string" string="%timegenerated:::date-rfc3339,date-utc% %syslogseverity-text% %syslogfacility-text% %timegenerated:::date-rfc3339% %hostname% %syslogtag%%msg:::sp-if-no-1st-sp%%msg:::drop-last-lf%\n")
action(type="omfile" dynaFile="selffile" template="selfline" fileOwner="root" fileGroup="adm" fileCreateMode="0640" dirCreateMode="0750" asyncWriting="on" flushInterval="1" ioBufferSize="16k")
input(type="imudp" port="514" ruleset="devices" rcvbufSize="8m")
input(type="imptcp" port="514" ruleset="devices" keepAlive="on")
input(type="imtcp" port="6514" ruleset="devices")
# Containers of this server, see syslog-client.sh. The firewall lets only those in.
input(type="imrelp" port="2514" keepAlive="on" maxDataSize="64k")
EOF
} | sed "s/SELF/$SELF/")
at=/etc/rsyslog.d/50-orchestration-server.conf
if [ "$new" = "$(cat $at 2>/dev/null)" ] && systemctl is-active -q rsyslog.service; then
  systemctl kill -s HUP --kill-whom=main rsyslog.service # reads the names again
else
  [ ! -f $at ] || cp -p $at /root/rsyslog.before
  printf '%s\n' "$new" | put 0640 root:root $at
  why=$(rsyslogd -N1 2>&1) || {
    if [ -f /root/rsyslog.before ]; then mv -f /root/rsyslog.before $at; else rm -f $at; fi
    fail "the settings of the syslog server are not valid: $(printf '%s' "$why" | grep -i error | head -n 1)"
  }
  rm -f /root/rsyslog.before
  systemctl restart rsyslog.service || fail "the syslog server did not start"
fi
