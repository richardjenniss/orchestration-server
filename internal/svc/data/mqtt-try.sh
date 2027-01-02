# Sends a message through the broker and waits for it. NAME TLS USER PASSWORD
systemctl is-active -q mosquitto.service || fail "the broker does not run in the container"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
# In a file, so that no list of processes shows the password.
printf -- '-h %s\n-p %s\n-u %s\n-P %s\n--cafile /etc/ssl/certs/ca-certificates.crt\n-t orchestration/test/%s\n' "$NAME" "$TLS" "$USER" "$PASSWORD" "$$" > "$t/mosquitto_sub"
cp "$t/mosquitto_sub" "$t/mosquitto_pub"
export XDG_CONFIG_HOME="$t"
mosquitto_sub -C 1 -W 15 > "$t/got" 2> "$t/why" & p=$!
i=0
while kill -0 $p 2>/dev/null && [ $i -lt 30 ]; do
  mosquitto_pub -m hello 2> "$t/why2" || { cat "$t/why2"; kill $p 2>/dev/null; fail "the broker refuses this server: $(head -n 1 "$t/why2")"; }
  sleep 0.5; i=$((i + 1))
done
wait $p || :
[ "$(cat "$t/got")" = hello ] || fail "a test message did not come back: $(head -n 1 "$t/why")"
