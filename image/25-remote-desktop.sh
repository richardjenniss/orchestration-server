#!/bin/bash
# The client's system once more, with the programs of the remote terminals, an X
# server and the graphics drivers of Intel and AMD. 40-assemble.sh packs only what
# this has and the client doesn't. A client loads that when somebody uses a remote
# terminal. With "web", it has the browser for web pages too, which is a pack of its own.
set -euo pipefail
K='/usr/lib/modules/*/kernel/drivers/gpu/drm'
NAME=client-rdp WEB=
if [ "${1:-}" = web ]; then
  NAME=client-web WEB=,chromium,chromium-sandbox,fonts-liberation,fonts-noto-color-emoji
fi
"$(dirname "$0")/20-client-rootfs.sh" $NAME \
  "freerdp3-x11,tigervnc-viewer,virt-viewer,gstreamer1.0-alsa,gstreamer1.0-plugins-good,openssh-client,xauth,xterm,nxproxy,openbox,fontconfig,fonts-dejavu-core,xserver-xorg-core,xserver-xorg-input-libinput,xserver-xorg-video-fbdev,x11-xserver-utils,x11-xkb-utils,cups-daemon,firmware-amd-graphics/trixie-backports,firmware-intel-graphics/trixie-backports$WEB" \
  --dpkgopt="path-include=$K/i915/*" --dpkgopt="path-include=$K/xe/*" \
  --dpkgopt="path-include=$K/amd/*" --dpkgopt="path-include=$K/radeon/*" \
  --dpkgopt='path-exclude=/usr/libexec/gcc/*'
