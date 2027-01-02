# The Wazuh agent on a computer with Debian, Ubuntu or a relative. It is a
# script of its own, for bash and sh.
# REMOVE, or URL SUM VERSION NAME TOKEN
set -eu
export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
PROXY=${PROXY:-}
say() { echo "$*"; }
stop() { echo "FAILED $*"; exit 1; }
have=$(dpkg-query -W -f='${db:Status-Status} ${Version}' wazuh-agent 2>/dev/null | sed -n 's/^installed //p') || stop "the Wazuh agent can only be installed on Debian, Ubuntu and systems based on them"
if [ -n "$REMOVE" ]; then
  [ -n "$have" ] || { say "The Wazuh agent is not installed."; exit 0; }
  apt-get -q -y -o DPkg::Lock::Timeout=600 purge wazuh-agent || stop "the Wazuh agent could not be removed"
  rm -rf /var/ossec
  say "The Wazuh agent was removed."
  exit 0
fi
command -v apt-get >/dev/null || stop "the Wazuh agent can only be installed on Debian, Ubuntu and systems based on them"
[ "$(dpkg --print-architecture)" = amd64 ] || stop "the Wazuh agent from here is only for 64-bit processors of Intel and AMD"
getent hosts "$NAME" >/dev/null || stop "this computer does not find $NAME. It has to use the DNS server of the orchestration server"
d=$(mktemp -d /var/cache/orch-wazuh.XXXXXX)
trap 'rm -rf "$d"' EXIT
chmod 0755 "$d"
f=$d/wazuh-agent.deb
if command -v curl >/dev/null; then curl -fsS --noproxy '*' -o "$f" "$URL" || stop "the package could not be loaded from the server"; else wget -q --no-proxy -O "$f" "$URL" || stop "the package could not be loaded from the server"; fi
echo "$SUM  $f" | sha256sum -c --status || stop "the package was damaged on its way"
chmod 0644 "$f"
enroll=$TOKEN
[ -z "$have" ] || [ "${AGAIN:-}" = 1 ] || enroll=
# An agent that belongs to another Wazuh starts anew with this one.
if [ -n "$have" ] && ! grep -qs "$NAME" /var/ossec/etc/ossec.conf; then
  say "The agent belonged to another Wazuh server. It is installed again."
  apt-get -q -y -o DPkg::Lock::Timeout=600 purge wazuh-agent; rm -rf /var/ossec
  have=; enroll=$TOKEN
fi
if [ -n "$enroll" ]; then export WAZUH_ENROLLMENT_TOKEN="$enroll"; fi
apt-get -q -y -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -o Dpkg::Use-Pty=0 ${PROXY:+-o "Acquire::http::Proxy=$PROXY"} --no-install-recommends install "$f" || stop "the Wazuh agent could not be installed"
unset WAZUH_ENROLLMENT_TOKEN
systemctl daemon-reload
systemctl enable wazuh-agent.service >/dev/null 2>&1 || :
systemctl restart wazuh-agent.service || stop "the Wazuh agent did not start"
i=0
until grep -qs "^status='connected'" /var/ossec/var/run/wazuh-agentd.state; do
  i=$((i + 1))
  [ $i -lt 90 ] || { tail -n 15 /var/ossec/logs/ossec.log 2>/dev/null || :; stop "the Wazuh agent is installed, but did not connect to $NAME"; }
  sleep 1
done
say "The Wazuh agent $VERSION is connected to $NAME."
