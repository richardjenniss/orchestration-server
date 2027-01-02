# The passwords of the two local accounts. Everything else goes through the API.
# USER PASSWORD, API_USER API_PASSWORD
step "Setting up the local logins"
hash_of() { printf '%s' "$1" | php -r 'echo password_hash(stream_get_contents(STDIN), PASSWORD_BCRYPT, ["cost" => 10]);'; }
one=$(hash_of "$PASSWORD"); two=$(hash_of "$API_PASSWORD")
case $one$two in '$2y$'*'$2y$'*) ;; *) fail "the passwords could not be prepared" ;; esac
i=0
until psql -qAt -U zabbix zabbix -c 'SELECT 1' >/dev/null 2>&1; do i=$((i + 1)); [ $i -lt 60 ] || fail "the database does not answer"; sleep 1; done
# User 1 is the first administrator of every Zabbix. The API can't change its own password without the old one.
psql -qAt -v ON_ERROR_STOP=1 -U zabbix zabbix >/dev/null <<SQL || fail "the passwords could not be set"
BEGIN;
UPDATE users SET username = '$USER', passwd = '$one', attempt_failed = 0 WHERE userid = 1;
UPDATE users SET passwd = '$two', attempt_failed = 0 WHERE username = '$API_USER';
DELETE FROM sessions WHERE userid IN (SELECT userid FROM users WHERE userid = 1 OR username = '$API_USER');
COMMIT;
SQL
