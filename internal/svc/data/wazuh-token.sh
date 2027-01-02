# A key with which agents join. NAME, TTL such as 2h, USES, WHO: shown in the list of keys
# OLD: the name of an agent that may be there from before
bin=/var/wazuh-manager/bin/wazuh-manager-authd
$bin --purge-enrollment-tokens --force >/dev/null 2>&1 || :
t=$($bin --create-enrollment-token --address "$NAME" --ttl "$TTL" --max-uses "$USES" --description "$WHO" | grep -E '^[A-Za-z0-9+/=_.:-]{20,}$' | tail -n 1)
[ -n "$t" ] || fail "Wazuh gave no key for the agent"
echo "TOKEN $t"
