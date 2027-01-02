# Signs in to Node-RED. INPUT for talk.js
systemctl is-active -q node-red.service || fail "Node-RED does not run in the container"
printf '%s' "$INPUT" | (cd /var/lib/node-red && setpriv --reuid=node-red --regid=node-red --clear-groups /usr/local/lib/node-red/bin/node /usr/local/lib/node-red/talk.js) || exit 1
