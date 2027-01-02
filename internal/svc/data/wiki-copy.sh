# A copy of all pages that opens without MediaWiki.
step "Writing all pages"
cd /var/lib/mediawiki
setpriv --reuid=www-data --regid=www-data --init-groups -- php maintenance/run.php ./extensions/OrchestrationServer/copy.php /var/lib/orchestration-wiki/copy.zip || fail "the readable copy could not be made"
