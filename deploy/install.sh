#!/bin/sh
# Builds whatsapp-gateway from this checkout and installs it as a new release:
# /opt/whatsapp-gateway/releases/<time>-<commit>, with current pointing at it.
# Restarts the service if it's running. Run from the checkout: sudo deploy/install.sh
set -eu
cd "$(dirname "$0")/.."
GO=/usr/local/go/bin/go
owner=$(stat -c %U .)
commit=$(sudo -u "$owner" git rev-parse --short HEAD 2>/dev/null || echo nogit)
if [ -n "$(sudo -u "$owner" git status --porcelain 2>/dev/null)" ]; then commit="$commit-dirty"; fi
release="$(date -u +%Y%m%d-%H%M%S)-$commit"

sudo -u "$owner" env CGO_ENABLED=0 "$GO" build -trimpath -ldflags="-s -w" -o "/tmp/whatsapp-gateway-$release" .
install -d -m 755 /opt/whatsapp-gateway/releases/"$release"
install -m 755 "/tmp/whatsapp-gateway-$release" /opt/whatsapp-gateway/releases/"$release"/whatsapp-gateway
rm -f "/tmp/whatsapp-gateway-$release"
ln -sfn "releases/$release" /opt/whatsapp-gateway/current.new
mv -T /opt/whatsapp-gateway/current.new /opt/whatsapp-gateway/current
install -m 755 deploy/wa-gateway /usr/local/sbin/wa-gateway
echo "installed $release"
if systemctl is-active --quiet whatsapp-gateway; then
  systemctl restart whatsapp-gateway
  echo "restarted whatsapp-gateway"
fi
