# The sign-in and the basic settings. PEOPLE (for orch-signin) LDAP TALK CA_TOOL COMPONENT MANIFEST INPUT for talk.py
step "Setting up the sign-in"
at=/var/lib/home-assistant
lib=/usr/local/lib/home-assistant
before=$(cat /etc/home-assistant/auth.yaml "$at/config/custom_components/orchestration_server/"*.* "$lib/ca.py" "$lib/authority" 2>/dev/null | sha256sum)
printf '%s' "$PEOPLE" | put 0640 root:homeassistant /etc/home-assistant/people.json
{
  [ -z "$LDAP" ] || printf -- '- type: command_line\n  name: Account of the LDAP server\n  command: /usr/local/bin/orch-signin\n  args: [/etc/home-assistant/people.json, home]\n  meta: true\n'
  printf -- '- type: homeassistant\n'
} | put 0644 root:root /etc/home-assistant/auth.yaml
printf '%s' "$CA_TOOL" | put 0644 root:root "$lib/ca.py"
cp /usr/local/share/ca-certificates/orchestration.crt "$lib/authority"
printf '%s' "$TALK" | put 0644 root:root "$lib/talk.py"
[ -d "$at/config/custom_components" ] || install -d -o homeassistant -g homeassistant -m 0750 "$at/config/custom_components"
printf '%s' "$MANIFEST" | put 0644 root:root "$at/config/custom_components/orchestration_server/manifest.json"
printf '%s' "$COMPONENT" | put 0644 root:root "$at/config/custom_components/orchestration_server/__init__.py"
after=$(cat /etc/home-assistant/auth.yaml "$at/config/custom_components/orchestration_server/"*.* "$lib/ca.py" "$lib/authority" | sha256sum)
if [ "$before" != "$after" ] || ! systemctl is-active -q home-assistant.service; then
  step "Starting Home Assistant"
  systemctl restart home-assistant.service || fail "Home Assistant did not start"
fi
step "Setting up Home Assistant"
code=0; talk setup || code=$?
if [ $code = 3 ]; then
  # Its local login has another password, as after a restore.
  systemctl stop home-assistant.service
  talk reset || exit 1
  systemctl start home-assistant.service || fail "Home Assistant did not start"
  code=0; talk setup || code=$?
  [ $code != 3 ] || fail "Home Assistant refuses the local login"
fi
[ $code = 0 ] || exit 1
