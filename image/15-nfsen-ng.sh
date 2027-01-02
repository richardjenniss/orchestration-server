#!/bin/bash
# nfsen-ng, the web page for NetFlow, OpenSwoole for PHP, which it needs, and nfdump.
# Debian has neither of the first two, and its nfdump is older than 1.7.9, which fixed
# how the collector reads damaged reports. The server puts this archive into the container of its NetFlow server.
# Every source is fixed by its commit; those of the libraries are in composer.lock.
. "$(dirname "$0")/common.sh"
NFSEN=61009d247cd1a93c449dd730ed078b4f5cc55e41    # v1.0.0-beta.7
SWOOLE=17d1810bfd2798bba37eb8a24e623d7f85f7a63c   # v26.11.1
NFDUMP=26c11d8bdae1e245e92eaeecd4060ad3bb3fce4e   # v1.7.11
b="$WORK/nfsen-build"
mmrootfs "$b" ca-certificates,git,php8.4-dev,build-essential,composer,unzip,libssl-dev,libcurl4-openssl-dev,zlib1g-dev,php8.4-curl,php8.4-mbstring,php8.4-xml,autoconf,automake,libtool,pkg-config,flex,bison,liblz4-dev,libzstd-dev,libbz2-dev
cp "${CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}" "$b/etc/ssl/certs/ca-certificates.crt"
cp --remove-destination -L /etc/resolv.conf "$b/etc/resolv.conf"
trap 'umount "$b/proc" "$b/dev" 2>/dev/null || :' EXIT
mount -t proc proc "$b/proc"; mount --bind /dev "$b/dev"
chroot "$b" env -u SSL_CERT_FILE -u GIT_SSL_CAINFO -u CURL_CA_BUNDLE HOME=/root LC_ALL=C.UTF-8 PATH=/usr/sbin:/usr/bin:/sbin:/bin COMPOSER_ALLOW_SUPERUSER=1 /bin/bash -euo pipefail -s "$NFSEN" "$SWOOLE" "$NFDUMP" <<'IN'
get() { git init -q "$1"; git -C "$1" fetch -q --depth 1 "https://github.com/$2" "$3"; git -C "$1" checkout -q FETCH_HEAD; }
get /src/swoole openswoole/ext-openswoole "$2"
get /src/nfsen mbolli/nfsen-ng "$1"
get /src/nfdump phaag/nfdump "$3"
cd /src/swoole
phpize8.4 >/dev/null
./configure --with-php-config=/usr/bin/php-config8.4 --enable-sockets --enable-openssl --enable-http2 --enable-hook-curl >/dev/null
make -j"$(nproc)" >/dev/null 2>/src/make.log || { tail -n 30 /src/make.log; exit 1; }
strip modules/openswoole.so
cd /src/nfdump
./autogen.sh >/dev/null 2>&1
./configure --disable-shared --enable-static >/dev/null
make -j"$(nproc)" >/dev/null 2>/src/make.log || { tail -n 30 /src/make.log; exit 1; }
make DESTDIR=/src/nfdump-out install >/dev/null
cd /src/nfsen
# This would need one more extension. In a local network pages need no compression.
grep -q -- '->withBrotli(dynamicLevel: 5)' backend/app.php
sed -i '/->withBrotli(dynamicLevel: 5)/d' backend/app.php
composer install --no-dev --no-interaction --no-progress --no-plugins --no-scripts --prefer-source --optimize-autoloader --ignore-platform-req='ext-*'
mkdir -p /out/nfsen-ng/swoole /out/nfsen-ng/nfdump
for p in nfdump nfcapd; do strip -o /out/nfsen-ng/nfdump/$p /src/nfdump-out/usr/local/bin/$p; /out/nfsen-ng/nfdump/$p -V; done
cp /src/nfdump/LICENSE /out/nfsen-ng/nfdump/
cp -a backend frontend vendor composer.json LICENSE /out/nfsen-ng/
cp /src/swoole/modules/openswoole.so /out/nfsen-ng/swoole/
cp /src/swoole/LICENSE /out/nfsen-ng/swoole/
find /out \( -name .git -o -name .github -o -name tests -o -name test -o -name docs \) -prune -exec rm -rf {} +
IN
mkdir -p "$WORK/nfsen-ng"
tar -C "$b/out" --sort=name --owner=0 --group=0 --numeric-owner -czf "$WORK/nfsen-ng/nfsen-ng.tar.gz" nfsen-ng
ls -l "$WORK/nfsen-ng/nfsen-ng.tar.gz"
