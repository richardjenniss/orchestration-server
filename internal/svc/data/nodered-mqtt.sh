# The broker of this server for the flows. MQTT_HOST MQTT_PORT MQTT_USER MQTT_PASSWORD
step "Connecting Node-RED with the MQTT broker"
for k in MQTT_HOST MQTT_PORT MQTT_USER MQTT_PASSWORD; do eval "printf '%s=\"%s\"\n' $k \"\$$k\""; done | put 0600 root:root /etc/node-red/env
systemctl restart node-red.service || fail "Node-RED did not start"
