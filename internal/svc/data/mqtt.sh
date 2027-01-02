# The MQTT broker Mosquitto, from the packages of Debian. Runs again for an update.
# PROXY
step "Installing Mosquitto"
installed mosquitto && installed mosquitto-clients || install_packages mosquitto mosquitto-clients
getent group ssl-cert >/dev/null || groupadd --system ssl-cert
usermod -aG ssl-cert mosquitto # for the key of the certificate
systemctl enable mosquitto.service >/dev/null 2>&1
echo "VERSION $(dpkg-query -W -f='${Version}' mosquitto | sed 's/^[0-9]*://; s/-.*//')"
