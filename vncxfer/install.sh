#!/bin/sh
# Installs (or repairs and starts) the TigerVNC transfer helper for the
# current user on macOS, then shows the pairing token. Run in Terminal:
#   curl -fsSL https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/install.sh | sh
set -eu
u=https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/vncxfer-darwin-universal
d=$(mktemp -d)
echo "Downloading the TigerVNC transfer helper..."
curl -fsSL "$u" -o "$d/vncxfer"
echo "@SHA256_DARWIN@  $d/vncxfer" | shasum -a 256 -c - >/dev/null
chmod +x "$d/vncxfer"
"$d/vncxfer" install --pair
rm -rf "$d"
