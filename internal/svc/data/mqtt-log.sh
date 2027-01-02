# The newest lines about connections, for readVisits. They begin with the time in seconds.
{ cat /var/log/mosquitto/mosquitto.log.1 2>/dev/null || :; cat /var/log/mosquitto/mosquitto.log 2>/dev/null || :; } | grep -aE ': (New c|Client )' | tail -n 5000 || :
