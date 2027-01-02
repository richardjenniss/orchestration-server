# Sends the log of this container to the syslog server of this server, or stops that.
# It needs only rsyslog, so it fits into every container with Debian or Ubuntu. RELP
# confirms each message. What can't be sent waits on the disk. SERVER: its address, or
# empty. FILES: lines with a name and a pattern of log files that a program writes by
# itself. PROXY
at=/etc/rsyslog.d/60-orchestration-syslog.conf
if [ -z "$SERVER" ]; then
  step "Ending the connection to the syslog server"
  if [ -f $at ]; then
    rm -f $at
    systemctl restart rsyslog.service || fail "rsyslog did not start"
    rm -f /var/spool/rsyslog/orchestration*
  fi
else
  step "Sending the log to the syslog server"
  installed rsyslog-relp || { lists; install_packages rsyslog rsyslog-relp; }
  install -d -o root -g adm -m 0700 /var/spool/rsyslog
  # On Ubuntu rsyslog gives up its rights, and has to write there.
  chown "$(sed -n 's/^\$PrivDropToUser //p' /etc/rsyslog.conf | grep . || echo root)" /var/spool/rsyslog
  {
    cat <<'EOF'
# Written by the orchestration server.
module(load="omrelp")
template(name="orchestration" type="string" string="<%PRI%>%TIMESTAMP:::date-rfc3339% %HOSTNAME% %syslogtag%%msg:::sp-if-no-1st-sp%%msg:::drop-last-lf%")
ruleset(name="orchestration") {
  action(type="omrelp" target="SERVER" port="2514" template="orchestration" timeout="30"
    queue.type="LinkedList" queue.size="20000" queue.filename="orchestration" queue.maxDiskSpace="500m" queue.saveOnShutdown="on" queue.timeoutEnqueue="0"
    action.resumeRetryCount="-1" action.resumeInterval="10" action.resumeIntervalMax="60")
}
call orchestration
EOF
    [ -z "$FILES" ] || echo 'module(load="imfile")'
    printf '%s\n' "$FILES" | while read -r tag f; do
      [ -n "$f" ] || continue
      printf 'input(type="imfile" file="%s" tag="%s:" ruleset="orchestration" reopenOnTruncate="on" freshStartTail="on")\n' "$f" "$tag"
    done
  } | sed "s/\"SERVER\"/\"$SERVER\"/" | put 0644 root:root $at.new
  if ! cmp -s $at.new $at || ! systemctl is-active -q rsyslog.service; then
    [ ! -f $at ] || cp -p $at /root/rsyslog.before
    mv -f $at.new $at
    rsyslogd -N1 >/dev/null 2>&1 || {
      if [ -f /root/rsyslog.before ]; then mv -f /root/rsyslog.before $at; else rm -f $at; fi
      fail "the settings for the syslog server are not valid"
    }
    rm -f /root/rsyslog.before
    systemctl restart rsyslog.service || fail "rsyslog did not start"
  fi
  rm -f $at.new
fi
