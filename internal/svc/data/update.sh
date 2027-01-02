# Updates of the system. PROXY
step "Loading the lists of packages"
lists
step "Installing updates"
apt --with-new-pkgs upgrade || fail "the updates could not be installed"
apt --purge autoremove || :
