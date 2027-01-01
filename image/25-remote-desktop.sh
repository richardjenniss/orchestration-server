#!/bin/bash
# The client's system once more, with FreeRDP, an X server and the graphics
# drivers of Intel and AMD. 40-assemble.sh packs only what this has and the
# client doesn't. A client loads that when somebody uses a remote desktop.
set -euo pipefail
K='/usr/lib/modules/*/kernel/drivers/gpu/drm'
"$(dirname "$0")/20-client-rootfs.sh" client-rdp \
  "freerdp3-x11,xserver-xorg-core,xserver-xorg-input-libinput,xserver-xorg-video-fbdev,x11-xserver-utils,x11-xkb-utils,cups-daemon,firmware-amd-graphics/trixie-backports,firmware-intel-graphics/trixie-backports" \
  --dpkgopt="path-include=$K/i915/*" --dpkgopt="path-include=$K/xe/*" \
  --dpkgopt="path-include=$K/amd/*" --dpkgopt="path-include=$K/radeon/*" \
  --dpkgopt='path-exclude=/usr/libexec/gcc/*'
