# Runs as root in a container after it has started. The output is read by the
# agent: lines with STEP are shown, and FAILED gives the reason of a failure.
# Environment: INSTALL, DESKTOP, DUSER, PACKAGES, PWHASH
fail() { echo "FAILED $*"; exit 1; }
export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8

if [ -n "$DESKTOP" ] && ! id "$DUSER" >/dev/null 2>&1; then
  command -v useradd >/dev/null || fail "a desktop needs a template with Debian or Ubuntu"
  useradd --create-home --shell /bin/bash "$DUSER" || fail "the user $DUSER could not be made"
fi
if [ -n "$PWHASH" ]; then
  echo "root:$PWHASH" | chpasswd -e || fail "the password could not be set"
  if id "$DUSER" >/dev/null 2>&1; then echo "$DUSER:$PWHASH" | chpasswd -e || fail "the password could not be set"; fi
fi
# A template that was saved from a container has no keys for SSH, as they must differ.
if command -v ssh-keygen >/dev/null && [ -d /etc/ssh ] && ! ls /etc/ssh/ssh_host_*_key >/dev/null 2>&1; then
  ssh-keygen -A >/dev/null 2>&1
  systemctl try-restart ssh.service sshd.service >/dev/null 2>&1
  systemctl is-enabled ssh.service >/dev/null 2>&1 && systemctl start ssh.service >/dev/null 2>&1
fi
[ -n "$INSTALL" ] || exit 0

want=$PACKAGES
if [ -n "$DESKTOP" ]; then
  want="$want tigervnc-standalone-server x11-xkb-utils x11-xserver-utils dbus-x11 dbus-user-session libpam-systemd xfce4-session xfce4-panel xfce4-settings xfce4-terminal xfwm4 xfdesktop4 xfce4-appfinder thunar adwaita-icon-theme fonts-dejavu-core"
fi
if [ -n "$(echo $want)" ]; then
  command -v apt-get >/dev/null || fail "a desktop or extra packages need a template with Debian or Ubuntu"
  missing=
  for p in $want; do
    dpkg-query -W -f '${Status}' "$p" 2>/dev/null | grep -q '^install ok installed' || missing="$missing $p"
  done
  if [ -n "$missing" ]; then
    echo "STEP Waiting for the internet"
    ok=
    for i in 1 2 3 4 5 6 7 8; do
      if apt-get -q -o APT::Update::Error-Mode=any update; then ok=1; break; fi
      sleep 8
    done
    [ -n "$ok" ] || fail "the container can't reach the package servers on the internet. Set a router on the server's Network page, then try again"
    for p in $missing; do
      apt-cache show "$p" >/dev/null 2>&1 || fail "there is no package with the name $p for this system"
    done
    echo "STEP Loading and installing $(echo $missing | wc -w) packages"
    # An earlier setup may still run, or may have been cut off.
    i=0
    while pgrep -x dpkg >/dev/null 2>&1 && [ $i -lt 600 ]; do i=$((i + 1)); sleep 3; done
    dpkg --force-confold --configure -a || :
    apt-get -q -y -o DPkg::Lock::Timeout=600 -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confold -f install || :
    apt-get -q -y --no-install-recommends -o DPkg::Lock::Timeout=600 -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confold install $missing || fail "the packages could not be installed"
    apt-get clean
  fi
fi
[ -n "$DESKTOP" ] || exit 0

echo "STEP Setting up the desktop"
command -v systemctl >/dev/null || fail "a desktop needs a template with systemd"
cat > /usr/local/bin/orch-desktop <<'EOF'
#!/bin/sh
# Written by the orchestration server: a desktop on a virtual screen.
. /etc/orch-desktop.conf
rm -f /tmp/.X1-lock /tmp/.X11-unix/X1
Xtigervnc :1 -geometry "$SIZE" -depth 24 -SecurityTypes None -rfbport -1 -rfbunixpath /run/orch-desktop/vnc -rfbunixmode 0600 \
  -RawKeyboard=1 -AcceptSetDesktopSize=0 -UseBlacklist=0 -nolisten tcp -desktop "$(hostname)" &
x=$!
export DISPLAY=:1 XDG_SESSION_TYPE=x11 XDG_CURRENT_DESKTOP=XFCE
i=0
until xset q >/dev/null 2>&1; do
  i=$((i + 1)); [ $i -lt 100 ] || exit 1
  sleep 0.2
done
set -- $LAYOUT
setxkbmap -layout "$1" ${2:+-variant "$2"}
xset s off
startxfce4
kill $x
EOF
chmod 755 /usr/local/bin/orch-desktop
cat > /etc/systemd/system/orch-desktop.service <<EOF
[Unit]
Description=Desktop for the orchestration server
After=systemd-user-sessions.service dbus.service systemd-logind.service

[Service]
User=$DUSER
PAMName=login
WorkingDirectory=~
RuntimeDirectory=orch-desktop
RuntimeDirectoryMode=0700
ExecStart=/usr/local/bin/orch-desktop
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable orch-desktop.service >/dev/null 2>&1
systemctl restart orch-desktop.service || fail "the desktop did not start"
