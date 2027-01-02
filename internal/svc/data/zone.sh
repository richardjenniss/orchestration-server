# The time zone of the server. ZONE
step "Setting the time zone"
if [ -e "/usr/share/zoneinfo/$ZONE" ]; then
  ln -sfn "/usr/share/zoneinfo/$ZONE" /etc/localtime
  echo "$ZONE" | put 0644 root:root /etc/timezone
fi
for d in /etc/php/*/mods-available; do
  [ -d "$d" ] || continue
  v=$(basename "$(dirname "$d")")
  printf 'date.timezone = "%s"\n' "$ZONE" > "$d/orchestration-zone.ini"
  phpenmod -v "$v" orchestration-zone
  systemctl try-restart "php$v-fpm.service" || :
done
for u in cron.service rsyslog.service mariadb.service; do systemctl try-restart "$u" 2>/dev/null || :; done
