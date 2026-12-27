#!/bin/sh
set -eu
# Reused after the /opt payload is extracted into the E2B base image.
apt-get update
apt-get install -y --no-install-recommends ca-certificates curl unzip zip xz-utils \
  python3 python3-pip python3-venv git ripgrep ffmpeg fontconfig \
  libgl1 libegl1 libx11-6 libxi6 libxrender1 libxfixes3 libxxf86vm1 libxkbcommon0 libsm6 libgomp1 \
  fonts-noto-core fonts-noto-cjk fonts-noto-color-emoji fonts-liberation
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
if [ "${1:-}" != "--system-only" ]; then
  python3 -m venv mcp
  mcp/bin/pip install --disable-pip-version-check --no-cache-dir --only-binary=:all: --require-hashes -r blender.lock
  npm ci --omit=dev --ignore-scripts --no-audit --no-fund
  # Installs Chromium and Chrome Headless Shell 149.0.7827.55 (Chrome for Testing) pinned by Playwright 1.61.1.
  PLAYWRIGHT_BROWSERS_PATH=/opt/oac-creative/browsers node node_modules/playwright/cli.js install chromium
  # Playwright exposes no archive hook, so verify every extracted file against the upstream archive's digest; README explains how to recompute it.
  (cd /opt/oac-creative/browsers/chromium_headless_shell-*/chrome-headless-shell-linux64 \
    && find . -type f | LC_ALL=C sort | xargs sha256sum | sha256sum) \
    | grep -q '^d274293ec131c7dc669ffc6e7ab447a70ed75caee42ea1b611400fcac2eec9ae ' \
    || { echo 'Chrome Headless Shell digest mismatch' >&2; exit 1; }
fi
node node_modules/playwright/cli.js install-deps chromium
rm -rf /var/lib/apt/lists/*
fc-cache -f
PLAYWRIGHT_BROWSERS_PATH=/opt/oac-creative/browsers node configure.mjs
# The E2B builder carries /usr/local/bin and /opt, so these links survive packaging.
ln -sf /opt/oac-creative/blender/blender /usr/local/bin/blender
ln -sf /opt/oac-creative/blender-mcp /usr/local/bin/blender-mcp
ln -sf /opt/oac-creative/check.mjs /usr/local/bin/oac-creative-check
ln -sf /opt/oac-creative/node_modules/hyperframes/bin/hyperframes.mjs /usr/local/bin/hyperframes
# Codex dispatches its own apply_patch implementation when invoked by that name.
if [ -x /usr/local/bin/codex ]; then ln -sf codex /usr/local/bin/apply_patch; fi
chmod -R a+rX /opt/oac-creative
chmod 0755 /opt/oac-creative/check.mjs /opt/oac-creative/blender-mcp
chown 1000:1000 tool-env.json
chmod 0600 tool-env.json
