# Settings inside of the wiki. CONFIG: what LocalSettings.php reads, INPUT: what setup.php reads, both JSON
step "Setting up the wiki"
printf '%s' "$CONFIG" | put 0640 root:www-data /etc/mediawiki/orchestration.json
cd /var/lib/mediawiki
printf '%s' "$INPUT" | setpriv --reuid=www-data --regid=www-data --init-groups -- php maintenance/run.php ./extensions/OrchestrationServer/setup.php || fail "the wiki could not be set up"
