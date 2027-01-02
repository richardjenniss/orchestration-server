# ACTION of talk.py
systemctl is-active -q home-assistant.service || fail "Home Assistant does not run in the container"
talk "$ACTION" || exit 1
