# Runs as root in a container of this server, before the script that follows.
# Lines with STEP name what happens now, FAILED gives the reason of a failure.
set -eu
export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
umask 022
fail() { echo "FAILED $*"; exit 1; }
step() { echo "STEP $*"; }
put() { # put MODE OWNER:GROUP PATH : writes its input there
  mkdir -p "$(dirname "$3")"
  rm -f "$3.new"
  (umask 077; cat > "$3.new")
  chown "$2" "$3.new"; chmod "$1" "$3.new"; mv -f "$3.new" "$3"
}
installed() { [ "$(dpkg-query -W -f='${db:Status-Status}' "$1" 2>/dev/null)" = installed ]; }
# The packages come through the server, which may have another way to the
# internet than the container.
apt() { apt-get -q -y -o DPkg::Lock::Timeout=600 -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold ${PROXY:+-o "Acquire::http::Proxy=$PROXY"} "$@"; }
lists() {
  for i in 1 2 3 4 5; do
    if apt -o APT::Update::Error-Mode=any update; then return 0; fi
    sleep 5
  done
  fail "the package servers of Debian can't be reached. The server needs the internet for this, through the router under Network or a second adapter"
}
install_packages() { apt --no-install-recommends install "$@" || fail "the packages could not be installed"; }
# hashed makes what /etc/shadow holds from the password in $1, which is not
# shown in any list of processes.
hashed() {
  printf '%s' "$1" | perl -e 'local $/; my $p = <STDIN>; open my $r, "<", "/dev/urandom" or die; read $r, my $b, 20; my @c = (".", "/", 0..9, "A".."Z", "a".."z"); print crypt($p, "\$y\$j9T\$" . join("", map { $c[ord($_) & 63] } split //, $b));'
}
