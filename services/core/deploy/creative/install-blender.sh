#!/bin/sh
set -eu
cd /opt/oac-creative
if [ ! -x blender/blender ]; then
  # Some build networks cannot reach the primary distribution host.
  blender_sha=cb46b4a3f2cb033e4a1813d024ca5b184bd8738194e5aca8e6d313cd8a4cde4e
  for base in https://download.blender.org/release https://mirrors.ocf.berkeley.edu/blender/release https://ftp.halifax.rwth-aachen.de/blender/release; do
    if curl -fsSL --proto '=https' --connect-timeout 15 --max-time 240 -o blender.tar.xz "$base/Blender5.2/blender-5.2.6-linux-x64.tar.xz" &&
        printf '%s  blender.tar.xz\n' "$blender_sha" | sha256sum -c -; then
      break
    fi
    rm -f blender.tar.xz
  done
  test -f blender.tar.xz || { echo 'No verified Blender archive available' >&2; exit 1; }
  mkdir blender
  tar -xJf blender.tar.xz --strip-components=1 -C blender
  rm blender.tar.xz
fi
