# When something arrived last from FROM, such as 10-77-0-100. Empty files don't count.
d=/var/lib/netflow/flows/live/$FROM
i=0
while [ ! -d "$d" ] && [ $i -lt 10 ]; do sleep 0.5; i=$((i + 1)); done
[ ! -d "$d" ] || echo "SEEN $(find "$d" -printf '%T@\n' | sort -n | tail -n 1 | cut -d. -f1)"
