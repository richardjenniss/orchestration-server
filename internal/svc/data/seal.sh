# The last step: the list of files that the daily check compares with (CIS 6.3).
step "Recording the files for the daily integrity check"
apt clean
systemctl enable dailyaidecheck.timer >/dev/null 2>&1 || :
aideinit --yes --force >/dev/null 2>&1 || echo "NOTE the list of files could not be made"
