#!/bin/sh
# Installs whatsapp-calls (the calls/ folder) as a new release:
# /opt/whatsapp-calls/releases/<time>, with current pointing at it, then restarts the service if
# it's running. Run from the checkout: sudo deploy/install-calls.sh
# Restarting drops any call in progress; the linked device stays linked (its keys are in
# /var/lib/whatsapp-calls).
set -eu
cd "$(dirname "$0")/.."
release="$(date -u +%Y%m%d-%H%M%S)"
dir=/opt/whatsapp-calls/releases/$release
install -d -m 755 "$dir"
install -m 644 calls/package.json calls/package-lock.json calls/server.mjs "$dir"/
# The exact packages in package-lock.json; --ignore-scripts: none of their install scripts run
# (node-datachannel ships its native module prebuilt).
(cd "$dir" && HOME=/root npm ci --omit=dev --ignore-scripts --no-audit --no-fund --loglevel=error)
chown -R root:root "$dir"
ln -sfn "releases/$release" /opt/whatsapp-calls/current.new
mv -T /opt/whatsapp-calls/current.new /opt/whatsapp-calls/current
echo "installed $release"
if systemctl is-active --quiet whatsapp-calls; then
  systemctl restart whatsapp-calls
  echo "restarted whatsapp-calls"
fi
# Keep the last five releases.
ls -1d /opt/whatsapp-calls/releases/* | head -n -5 | xargs -r rm -rf
